package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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
		t.Fatalf("status=%d, body prefix=%q", w.Code, w.Body.Bytes()[:min(256, w.Body.Len())])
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

func TestPlainTextChapterPages(t *testing.T) {
	start := "# source heading\r\n　第一章　雨夜\r\n正文 & <tag>\nChapter 2: Dawn\n# appendix\n"
	body := start + strings.Repeat("故事仍在继续。\n", 14000)
	smallText := "\ufeff第一章　小雨\n# source heading\n" + strings.Repeat("短篇正文。\n", 20) + "第二章：归来\nChapter 3: Harbor\n"
	noChapter := "# plain introduction\n" + strings.Repeat("A quiet paragraph with no section marker.\n", 10000)
	f := newStreamFixture(t, map[string]string{"novel.TXT": body, "short.text": smallText, "code.go": body, "plain.txt": noChapter, "bom.txt": "\ufeff第一章　雨夜\ntext"})
	want := []cache.Heading{{Line: 0, Label: "# source heading"}, {Line: 1, Label: "第一章　雨夜", Chapter: true}, {Line: 3, Label: "Chapter 2: Dawn", Chapter: true}, {Line: 4, Label: "# appendix"}}
	for _, query := range []string{"preview=auto&per_page=2", "preview=auto&page=2&per_page=3"} {
		page := decodePage(t, f.fetch(t, "/site/novel.TXT?"+query))
		if !slices.Equal(page.Headings, want) {
			t.Fatalf("%s: unexpected headings %+v", query, page.Headings)
		}
		if page.Page == 2 && (page.StartLine != 4 || !strings.HasPrefix(page.Content, want[2].Label+"\n")) {
			t.Fatalf("chapter jump: %+v", page)
		}
	}
	for _, path := range []string{"novel.TXT?preview=source&per_page=2", "novel.TXT?page=2&per_page=2", "code.go?preview=auto&per_page=2"} {
		page := decodePage(t, f.fetch(t, "/site/"+path))
		wantSource := []cache.Heading{{Line: 0, Label: "# source heading"}, {Line: 4, Label: "# appendix"}}
		if !slices.Equal(page.Headings, wantSource) {
			t.Fatalf("%s: unexpected source headings %+v", path, page.Headings)
		}
	}
	if f.hits.Load() != 2 {
		t.Fatalf("source and reader should share the disk fill, got %d upstream calls", f.hits.Load())
	}
	plain := decodePage(t, f.fetch(t, "/site/plain.txt?preview=auto&per_page=2"))
	if !slices.Equal(plain.Headings, []cache.Heading{{Line: 0, Label: "# plain introduction"}}) {
		t.Fatalf("plain text without chapters should retain its existing outline: %+v", plain.Headings)
	}
	bom := decodePage(t, f.fetch(t, "/site/bom.txt?preview=auto&per_page=2"))
	if !slices.Equal(bom.Headings, []cache.Heading{{Line: 0, Label: "第一章　雨夜", Chapter: true}}) || !strings.HasPrefix(bom.Content, "\ufeff") {
		t.Fatalf("BOM chapter response: %+v", bom)
	}
	merged := mergePlainTextHeadings([]cache.Heading{{Line: 9, Label: "late"}, {Line: 1, Label: "same"}}, []cache.Heading{{Line: 1, Label: "chapter", Chapter: true}, {Line: 4, Label: "middle", Chapter: true}})
	if !slices.Equal(merged, []cache.Heading{{Line: 1, Label: "same"}, {Line: 4, Label: "middle", Chapter: true}, {Line: 9, Label: "late"}}) {
		t.Fatalf("merged outline is not sorted/deduplicated: %+v", merged)
	}
	bounded := mergePlainTextHeadings(nil, func() []cache.Heading {
		entries := make([]cache.Heading, cache.MaxHeadings+100)
		for i := range entries {
			entries[i] = cache.Heading{Line: i, Label: "chapter", Chapter: true}
		}
		return entries
	}())
	if len(bounded) != cache.MaxHeadings || bounded[0].Line != 0 || bounded[len(bounded)-1].Line != cache.MaxHeadings-1 {
		t.Fatalf("combined outline cap/order: len=%d first=%+v last=%+v", len(bounded), bounded[0], bounded[len(bounded)-1])
	}
	for _, ext := range []string{"txt", "text", "log", "rst", "asciidoc", "adoc"} {
		if !isPlainTextReadingExt("." + ext) {
			t.Errorf("%s should use the plain-text reader", ext)
		}
	}
	for _, ext := range []string{"go", "json", "csv", "tsv"} {
		if isPlainTextReadingExt("." + ext) {
			t.Errorf("%s should keep the code/data view", ext)
		}
	}
	short := f.fetch(t, "/site/short.text?preview=auto&per_page=2")
	shortPage := decodePage(t, short)
	wantShort := []cache.Heading{{Line: 0, Label: "第一章　小雨", Chapter: true}, {Line: 1, Label: "# source heading"}, {Line: 22, Label: "第二章：归来", Chapter: true}, {Line: 23, Label: "Chapter 3: Harbor", Chapter: true}}
	if !slices.Equal(shortPage.Headings, wantShort) || !strings.HasPrefix(shortPage.Content, "\ufeff") {
		t.Fatalf("short preview: %d %s", short.Code, short.Body.String())
	}
	direct := f.fetch(t, "/site/short.text")
	if direct.Code != 200 || !strings.Contains(direct.Header().Get("Content-Type"), "text/html") || !strings.Contains(direct.Body.String(), "<pre><code>") {
		t.Fatalf("direct file view changed: %d %s", direct.Code, direct.Body.String())
	}
}
