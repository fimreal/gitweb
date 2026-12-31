package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestAnonymous404DisambiguationAcrossProviders 锁定 QEST-404 核心修复：
// 匿名请求收到 404 时，通过仓库元数据端点区分「公开仓库的分支/文件不存在」与
// 「私有仓库需要鉴权」，覆盖 GitHub(GHE) / GitLab / Gitea 的 FetchTree、Fetch 与 FetchStream。
func TestAnonymous404DisambiguationAcrossProviders(t *testing.T) {
	providers := []struct {
		name      string
		repoPath  string
		metaPath  string
		useGHE    bool
	}{
		{
			name:     "github",
			repoPath: "/datawhalechina/llm-universe",
			metaPath: "/api/v3/repos/datawhalechina/llm-universe",
			useGHE:   true,
		},
		{
			name:     "gitlab",
			repoPath: "/group/sub/llm-universe",
			metaPath: "/api/v4/projects/group%2Fsub%2Fllm-universe",
		},
		{
			name:     "gitea",
			repoPath: "/datawhalechina/llm-universe",
			metaPath: "/api/v1/repos/datawhalechina/llm-universe",
		},
	}

	scenarios := []struct {
		name     string
		metaFunc func(w http.ResponseWriter, r *http.Request)
		wantErr  error
	}{
		{
			name: "public repo metadata 200 yields ErrNotFound",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{"id":1,"private":false,"default_branch":"main"}`))
			},
			wantErr: ErrNotFound,
		},
		{
			name: "private repo metadata 404 stays ErrAuthRequired",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			},
			wantErr: ErrAuthRequired,
		},
		{
			name: "private repo metadata 401 stays ErrAuthRequired",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			},
			wantErr: ErrAuthRequired,
		},
		{
			name: "private repo metadata 403 stays ErrAuthRequired",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
			},
			wantErr: ErrAuthRequired,
		},
		{
			name: "metadata login redirect stays ErrAuthRequired",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/user/login", http.StatusFound)
			},
			wantErr: ErrAuthRequired,
		},
		{
			name: "metadata 200 html interstitial stays ErrAuthRequired",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`<html><body>Sign in</body></html>`))
			},
			wantErr: ErrAuthRequired,
		},
		{
			name: "metadata 403 rate limit yields ErrRateLimited",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.WriteHeader(http.StatusForbidden)
			},
			wantErr: ErrRateLimited,
		},
		{
			name: "metadata 403 retry-after yields ErrRateLimited",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusForbidden)
			},
			wantErr: ErrRateLimited,
		},
		{
			name: "metadata 429 yields ErrRateLimited",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusTooManyRequests)
			},
			wantErr: ErrRateLimited,
		},
		{
			name: "metadata 500 fallback stays ErrAuthRequired",
			metaFunc: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			wantErr: ErrAuthRequired,
		},
	}

	for _, p := range providers {
		for _, sc := range scenarios {
			t.Run(p.name+"/"+sc.name, func(t *testing.T) {
				var metaHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/user/login" {
						w.Header().Set("Content-Type", "text/html; charset=utf-8")
						w.Write([]byte("<html>login</html>"))
						return
					}
					if r.URL.EscapedPath() == p.metaPath {
						metaHits.Add(1)
						if r.Header.Get("Authorization") != "" || r.Header.Get("PRIVATE-TOKEN") != "" {
							t.Errorf("metadata probe unexpectedly carried auth headers")
						}
						if r.Header.Get("Accept-Encoding") == "identity" {
							t.Errorf("metadata probe should not inherit identity Accept-Encoding")
						}
						sc.metaFunc(w, r)
						return
					}
					http.NotFound(w, r)
				}))
				defer srv.Close()

				var m *Manager
				if p.useGHE {
					m = newGitHubTestManager(t, srv.URL)
				} else {
					m = newTestManager(t, 1<<20)
				}
				gitURL := srv.URL + p.repoPath

				if _, err := m.FetchTree(context.Background(), p.name, gitURL, "master", nil); !errors.Is(err, sc.wantErr) {
					t.Errorf("FetchTree err = %v, want %v", err, sc.wantErr)
				}
				if _, err := m.Fetch(context.Background(), p.name, gitURL, "master", "README.md", nil); !errors.Is(err, sc.wantErr) {
					t.Errorf("Fetch err = %v, want %v", err, sc.wantErr)
				}
				if st, err := m.FetchStream(context.Background(), p.name, gitURL, "master", "README.md", nil); !errors.Is(err, sc.wantErr) {
					if st != nil {
						st.Body.Close()
					}
					t.Errorf("FetchStream err = %v, want %v", err, sc.wantErr)
				}
				if got := metaHits.Load(); got != 3 {
					t.Errorf("metadata probe hits = %d, want 3 (once per FetchTree/Fetch/FetchStream)", got)
				}
			})
		}
	}
}

// TestMetadataProbeSkippedWhenNotAnonymous404 验证元数据探测仅在「匿名 + 404」慢路径触发：
// 正常 200、带凭据 404、以及明确的 401/403 都不产生额外上游请求。
func TestMetadataProbeSkippedWhenNotAnonymous404(t *testing.T) {
	const metaPath = "/api/v3/repos/o/repo"

	t.Run("happy path 200 does not probe metadata", func(t *testing.T) {
		var metaHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == metaPath {
				metaHits.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "/git/trees/") {
				w.Write([]byte(`{"tree":[{"path":"README.md","type":"blob","size":2}]}`))
				return
			}
			w.Write([]byte("ok"))
		}))
		defer srv.Close()

		m := newGitHubTestManager(t, srv.URL)
		gitURL := srv.URL + "/o/repo"
		if _, err := m.FetchTree(context.Background(), "github", gitURL, "main", nil); err != nil {
			t.Fatalf("FetchTree: %v", err)
		}
		if _, err := m.Fetch(context.Background(), "github", gitURL, "main", "README.md", nil); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if got := metaHits.Load(); got != 0 {
			t.Errorf("metadata probe hits = %d, want 0 on 200 path", got)
		}
	})

	t.Run("authenticated 404 does not probe metadata", func(t *testing.T) {
		var metaHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == metaPath {
				metaHits.Add(1)
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		m := newGitHubTestManager(t, srv.URL)
		gitURL := srv.URL + "/o/repo"
		auth := &Auth{Type: "token", Token: "ghp_test"}
		if _, err := m.FetchTree(context.Background(), "github", gitURL, "missing", auth); !errors.Is(err, ErrNotFound) {
			t.Fatalf("FetchTree err = %v, want ErrNotFound", err)
		}
		if got := metaHits.Load(); got != 0 {
			t.Errorf("metadata probe hits = %d, want 0 when auth is present", got)
		}
	})

	t.Run("explicit 401 or 403 does not probe metadata", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			var metaHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == metaPath {
					metaHits.Add(1)
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()

			m := newGitHubTestManager(t, srv.URL)
			gitURL := srv.URL + "/o/repo"
			if _, err := m.FetchTree(context.Background(), "github", gitURL, "main", nil); !errors.Is(err, ErrAuthRequired) {
				t.Fatalf("status=%d FetchTree err = %v, want ErrAuthRequired", status, err)
			}
			if got := metaHits.Load(); got != 0 {
				t.Errorf("status=%d metadata probe hits = %d, want 0", status, got)
			}
		}
	})
}

// TestRepoMetadataURLShapes 校验三个平台（含公网 GitHub、GHE、GitLab 子组、.git 后缀）
// 构造出的元数据探测地址格式正确。
func TestRepoMetadataURLShapes(t *testing.T) {
	pub := providerBase{}
	ghe := providerBase{githubBase: "https://ghe.example.com", githubBaseHost: "ghe.example.com"}

	cases := []struct {
		name         string
		base         providerBase
		providerName string
		gitURL       string
		want         string
	}{
		{
			name:         "public github",
			base:         pub,
			providerName: "github",
			gitURL:       "https://github.com/datawhalechina/llm-universe.git",
			want:         "https://api.github.com/repos/datawhalechina/llm-universe",
		},
		{
			name:         "ghe github",
			base:         ghe,
			providerName: "github",
			gitURL:       "https://ghe.example.com/org/repo",
			want:         "https://ghe.example.com/api/v3/repos/org/repo",
		},
		{
			name:         "gitlab subgroup",
			base:         pub,
			providerName: "gitlab",
			gitURL:       "https://gitlab.example.com/group/sub/repo.git",
			want:         "https://gitlab.example.com/api/v4/projects/group%2Fsub%2Frepo",
		},
		{
			name:         "gitea custom port",
			base:         pub,
			providerName: "gitea",
			gitURL:       "http://gitea.local:3000/owner/repo.git",
			want:         "http://gitea.local:3000/api/v1/repos/owner/repo",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.base.repoMetadataURL(tc.providerName, tc.gitURL)
			if err != nil {
				t.Fatalf("repoMetadataURL: %v", err)
			}
			if got != tc.want {
				t.Errorf("repoMetadataURL = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMetadataProbeConsumesHostRateLimit 验证匿名 404 元数据探测纳入同一 host 的限流预算：
//   - 预算耗尽时探测直接返回 ErrRateLimited，不再发出上游元数据请求；
//   - 重复匿名 404 每次消耗 2 个配额（主请求 + 元数据探测），总上游请求受同一 host 限流约束；
//   - Gitea raw 多 ref 探测全 404 后触发元数据探测时同样受同一 host 限流约束；
//   - 正常 200 路径不触发探测，仅消耗 1 个配额。
func TestMetadataProbeConsumesHostRateLimit(t *testing.T) {
	t.Run("probe blocked when host budget exhausted", func(t *testing.T) {
		var treeHits, metaHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/repos/o/repo" {
				metaHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"id":1,"private":false}`))
				return
			}
			treeHits.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()

		// burst=1：入口消耗掉唯一令牌后，元数据探测必须被同一 host limiter 拦截。
		m := NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1, srv.URL)
		if _, err := m.FetchTree(context.Background(), "github", srv.URL+"/o/repo", "missing", nil); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("FetchTree err = %v, want ErrRateLimited", err)
		}
		if got := treeHits.Load(); got != 1 {
			t.Errorf("tree hits = %d, want 1", got)
		}
		if got := metaHits.Load(); got != 0 {
			t.Errorf("metadata probe hits = %d, want 0 when host limiter is exhausted", got)
		}
	})

	t.Run("repeated anonymous 404 stays within host budget", func(t *testing.T) {
		var treeHits, metaHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/repos/o/repo" {
				metaHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"id":1,"private":false}`))
				return
			}
			treeHits.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()

		// burst=4：每次匿名 404（主请求 + 元数据探测）消耗 2 个令牌，仅允许完整完成 2 次，第 3 次在入口即限流。
		m := NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 4, srv.URL)
		for i := 1; i <= 2; i++ {
			if _, err := m.FetchTree(context.Background(), "github", srv.URL+"/o/repo", "missing", nil); !errors.Is(err, ErrNotFound) {
				t.Fatalf("attempt %d err = %v, want ErrNotFound", i, err)
			}
		}
		if _, err := m.FetchTree(context.Background(), "github", srv.URL+"/o/repo", "missing", nil); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("attempt 3 err = %v, want ErrRateLimited", err)
		}
		if got := treeHits.Load(); got != 2 {
			t.Errorf("tree hits = %d, want 2", got)
		}
		if got := metaHits.Load(); got != 2 {
			t.Errorf("metadata probe hits = %d, want 2", got)
		}
	})

	t.Run("gitea raw fallback probe blocked when host budget exhausted", func(t *testing.T) {
		var metaHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/repos/o/repo" {
				metaHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"id":1,"private":false}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		m := NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 1, "")
		if _, err := m.Fetch(context.Background(), "gitea", srv.URL+"/o/repo", "missing", "README.md", nil); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("Fetch err = %v, want ErrRateLimited", err)
		}
		if got := metaHits.Load(); got != 0 {
			t.Errorf("metadata probe hits = %d, want 0 when host limiter is exhausted", got)
		}
	})

	t.Run("happy path 200 consumes only one token", func(t *testing.T) {
		var metaHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v3/repos/o/repo" {
				metaHits.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"tree":[{"path":"README.md","type":"blob","size":2}]}`))
		}))
		defer srv.Close()

		m := NewManager(3*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 2, srv.URL)
		for i := 1; i <= 2; i++ {
			if _, err := m.FetchTree(context.Background(), "github", srv.URL+"/o/repo", "main", nil); err != nil {
				t.Fatalf("attempt %d err = %v, want nil", i, err)
			}
		}
		if _, err := m.FetchTree(context.Background(), "github", srv.URL+"/o/repo", "main", nil); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("attempt 3 err = %v, want ErrRateLimited", err)
		}
		if got := metaHits.Load(); got != 0 {
			t.Errorf("metadata probe hits = %d, want 0 on 200 path", got)
		}
	})
}
