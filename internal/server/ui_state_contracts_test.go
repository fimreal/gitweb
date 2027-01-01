package server

import (
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

// TestHomepageOwnerManageAndUIPersistenceContracts 守住首页记录管理与 UI 状态持久化的
// 前端契约：
//  1. 创建成功后把 owner_token 存到本浏览器 localStorage（按 origin 隔离），
//     仅在改删与 mine=1 请求的 X-Gitweb-Owner-Token 请求头携带，不进 URL/查询串；
//  2. 仅对窗口内且归属匹配的站点展示编辑/删除入口，过期展示明确提示；
//  3. 站点列表浮层的打开/关闭、页码、搜索词写入 localStorage 并做坏值/超长兜底；
//  4. 编辑弹层具备对话框语义、焦点可见与 Esc 关闭。
func TestHomepageOwnerManageAndUIPersistenceContracts(t *testing.T) {
	appBytes, err := web.Static.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	js := string(appBytes)
	for _, want := range []string{
		"const OWNER_TOKENS_KEY = 'gitweb_owner_tokens';",
		"const SITE_TOKENS_KEY = 'gitweb_owner_site_tokens';",
		"const UI_PREFS_KEY = 'gitweb_index_ui';",
		"const OWNER_TOKEN_RE = /^[A-Za-z0-9_-]{22,128}$/;",
		"const OWNER_TOKENS_MAX = 20;",
		"const SEARCH_MAX_LEN = 200;",
		"if (result.owner_token) rememberOwnerToken(result.owner_token);",
		"'X-Gitweb-Owner-Token': token",
		"fetch('/api/sites?mine=1', { headers: { 'X-Gitweb-Owner-Token': token } });",
		"'X-Gitweb-Owner-Token': own.token",
		"method: 'PATCH'",
		"method: 'DELETE'",
		"/api/sites/' + encodeURIComponent(pathid)",
		"owner_window_expired",
		"site-expired-badge",
		"data-manage=\"edit\"",
		"data-manage=\"delete\"",
		"saveUIPrefs({ overlayOpen: true });",
		"saveUIPrefs({ overlayOpen: false, page: page, q: (filterInp.value || '').trim() });",
		"overlayApi.restore()",
		"localStorage.getItem(UI_PREFS_KEY)",
		"localStorage.setItem(UI_PREFS_KEY, JSON.stringify(clean));",
		"localStorage.getItem(OWNER_TOKENS_KEY)",
		"localStorage.setItem(OWNER_TOKENS_KEY, JSON.stringify(tokens.slice(0, OWNER_TOKENS_MAX)));",
		"document.addEventListener('keydown'",
		"e.key === 'Escape'",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	for _, banned := range []string{
		"?owner_token=",
		"X-Gitweb-Owner-Token=+",
		"sessionStorage.setItem('owner",
	} {
		if strings.Contains(js, banned) {
			t.Errorf("app.js must not leak owner token: found %q", banned)
		}
	}

	tplBytes, err := web.Templates.ReadFile("templates/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(tplBytes)
	for _, want := range []string{
		`id="sites-panel-mine"`,
		`id="sites-entry-btn"`,
		`aria-expanded="false"`,
		`aria-controls="sites-overlay"`,
		`id="site-edit-backdrop" hidden`,
		`role="dialog"`,
		`aria-modal="true"`,
		`id="site-edit-form"`,
		`id="site-edit-pathid"`,
		`id="site-edit-giturl"`,
		`id="site-edit-ref"`,
		`id="site-edit-public"`,
		`id="site-edit-cancel"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing %q", want)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/style.css")
	if err != nil {
		t.Fatalf("read style.css: %v", err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		".site-manage-btn:focus-visible {",
		".site-edit-backdrop[hidden] { display: none; }",
		".site-manage-btn.danger {",
		".site-edit-check {",
		"min-height: 44px;",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css missing %q", want)
		}
	}
}

// TestViewerUIPersistenceAndOwnerTokenContracts 守住 viewer 侧：
//  1. 文件树所在浮窗位置/尺寸/停靠态按 pathID 隔离持久化（跨仓库不串）；
//  2. 文件列表/大纲 tab 与最小化/展开状态写入 localStorage 并在启动时恢复；
//  3. 可见性切换携带当前站点 owner_token 请求头，不进入 URL。
func TestViewerUIPersistenceAndOwnerTokenContracts(t *testing.T) {
	tplBytes, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tplBytes)
	for _, want := range []string{
		`const VIEWER_UI_KEY = 'gitweb_viewer_ui:' + pathID;`,
		"function loadViewerUI()",
		"function saveViewerUI(patch)",
		"tab: raw.tab === 'toc' ? 'toc' : 'files'",
		"minimized: typeof raw.minimized === 'boolean' ? raw.minimized : null",
		"const POS_KEY = 'gitweb_viewer_pos:' + pathID;",
		"saveViewerUI({ tab: treeMode });",
		"if (savedUI.tab === 'toc') treeMode = 'toc';",
		"if (!skipAnim) saveViewerUI({ minimized: true });",
		"saveViewerUI({ minimized: false });",
		"const savedUIStart = loadViewerUI();",
		"const startExpanded = savedUIStart.minimized === false",
		"function ownerTokenForSite()",
		"getOwnerToken: ownerTokenForSite,",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html missing QEST-415 persistence contract %q", want)
		}
	}
	for _, banned := range []string{
		"?owner_token=",
		"localStorage.setItem(VIEWER_UI_KEY, JSON.stringify({ token",
	} {
		if strings.Contains(html, banned) {
			t.Errorf("viewer.html must not persist credentials in UI state: found %q", banned)
		}
	}
}
