package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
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
		code := runSiteCommand("delete", []string{"--server", server.URL, "s1"}, &out, &stderr, func(string) string { return "" })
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
