package provider

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// newGitHubTestManager 指向 httptest 模拟的 GitHub 企业版实例（github_base_url），
// 让 GitHubProvider 的 raw URL 可被测试路由。
func newGitHubTestManager(t *testing.T, baseURL string) *Manager {
	t.Helper()
	return NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, baseURL)
}

// TestGitHubGoFileStreamWithRealisticEncodings 复现 GitHub 项目查看 .go 文件走
// 文本预览（FetchStream）的路径：上游是 raw 文件、带 identity/gzip 编码时都必须
// 正常拿到源码，而不是 502。
func TestGitHubGoFileStreamWithRealisticEncodings(t *testing.T) {
	source := []byte("package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n")

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(source); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		encoding string
		body     []byte
	}{
		{"plain", "", source},
		{"identity header echoed by proxy", "identity", source},
		{"gzip despite identity request", "gzip", compressed.Bytes()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawPath, sawAuth, sawEnc string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawPath = r.URL.Path
				sawAuth = r.Header.Get("Authorization")
				sawEnc = r.Header.Get("Accept-Encoding")
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.Write(tc.body)
			}))
			defer srv.Close()

			m := newGitHubTestManager(t, srv.URL)
			gitURL := srv.URL + "/owner/repo"
			auth := &Auth{Type: "token", Token: "ghp_test"}
			st, err := m.FetchStream(context.Background(), "github", gitURL, "main", "cmd/main.go", auth)
			if err != nil {
				t.Fatalf("FetchStream: %v", err)
			}
			defer st.Body.Close()
			got, err := io.ReadAll(st.Body)
			if err != nil {
				t.Fatalf("read stream: %v", err)
			}
			if !bytes.Equal(got, source) {
				t.Errorf("streamed .go body = %q, want %q", got, source)
			}
			if sawPath != "/owner/repo/raw/main/cmd/main.go" {
				t.Errorf("raw path = %q", sawPath)
			}
			if sawAuth != "token ghp_test" {
				t.Errorf("Authorization = %q, want token ghp_test", sawAuth)
			}
			if sawEnc != "identity" {
				t.Errorf("Accept-Encoding = %q, want identity on stream path", sawEnc)
			}
		})
	}
}

// TestGiteaAuthWebRawFallbackToAPIRaw 复现 Gitea 项目走 auth（运行时 token / Basic
// 或预置凭据）抓文件的根因：部分 Gitea 版本的 web /raw/ 路由不认 Authorization
// token 头，会 302 到登录页或返回 401/403；携带凭据时必须回退到接受 token/Basic
// 的官方 API raw 端点，而不是把登录页当文件或一路 502。
func TestGiteaAuthWebRawFallbackToAPIRaw(t *testing.T) {
	const content = "package main\n\nfunc main() {}\n"

	for _, tc := range []struct {
		name     string
		auth     *Auth
		mode     string
		filepath string
		expect   func(r *http.Request) bool
	}{
		{
			name:     "token with web login redirect",
			auth:     &Auth{Type: "token", Token: "gitea-tok"},
			mode:     "redirect",
			filepath: "main.go",
			expect: func(r *http.Request) bool {
				return r.Header.Get("Authorization") == "token gitea-tok"
			},
		},
		{
			name:     "basic auth with web 401",
			auth:     &Auth{Type: "basic", Username: "alice", Password: "s3cret"},
			mode:     "unauthorized",
			filepath: "main.go",
			expect: func(r *http.Request) bool {
				u, p, ok := r.BasicAuth()
				return ok && u == "alice" && p == "s3cret"
			},
		},
		{
			name:     "token with web 403",
			auth:     &Auth{Type: "token", Token: "scope-tok"},
			mode:     "forbidden",
			filepath: "main.go",
			expect: func(r *http.Request) bool {
				return r.Header.Get("Authorization") == "token scope-tok"
			},
		},
		{
			name:     "token with web 404 falls back to API raw (nested path)",
			auth:     &Auth{Type: "token", Token: "gitea-tok"},
			mode:     "notfound",
			filepath: "cmd/main.go",
			expect: func(r *http.Request) bool {
				return r.Header.Get("Authorization") == "token gitea-tok"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var webHits, apiHits int
			wantAPIPath := "/api/v1/repos/o/repo/raw/" + tc.filepath
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/api/v1/repos/o/repo/raw/"):
					apiHits++
					if r.URL.Path != wantAPIPath || r.URL.Query().Get("ref") != "main" || !tc.expect(r) {
						http.NotFound(w, r)
						return
					}
					w.Write([]byte(content))
				case strings.HasPrefix(r.URL.Path, "/o/repo/raw/"):
					webHits++
					switch tc.mode {
					case "redirect":
						http.Redirect(w, r, "/user/login?redirect_to=%2Fo%2Frepo", http.StatusFound)
					case "unauthorized":
						w.WriteHeader(http.StatusUnauthorized)
					case "notfound":
						http.NotFound(w, r)
					default:
						w.WriteHeader(http.StatusForbidden)
					}
				case r.URL.Path == "/user/login":
					w.Header().Set("Content-Type", "text/html")
					w.Write([]byte("<html>login page</html>"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			m := newTestManager(t, 1<<20)
			gitURL := srv.URL + "/o/repo"

			buf, err := m.Fetch(context.Background(), "gitea", gitURL, "main", tc.filepath, tc.auth)
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if string(buf) != content {
				t.Errorf("Fetch body = %q, want source (must not be login HTML)", buf)
			}

			st, err := m.FetchStream(context.Background(), "gitea", gitURL, "main", tc.filepath, tc.auth)
			if err != nil {
				t.Fatalf("FetchStream: %v", err)
			}
			got, err := io.ReadAll(st.Body)
			st.Body.Close()
			if err != nil {
				t.Fatalf("read stream: %v", err)
			}
			if string(got) != content {
				t.Errorf("FetchStream body = %q, want source", got)
			}
			if apiHits < 2 || webHits < 2 {
				t.Errorf("hits: web=%d api=%d, want both paths exercised", webHits, apiHits)
			}
		})
	}
}

// TestGiteaPrivateLoginRedirectWithoutAuth 无凭据遇到登录重定向必须返回
// ErrAuthRequired（触发前端凭据输入），不能把登录页当文件内容返回。
func TestGiteaPrivateLoginRedirectWithoutAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/login" {
			w.Write([]byte("<html>login page</html>"))
			return
		}
		http.Redirect(w, r, "/user/login", http.StatusFound)
	}))
	defer srv.Close()

	m := newTestManager(t, 1<<20)
	_, err := m.FetchStream(context.Background(), "gitea", srv.URL+"/o/repo", "main", "main.go", nil)
	if !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("err = %v, want ErrAuthRequired", err)
	}
}

// TestMapStatusClassifiesUpstreamStatuses 锁定状态码映射：不同原因必须落到
// 可区分的哨兵/结构化错误，而不是一个笼统 502。
func TestMapStatusClassifiesUpstreamStatuses(t *testing.T) {
	auth := &Auth{Type: "token", Token: "secret"}
	cases := []struct {
		name       string
		status     int
		header     map[string]string
		auth       *Auth
		wantErr    error
		wantStatus int
	}{
		{"401 is auth", 401, nil, nil, ErrAuthRequired, 0},
		{"403 is auth", 403, nil, auth, ErrAuthRequired, 0},
		{"403 rate limited", 403, map[string]string{"X-RateLimit-Remaining": "0"}, auth, ErrRateLimited, 0},
		{"429 is rate limited", 429, nil, nil, ErrRateLimited, 0},
		{"404 anonymous is auth", 404, nil, nil, ErrAuthRequired, 0},
		{"404 with auth is not found", 404, nil, auth, ErrNotFound, 0},
		{"413 is too large", 413, nil, nil, ErrTooLarge, 0},
		{"419 is upstream 419", 419, nil, nil, ErrUpstream419, 0},
		{"500 carries status", 500, nil, nil, nil, 500},
		{"503 carries status", 503, nil, auth, nil, 503},
		{"504 carries status", 504, nil, nil, nil, 504},
		{"400 carries status", 400, nil, auth, nil, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{}}
			for k, v := range tc.header {
				resp.Header.Set(k, v)
			}
			err := mapStatus(resp, "github", tc.auth)
			if err == nil {
				t.Fatal("mapStatus returned nil")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error must not leak credential: %v", err)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			var statusErr *StatusError
			if !errors.As(err, &statusErr) || statusErr.Status != tc.wantStatus || statusErr.Provider != "github" {
				t.Errorf("err = %v, want *StatusError{Provider:github, Status:%d}", err, tc.wantStatus)
			}
		})
	}
}

// TestSSRFBlockedIsClassifiable SSRF 拒绝要有可识别的哨兵错误，供 HTTP 层
// 返回 403 与可操作提示而不是 502。
func TestSSRFBlockedIsClassifiable(t *testing.T) {
	m := NewManager(time.Second, "", "", nil, nil, 1<<20, 0, "")
	_, err := m.Fetch(context.Background(), "gitea", "http://127.0.0.1:9/o/repo", "main", "f.txt", nil)
	if !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("err = %v, want ErrHostNotAllowed", err)
	}
	if !strings.Contains(err.Error(), "SSRF") {
		t.Errorf("err = %v, want actionable SSRF message", err)
	}
}

// TestIsLoginRedirectPathShape 登录页识别必须结合 HTML Content-Type 与常见
// 登录路径形态，不能因为文件路径里含 login/signin 子串就误判为登录重定向。
func TestIsLoginRedirectPathShape(t *testing.T) {
	cases := []struct {
		name        string
		requested   string
		finalPath   string
		contentType string
		want        bool
	}{
		{"gitea user login html", "/o/repo/raw/branch/main/a.go", "/user/login", "text/html; charset=utf-8", true},
		{"root login html", "/o/repo/raw/branch/main/a.go", "/login", "text/html", true},
		{"gitlab sign_in html", "/g/r/raw/main/a.go", "/users/sign_in", "text/html; charset=utf-8", true},
		{"same path is not redirect", "/o/repo/raw/branch/main/login", "/o/repo/raw/branch/main/login", "text/html", false},
		{"file path containing login segment", "/old/repo/raw/branch/main/pkg/login/auth.go", "/new/repo/raw/branch/main/pkg/login/auth.go", "text/plain; charset=utf-8", false},
		{"login leaf inside deep file path", "/old/repo/raw/branch/main/pkg/login", "/new/repo/raw/branch/main/pkg/login", "text/html", false},
		{"login path but not html", "/o/repo/raw/branch/main/a.go", "/user/login", "application/json", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, _ := url.Parse("http://gitea.local" + tc.finalPath)
			resp := &http.Response{
				Header:  http.Header{"Content-Type": []string{tc.contentType}},
				Request: &http.Request{URL: u},
			}
			if got := isLoginRedirect(resp, "http://gitea.local"+tc.requested); got != tc.want {
				t.Errorf("isLoginRedirect = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGiteaRateLimited403DoesNotFallBackToAPI web raw 返回 403 限流时不能再打
// API raw，也不能丢掉 ErrRateLimited 分类。
func TestGiteaRateLimited403DoesNotFallBackToAPI(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	m := newTestManager(t, 1<<20)
	auth := &Auth{Type: "token", Token: "secret"}
	_, err := m.Fetch(context.Background(), "gitea", srv.URL+"/o/repo", "main", "main.go", auth)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if hits != 1 {
		t.Errorf("upstream hits = %d, want 1 (no API fallback on 403 rate limit)", hits)
	}
}

// TestTreeLoginRedirectIsAuthRequired API 被重定向到 HTML 登录页时必须识别为
// ErrAuthRequired（401），而不是把登录 HTML 当 JSON 解析后变成 502。
func TestTreeLoginRedirectIsAuthRequired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/login" {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>login</html>"))
			return
		}
		http.Redirect(w, r, "/user/login?redirect_to=%2Fapi", http.StatusFound)
	}))
	defer srv.Close()

	m := newTestManager(t, 1<<20)
	_, err := m.FetchTree(context.Background(), "gitea", srv.URL+"/o/repo", "main", nil)
	if !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("FetchTree err = %v, want ErrAuthRequired", err)
	}
	_, err = m.ListBranches(context.Background(), "gitea", srv.URL+"/o/repo", nil)
	if !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("ListBranches err = %v, want ErrAuthRequired", err)
	}
}

// TestTreeTransportErrorRedactsURL tree/branches 统一走 b.open 后，传输失败
// 包成 transportError，错误文本不暴露完整上游 URL。
func TestTreeTransportErrorRedactsURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	base := srv.URL
	srv.Close() // 连接拒绝

	m := newTestManager(t, 1<<20)
	_, err := m.FetchTree(context.Background(), "gitea", base+"/o/repo", "main", nil)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), "http://") {
		t.Errorf("transport error leaked full upstream URL: %v", err)
	}
	if !strings.Contains(err.Error(), "request to gitea upstream failed") {
		t.Errorf("err = %v, want wrapped transportError message", err)
	}
}
