package server

import (
	"net/http"
	"strings"
	"testing"
)

// TestPaginationValueContract 锁定分页参数解析与边界收敛：缺省用默认值、
// 非数字/超出 int64 报错（handler 回 400）、合法数字夹到 [1, maxValue]。
func TestPaginationValueContract(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		fallback int
		max      int
		want     int
		wantErr  bool
	}{
		{"empty uses fallback", "", 1000, 5000, 1000, false},
		{"valid middle", "42", 1000, 5000, 42, false},
		{"zero clamps to one", "0", 1000, 5000, 1, false},
		{"negative clamps to one", "-9", 1000, 5000, 1, false},
		{"above max clamps", "99999", 1000, 5000, 5000, false},
		{"non numeric", "abc", 1000, 5000, 0, true},
		{"decimal", "1.5", 1000, 5000, 0, true},
		{"leading space", " 2", 1000, 5000, 0, true},
		{"int64 overflow", "999999999999999999999999", 1000, 5000, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := paginationValue(tc.input, tc.fallback, tc.max)
			if (err != nil) != tc.wantErr {
				t.Fatalf("paginationValue(%q) err = %v, wantErr %v", tc.input, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("paginationValue(%q) = %d, want %d", tc.input, got, tc.want)
			}
		})
	}
}

// TestTextPaginationParameterValidationHTTP 走真实路由校验分页参数错误处理：
// page/per_page 非法值回 400 且不得触达上游；0 收敛为第 1 页/每页 1 行。
func TestTextPaginationParameterValidationHTTP(t *testing.T) {
	const source = "line1\nline2\nline3\nline4\nline5\n"
	f := newStreamFixture(t, map[string]string{"doc.md": source})

	for target, wantBody := range map[string]string{
		"/site/doc.md?page=invalid":                             "invalid page",
		"/site/doc.md?page=1.5":                                 "invalid page",
		"/site/doc.md?page=999999999999999999999999":            "invalid page",
		"/site/doc.md?per_page=invalid":                         "invalid per_page",
		"/site/doc.md?per_page=-1.5":                            "invalid per_page",
		"/site/doc.md?page=1&per_page=999999999999999999999999": "invalid per_page",
	} {
		w := f.fetch(t, target)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d body=%s, want 400", target, w.Code, w.Body.String())
			continue
		}
		if !strings.Contains(w.Body.String(), wantBody) {
			t.Errorf("%s: body = %s, want mention %q", target, w.Body.String(), wantBody)
		}
	}
	if hits := f.hits.Load(); hits != 0 {
		t.Errorf("invalid pagination parameters reached upstream %d times, want 0", hits)
	}

	first := decodePage(t, f.fetch(t, "/site/doc.md?per_page=0"))
	if first.Page != 1 || first.PerPage != 1 || first.TotalPages != 5 {
		t.Errorf("per_page=0 result = %+v, want page=1 per_page=1 total_pages=5", first)
	}
	if hits := f.hits.Load(); hits != 1 {
		t.Errorf("upstream hits after valid clamped request = %d, want 1", hits)
	}
}
