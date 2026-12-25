package server

import (
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

// TestViewerContentsAndPaginationContracts 守住 QEST-276 目录收纳与文本分页的
// 前端静态契约，并作为 320px 窄屏/横竖屏布局的自动化回归基线（人工验收清单见
// docs/quality-gate.md）：
// 1. 目录默认收起、只在有标题时出现、可键盘 Escape 关闭；
// 2. 目录弹层在阅读栏上方展开，受视口安全区与高度约束，不遮挡正文与底部停靠列表；
// 3. 分页控件具备上一页/下一页禁用边界、页码校验、每页行数 1~5000 校验；
// 4. 窄屏：<360px 隐藏标题文字、<=420px 压缩分页与目录控件、阅读栏扣除安全区。
func TestViewerContentsAndPaginationContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tpl)
	for _, want := range []string{
		"function createContents(entries, navigate)",
		"if (!entries.length) return;",
		"toc.className = 'viewer-toc';",
		"toc.open = false;",
		"summary.setAttribute('aria-expanded', 'false')",
		"event.key === 'Escape' && toc.open",
		"button.className = 'viewer-toc-item'",
		"if (toc) bar.append(toc);",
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
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html 缺少目录/分页/窄屏契约 %q", want)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatalf("read viewer.css: %v", err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		".viewer-toc-list {",
		"position: absolute;",
		"bottom: 100%;",
		"width: min(320px, calc(100% - 8px - env(safe-area-inset-left) - env(safe-area-inset-right)));",
		"max-height: min(50dvh, 420px, calc(100dvh - var(--header-h, 56px) - var(--reading-bottom, 0px) - 48px));",
		"overflow: auto;",
		"overscroll-behavior: contain;",
		"max-width: calc(100vw - 16px);",
		".reading-controls.collapsed > *:not(.reading-collapse) { display: none; }",
		"@media (max-width: 360px)",
		".floating-tree-titlebar h3 .ft-title { display: none; }",
		"@media (max-width: 420px)",
		".reading-controls input { width: 3em; padding-inline: 2px; }",
		"padding: 4px max(4px, env(safe-area-inset-right)) calc(4px + env(safe-area-inset-bottom)) max(4px, env(safe-area-inset-left));",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("viewer.css 缺少目录/分页/窄屏契约 %q", want)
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
	for _, want := range []string{
		"function setSafeGitUrl(value)",
		"url.protocol === 'http:' || url.protocol === 'https:'",
		"link.target = '_blank';",
		"link.rel = 'noopener noreferrer';",
		"link.textContent = raw;",
		"hiddenToggle.checked = !siteInfo.hidden;",
		"const hidden = !hiddenToggle.checked;",
		"body: JSON.stringify({ hidden })",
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
