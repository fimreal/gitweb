package server

import (
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

// TestViewerContentsAndPaginationContracts 守住 QEST-276 目录收纳与文本分页的
// 前端静态契约，并作为 320px 窄屏/横竖屏布局的自动化回归基线（人工验收清单见
// docs/quality-gate.md）：
// 内联大纲默认展开并挂载到面板，点击条目调用既有跳转函数。
func TestViewerContentsAndPaginationContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tpl)
	for _, want := range []string{
		"function createContents(entries, navigate, inline = false, filterChapters = false)",
		"if (!entries.length) return;",
		"toc.className = 'viewer-toc';",
		"button.className = 'viewer-toc-item'",
		"button.textContent = entry.label",
		"button.addEventListener('click', () => { if (!inline) toc.open = false; navigate(entry); });",
		"if (inline) {\n            toc.open = true;",
		"outlineToc = entries?.length ? createContents(entries, navigate, true, filterChapters) : null;",
		"createContents(entries, navigate, true, filterChapters)",
		"function renderTextWithPagination(",
		"controls.className = 'reading-controls';",
		"previous.disabled = page === 1",
		"next.disabled = page === total",
		`/^\d+$/.test(input.value)`,
		"renderPage(page - 1, true)",
		"renderPage(page + 1, true)",
		"!Number.isInteger(value) || value < 1 || value > 5000",
		`id="reading-bar"`,
		`id="page-size-btn"`,
		`id="page-size-dialog"`,
		`id="page-size-input"`,
		"function placeReadingControls()",
		"mountReadingControls(controls);",
		"clearReadingControls();",
		"className = 'reading-divider'",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html 缺少目录/分页/窄屏契约 %q", want)
		}
	}
	if strings.Contains(html, "reading-collapse") || strings.Contains(html, "syncCollapse") {
		t.Error("viewer.html 仍包含分页折叠交互")
	}

	cssBytes, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatalf("read viewer.css: %v", err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		".viewer-toc-list {",
		"list-style: none;",
		".viewer-toc-inline > summary { display: none; }",
		".floating-tree-outline-list {",
		"overscroll-behavior: contain;",
		"max-width: calc(100% - 8px);",
		".main-content.has-reading-controls .content-area {",
		".floating-tree-tab span { display: none; }",
		".reading-bar:not(:empty) {",
		"pointer-events: none;",
		".reading-controls {",
		"border-radius: var(--r-pill);",
		".reading-divider {",
		"@media (max-width: 360px)",
		".floating-tree-tab {",
		"@media (max-width: 420px)",
		".reading-controls input { width: 3em;",
		"env(safe-area-inset-bottom, 0px)",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("viewer.css 缺少目录/分页/窄屏契约 %q", want)
		}
	}
	for property, expected := range map[string]string{"position": "absolute", "pointer-events": "none", "background": "", "border-top": ""} {
		if value, _ := lastCSSDeclaration(css, ".reading-bar:not(:empty)", property); value != expected {
			t.Errorf("reading bar %s = %s, want %s", property, value, expected)
		}
	}
	for _, banned := range []string{".reading-controls.collapsed", ".reading-collapse", ".reading-bar:not(:empty) { margin-inline:"} {
		if strings.Contains(css, banned) {
			t.Errorf("viewer.css 仍残留分页折叠/全宽条带契约 %q", banned)
		}
	}
}

// TestViewerTreeGesturesAndSiteInfoContracts 守住 QEST-312 的前端交互与安全契约：
// 1. 停靠态边缘高亮仅在精细指针 hover 设备生效，防止 iOS Safari 粘性 :hover 出现顶部遮挡条；
// 2. 停靠态上拉撕下具备死区容忍度、弹性阻尼与 touchcancel 清理，不误触即刻缩小；
// 3. 站点信息原始地址仅对 http/https 渲染安全外链（noopener noreferrer + textContent），防 XSS；
// 4. 可见性开关语义为 checked=公开、unchecked=隐藏，并同步 PATCH {hidden: !checked} 与语言切换。
func TestViewerTreeGesturesAndSiteInfoContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tpl)
	visBytes, err := web.Static.ReadFile("static/js/visibility.js")
	if err != nil {
		t.Fatalf("read visibility.js: %v", err)
	}
	visJS := string(visBytes)
	for _, want := range []string{
		"function setSafeGitUrl(value)",
		"url.protocol === 'http:' || url.protocol === 'https:'",
		"link.target = '_blank';",
		"link.rel = 'noopener noreferrer';",
		"link.textContent = raw;",
		`<script src="/static/js/visibility.js"></script>`,
		"updateInfoHiddenLabel();",
		`<span class="vt-label" id="info-hidden-label"></span>`,
		"const deadzone = tearIsTouch ? 12 : 6;",
		"const threshold = tearIsTouch ? 56 : 28;",
		"document.addEventListener('touchcancel', endTear);",
		"document.addEventListener('touchcancel', up);",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html 缺少 QEST-312 契约 %q", want)
		}
	}
	for _, want := range []string{
		"hiddenToggle.checked = !siteInfo.hidden;",
		"const hidden = !hiddenToggle.checked;",
		"body: JSON.stringify({ hidden })",
	} {
		if !strings.Contains(visJS, want) {
			t.Errorf("visibility.js 缺少 QEST-312 契约 %q", want)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatalf("read viewer.css: %v", err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		"-webkit-tap-highlight-color: transparent;",
		"@media (hover: hover) and (pointer: fine)",
		".floating-tree-window.docked-bottom:hover::after { background: var(--accent-soft); }",
		".floating-tree-window.docked.tear-rebound",
		".info-row dd a {",
		".visibility-toggle-inline input:focus-visible + .vt-switch",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("viewer.css 缺少 QEST-312 契约 %q", want)
		}
	}
}

// TestViewerMergedOutlineModeContracts 守住 QEST-323 的合并面板契约：
//  1. 标题栏切换按钮在文件列表与目录大纲间切换，模式/文案中英双语清晰；
//  2. 目录复用 createContents + 原跳转逻辑（Markdown focusReadingTarget / 源码 jumpToLine），
//     条目文本用 textContent 渲染，无 XSS；
//  3. 分页控件只在多页时存在，且文件列表模式在阅读栏、目录模式迁入面板底部（单一 DOM，不重复）；
//  4. 页面下方阅读栏不再承载独立 .viewer-toc，并移除其布局补偿（:has 规则）。
func TestViewerMergedOutlineModeContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tpl)
	for _, want := range []string{
		`id="tree-files-tab"`,
		`id="tree-outline-tab"`,
		`role="tablist"`,
		`role="tab"`,
		`aria-selected="true"`,
		`aria-controls="floating-tree-outline"`,
		`role="tabpanel"`,
		`id="floating-tree-outline"`,
		`id="floating-tree-outline-list"`,
		`id="floating-tree-outline-controls"`,
		"let treeMode = 'files';",
		"function initTreeModeToggle()",
		"function updateTreeModeUI()",
		"function setTreeMode(mode, focusTab = false)",
		"function placeReadingControls()",
		"function clearReadingChrome()",
		"event.key === 'ArrowRight' || event.key === 'ArrowDown'",
		"event.key === 'ArrowLeft' || event.key === 'ArrowUp'",
		"event.key === 'Home'",
		"event.key === 'End'",
		"if (treeMode === 'toc' && searchOpen) setSearchOpen(false);",
		"setOutline(entries, entry => focusReadingTarget(area, entry.target));",
		"setOutline(entries, jumpToLine, reading);",
		"controls.className = 'reading-controls';",
		"sizeBtn.className = 'reading-page-size';",
		"setReadingLabel(sizeBtn, linesPerPage + ' / page', '每页 ' + linesPerPage + ' 行');",
		"openPageSizeDialog(sizeBtn)",
		"controls.append(previous, label, next, divider, sizeBtn);",
		"clearReadingChrome();",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html 缺少 QEST-323 合并目录契约 %q", want)
		}
	}
	for _, banned := range []string{
		"bar.append(toc)",
		"bar.prepend(controls)",
		"bar.querySelector('.viewer-toc')",
		"bar.querySelector('.reading-controls')",
	} {
		if strings.Contains(html, banned) {
			t.Errorf("viewer.html 仍残留阅读栏独立目录/分页挂载 %q", banned)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatalf("read viewer.css: %v", err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		".floating-tree-tabs {",
		".floating-tree-tab.is-active {",
		".floating-tree-tab:focus-visible {",
		".floating-tree-outline-controls .reading-controls {",
		".reading-controls .reading-page-size {",
		".floating-tree-outline {",
		".floating-tree-outline[hidden] { display: none; }",
		".floating-tree-outline-list {",
		".floating-tree-outline-controls:empty { display: none; }",
		".floating-tree-outline-controls:not(:empty) {",
		".floating-tree-outline-controls .reading-controls {",
		".viewer-toc-inline > summary { display: none; }",
		".reading-controls .reading-page-size {",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("viewer.css 缺少 QEST-323 合并目录契约 %q", want)
		}
	}
	for _, banned := range []string{
		".content-area:has(+ .reading-bar:not(:empty))",
		".reading-bar:not(:has(.reading-controls))",
		"inset-inline-end: max(4px, env(safe-area-inset-right));",
		"max-height: min(50dvh, 420px",
		"bottom: 100%;",
	} {
		if strings.Contains(css, banned) {
			t.Errorf("viewer.css 仍残留阅读栏目录弹层/布局补偿 %q", banned)
		}
	}
}

// TestViewerSettingsPageSizeContracts 守住 QEST-353 的设置菜单与每页行数弹层契约：
// 1. 每页行数使用与其他菜单项相同的 SVG 图标/标签结构；
// 2. 菜单在窄屏上有视口内宽度与滚动边界，菜单项和弹层控件保持可触达；
// 3. 弹层使用统一的面板层级、边框、圆角与键盘焦点样式。
func TestViewerSettingsPageSizeContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tpl)
	pageSize := strings.Index(html, `id="page-size-btn"`)
	if pageSize < 0 {
		t.Fatal("viewer.html 缺少每页行数菜单项")
	}
	pageSizeEnd := strings.Index(html[pageSize:], `</button>`)
	if pageSizeEnd < 0 {
		t.Fatal("每页行数菜单项未闭合")
	}
	pageSizeItem := html[pageSize : pageSize+pageSizeEnd]
	for _, want := range []string{
		`aria-haspopup="dialog"`,
		`<svg `,
		`class="si-label"`,
		`data-en="Lines per page"`,
		`data-zh="每页行数"`,
	} {
		if !strings.Contains(pageSizeItem, want) {
			t.Errorf("每页行数菜单项缺少 %q", want)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatalf("read viewer.css: %v", err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		`id="settings-dropdown" role="menu" inert`,
		"function setSettingsOpen(open, restoreFocus = false)",
		"dropdown.inert = !open;",
		"if (!open && restoreFocus) trigger.focus();",
		"b.addEventListener('click', () => closeSettings(b.id !== 'page-size-btn'));",
		"if (e.key === 'Escape' && document.querySelector('#settings-menu.open')) closeSettings(true);",
		`<button type="button" data-page-size-cancel formnovalidate`,
		"pageSizeDialog.querySelector('[data-page-size-cancel]').addEventListener('click', () => pageSizeDialog.close('cancel'));",
		"if (event.submitter && event.submitter.value !== 'save') return;",
		"每页行数已设为 ' + value + ' 行",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html 缺少 QEST-353 菜单焦点契约 %q", want)
		}
	}

	for _, want := range []string{
		"top: calc(100% + 8px);",
		"width: min(248px, calc(100vw - 16px));",
		"min-width: min(210px, calc(100vw - 16px));",
		"max-height: calc(100dvh - var(--header-h, 56px) - 16px);",
		"overscroll-behavior: contain;",
		"border-radius: var(--r-lg);",
		".settings-item:focus-visible {",
		"min-height: 44px;",
		"gap: 8px;\n    width: 100%;\n    min-height: 44px;\n    padding: 8px 12px;",
		"width: min(360px, calc(100vw - 32px));",
		"max-height: calc(100dvh - 32px);",
		".viewer-reading-dialog input:focus-visible, .viewer-reading-dialog button:focus-visible",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("viewer.css 缺少 QEST-353 设置菜单/弹层契约 %q", want)
		}
	}
}

// TestViewerVisibilityQueueAndSettingsLayerContracts 守住 QEST-335/QEST-336/QEST-337 的前端回归契约：
//  1. 可见性切换通过 /static/js/visibility.js 严格串行提交，仅在响应体含布尔值 hidden 时确认成功；
//  2. 仅在接口明确返回可识别的拒绝/回滚结果时保留原确认值，其余异常响应（网关 524、HTML/非约定 500、
//     504、其他 4xx/5xx、缺失布尔 hidden 的 200、网络错误）一律按未确认处理并允许重试，绝不误显隐藏；
//  3. 设置或分支下拉菜单展开时标题栏提升到浮动文件树之上，防止误点文件行；
//  4. 解除停靠注释使用准确描述，不保留「撕下来」「一碰就瞬间缩小」等含糊用语。
func TestViewerVisibilityQueueAndSettingsLayerContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tpl)
	for _, want := range []string{
		"function syncHeaderMenuLayer()",
		"header.classList.toggle('menu-open', settingsOpen || branchOpen);",
		`<script src="/static/js/visibility.js"></script>`,
		"window.GitwebVisibility.createVisibilityController(",
		"hiddenConfirmed: true,",
		`id="info-hidden-retry"`,
		"状态未确认",
		"Status unconfirmed",
		"拖动距离超过阈值后解除停靠；未超过时恢复原位",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html 缺少 QEST-335/QEST-336/QEST-337 契约 %q", want)
		}
	}
	for _, banned := range []string{
		"撕下来",
		"一碰就瞬间缩小",
		"isDefiniteRollbackStatus",
		"typeof data.hidden === 'boolean' ? data.hidden : hidden",
	} {
		if strings.Contains(html, banned) {
			t.Errorf("viewer.html 仍包含应替换的用语或旧实现 %q", banned)
		}
	}

	visBytes, err := web.Static.ReadFile("static/js/visibility.js")
	if err != nil {
		t.Fatalf("read visibility.js: %v", err)
	}
	visJS := string(visBytes)
	for _, want := range []string{
		"async function parseVisibilityResponse(resp)",
		"function isDefiniteRollbackResponse(resp, data)",
		"function classifyVisibilityResponse(resp, data)",
		"function createVisibilityController(opts)",
		"while (pendingHidden !== null)",
		"if (siteInfo.hiddenConfirmed && hidden === siteInfo.hidden)",
		"siteInfo.hidden = outcome.hidden;",
		"siteInfo.hiddenConfirmed = true;",
		"siteInfo.hiddenConfirmed = false;",
		"hiddenToggle.indeterminate = true;",
		"hiddenToggle.checked = !siteInfo.hidden;",
	} {
		if !strings.Contains(visJS, want) {
			t.Errorf("visibility.js 缺少可见性状态机契约 %q", want)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatalf("read viewer.css: %v", err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		".viewer-header.menu-open,",
		".viewer-header:has(.settings-menu.open),",
		".viewer-header:has(.branch-menu.open)",
		"z-index: 1010;",
		"max-height: calc(100dvh - var(--header-h, 56px) - 16px);",
		".visibility-toggle-inline input:indeterminate + .vt-switch",
		".visibility-toggle-inline.is-unconfirmed .vt-label",
		".vt-retry-btn {",
		".vt-retry-btn:focus-visible {",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("viewer.css 缺少 QEST-335/QEST-336 契约 %q", want)
		}
	}
}

func TestPlainTextReaderContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`const reading = !rawMode && /\.(?:txt|text|log|rst|asciidoc|adoc)$/i.test(path);`,
		`container.className = reading ? 'text-reader' : 'code-container';`,
		`<pre class="text-reader-body" data-line-content></pre>`,
		`body.textContent = data.content;`,
		`if (!reading) applyLineNumbers();`,
		`#content-area > [data-paged-text]`,
		`headings.length < 500`,
		`const chapter = reading ? chapterTitle(lines[index], index === 0) : '';`,
		`input.setAttribute('aria-controls', 'chapter-results')`,
		`empty.setAttribute('role', 'status')`,
		`item.hidden = query ? item.dataset.chapter !== 'true' || !label.includes(query) : false`,
		`'No matching chapters', '没有匹配的章节'`,
		`Math.floor(entry.line / linesPerPage) + 1`,
		`if (!await renderPage(targetPage)) return;`,
		`outlineControls?.removeAttribute('aria-busy');`,
		`focusReadingTarget(area, body, range.getBoundingClientRect());`,
	} {
		if !strings.Contains(string(tpl), want) {
			t.Errorf("viewer.html missing plain-text reader contract %q", want)
		}
	}
	css, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), `.text-reader-body:focus-visible { outline: 2px solid var(--focus-ring); outline-offset: 2px; }`) {
		t.Error("reader focus should use one visible focus ring")
	}
	for _, selector := range []string{".text-reader", ".text-reader-body"} {
		_, tail, ok := strings.Cut(string(css), selector+" {")
		rule, _, _ := strings.Cut(tail, "}")
		if !ok || strings.Contains(rule, "border") || strings.Contains(rule, "background") {
			t.Errorf("%s must not add its own frame: %q", selector, rule)
		}
		if selector == ".text-reader" && (!strings.Contains(rule, "max-width:") || !strings.Contains(rule, "margin-inline: auto")) {
			t.Error("plain-text column must be centered and width-limited")
		}
		if selector == ".text-reader-body" && !strings.Contains(rule, "white-space: pre-wrap") {
			t.Error("plain-text body must preserve line breaks and wrap")
		}
	}
}
