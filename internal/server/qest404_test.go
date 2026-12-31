package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fimreal/gitweb/internal/provider"
)

// TestPublicRepoMissingRefReturns404Not401 端到端复现 QEST-404：
// 公开仓库配置的默认分支（如 master）在上游不存在时，tree 与文件接口都应返回 404，
// 不应返回 401 诱导前端弹出「该仓库需要鉴权」；同时私有仓库仍保持 401，限流仍返回 429。
func TestPublicRepoMissingRefReturns404Not401(t *testing.T) {
	t.Run("public repo missing branch returns 404", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v3/repos/datawhalechina/llm-universe":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"full_name":"datawhalechina/llm-universe","private":false,"default_branch":"main"}`))
			case "/api/v3/repos/datawhalechina/llm-universe/git/trees/main":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"tree":[{"path":"README.md","type":"blob","size":5}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer up.Close()

		prov := provider.NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, up.URL)
		r, reg := newTestServerWithProvider(t, prov, "")
		if _, err := reg.Register(up.URL+"/datawhalechina/llm-universe", "llm-universe", "master", "github", nil, false); err != nil {
			t.Fatalf("register: %v", err)
		}

		// 站点配置了不存在的 master 分支：不得误报 401。
		if w := doRequest(t, r, http.MethodGet, "/api/sites/llm-universe/tree", ""); w.Code != http.StatusNotFound {
			t.Fatalf("tree on missing ref: status=%d body=%s, want 404", w.Code, w.Body.String())
		}
		if w := doRequest(t, r, http.MethodGet, "/llm-universe/missing.md", ""); w.Code != http.StatusNotFound {
			t.Fatalf("file on missing ref: status=%d body=%s, want 404", w.Code, w.Body.String())
		}
		// 切换到存在的 main 分支仍正常返回 200。
		if w := doRequest(t, r, http.MethodGet, "/api/sites/llm-universe/tree?ref=main", ""); w.Code != http.StatusOK {
			t.Fatalf("tree on main ref: status=%d body=%s, want 200", w.Code, w.Body.String())
		}
	})

	t.Run("private repo keeps returning 401", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer up.Close()

		prov := provider.NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, up.URL)
		r, reg := newTestServerWithProvider(t, prov, "")
		if _, err := reg.Register(up.URL+"/org/secret", "secret", "main", "github", nil, false); err != nil {
			t.Fatalf("register: %v", err)
		}

		if w := doRequest(t, r, http.MethodGet, "/api/sites/secret/tree", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("private tree: status=%d body=%s, want 401", w.Code, w.Body.String())
		}
	})

	t.Run("rate limited metadata probe returns 429", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/repos/org/repo" {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			http.NotFound(w, r)
		}))
		defer up.Close()

		prov := provider.NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1000, up.URL)
		r, reg := newTestServerWithProvider(t, prov, "")
		if _, err := reg.Register(up.URL+"/org/repo", "limited", "master", "github", nil, false); err != nil {
			t.Fatalf("register: %v", err)
		}

		if w := doRequest(t, r, http.MethodGet, "/api/sites/limited/tree", ""); w.Code != http.StatusTooManyRequests {
			t.Fatalf("rate-limited tree: status=%d body=%s, want 429", w.Code, w.Body.String())
		}
	})
}
