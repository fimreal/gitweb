package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fimreal/gitweb/internal/cache"
	"github.com/fimreal/gitweb/internal/provider"
	"github.com/fimreal/gitweb/internal/registry"
	"github.com/fimreal/gitweb/internal/render"
	"github.com/fimreal/gitweb/web"
	"github.com/gin-gonic/gin"
)

// streamFixture 是一个可打真实路由的 Server，上游换成一个假装成 Gitea 的 httptest 源站。
// hits 计数用来判定「这次请求有没有真的走缓存」——走缓存时源站必须一次都不被碰。
type streamFixture struct {
	r    *gin.Engine
	hits *atomic.Int64
}

func (f *streamFixture) fetch(t *testing.T, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	return w
}

// newStreamFixture 复刻 main.go 的装配，但把 provider 的 allow 列表放开到 127.0.0.1
// 并把 pathid=site 指向模拟源站，绕开注册接口直接验文件路由。
func newStreamFixture(t *testing.T, files map[string]string) *streamFixture {
	t.Helper()
	return newStreamFixtureWithRenderer(t, files, render.New())
}

// newStreamFixtureWithRenderer 允许注入带配置的 Renderer（如自定义 extra_text_exts）。
func newStreamFixtureWithRenderer(t *testing.T, files map[string]string, renderer *render.Renderer) *streamFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard

	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		// Gitea 文件树接口：用同一个 files 表生成，供树过滤测试使用。
		if r.URL.Path == "/api/v1/repos/o/repo/git/trees/main" {
			names := make([]string, 0, len(files))
			for name := range files {
				names = append(names, name)
			}
			sort.Strings(names)
			tree := make([]map[string]any, 0, len(names))
			for _, name := range names {
				tree = append(tree, map[string]any{"path": name, "type": "blob", "size": len(files[name])})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": tree})
			return
		}
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		body, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(up.Close)

	reg := registry.New()
	prov := provider.NewManager(5*time.Second, "", "", []string{"127.0.0.1", "localhost"}, nil, 1<<20, 100, "")
	srv := New(reg, prov, cache.New(time.Minute, 16), renderer, testBaseURL, "")
	t.Cleanup(srv.Close)
	if _, err := reg.Register(up.URL+"/o/repo", "site", "main", "gitea", nil, false); err != nil {
		t.Fatalf("register site: %v", err)
	}
	r := srv.SetupRoutes()
	tpl, err := web.LoadTemplates()
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	r.SetHTMLTemplate(tpl)

	return &streamFixture{r: r, hits: &hits}
}

// TestStreamedPassthroughCarriesLengthAndHitsCache 验透传类文件的流式契约：响应必须带
// Content-Length（前端进度条的分母全靠它）、Content-Type 与缓冲版一致、字节原样不出错，
// 且二次请求不再碰源站。
func TestStreamedPassthroughCarriesLengthAndHitsCache(t *testing.T) {
	body := strings.Repeat("abcdefghij", 64) // 640 字节，源站会自动给出 Content-Length
	f := newStreamFixture(t, map[string]string{"blob.dat": body})

	first := f.fetch(t, "/site/blob.dat")
	if first.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", first.Code)
	}
	if got := first.Body.String(); got != body {
		t.Errorf("body mismatch: got %d bytes, want %d", len(got), len(body))
	}
	if got := first.Header().Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length = %q, want %q", got, strconv.Itoa(len(body)))
	}
	if got := first.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("Content-Type = %q, want application/octet-stream", got)
	}

	second := f.fetch(t, "/site/blob.dat")
	if second.Body.String() != body {
		t.Errorf("cached body mismatch: got %d bytes, want %d", second.Body.Len(), len(body))
	}
	if n := f.hits.Load(); n != 1 {
		t.Errorf("upstream hits = %d, want 1 (second request should come from cache)", n)
	}
}

// TestScriptExtensionsServeAsText 锁定 Windows 脚本扩展名的分发契约：
// 普通浏览页按文本渲染成 <pre><code>，?raw=1 以 text/plain 返回原始源码
// （否则 `irm <url>?raw=1 | iex` 拿到的是字节流而不是脚本）。
func TestScriptExtensionsServeAsText(t *testing.T) {
	ps1 := "Write-Host 'hi'\n$env:FOO = 'bar'\n"
	cmd := "@echo off\r\necho hi\r\n"
	f := newStreamFixture(t, map[string]string{"bootstrap.ps1": ps1, "install.cmd": cmd})

	raw := f.fetch(t, "/site/bootstrap.ps1?raw=1")
	if got := raw.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("ps1 raw Content-Type = %q, want text/plain; charset=utf-8", got)
	}
	if got := raw.Body.String(); got != ps1 {
		t.Errorf("ps1 raw body = %q, want %q", got, ps1)
	}

	view := f.fetch(t, "/site/bootstrap.ps1")
	if got := view.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("ps1 view Content-Type = %q, want text/html; charset=utf-8", got)
	}
	if got := view.Body.String(); !strings.HasPrefix(got, "<pre><code>") || !strings.Contains(got, "Write-Host") {
		t.Errorf("ps1 view body = %q, want plain-text rendering", got)
	}

	cmdRaw := f.fetch(t, "/site/install.cmd?raw=1")
	if got := cmdRaw.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("cmd raw Content-Type = %q, want text/plain; charset=utf-8", got)
	}
	if got := cmdRaw.Body.String(); got != cmd {
		t.Errorf("cmd raw body = %q, want %q", got, cmd)
	}

	cmdView := f.fetch(t, "/site/install.cmd")
	if got := cmdView.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("cmd view Content-Type = %q, want text/html; charset=utf-8", got)
	}
	if got := cmdView.Body.String(); !strings.HasPrefix(got, "<pre><code>") || !strings.Contains(got, "@echo off") {
		t.Errorf("cmd view body = %q, want plain-text rendering", got)
	}
}

// TestScriptExtensionsEscapeInjection 锁住 .reg/.vbs 及自定义扩展名的安全边界：
// 内容一律走 KindText 转义，普通浏览响应里不能出现可执行标签，raw 仍是原始字节。
func TestScriptExtensionsEscapeInjection(t *testing.T) {
	payload := `<script>alert(1)</script></code><img src=x onerror=alert(1)>`
	files := map[string]string{
		"evil.reg": payload,
		"evil.vbs": payload,
		"evil.abc": payload,
	}
	f := newStreamFixtureWithRenderer(t, files, render.New(".abc"))

	for _, name := range []string{"evil.reg", "evil.vbs", "evil.abc"} {
		view := f.fetch(t, "/site/"+name)
		if got := view.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Errorf("%s view Content-Type = %q, want text/html; charset=utf-8", name, got)
		}
		body := view.Body.String()
		if strings.Contains(body, "<script") || strings.Contains(body, "<img") {
			t.Errorf("%s view body contains live tag: %q", name, body)
		}
		if !strings.Contains(body, "&lt;script&gt;") || !strings.Contains(body, "&lt;img") {
			t.Errorf("%s view body missing escaped payload: %q", name, body)
		}
		// 注入的 </code> 必须被转义：响应里只剩包装标签自己那一个闭合。
		if n := strings.Count(body, "</code>"); n != 1 {
			t.Errorf("%s view body has %d </code> occurrences, want 1 (payload must stay escaped)", name, n)
		}

		raw := f.fetch(t, "/site/"+name+"?raw=1")
		if got := raw.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
			t.Errorf("%s raw Content-Type = %q, want text/plain; charset=utf-8", name, got)
		}
		if got := raw.Body.String(); got != payload {
			t.Errorf("%s raw body = %q, want %q", name, got, payload)
		}
	}
}

// TestTreeFilterFollowsExtraTextExts 验文件树过滤与渲染分派共用同一判定：
// 内置脚本扩展名默认就在树里，自定义扩展名只在配置后出现。
func TestTreeFilterFollowsExtraTextExts(t *testing.T) {
	files := map[string]string{
		"bootstrap.ps1": "Write-Host 'hi'\n",
		"notes.abc":     "hello\n",
	}
	treePaths := func(f *streamFixture) map[string]bool {
		t.Helper()
		w := f.fetch(t, "/api/sites/site/tree")
		if w.Code != http.StatusOK {
			t.Fatalf("tree status = %d, want 200 (body %q)", w.Code, w.Body.String())
		}
		var out struct {
			Files []struct {
				Path string `json:"path"`
			} `json:"files"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("tree decode: %v (body %q)", err, w.Body.String())
		}
		paths := make(map[string]bool, len(out.Files))
		for _, f := range out.Files {
			paths[f.Path] = true
		}
		return paths
	}

	off := treePaths(newStreamFixture(t, files))
	if !off["bootstrap.ps1"] {
		t.Error("without config: tree should list built-in script extension bootstrap.ps1")
	}
	if off["notes.abc"] {
		t.Error("without config: tree should filter out notes.abc (binary)")
	}

	on := treePaths(newStreamFixtureWithRenderer(t, files, render.New(".abc")))
	if !on["bootstrap.ps1"] || !on["notes.abc"] {
		t.Errorf("with config: tree = %v, want both bootstrap.ps1 and notes.abc", on)
	}
}

// TestConfiguredExtraTextExts 验 render.extra_text_exts 端到端生效：同一扩展名
// 不开配置时仍是二进制，开启后 raw 与渲染页都走文本路径。
func TestConfiguredExtraTextExts(t *testing.T) {
	src := "hello from a custom extension\n"
	files := map[string]string{"notes.abc": src}

	off := newStreamFixture(t, files)
	if got := off.fetch(t, "/site/notes.abc?raw=1").Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("without config: Content-Type = %q, want application/octet-stream", got)
	}

	on := newStreamFixtureWithRenderer(t, files, render.New(".abc"))
	raw := on.fetch(t, "/site/notes.abc?raw=1")
	if got := raw.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("with config: raw Content-Type = %q, want text/plain; charset=utf-8", got)
	}
	if got := raw.Body.String(); got != src {
		t.Errorf("with config: raw body = %q, want %q", got, src)
	}

	view := on.fetch(t, "/site/notes.abc")
	if got := view.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("with config: view Content-Type = %q, want text/html; charset=utf-8", got)
	}
	if got := view.Body.String(); !strings.HasPrefix(got, "<pre><code>") || !strings.Contains(got, "custom extension") {
		t.Errorf("with config: view body = %q, want plain-text rendering", got)
	}
}

// TestStreamedRawSourceIsPlainText 验「查看源码」走的是流式透传：拿到的是原始字节而非
// 渲染片段，且类型为 text/plain。
func TestStreamedRawSourceIsPlainText(t *testing.T) {
	src := "package main\n\nfunc main() {}\n"
	f := newStreamFixture(t, map[string]string{"main.go": src})

	w := f.fetch(t, "/site/main.go?raw=1")
	if got := w.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/plain; charset=utf-8", got)
	}
	if got := w.Body.String(); got != src {
		t.Errorf("body = %q, want raw source %q", got, src)
	}
	if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(src)) {
		t.Errorf("Content-Length = %q, want %q", got, strconv.Itoa(len(src)))
	}
}

// TestRenderedTypesStayBuffered 锁住流式的边界：md 与 embed 必须整体渲染，不能因为
// 「顺手也流一下」而把渲染这一步跳过。同时验 raw 与非 raw 的缓存键互不污染。
func TestRenderedTypesStayBuffered(t *testing.T) {
	md := "# Title\n\nsome *text*\n"
	f := newStreamFixture(t, map[string]string{"README.md": md})

	rendered := f.fetch(t, "/site/README.md")
	if got := rendered.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/html; charset=utf-8", got)
	}
	if got := rendered.Body.String(); !strings.Contains(got, "<h1") || strings.Contains(got, "*text*") {
		t.Errorf("body = %q, want rendered markdown", got)
	}

	// 同一文件的 raw 视图必须落在另一个缓存键上。
	rawView := f.fetch(t, "/site/README.md?raw=1")
	if got := rawView.Body.String(); got != md {
		t.Errorf("raw body = %q, want original markdown %q", got, md)
	}

	again := f.fetch(t, "/site/README.md")
	if got := again.Body.String(); !strings.Contains(got, "<h1") {
		t.Errorf("second render came back as %q — raw bytes leaked into the view cache", got)
	}
	// 四次请求只回源两次：view 与 embed 共用一个缓存键（都存渲染片段），raw 单独占一个。
	if n := f.hits.Load(); n != 2 {
		t.Errorf("upstream hits = %d, want 2", n)
	}

	embedded := f.fetch(t, "/site/README.md?embed=1")
	if embedded.Code != http.StatusOK {
		t.Fatalf("embed status = %d, want 200", embedded.Code)
	}
	if got := embedded.Body.String(); !strings.Contains(got, "<h1") {
		t.Errorf("embed body = %q, want rendered markdown inside the embed page", got)
	}
}

func TestViewerDeepLinkAndSafeMarkdownPreview(t *testing.T) {
	files := map[string]string{"README.md": "# Readme\n\n<script>alert(1)</script>\n", "docs/a b.md": "# Deep\n"}
	f := newStreamFixture(t, files)
	viewer := f.fetch(t, "/site/docs/a%20b.md?ref=main&view=1")
	if viewer.Code != http.StatusOK || !strings.Contains(viewer.Body.String(), `id="content-area"`) {
		t.Fatalf("deep link should render the viewer: status=%d", viewer.Code)
	}
	preview := f.fetch(t, "/site/README.md?preview=auto&per_page=100")
	if preview.Code != http.StatusOK || strings.Contains(preview.Body.String(), "<script>") {
		t.Fatalf("viewer markdown should escape raw HTML: status=%d body=%q", preview.Code, preview.Body.String())
	}
	raw := f.fetch(t, "/site/README.md?raw=1")
	if raw.Body.String() != files["README.md"] {
		t.Fatal("raw endpoint must retain precedence")
	}
}

func TestViewerTableAndEmbedRenderWithoutRawHTML(t *testing.T) {
	files := map[string]string{
		"data.csv":  "Name,Value\nAlpha,<mark>formatted</mark>\n",
		"data.tsv":  "Name\tValue\nBeta\t<mark>formatted</mark>\n",
		"README.md": "# Title\n\n<details>standalone</details>\n",
		`a" #%.png`: "image bytes",
		"page.html": "<!doctype html><p>HTML embed</p>",
	}
	f := newStreamFixture(t, files)
	for _, name := range []string{"data.csv", "data.tsv", "README.md"} {
		t.Run(name, func(t *testing.T) {
			// Prime the legacy fragment cache before requesting the independent embed.
			f.fetch(t, "/site/"+name)
			for _, query := range []string{"?preview=auto&per_page=100", "?view=1&embed=1"} {
				w := f.fetch(t, "/site/"+name+query)
				body := w.Body.String()
				if w.Code != http.StatusOK || strings.Contains(body, "<mark>") || strings.Contains(body, "<details>") {
					t.Fatalf("%s preview: status=%d body=%q", query, w.Code, body)
				}
				if name != "README.md" && !strings.Contains(body, "<table>") {
					t.Fatalf("table rendering was lost: %q", body)
				}
				if strings.Contains(query, "embed=1") && (!strings.Contains(body, "embed-wrap") || w.Header().Get("Content-Security-Policy") == "") {
					t.Fatal("embed must return its CSP-protected wrapper even after warming the legacy cache")
				}
			}
			if w := f.fetch(t, "/site/"+name+"?view=1&embed=1&raw=1"); w.Body.String() != files[name] {
				t.Fatal("raw must take precedence over view and embed")
			}
		})
	}
	w := f.fetch(t, "/site/a%22%20%23%25.png?embed=1")
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, `src="/site/a%22%20%23%25.png?ref=main"`) || !strings.Contains(body, `alt="a&#34; #%.png"`) {
		t.Fatalf("embed image must escape both URL and alt text: status=%d body=%q", w.Code, body)
	}
	f.fetch(t, "/site/page.html")
	w = f.fetch(t, "/site/page.html?embed=1")
	if w.Code != http.StatusOK || w.Body.String() != files["page.html"] || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatal("HTML embed must retain markup under a sandbox, even on a warm legacy cache")
	}
}
