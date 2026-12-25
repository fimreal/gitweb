package provider

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestApplyAuthHeaderMatrix 锁定三类 provider 的凭据头差异与优先级：
// GitHub/Gitea 用 Authorization: token；GitLab 用 PRIVATE-TOKEN；Gitea 无 token
// 时回退 Basic；未知 provider 或空凭据不得带任何认证头。
func TestApplyAuthHeaderMatrix(t *testing.T) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	cases := []struct {
		name         string
		providerType string
		auth         *Auth
		wantAuth     string
		wantPrivate  string
	}{
		{"nil auth", "github", nil, "", ""},
		{"github token", "github", &Auth{Type: "token", Token: "gh-tok"}, "token gh-tok", ""},
		{"gitlab token", "gitlab", &Auth{Type: "token", Token: "gl-tok"}, "", "gl-tok"},
		{"gitea token", "gitea", &Auth{Type: "token", Token: "gt-tok"}, "token gt-tok", ""},
		{"gitea token wins over basic", "gitea", &Auth{Type: "token", Token: "gt-tok", Username: "alice", Password: "s3cret"}, "token gt-tok", ""},
		{"gitea basic fallback", "gitea", &Auth{Type: "basic", Username: "alice", Password: "s3cret"}, basic, ""},
		{"gitea password only has no header", "gitea", &Auth{Type: "basic", Password: "s3cret"}, "", ""},
		{"unknown provider ignores auth", "custom", &Auth{Type: "token", Token: "tok"}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://example.invalid/o/r/raw/main/a.go", nil)
			applyAuth(req, tc.providerType, tc.auth)
			if got := req.Header.Get("Authorization"); got != tc.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
			}
			if got := req.Header.Get("PRIVATE-TOKEN"); got != tc.wantPrivate {
				t.Errorf("PRIVATE-TOKEN = %q, want %q", got, tc.wantPrivate)
			}
		})
	}
}

// TestMapStatusOKReturnsNilAndRedactsCredential 锁定 200 不报错，且所有错误
// 文本都不包含凭据原文（供日志与 HTTP 响应直接使用）。
func TestMapStatusOKReturnsNilAndRedactsCredential(t *testing.T) {
	auth := &Auth{Type: "token", Token: "super-secret-token"}
	if err := mapStatus(&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, "github", auth); err != nil {
		t.Fatalf("mapStatus(200) = %v, want nil", err)
	}
	for _, code := range []int{401, 403, 404, 413, 419, 429, 500, 502, 503} {
		resp := &http.Response{StatusCode: code, Header: http.Header{}}
		err := mapStatus(resp, "github", auth)
		if err == nil {
			t.Fatalf("mapStatus(%d) = nil, want error", code)
		}
		if strings.Contains(err.Error(), auth.Token) {
			t.Errorf("mapStatus(%d) error leaked credential: %v", code, err)
		}
	}
}
