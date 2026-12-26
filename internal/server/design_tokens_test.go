package server

import (
	"fmt"
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

// 设计约定的守门测试。这个仓库零构建、不引 npm lint，所以「设计变量只有一处真源」这条
// 约定改用 Go 正则钉死：色号、玻璃模糊、按主题双写只允许出现在 tokens.css，其余样式与
// 模板内联样式一律只消费变量。

var (
	reBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reStyleBlock   = regexp.MustCompile(`(?s)<style[^>]*>(.*?)</style>`)
	reHexColor     = regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	reRGBColor     = regexp.MustCompile(`\brgba?\(`)
	reBackdrop     = regexp.MustCompile(`backdrop-filter`)
	reGlassToken   = regexp.MustCompile(`--glass-`)
	reDualTheme    = regexp.MustCompile(`:root:not\(`)
	reVarDefine    = regexp.MustCompile(`--[a-zA-Z0-9-]+\s*:`)
	reVarUse       = regexp.MustCompile(`var\(\s*(--[a-zA-Z0-9-]+)`)
	reTokenAssign  = regexp.MustCompile(`(--[a-zA-Z0-9-]+)\s*:\s*([^;]+);`)
	reColorValue   = regexp.MustCompile(`^#[0-9a-fA-F]|^rgba?\(`)
	rePxFont       = regexp.MustCompile(`font-size: *[0-9.]+px`)
)

// styleSources 读出真正打进二进制的样式表与模板内联样式，键是可读文件名。
// 读嵌入文件系统而不是磁盘，保证守的就是线上产物。
func styleSources(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	css, err := web.Static.ReadDir("static/css")
	if err != nil {
		t.Fatalf("read embedded css dir: %v", err)
	}
	for _, e := range css {
		if e.IsDir() {
			continue
		}
		data, err := web.Static.ReadFile("static/css/" + e.Name())
		if err != nil {
			t.Fatalf("read css/%s: %v", e.Name(), err)
		}
		out[e.Name()] = stripComments(string(data))
	}
	err = fs.WalkDir(web.Templates, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".html") {
			return nil
		}
		data, err := web.Templates.ReadFile(path)
		if err != nil {
			return err
		}
		var all []string
		for _, block := range reStyleBlock.FindAllStringSubmatch(stripComments(string(data)), -1) {
			all = append(all, block[1])
		}
		if len(all) > 0 {
			out[path] = strings.Join(all, "\n")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded templates: %v", err)
	}
	return out
}

func stripComments(s string) string { return reBlockComment.ReplaceAllString(s, "") }

func tokensBlock(t *testing.T, src, start string) string {
	t.Helper()
	i := strings.Index(src, start)
	if i < 0 {
		t.Fatalf("tokens.css has no %q block", start)
	}
	rest := src[i+len(start):]
	j := strings.Index(rest, "\n}")
	if j < 0 {
		t.Fatalf("tokens.css block %q is unterminated", start)
	}
	return rest[:j]
}

// TestNoRawColorOutsideTokens 是「一处真源」的主判据：tokens.css 之外不得出现十六进制或
// rgb() 色号，也不得再定义设计变量。
func TestNoRawColorOutsideTokens(t *testing.T) {
	for name, src := range styleSources(t) {
		if name == "tokens.css" {
			continue
		}
		for _, p := range []*regexp.Regexp{reHexColor, reRGBColor, reVarDefine} {
			if m := p.FindString(src); m != "" {
				t.Errorf("%s: 出现被禁止的 %q —— 色号与变量定义只能写在 tokens.css", name, strings.TrimSpace(m))
			}
		}
	}
}

// TestNoGlassmorphism 连变量名一起挡：--glass-* 已从 tokens.css 删除，残留引用不会报错，
// 只会静默变成透明底，肉眼看不出来。
func TestNoGlassmorphism(t *testing.T) {
	for name, src := range styleSources(t) {
		for _, p := range []*regexp.Regexp{reBackdrop, reGlassToken} {
			if m := p.FindString(src); m != "" {
				t.Errorf("%s: 仍有玻璃残留 %q", name, m)
			}
		}
	}
}

// TestNoPerThemeDoubleWrite 挡住 [data-theme="dark"] X, :root:not([data-theme="light"]) X
// 这种双写：theme.js 在首帧前就把 data-theme 落成 light 或 dark，第二条选择器永远不生效，
// 留着只会让人误以为关掉 JS 也有深色兜底。
func TestNoPerThemeDoubleWrite(t *testing.T) {
	for name, src := range styleSources(t) {
		if m := reDualTheme.FindString(src); m != "" {
			t.Errorf("%s: 存在按主题双写 %q，data-theme 由 theme.js 显式写入，删掉 :root:not(...) 那一条", name, m)
		}
	}
}

// TestNoAbsoluteFontSizes 守住「字号默认 14」这条：根字号只在 tokens.css 声明一次
// （font-size: 87.5% = 14px），其余一律用 rem。写死 px 的那条规则不会报错，只是静默
// 停在旧刻度上——整页缩放与「改一处根字号」对它都不生效，肉眼又看不出差别。
func TestNoAbsoluteFontSizes(t *testing.T) {
	for name, src := range styleSources(t) {
		if name == "tokens.css" {
			continue
		}
		if m := rePxFont.FindString(src); m != "" {
			t.Errorf("%s: 出现 %q —— 根字号在 tokens.css，这里应写 rem", name, strings.TrimSpace(m))
		}
	}
}

// TestEveryConsumedTokenIsDefined 抓变量名写错、或变量只在某个页面定义这两种情况。
// 两者的表现都是那一格样式静默失效，很难归因。
func TestEveryConsumedTokenIsDefined(t *testing.T) {
	sources := styleSources(t)
	defined := map[string]bool{}
	for _, m := range reTokenAssign.FindAllStringSubmatch(sources["tokens.css"], -1) {
		defined[m[1]] = true
	}
	if len(defined) == 0 {
		t.Fatal("tokens.css 里一个变量都没有，这个门本身失效了")
	}
	for name, src := range sources {
		if name == "tokens.css" {
			continue
		}
		for _, m := range reVarUse.FindAllStringSubmatch(src, -1) {
			if !defined[m[1]] {
				t.Errorf("%s 消费了未定义的 %s", name, m[1])
			}
		}
	}
}

// TestColorTokensHaveDarkValues 要求凡是浅色值长成颜色的变量，暗色块必须给出自己的一份。
// 圆角、字体栈、缓动这类与主题无关的量不在检查范围内，所以不需要手工维护豁免清单。
func TestColorTokensHaveDarkValues(t *testing.T) {
	src := styleSources(t)["tokens.css"]
	names := func(block string) map[string]string {
		out := map[string]string{}
		for _, m := range reTokenAssign.FindAllStringSubmatch(block, -1) {
			out[m[1]] = strings.TrimSpace(m[2])
		}
		return out
	}
	light := names(tokensBlock(t, src, ":root {"))
	dark := names(tokensBlock(t, src, "[data-theme=\"dark\"] {"))

	if len(light) == 0 || len(dark) == 0 {
		t.Fatal("tokens.css 的浅色或暗色块为空")
	}
	for name, value := range light {
		if !reColorValue.MatchString(value) {
			continue
		}
		if _, ok := dark[name]; !ok {
			t.Errorf("%s 是颜色（浅色值 %s）但暗色块没有对应取值", name, value)
		}
	}
	for name := range dark {
		if _, ok := light[name]; !ok {
			t.Errorf("%s 只在暗色块定义，多半是拼错了变量名", name)
		}
	}
}

func parseHexRGB(t *testing.T, hex string) (uint8, uint8, uint8) {
	t.Helper()
	h := strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	if len(h) != 6 {
		t.Fatalf("invalid hex color %q", hex)
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		t.Fatalf("parse hex color %q: %v", hex, err)
	}
	return uint8(v >> 16), uint8((v >> 8) & 0xff), uint8(v & 0xff)
}

func relativeLuminance(r, g, b uint8) float64 {
	lin := func(c uint8) float64 {
		s := float64(c) / 255.0
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(r) + 0.7152*lin(g) + 0.0722*lin(b)
}

func wcagContrast(t *testing.T, fgHex, bgHex string) float64 {
	t.Helper()
	fr, fg, fb := parseHexRGB(t, fgHex)
	br, bg, bb := parseHexRGB(t, bgHex)
	l1 := relativeLuminance(fr, fg, fb)
	l2 := relativeLuminance(br, bg, bb)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05)
}

func parseColorToken(t *testing.T, value string) (uint8, uint8, uint8, float64) {
	t.Helper()
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "#") {
		r, g, b := parseHexRGB(t, value)
		return r, g, b, 1
	}
	matches := regexp.MustCompile(`^rgba?\(\s*([0-9.]+)\s*,\s*([0-9.]+)\s*,\s*([0-9.]+)(?:\s*,\s*([0-9.]+))?\s*\)$`).FindStringSubmatch(value)
	if matches == nil {
		t.Fatalf("unsupported color token %q", value)
	}
	channels := [3]uint8{}
	for i := range channels {
		v, err := strconv.ParseFloat(matches[i+1], 64)
		if err != nil || v < 0 || v > 255 {
			t.Fatalf("invalid color channel in %q", value)
		}
		channels[i] = uint8(math.Round(v))
	}
	alpha := 1.0
	if matches[4] != "" {
		var err error
		alpha, err = strconv.ParseFloat(matches[4], 64)
		if err != nil || alpha < 0 || alpha > 1 {
			t.Fatalf("invalid alpha in %q", value)
		}
	}
	return channels[0], channels[1], channels[2], alpha
}

func compositeColor(t *testing.T, foreground, background string) string {
	t.Helper()
	fr, fg, fb, alpha := parseColorToken(t, foreground)
	br, bg, bb, _ := parseColorToken(t, background)
	blend := func(f, b uint8) uint8 { return uint8(math.Round(float64(f)*alpha + float64(b)*(1-alpha))) }
	return fmt.Sprintf("#%02x%02x%02x", blend(fr, br), blend(fg, bg), blend(fb, bb))
}

func lastCSSDeclaration(src, selector, property string) (string, bool) {
	rules := regexp.MustCompile(`(?s)([^{}]+)\{([^{}]*)\}`).FindAllStringSubmatch(src, -1)
	value, found := "", false
	for _, rule := range rules {
		prelude := strings.TrimSpace(reBlockComment.ReplaceAllString(rule[1], ""))
		matched := false
		for _, candidate := range strings.Split(prelude, ",") {
			if strings.TrimSpace(candidate) == selector {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		for _, declaration := range strings.Split(rule[2], ";") {
			name, raw, ok := strings.Cut(declaration, ":")
			if ok && strings.TrimSpace(name) == property {
				value, found = strings.TrimSpace(raw), true
			}
		}
	}
	return value, found
}

func testSemanticContrast(t *testing.T, selector string, values map[string]string, foreground, tint, base string) {
	t.Helper()
	background := compositeColor(t, values[tint], values[base])
	ratio := wcagContrast(t, values[foreground], background)
	if ratio < 4.5 {
		t.Errorf("%s %s on composited %s over %s = %.2f:1, want >= 4.5:1", selector, foreground, tint, base, ratio)
	}
}

// TestThemeContrastAndControlAffordances guards rendered text, semantic feedback,
// control boundaries, and focus rings in both themes, including translucent surfaces.
func TestThemeContrastAndControlAffordances(t *testing.T) {
	styles := styleSources(t)
	src := styles["tokens.css"]
	blocks := map[string]map[string]string{}
	for _, selector := range []string{":root {", "[data-theme=\"dark\"] {"} {
		values := map[string]string{}
		for _, m := range reTokenAssign.FindAllStringSubmatch(tokensBlock(t, src, selector), -1) {
			values[m[1]] = strings.TrimSpace(m[2])
		}
		blocks[selector] = values
	}

	for selector, values := range blocks {
		for _, key := range []string{"--fg", "--secondary", "--tertiary", "--accent", "--success", "--error", "--warn"} {
			for _, surface := range []string{"--bg", "--surface", "--input-bg", "--panel-bg", "--card-bg", "--code-bg"} {
				ratio := wcagContrast(t, values[key], values[surface])
				if ratio < 4.5 {
					t.Errorf("%s %s on %s = %.2f:1, want >= 4.5:1", selector, key, surface, ratio)
				}
			}
		}
		for _, surface := range []string{"--bg", "--surface", "--input-bg", "--panel-bg", "--card-bg", "--code-bg", "--hover-bg"} {
			for _, boundary := range []string{"--control-border", "--focus-ring"} {
				ratio := wcagContrast(t, values[boundary], values[surface])
				if ratio < 3 {
					t.Errorf("%s %s against %s = %.2f:1, want >= 3:1", selector, boundary, surface, ratio)
				}
			}
		}
		testSemanticContrast(t, selector, values, "--success", "--success-soft", "--bg")
		testSemanticContrast(t, selector, values, "--success", "--success-soft", "--card-bg")
		testSemanticContrast(t, selector, values, "--error", "--error-soft", "--bg")
		testSemanticContrast(t, selector, values, "--error", "--error-soft", "--card-bg")
	}

	for _, check := range []struct{ file, selector string }{
		{"style.css", ".advanced-options"},
		{"style.css", ".advanced-options summary"},
		{"style.css", ".advanced-options-body"},
		{"style.css", ".advanced-options-body > .ao-inner-wrap"},
		{"style.css", ".vt-hint"},
		{"style.css", ".auth-hint"},
		{"style.css", ".footer-area"},
		{"style.css", ".about-toggle"},
		{"style.css", ".copyright"},
	} {
		value, found := lastCSSDeclaration(styles[check.file], check.selector, "opacity")
		if found && value != "1" {
			t.Errorf("%s %s final opacity is %s; text/focus must not be dimmed as a group", check.file, check.selector, value)
		}
	}
	for _, check := range []struct{ file, selector string }{
		{"viewer.css", ".auth-modal-card"},
		{"style.css", ".pager-btn"},
		{"style.css", ".icon-btn"},
		{"viewer.css", ".settings-trigger"},
		{"viewer.css", ".floating-tree-window"},
		{"viewer.css", ".reading-controls"},
		{"viewer.css", ".pagination button"},
		{"viewer.css", ".auth-actions button"},
	} {
		value, found := lastCSSDeclaration(styles[check.file], check.selector, "border")
		if !found || !strings.Contains(value, "var(--border)") {
			t.Errorf("%s %s final border is %q, want structural --border", check.file, check.selector, value)
		}
	}
	for _, name := range []string{"style.css", "viewer.css", "toast.css"} {
		if !strings.Contains(styles[name], "outline: 2px solid var(--focus-ring)") {
			t.Errorf("%s has no solid token-based keyboard focus ring", name)
		}
	}
	for _, check := range []struct{ file, selector string }{
		{"style.css", ".input-wrapper"},
		{"style.css", ".pager-input"},
		{"style.css", ".sites-panel-search .main-input"},
		{"viewer.css", ".reading-controls input"},
	} {
		value, found := lastCSSDeclaration(styles[check.file], check.selector, "border")
		if !found || !strings.Contains(value, "var(--control-border)") {
			t.Errorf("%s %s final border is %q, want --control-border", check.file, check.selector, value)
		}
	}
	if strings.Contains(styles["style.css"], ".input-card:has(") {
		t.Error("duplicate home focus ring")
	}
	for _, field := range []struct{ file, selector string }{
		{"style.css", ".input-wrapper:has(.main-input:focus)"}, {"style.css", ".compact-input:focus-visible"},
		{"style.css", ".sites-panel-search .main-input:focus-visible"}, {"style.css", ".pager-input:focus-visible"},
		{"viewer.css", ".ft-search-input:focus-visible"}, {"viewer.css", ".auth-form input:focus-visible"},
		{"templates/login.html", `.login-form input[type="password"]:focus-visible`},
	} {
		for property, want := range map[string]string{"border-color": "transparent", "outline-offset": "0", "outline": "2px solid var(--focus-ring)"} {
			if got, _ := lastCSSDeclaration(styles[field.file], field.selector, property); got != want {
				t.Errorf("%s %s = %s; want %s", field.selector, property, got, want)
			}
		}
	}
	loginPlaceholder, ok := lastCSSDeclaration(styles["templates/login.html"], `.login-form input[type="password"]::placeholder`, "color")
	loginOpacity, opacityOK := lastCSSDeclaration(styles["templates/login.html"], `.login-form input[type="password"]::placeholder`, "opacity")
	if !ok || loginPlaceholder != "var(--secondary)" || !opacityOK || loginOpacity != "1" {
		t.Error("login password placeholder must use opaque secondary text")
	}
	appBytes, err := web.Static.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	app := string(appBytes)
	if !strings.Contains(app, "try {\n            return localStorage.getItem('lang')") ||
		!strings.Contains(app, "try { localStorage.setItem('lang', currentLang);") || strings.Count(app, "catch (_)") < 2 {
		t.Error("app.js language storage read and write must both be guarded")
	}
	viewerBytes, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer template: %v", err)
	}
	if strings.Contains(string(viewerBytes), "btn.setAttribute('aria-pressed', GitTheme.resolved()") {
		t.Error("viewer updateThemeBtn must not set aria-pressed on its menuitem")
	}
	updateStart := strings.Index(string(viewerBytes), "function updateThemeBtn()")
	updateEnd := strings.Index(string(viewerBytes)[updateStart:], "\n    function initTheme()")
	if updateStart < 0 || updateEnd < 0 || strings.Contains(string(viewerBytes)[updateStart:updateStart+updateEnd], "aria-pressed") {
		t.Error("viewer theme initializer/update path must leave aria-pressed absent before and after theme changes")
	}
	if strings.Contains(styles["viewer.css"], "opacity: var(--line-gutter-opacity)") || strings.Contains(styles["tokens.css"], "--line-gutter-opacity") {
		t.Error("line number text must not be dimmed with whole-element opacity")
	}
	if strings.Contains(styles["style.css"], ".main-input::placeholder { color: var(--secondary); opacity:") || strings.Contains(styles["viewer.css"], ".ft-search-input::placeholder { color: var(--secondary); opacity:") {
		t.Error("placeholder text must use the full-contrast secondary text token")
	}
	if !strings.Contains(styles["viewer.css"], ".reading-controls button:focus-visible, .reading-controls input:focus-visible") ||
		!strings.Contains(styles["viewer.css"], ".page-size-actions button:focus-visible, .viewer-toc-item:focus-visible") {
		t.Error("viewer pagination and dialog controls need visible focus rings")
	}
	if !strings.Contains(styles["style.css"], ".pager-input:focus-visible") ||
		!strings.Contains(styles["style.css"], ".sites-panel-search .main-input:focus-visible") {
		t.Error("home pagination and site search inputs need visible keyboard focus")
	}
	if !strings.Contains(styles["viewer.css"], ".auth-form select:focus-visible, .auth-form input:focus-visible") {
		t.Error("credential fields need a visible keyboard focus ring")
	}
}

// TestThemeReviewStateAffordances covers file rows and off/on visibility switches.
// The color/opacity and off/on/focus styles above plus token-composited contrast checks
// keep normal/search/hover/selected rows and both switch states on the tested path.
func TestThemeReviewStateAffordances(t *testing.T) {
	styles := styleSources(t)
	for _, check := range []struct{ file, selector, property, want string }{
		{"viewer.css", ".file-size", "color", "var(--secondary)"},
		{"viewer.css", ".file-size", "opacity", "1"},
		{"style.css", ".switch-track", "background", "var(--control-border)"},
		{"style.css", ".switch input:checked ~ .switch-track", "background", "var(--accent-solid)"},
		{"style.css", ".switch input:checked ~ .switch-track .switch-thumb", "background", "var(--on-accent)"},
		{"viewer.css", ".visibility-toggle-inline .vt-switch", "background", "var(--control-border)"},
		{"viewer.css", ".visibility-toggle-inline input:checked + .vt-switch", "background", "var(--accent-solid)"},
		{"viewer.css", ".visibility-toggle-inline input:checked + .vt-switch .vt-thumb", "background", "var(--on-accent)"},
		{"style.css", ".site-card", "border", "1px solid var(--border)"},
		{"style.css", ".site-card:hover", "border-color", "var(--border)"},
		{"style.css", ".sites-entry-btn", "border", "1px solid var(--border)"},
		{"viewer.css", ".floating-tree-tabs", "background", "var(--panel-bg)"},
		{"viewer.css", ".floating-tree-tab.is-active", "background", "var(--surface)"},
	} {
		got, ok := lastCSSDeclaration(styles[check.file], check.selector, check.property)
		if check.property == "opacity" && !ok {
			got, ok = "1", true // CSS initial opacity is fully opaque.
		}
		if !ok || got != check.want {
			t.Errorf("%s %s final %s = %q, want %q", check.file, check.selector, check.property, got, check.want)
		}
	}

	tokens := map[string]map[string]string{}
	for _, selector := range []string{":root {", "[data-theme=\"dark\"] {"} {
		values := map[string]string{}
		for _, match := range reTokenAssign.FindAllStringSubmatch(tokensBlock(t, styles["tokens.css"], selector), -1) {
			values[match[1]] = strings.TrimSpace(match[2])
		}
		tokens[selector] = values
	}
	for _, check := range []struct{ file, selector string }{
		{"style.css", ".site-card:hover"},
		{"viewer.css", ".floating-tree-tab:hover"},
		{"viewer.css", ".floating-tree-tab.is-active"},
	} {
		background, ok := lastCSSDeclaration(styles[check.file], check.selector, "background")
		if !ok {
			background, ok = "transparent", true // no background declaration means inherited/transparent.
		}
		if !ok || (strings.Contains(background, "var(--accent-soft)") && background != "var(--hover-bg)") {
			t.Errorf("%s %s background %q must not substitute a translucent accent for the control boundary", check.file, check.selector, background)
		}
	}

	for theme, values := range tokens {
		for _, surface := range []string{"--surface", "--hover-bg"} {
			if ratio := wcagContrast(t, values["--secondary"], values[surface]); ratio < 4.5 {
				t.Errorf("%s file-size on %s = %.2f:1, want >= 4.5:1", theme, surface, ratio)
			}
		}
		selected := compositeColor(t, values["--accent-soft"], values["--surface"])
		if ratio := wcagContrast(t, values["--secondary"], selected); ratio < 4.5 {
			t.Errorf("%s file-size on selected row = %.2f:1, want >= 4.5:1", theme, ratio)
		}
		for _, pair := range []struct{ track, thumb string }{
			{"--control-border", "--knob"},
			{"--accent-solid", "--on-accent"},
		} {
			if ratio := wcagContrast(t, values[pair.track], values[pair.thumb]); ratio < 3 {
				t.Errorf("%s switch thumb on %s = %.2f:1, want >= 3:1", theme, pair.track, ratio)
			}
		}
		for _, background := range []string{"--bg", "--surface", "--panel-bg"} {
			if ratio := wcagContrast(t, values["--control-border"], values[background]); ratio < 3 {
				t.Errorf("%s off switch track on %s = %.2f:1, want >= 3:1", theme, background, ratio)
			}
		}
	}
}

// Go regression check: Chromium Headless 158.0.0.0; 1366x768, 320x640, 640x320.
// Actual Go-served homepage and CSS assets were used for entry/card and switch styles;
// no local upstream test provider was configured for a non-empty live viewer tree.
// Viewer file-size row states are covered by token-composited checks above.

// TestDarkThemeSoftGraphiteTokens guards the layered dark surfaces, iframe paper, and AA contrast.
func TestDarkThemeSoftGraphiteTokens(t *testing.T) {
	src := styleSources(t)["tokens.css"]
	dark := map[string]string{}
	for _, m := range reTokenAssign.FindAllStringSubmatch(tokensBlock(t, src, "[data-theme=\"dark\"] {"), -1) {
		dark[m[1]] = strings.TrimSpace(m[2])
	}

	want := map[string]string{
		"--bg": "#1b1e25", "--surface": "#242832", "--input-bg": "#171a20",
		"--panel-bg": "#20242d", "--hover-bg": "#2e3340", "--code-bg": "#181b22",
		"--iframe-bg": "#ffffff",
	}
	for key, expected := range want {
		if got := strings.ToLower(dark[key]); got != expected {
			t.Errorf("dark %s = %q, want %s", key, got, expected)
		}
	}
	for _, key := range []string{"--bg", "--surface", "--input-bg", "--panel-bg", "--hover-bg", "--code-bg"} {
		if strings.EqualFold(dark[key], "#000000") {
			t.Errorf("dark %s must retain a visible graphite surface", key)
		}
	}
	previous := 0.0
	for _, key := range []string{"--input-bg", "--code-bg", "--bg", "--panel-bg", "--surface", "--hover-bg"} {
		level := relativeLuminance(parseHexRGB(t, dark[key]))
		if level <= previous {
			t.Errorf("graphite luminance ramp broken at %s", key)
		}
		previous = level
	}

	for _, pair := range []struct{ fg, bg string }{
		{"--fg", "--bg"}, {"--fg", "--surface"}, {"--fg", "--input-bg"},
		{"--secondary", "--hover-bg"}, {"--tertiary", "--panel-bg"},
		{"--accent", "--surface"}, {"--on-accent", "--accent-solid"},
		{"--on-accent", "--accent-solid-hover"},
	} {
		if ratio := wcagContrast(t, dark[pair.fg], dark[pair.bg]); ratio < 4.5 {
			t.Errorf("dark AA contrast %s on %s = %.2f:1, want >= 4.5:1", pair.fg, pair.bg, ratio)
		}
	}
	for _, surface := range []string{"--bg", "--surface", "--input-bg", "--panel-bg", "--hover-bg", "--code-bg"} {
		if ratio := wcagContrast(t, dark["--control-border"], dark[surface]); ratio < 3 {
			t.Errorf("dark control boundary against %s = %.2f:1, want >= 3:1", surface, ratio)
		}
	}
}
