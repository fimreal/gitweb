package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

func getJSON(t *testing.T, r http.Handler, path string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	body, _ := io.ReadAll(w.Result().Body)
	out := map[string]any{}
	_ = json.Unmarshal(body, &out)
	return w.Code, out
}

func TestRegisterRejectsWhenSiteLimitReached(t *testing.T) {
	r, reg := newTestServer(t)
	reg.SetMaxSites(2)

	body := `{"git_url":"https://github.com/o/a.git","pathid":"a","ref":"main"}`
	if code, resp := postSite(t, r, body, nil); code != http.StatusCreated {
		t.Fatalf("first register: status %d body %v", code, resp)
	}
	hidden := `{"git_url":"https://github.com/o/b.git","pathid":"b","ref":"main","hidden":true}`
	if code, resp := postSite(t, r, hidden, nil); code != http.StatusCreated {
		t.Fatalf("second register: status %d body %v", code, resp)
	}
	third := `{"git_url":"https://github.com/o/c.git","pathid":"c","ref":"main"}`
	code, resp := postSite(t, r, third, nil)
	if code != http.StatusConflict {
		t.Fatalf("third register: status %d, want 409 body %v", code, resp)
	}
	if msg, _ := resp["error"].(string); !strings.Contains(msg, "site limit reached") {
		t.Errorf("error = %q, want mention of site limit reached", msg)
	}
	if _, err := reg.Get("c"); err == nil {
		t.Fatal("rejected site c was stored")
	}
	if got := len(reg.ListPublic()); got != 1 {
		t.Fatalf("public sites = %d, want 1", got)
	}
}

func TestListSitesPaginationAndHiddenIsolation(t *testing.T) {
	r, reg := newTestServer(t)
	for _, id := range []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7"} {
		if _, err := reg.Register("https://github.com/o/"+id+".git", id, "main", "github", nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reg.Register("https://github.com/o/secret.git", "hidden", "main", "github", nil, true); err != nil {
		t.Fatal(err)
	}

	code, resp := getJSON(t, r, "/api/sites?limit=3&offset=0")
	if code != http.StatusOK {
		t.Fatalf("GET /api/sites: status %d", code)
	}
	if total, ok := resp["total"].(float64); !ok || total != 7 {
		t.Fatalf("total = %v, want 7", resp["total"])
	}
	sites, _ := resp["sites"].([]any)
	if len(sites) != 3 {
		t.Fatalf("page size = %d, want 3", len(sites))
	}
	for _, raw := range sites {
		site := raw.(map[string]any)
		if site["pathid"] == "hidden" {
			t.Fatal("hidden site leaked into /api/sites")
		}
		if _, ok := site["auth"]; ok {
			t.Fatal("credentials leaked into /api/sites")
		}
		for _, forbidden := range []string{"token", "password", "username"} {
			if _, ok := site[forbidden]; ok {
				t.Fatalf("sensitive field %q leaked into /api/sites", forbidden)
			}
		}
	}

	_, resp = getJSON(t, r, "/api/sites?limit=3&offset=6")
	if sites, _ := resp["sites"].([]any); len(sites) != 1 {
		t.Fatalf("last page = %d sites, want 1", len(sites))
	}
	_, resp = getJSON(t, r, "/api/sites?limit=10&offset=99")
	if sites, _ := resp["sites"].([]any); len(sites) != 0 {
		t.Fatalf("beyond end = %d sites, want 0", len(sites))
	}
	if total := resp["total"].(float64); total != 7 {
		t.Fatalf("beyond end total = %v, want 7", total)
	}

	_, resp = getJSON(t, r, "/api/sites?q="+url.QueryEscape("S2"))
	if sites, _ := resp["sites"].([]any); len(sites) != 1 || sites[0].(map[string]any)["pathid"] != "s2" {
		t.Fatalf("q filter = %v, want [s2]", resp["sites"])
	}
	_, resp = getJSON(t, r, "/api/sites?q=secret")
	if total := resp["total"].(float64); total != 0 {
		t.Fatalf("hidden site matched q: total %v", total)
	}

	for _, bad := range []string{
		"/api/sites?limit=0",
		"/api/sites?limit=abc",
		"/api/sites?limit=9999",
		"/api/sites?offset=-1",
		"/api/sites?offset=x",
		"/api/sites?q=" + strings.Repeat("a", 201),
	} {
		if code, _ := getJSON(t, r, bad); code != http.StatusBadRequest {
			t.Errorf("GET %s: status %d, want 400", bad, code)
		}
	}
}

func TestListSitesDefaultPageCapsFullList(t *testing.T) {
	r, reg := newTestServer(t)
	for i := 0; i < 105; i++ {
		id := "site" + strings.Repeat("0", 3) + string(rune('a'+i%26)) + string(rune('0'+i/26))
		if _, err := reg.Register("https://github.com/o/"+id+".git", id, "main", "github", nil, false); err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
	}
	_, resp := getJSON(t, r, "/api/sites")
	sites, _ := resp["sites"].([]any)
	if len(sites) != defaultSitesPageLimit {
		t.Fatalf("default page size = %d, want %d", len(sites), defaultSitesPageLimit)
	}
	if total := resp["total"].(float64); total != 105 {
		t.Fatalf("total = %v, want 105", total)
	}
}

func TestHomepageFrontendContracts(t *testing.T) {
	b, err := web.Static.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{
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
	if strings.Contains(js, `target="_blank"`) {
		t.Error("app.js still opens site links in a new tab")
	}
	if strings.Contains(js, "slice(0, 3)") {
		t.Error("app.js still hardcodes 3 recent sites")
	}
	if strings.Contains(js, "fetch('/api/sites')") {
		t.Error("app.js still fetches the full site list")
	}

	tpl, err := web.Templates.ReadFile("templates/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(tpl)
	for _, want := range []string{`id="pager-input"`, `id="pager-total"`, `id="sites-panel-pager"`} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing %q", want)
		}
	}

	cssBytes, err := web.Static.ReadFile("static/css/style.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(cssBytes)
	for _, want := range []string{
		"min-width: 1100px",
		"grid-template-columns: repeat(4, minmax(0, 1fr))",
		".pager-input",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css missing %q", want)
		}
	}
}
