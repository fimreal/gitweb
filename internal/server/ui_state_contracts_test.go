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
//  3. 站点列表浮层的打开/关闭、页码、搜索词写入 localStorage 并做坏值/超长值兜底；
//  4. 编辑弹层层级高于站点列表浮层，具备对话框语义、焦点陷阱、Esc 只关闭最上层与焦点恢复；
//  5. 搜索词按 UTF-8 字节限制（与服务端 200 字节上限一致），被拒时提示并清理筛选。
func TestHomepageOwnerManageAndUIPersistenceContracts(t *testing.T) {
	modBytes, err := web.Static.ReadFile("static/js/site-manage.js")
	if err != nil {
		t.Fatalf("read site-manage.js: %v", err)
	}
	mod := string(modBytes)
	for _, want := range []string{
		"const OWNER_TOKENS_KEY = 'gitweb_owner_tokens';",
		"const SITE_TOKENS_KEY = 'gitweb_owner_site_tokens';",
		"const UI_PREFS_KEY = 'gitweb_index_ui';",
		"const OWNER_TOKEN_RE = /^[A-Za-z0-9_-]{22,128}$/;",
		"const MAX_OWNER_TOKENS = 100;",
		"const SEARCH_MAX_BYTES = 200;",
		"function utf8Bytes(str)",
		"function truncateToUtf8Bytes(str, maxBytes)",
		"function rememberOwnerToken(storage, token, activeTokens)",
		"function pruneOwnerTokens(storage, orphanTokens)",
		"function createEditDialogController(opts)",
		"event.key === 'Escape'",
		"event.key !== 'Tab'",
		"focusableList()",
		"'X-Gitweb-Owner-Token': token",
		"method: 'PATCH'",
		"restoreTarget",
		"owner_window_expired",
		"truncateToUtf8Bytes(raw.q, SEARCH_MAX_BYTES)",
	} {
		if !strings.Contains(mod, want) {
			t.Errorf("site-manage.js missing %q", want)
		}
	}

	appBytes, err := web.Static.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	js := string(appBytes)
	for _, want := range []string{
		"const SM = window.GitwebSiteManage;",
		"SM.createEditDialogController({",
		"SM.rememberOwnerToken(null, token, active)",
		"SM.pruneOwnerTokens(null, orphans)",
		"SM.saveSiteTokens(null, tokenMap)",
		"SM.truncateToUtf8Bytes(filterInp.value || '', SEARCH_MAX_BYTES)",
		"SM.truncateToUtf8Bytes((filterInp.value || '').trim(), SEARCH_MAX_BYTES)",
		"SM.ownerErrorMessage(resp.status, data, currentLang)",
		"siteDialog.handleKeydown(e)",
		"siteDialog.isOpen()",
		"Search filter was rejected; cleared the invalid filter",
		"fetch('/api/sites?mine=1', { headers: { 'X-Gitweb-Owner-Token': token } });",
		"'X-Gitweb-Owner-Token': own.token",
		"method: 'DELETE'",
		"/api/sites/' + encodeURIComponent(pathid)",
		"site-expired-badge",
		"data-manage=\"edit\"",
		"data-manage=\"delete\"",
		"saveUIPrefs({ overlayOpen: true });",
		"overlayApi.restore()",
		"escapeHtml(",
		"recentVisibleCount()",
		"RECENT_FETCH_LIMIT = 12",
		"/api/sites?limit=",
		"document.getElementById('pager-input')",
		"jumpFromInput()",
		"event.key === 'Enter'",
		"new URLSearchParams()",
		"params.set('offset'",
		"params.set('q'",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	for _, banned := range []string{
		"?owner_token=",
		"sessionStorage.setItem('owner",
		"slice(0, 200)",
		"slice(0, SEARCH_MAX_LEN)",
		"target=\"_blank\"",
		"slice(0, 3)",
		"fetch('/api/sites')",
	} {
		if strings.Contains(js, banned) {
			t.Errorf("app.js must not contain %q", banned)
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
	modIdx := strings.Index(html, `/static/js/site-manage.js`)
	appIdx := strings.Index(html, `/static/js/app.js`)
	if modIdx < 0 || appIdx < 0 || modIdx > appIdx {
		t.Errorf("index.html must load site-manage.js before app.js (mod=%d app=%d)", modIdx, appIdx)
	}

	cssBytes, err := web.Static.ReadFile("static/css/style.css")
	if err != nil {
		t.Fatalf("read style.css: %v", err)
	}
	css := string(cssBytes)
	editBlock := cssBlock(css, ".site-edit-backdrop {")
	panelBlock := cssBlock(css, ".sites-overlay {")
	if !strings.Contains(editBlock, "z-index: 1000") {
		t.Errorf(".site-edit-backdrop must sit above sites overlay, got block: %q", editBlock)
	}
	if !strings.Contains(panelBlock, "z-index: 500") {
		t.Fatalf("expected .sites-overlay z-index 500 baseline, got %q", panelBlock)
	}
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

func cssBlock(css, selector string) string {
	i := strings.Index(css, selector)
	if i < 0 {
		return ""
	}
	rest := css[i:]
	j := strings.Index(rest, "}")
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// TestViewerUIPersistenceAndOwnerTokenContracts 守住 viewer 侧：
//  1. 文件树浮窗位置/尺寸/停靠态与 tab/最小化偏好按 pathID + 仓库指纹隔离（跨仓库不串）；
//  2. 停用全局展开键，旧值只做一次迁移到当前站点+仓库的新键；
//  3. 可见性切换携带当前站点 owner_token 请求头，不进入 URL。
func TestViewerUIPersistenceAndOwnerTokenContracts(t *testing.T) {
	tplBytes, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tplBytes)
	for _, want := range []string{
		"const VIEWER_REPO_KEY = repoKeyFor(gitURL);",
		"const VIEWER_UI_KEY = 'gitweb_viewer_ui:' + pathID + ':' + VIEWER_REPO_KEY;",
		"const POS_KEY = 'gitweb_viewer_pos:' + pathID + ':' + VIEWER_REPO_KEY;",
		"const LEGACY_EXPAND_KEY = 'gitweb_tree_start_expanded';",
		"function migrateLegacyStorage(newKey, legacyKey)",
		"localStorage.removeItem(LEGACY_EXPAND_KEY);",
		"localStorage.removeItem(legacyKey);",
		"function loadViewerUI()",
		"function saveViewerUI(patch)",
		"tab: raw.tab === 'toc' ? 'toc' : 'files'",
		"minimized: typeof raw.minimized === 'boolean' ? raw.minimized : null",
		"saveViewerUI({ tab: treeMode });",
		"if (savedUI.tab === 'toc') treeMode = 'toc';",
		"if (!skipAnim) saveViewerUI({ minimized: true });",
		"saveViewerUI({ minimized: false });",
		"const savedUIStart = loadViewerUI();",
		"const startExpanded = savedUIStart.minimized === false;",
		"saveViewerUI({ minimized: false });",
		"function ownerTokenForSite()",
		"getOwnerToken: ownerTokenForSite,",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html missing QEST-415 persistence contract %q", want)
		}
	}
	for _, banned := range []string{
		"?owner_token=",
		"localStorage.setItem(EXPAND_KEY",
		"const EXPAND_KEY = 'gitweb_tree_start_expanded';",
		"legacyExpanded",
		"localStorage.setItem(VIEWER_UI_KEY, JSON.stringify({ token",
	} {
		if strings.Contains(html, banned) {
			t.Errorf("viewer.html must not contain %q", banned)
		}
	}
}
