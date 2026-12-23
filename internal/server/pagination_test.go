package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fimreal/gitweb/internal/cache"
	"github.com/fimreal/gitweb/internal/provider"
	"github.com/fimreal/gitweb/internal/registry"
	"github.com/fimreal/gitweb/internal/render"
	"github.com/fimreal/gitweb/web"
)

type pageResult struct {
	Content    string
	Page       int
	PerPage    int `json:"per_page"`
	TotalLines int `json:"total_lines"`
	TotalPages int `json:"total_pages"`
	StartLine  int `json:"start_line"`
	EndLine    int `json:"end_line"`
	Headings   []cache.Heading
	Truncated  bool
}

func decodePage(t *testing.T, w *httptest.ResponseRecorder) pageResult {
	t.Helper()
	var page pageResult
	if w.Code != 200 || w.Header().Get("X-Gitweb-Text-Page") != "1" {
		t.Fatalf("status=%d, body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestTextPagination(t *testing.T) {
	const source = "# 第一节\r\nα\r🙂\r\n## 第二节\n末行\n"
	f := newStreamFixture(t, map[string]string{"doc.md": source})
	first := decodePage(t, f.fetch(t, "/site/doc.md?page=-9&per_page=2"))
	if first.Page != 1 || first.TotalPages != 3 || first.TotalLines != 5 || first.StartLine != 1 || first.EndLine != 2 || first.Content != "# 第一节\nα" || len(first.Headings) != 2 || first.Headings[1].Line != 3 {
		t.Fatalf("first page: %+v", first)
	}
	middle := decodePage(t, f.fetch(t, "/site/doc.md?page=2&per_page=2"))
	if middle.Content != "🙂\n## 第二节" || middle.StartLine != 3 || middle.EndLine != 4 {
		t.Fatalf("middle page: %+v", middle)
	}
	last := decodePage(t, f.fetch(t, "/site/doc.md?page=99999&per_page=2"))
	if last.Page != 3 || last.StartLine != 5 || last.EndLine != 5 || last.Content != "末行" {
		t.Fatalf("last page: %+v", last)
	}
	clamped := decodePage(t, f.fetch(t, "/site/doc.md?per_page=99999"))
	if clamped.PerPage != 5000 || clamped.TotalPages != 1 {
		t.Fatalf("clamped size: %+v", clamped)
	}
	if w := f.fetch(t, "/site/doc.md?page=invalid"); w.Code != 400 {
		t.Fatalf("invalid status=%d", w.Code)
	}
	if f.hits.Load() != 1 {
		t.Fatalf("upstream hits=%d, want 1", f.hits.Load())
	}
	if w := f.fetch(t, "/site/doc.md?raw=1&page=2"); w.Body.String() != source {
		t.Fatalf("raw changed: %q", w.Body.String())
	}
	if w := f.fetch(t, "/site/doc.md?embed=1&page=1"); w.Code != 200 || strings.Contains(w.Header().Get("Content-Type"), "json") {
		t.Fatalf("embed changed: %d %v", w.Code, w.Header())
	}
	if w := f.fetch(t, "/site/doc.md?preview=auto&per_page=2"); w.Code != 200 || !strings.Contains(w.Body.String(), "<h2") {
		t.Fatalf("Markdown render: %d %s", w.Code, w.Body.String())
	}
}

func TestTextPaginationUpstream(t *testing.T) {
	var hits atomic.Int64
	const line = "abcdefghijklmnopqrstuvwxyz🙂\r\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/expired.txt"):
			w.WriteHeader(419)
		case strings.HasSuffix(r.URL.Path, "/slow.txt"):
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/declared.txt"):
			w.Header().Set("Content-Length", "16777217")
			w.WriteHeader(200)
		case strings.HasSuffix(r.URL.Path, "/oversize.txt"):
			w.(http.Flusher).Flush()
			data := strings.Repeat("x", 1<<20)
			for i := 0; i < 17; i++ {
				if _, err := io.WriteString(w, data); err != nil {
					return
				}
			}
		case strings.HasSuffix(r.URL.Path, "/large.txt"):
			if r.Header.Get("Authorization") != "token preview-test-user" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			for i := 0; i < 12; i++ {
				if _, err := io.WriteString(w, strings.Repeat(line, 32768)); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	reg := registry.New()
	if _, err := reg.Register(up.URL+"/o/repo", "site", "main", "gitea", nil, false); err != nil {
		t.Fatal(err)
	}
	srv := New(reg, provider.NewManager(2*time.Second, "", "", []string{"127.0.0.1"}, nil, 16<<20, 100, ""), cache.New(time.Minute, 16), render.New(), testBaseURL, "")
	defer srv.Close()
	r := srv.SetupRoutes()
	templates, err := web.LoadTemplates()
	if err != nil {
		t.Fatal(err)
	}
	r.SetHTMLTemplate(templates)
	request := func(path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	start := decodePage(t, request("/site/large.txt?preview=auto&per_page=5", "preview-test-user"))
	if start.TotalLines != 12*32768 || len(start.Content) > 200 || start.Truncated {
		t.Fatalf("large preview: %+v", start)
	}
	end := decodePage(t, request("/site/large.txt?page=999999&per_page=5", "preview-test-user"))
	if end.EndLine != start.TotalLines || end.Page != start.TotalPages || hits.Load() != 1 {
		t.Fatalf("last=%+v hits=%d", end, hits.Load())
	}
	for _, auth := range []string{"", "another-test-user"} {
		if w := request("/site/large.txt?page=1", auth); w.Code != 401 {
			t.Fatalf("unexpected private page status=%d", w.Code)
		}
	}
	for path, status := range map[string]int{"declared.txt": 413, "oversize.txt": 413, "expired.txt": 502, "slow.txt": 504} {
		w := request("/site/"+path+"?page=1", "")
		if w.Code != status {
			t.Errorf("%s: %d != %d (%s)", path, w.Code, status, w.Body.String())
		}
		if path == "expired.txt" && !strings.Contains(w.Body.String(), "419") {
			t.Errorf("upstream status not clear: %s", w.Body.String())
		}
	}
}
