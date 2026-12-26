package server

import (
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

// TestThemeContract keeps the shared theme loader, supported modes, resilience,
// and page controls aligned with the server-embedded templates and assets.
func TestThemeContract(t *testing.T) {
	scriptBytes, err := web.Static.ReadFile("static/js/theme.js")
	if err != nil {
		t.Fatalf("read embedded theme.js: %v", err)
	}
	script := string(scriptBytes)
	for _, want := range []string{
		"var ORDER = ['auto', 'light', 'dark']",
		"window.localStorage.getItem(key)",
		"window.localStorage.setItem(KEY, next)",
		"window.localStorage.removeItem(KEY)",
		"window.addEventListener('storage'",
		"event.key !== KEY && event.key !== null",
		"mq.addEventListener('change'",
		"document.querySelectorAll('[data-theme-toggle]')",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("theme.js missing contract %q", want)
		}
	}
	if strings.Count(script, "catch (_)") < 2 {
		t.Error("theme.js must safely handle storage read and write failures")
	}
	if strings.Contains(script, "btn.setAttribute('aria-pressed'") {
		t.Error("theme.js must not set aria-pressed on viewer menuitem")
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

	tpl, err := web.LoadTemplates()
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	pages := []struct {
		name string
		data map[string]any
	}{
		{"index.html", map[string]any{}},
		{"error.html", map[string]any{"Code": 404, "Message": "not found"}},
		{"login.html", map[string]any{"Redirect": "/", "Error": false, "Locked": false, "LockSec": 0}},
		{"viewer.html", map[string]any{
			"RepoName": "demo", "PathID": "demo", "Ref": "main", "GitURL": "https://github.com/o/demo.git",
			"Provider": "github", "Nonce": "nonce", "Hidden": false, "HasPresetAuth": false,
			"CreatedAt": "", "Views": 0,
		}},
	}
	for _, page := range pages {
		t.Run(page.name, func(t *testing.T) {
			var out strings.Builder
			if err := tpl.ExecuteTemplate(&out, page.name, page.data); err != nil {
				t.Fatalf("render %s: %v", page.name, err)
			}
			html := out.String()
			if strings.Count(html, "/static/js/theme.js") != 1 {
				t.Errorf("%s must load the shared theme script exactly once", page.name)
			}
			switch page.name {
			case "viewer.html":
				if !strings.Contains(html, `id="theme-toggle-viewer" data-theme-toggle role="menuitem" type="button"`) {
					t.Error("viewer theme item is not registered as a menu item")
				}
				tagStart := strings.Index(html, `id="theme-toggle-viewer"`)
				if tagStart < 0 {
					t.Fatal("viewer theme menu item was not rendered")
				}
				tagEnd := strings.Index(html[tagStart:], ">")
				if tagEnd < 0 {
					t.Fatal("viewer theme menu item tag is unterminated")
				}
				if strings.Contains(html[tagStart:tagStart+tagEnd], "aria-pressed") {
					t.Error("role=menuitem must not expose unsupported aria-pressed state")
				}
				if !strings.Contains(html, "themeLabel") || !strings.Contains(html, "currently dark") {
					t.Error("viewer theme accessible name must include resolved mode when following system")
				}
			case "error.html":
				if !strings.Contains(html, `id="theme-toggle-error"`) || !strings.Contains(html, `data-theme-toggle`) {
					t.Error("error page is missing its accessible theme control")
				}
			default:
				if !strings.Contains(html, `data-theme-toggle`) {
					t.Errorf("%s is missing a shared theme control", page.name)
				}
			}
		})
	}
}
