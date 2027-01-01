package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestSiteCLIListMineAndJSON(t *testing.T) {
	const token = "owner-secret-test"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/sites" || r.URL.Query().Get("mine") != "1" {
			t.Errorf("request URL = %s", r.URL.String())
		}
		if got := r.Header.Get(ownerTokenHeader); got != token {
			t.Errorf("owner header missing")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sites":[{"pathid":"owned","git_url":"https://example.test/org/repo","ref":"main","hidden":true,"editable":true,"deletable":true}]}`))
	}))
	defer server.Close()
	var out, stderr bytes.Buffer
	code := runSiteCommand("list", []string{"--server", server.URL, "--mine", "--json"}, &out, &stderr, func(k string) string {
		if k == "GITWEB_OWNER_TOKEN" {
			return token
		}
		return ""
	})
	if code != 0 || !strings.Contains(out.String(), `"pathid":"owned"`) {
		t.Fatalf("code=%d output=%s error=%s", code, out.String(), stderr.String())
	}
	if strings.Contains(out.String()+stderr.String(), token) {
		t.Fatal("credential leaked to output")
	}
}

func TestSiteCLIPatchAndEditAlias(t *testing.T) {
	for _, command := range []string{"patch", "edit"} {
		t.Run(command, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/api/sites/site-1" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get(ownerTokenHeader) != "secret" {
					t.Error("owner token header missing")
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			var out, stderr bytes.Buffer
			code := runSiteCommand(command, []string{"--server", server.URL, "--git-url", "https://example.test/o/r", "--hidden", "true", "site-1"}, &out, &stderr, func(k string) string {
				if k == "GITWEB_OWNER_TOKEN" {
					return "secret"
				}
				return ""
			})
			if code != 0 {
				t.Fatalf("code=%d stderr=%s", code, stderr.String())
			}
		})
	}
}

func TestSiteCLIDeleteAndSafeErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{{http.StatusGone, "12-hour"}, {http.StatusForbidden, "owner credential"}, {http.StatusNotFound, "not found"}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete || r.URL.Path != "/api/sites/s1" {
				t.Errorf("request = %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{"error":"secret-reflected-by-server"}`))
		}))
		var out, stderr bytes.Buffer
		code := runSiteCommand("delete", []string{"--server", server.URL, "s1"}, &out, &stderr, testOwnerEnv)
		server.Close()
		if code == 0 || !strings.Contains(stderr.String(), tc.want) {
			t.Fatalf("status=%d code=%d stderr=%s", tc.status, code, stderr.String())
		}
		if strings.Contains(stderr.String(), "secret-reflected-by-server") {
			t.Fatal("server error body leaked")
		}
	}
}

func TestSiteCLIRejectsCredentialFlagAndNeedsTokenForMine(t *testing.T) {
	var out, stderr bytes.Buffer
	code := runSiteCommand("list", []string{"--token", "secret"}, &out, &stderr, func(string) string { return "" })
	if code != 2 || strings.Contains(stderr.String(), "secret") {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	out.Reset()
	stderr.Reset()
	code = runSiteCommand("list", []string{"--mine"}, &out, &stderr, func(string) string { return "" })
	if code != 2 || !strings.Contains(stderr.String(), "requires") {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
}

func testOwnerEnv(key string) string {
	if key == "GITWEB_OWNER_TOKEN" {
		return "test-only"
	}
	return ""
}

func TestPublicListAllPagesWithoutCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if _, ok := r.Header[http.CanonicalHeaderKey(ownerTokenHeader)]; ok || q.Has("mine") {
			t.Error("unexpected owner credentials or mine query")
		}
		offset, err := strconv.Atoi(q.Get("offset"))
		if err != nil || (offset != 0 && offset != 100) || q.Get("limit") != "100" {
			t.Error("invalid pagination")
			w.WriteHeader(400)
			return
		}
		var sites []siteRecord
		for i := offset; i < min(offset+100, 102); i++ {
			sites = append(sites, siteRecord{PathID: strconv.Itoa(i)})
		}
		json.NewEncoder(w).Encode(map[string]any{"sites": sites, "offset": offset, "total": 102, "limit": 100})
	}))
	defer server.Close()
	var out, stderr bytes.Buffer
	code := runSiteCommand("list", []string{"--json", "--server", server.URL, "--token-file", t.TempDir() + "/missing"}, &out, &stderr, func(k string) string { t.Error("public list consulted environment:", k); return testOwnerEnv(k) })
	var sites []siteRecord
	if code != 0 || json.Unmarshal(out.Bytes(), &sites) != nil || len(sites) != 102 {
		t.Fatalf("exit %d, got %d sites: %s", code, len(sites), &stderr)
	}
	for i, s := range sites {
		if s.PathID != strconv.Itoa(i) {
			t.Fatalf("wrong site at %d", i)
		}
	}
}

func TestListIncompletePageFailsWithoutPartialOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "0" {
			io.WriteString(w, `{"sites":[{"pathid":"first"}],"total":2}`)
			return
		}
		io.WriteString(w, `{"sites":[],"total":2}`)
	}))
	defer server.Close()
	var out bytes.Buffer
	if runSiteCommand("list", []string{"--server", server.URL}, &out, io.Discard, testOwnerEnv) == 0 || out.Len() != 0 {
		t.Fatal("accepted incomplete result")
	}
}

func TestOwnerRequestsRejectRedirects(t *testing.T) {
	dest := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed redirect") }))
	defer dest.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(ownerTokenHeader) == "" {
			t.Error("missing owner header")
		}
		http.Redirect(w, r, dest.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	for _, args := range [][]string{{"list", "--mine"}, {"patch", "--ref", "main", "s"}, {"delete", "s"}} {
		var stderr bytes.Buffer
		code := runSiteCommand(args[0], append([]string{"--server", source.URL}, args[1:]...), io.Discard, &stderr, testOwnerEnv)
		if code != 1 || !strings.Contains(stderr.String(), "307") {
			t.Errorf("%s did not reject redirect", args[0])
		}
	}
}

func TestSiteHelpAndCommandFlags(t *testing.T) {
	for _, tc := range []struct{ name, want, invalid string }{{"list", "-mine", "-hidden"}, {"patch", "-ref", "-json"}, {"edit", "-git-url", "-mine"}, {"delete", "-server", "-ref"}} {
		var out bytes.Buffer
		code := runSiteCommand(tc.name, []string{"--help"}, &out, io.Discard, testOwnerEnv)
		if code != 0 || !strings.Contains(out.String(), "gitweb "+tc.name+" ") || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), tc.invalid) {
			t.Errorf("bad help for %s: %s", tc.name, &out)
		}
		if runSiteCommand(tc.name, []string{tc.invalid}, io.Discard, io.Discard, testOwnerEnv) != 2 {
			t.Errorf("%s accepted invalid flag", tc.name)
		}
	}
}
