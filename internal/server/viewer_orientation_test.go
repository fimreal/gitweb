package server

import (
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

// TestViewerOrientationReflowContracts 守住 QEST-274 横竖屏与窄屏文件列表布局收敛的关键契约：
// 1. 旋转/resize/visualViewport 变更必须走统一收敛入口，同时覆盖停靠态、展开浮窗态与迷你浮岛态；
// 2. 停靠重排与退出停靠必须清理残留内联定位/尺寸/transform；
// 3. --reading-left/right/bottom 挂在 .main-content 上，保证 #reading-bar 同步让位；
// 4. viewer.css 对停靠三侧与浮窗保留安全区与窄屏上限约束。
func TestViewerOrientationReflowContracts(t *testing.T) {
	tpl, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	html := string(tpl)
	for _, want := range []string{
		"function prefersBottomDock()",
		"function clearWindowInlineGeometry()",
		"function suppressResizeSaveForFrame(",
		"lastClampedSize",
		"function clampFloatingWindow(",
		"function clampMinimizedIsland()",
		"function clampDockSize(",
		"function reconcileViewportLayout(",
		"window.addEventListener('orientationchange', onOrientationChange)",
		"window.addEventListener('resize', onViewportResize)",
		"window.visualViewport.addEventListener('resize', onViewportResize)",
		"const mainContent = document.querySelector('.main-content');",
		"reconcileViewportLayout(true);",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("viewer.html 缺少横竖屏布局收敛契约 %q", want)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/viewer.css")
	if err != nil {
		t.Fatalf("read viewer.css: %v", err)
	}
	css := string(cssBytes)
	if strings.Contains(css, ".content-area:has(+ .reading-bar:not(:empty))") {
		t.Error("viewer.css 不应再保留阅读栏目录的 :has 布局补偿（QEST-323 已移除独立阅读栏目录）")
	}
	for _, want := range []string{
		"min-width: min(180px, 60vw);",
		"padding-left: env(safe-area-inset-left, 0px);",
		"padding-right: env(safe-area-inset-right, 0px);",
		"padding-bottom: env(safe-area-inset-bottom, 0px);",
		"max-height: min(70dvh, calc(100dvh - var(--header-h, 52px)));",
		".floating-tree-outline {",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("viewer.css 缺少安全区/窄屏防溢出规则 %q", want)
		}
	}
}
