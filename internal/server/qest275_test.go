package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fimreal/gitweb/internal/provider"
	"github.com/fimreal/gitweb/internal/registry"
)

func doRequest(t *testing.T, r http.Handler, method, target, auth string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Host = "localhost:8080"
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestGitHubGoTextPreviewSucceeds 复现场景一：GitHub 项目查看 .go 文件走文本
// 预览（handleTextPage → FetchStream）。plain / identity / gzip 三种真实上游
// 响应都必须返回 200 与源码；此前 gzip 或显式 identity 都会落成 502。
func TestGitHubGoTextPreviewSucceeds(t *testing.T) {
	const source = "package main\n\nfunc main() {\n\tprintln(\"hello\")\n}\n"
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte(source)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		encoding string
		body     []byte
	}{
		{"plain", "", []byte(source)},
		{"identity", "identity", []byte(source)},
		{"gzip", "gzip", compressed.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sawPath, sawAuth, sawEncoding string
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawPath = r.URL.Path
				sawAuth = r.Header.Get("Authorization")
				sawEncoding = r.Header.Get("Accept-Encoding")
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.Write(tc.body)
			}))
			defer up.Close()

			prov := provider.NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, up.URL)
			r, reg := newTestServerWithProvider(t, prov, "")
			if _, err := reg.Register(up.URL+"/o/repo", "site", "main", "github", nil, false); err != nil {
				t.Fatalf("register: %v", err)
			}

			w := doRequest(t, r, http.MethodGet, "/site/main.go?preview=auto&per_page=100", "Bearer gh-token")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s, want 200", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "package main") || !strings.Contains(w.Body.String(), "println") {
				t.Errorf("body missing .go source: %s", w.Body.String())
			}
			if sawPath != "/o/repo/raw/main/main.go" {
				t.Errorf("upstream path = %q, want /o/repo/raw/main/main.go", sawPath)
			}
			if sawAuth != "token gh-token" {
				t.Errorf("upstream Authorization = %q, want token gh-token", sawAuth)
			}
			if sawEncoding != "identity" {
				t.Errorf("upstream Accept-Encoding = %q, want identity", sawEncoding)
			}
		})
	}
}

// TestGiteaAuthTextPreviewAndTree 复现场景二：Gitea 私有仓库走运行时凭据或
// 预置凭据。上游模拟真实 Gitea 的行为——web /raw/ 路由不认 token 头而跳登录，
// 只有 API raw 与 API tree 端点认 Authorization。两个入口都必须成功，且匿名
// 访问要得到 401 而不是 502 / 登录页。
func TestGiteaAuthTextPreviewAndTree(t *testing.T) {
	const source = "package main\n\nfunc main() {}\n"
	const token = "gitea-secret-token"

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/repos/"):
			if r.Header.Get("Authorization") != "token "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/raw/main.go") {
				if r.URL.Query().Get("ref") != "main" {
					http.NotFound(w, r)
					return
				}
				w.Write([]byte(source))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/git/trees/main") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tree": []map[string]any{{"path": "main.go", "type": "blob", "size": len(source)}},
				})
				return
			}
		case strings.HasPrefix(r.URL.Path, "/o/repo/raw/"):
			// 模拟 web raw 路由不认 Authorization token 头：跳登录页。
			http.Redirect(w, r, "/user/login?redirect_to=%2Fo%2Frepo", http.StatusFound)
			return
		case r.URL.Path == "/user/login":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>login page</html>"))
			return
		}
		http.NotFound(w, r)
	}))
	defer up.Close()

	prov := provider.NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, "")
	r, reg := newTestServerWithProvider(t, prov, "")
	if _, err := reg.Register(up.URL+"/o/repo", "runtime", "main", "gitea", nil, false); err != nil {
		t.Fatalf("register runtime site: %v", err)
	}
	if _, err := reg.Register(up.URL+"/o/repo", "preset", "main", "gitea",
		&registry.Auth{Type: "token", Token: token}, false); err != nil {
		t.Fatalf("register preset site: %v", err)
	}

	t.Run("runtime auth preview", func(t *testing.T) {
		w := doRequest(t, r, http.MethodGet, "/runtime/main.go?preview=auto&per_page=50", "Bearer "+token)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "package main") {
			t.Fatalf("status=%d body=%s, want 200 with .go source", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "login page") {
			t.Fatal("login HTML leaked as file content")
		}
	})
	t.Run("preset auth preview", func(t *testing.T) {
		w := doRequest(t, r, http.MethodGet, "/preset/main.go?preview=auto&per_page=50", "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "package main") {
			t.Fatalf("status=%d body=%s, want 200 with .go source", w.Code, w.Body.String())
		}
	})
	t.Run("anonymous preview gets 401", func(t *testing.T) {
		w := doRequest(t, r, http.MethodGet, "/runtime/main.go?preview=auto&per_page=50", "")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d body=%s, want 401", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "login page") {
			t.Fatal("login HTML leaked to anonymous response")
		}
	})
	t.Run("authenticated tree", func(t *testing.T) {
		w := doRequest(t, r, http.MethodGet, "/api/sites/runtime/tree", "Bearer "+token)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "main.go") {
			t.Fatalf("status=%d body=%s, want 200 with file tree", w.Code, w.Body.String())
		}
	})
	t.Run("anonymous tree gets 401", func(t *testing.T) {
		w := doRequest(t, r, http.MethodGet, "/api/sites/runtime/tree", "")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d body=%s, want 401", w.Code, w.Body.String())
		}
	})
}

// TestFetchErrorClassification 覆盖不再笼统 502 的各类失败原因：上游 5xx/504/
// 429、SSRF、编码错误都要返回准确状态码与可操作的错误文本。
func TestFetchErrorClassification(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		encoding   string
		body       []byte
		header     map[string]string
		wantStatus int
		wantInBody string
		wantHeader string
	}{
		{"upstream 500", 500, "", nil, nil, 502, "HTTP 500", "500"},
		{"upstream 503 on tree", 503, "", nil, nil, 502, "HTTP 503", "503"},
		{"upstream 504", 504, "", nil, nil, 504, "HTTP 504", "504"},
		{"upstream 429", 429, "", nil, nil, 429, "429", "429"},
		{"upstream 403 rate limit", 403, "", nil, map[string]string{"X-RateLimit-Remaining": "0"}, 429, "403", "403"},
		{"unsupported br encoding", 200, "br", []byte("x"), nil, 502, "Content-Encoding=br", ""},
		{"malformed gzip", 200, "gzip", []byte("not-gzip"), nil, 502, "gzip", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				if tc.body != nil {
					w.Write(tc.body)
				}
			}))
			defer up.Close()

			prov := provider.NewManager(2*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, "")
			r, reg := newTestServerWithProvider(t, prov, "")
			if _, err := reg.Register(up.URL+"/o/repo", "site", "main", "gitea", nil, false); err != nil {
				t.Fatalf("register: %v", err)
			}

			w := doRequest(t, r, http.MethodGet, "/site/main.go?preview=auto&per_page=10", "")
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d body=%s, want %d", w.Code, w.Body.String(), tc.wantStatus)
			}
			if !strings.Contains(w.Body.String(), tc.wantInBody) {
				t.Errorf("body = %s, want it to mention %q", w.Body.String(), tc.wantInBody)
			}
			if tc.wantHeader != "" {
				if got := w.Header().Get("X-Gitweb-Upstream-Error"); got != tc.wantHeader {
					t.Errorf("X-Gitweb-Upstream-Error = %q, want %q", got, tc.wantHeader)
				}
			}
		})
	}
}

// TestFetchTimeoutReturns504 上游超时必须回 504（可区分于 502 的上游 5xx）。
func TestFetchTimeoutReturns504(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer up.Close()

	prov := provider.NewManager(80*time.Millisecond, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, "")
	r, reg := newTestServerWithProvider(t, prov, "")
	if _, err := reg.Register(up.URL+"/o/repo", "site", "main", "gitea", nil, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	w := doRequest(t, r, http.MethodGet, "/site/main.go?preview=auto&per_page=10", "")
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d body=%s, want 504", w.Code, w.Body.String())
	}
	if !strings.Contains(strings.ToLower(w.Body.String()), "timed out") {
		t.Errorf("body = %s, want timeout explanation", w.Body.String())
	}
}

// TestSSRFBlockReturns403 SSRF 拦截属于策略拒绝，应回 403 并给出 allow_hosts 提示。
func TestSSRFBlockReturns403(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("should not be reached"))
	}))
	defer up.Close()

	prov := provider.NewManager(2*time.Second, "", "", nil, nil, 1<<20, 1000, "")
	r, reg := newTestServerWithProvider(t, prov, "")
	if _, err := reg.Register(up.URL+"/o/repo", "site", "main", "gitea", nil, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	w := doRequest(t, r, http.MethodGet, "/site/main.go?preview=auto&per_page=10", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want 403", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "SSRF") {
		t.Errorf("body = %s, want SSRF protection explanation", w.Body.String())
	}
}

// TestTreeUpstream404WithAuthIs404Not502 Gitea API 对带凭据的缺失仓库/ref 返回
// 404 时，tree 接口应回 404 而不是笼统 502；上游 5xx 才回 502 且带真实状态。
func TestTreeUpstream404WithAuthIs404Not502(t *testing.T) {
	var seenStatus atomic.Int32
	seenStatus.Store(404)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(seenStatus.Load()))
	}))
	defer up.Close()

	prov := provider.NewManager(2*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, "")
	r, reg := newTestServerWithProvider(t, prov, "")
	if _, err := reg.Register(up.URL+"/o/repo", "site", "main", "gitea", nil, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	w := doRequest(t, r, http.MethodGet, "/api/sites/site/tree", "Bearer token")
	if w.Code != http.StatusNotFound {
		t.Fatalf("tree 404 with auth: status=%d body=%s, want 404", w.Code, w.Body.String())
	}

	seenStatus.Store(500)
	w = doRequest(t, r, http.MethodGet, "/api/sites/site/tree?ref=other", "Bearer token")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("tree 500: status=%d body=%s, want 502", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "HTTP 500") {
		t.Errorf("tree 500 body = %s, want real upstream status", w.Body.String())
	}
	if got := w.Header().Get("X-Gitweb-Upstream-Error"); got != "500" {
		t.Errorf("X-Gitweb-Upstream-Error = %q, want 500", got)
	}
}
