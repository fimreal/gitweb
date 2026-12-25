package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/fimreal/gitweb/internal/cache"
	"github.com/fimreal/gitweb/internal/provider"
)

type timeoutTestError struct{}

func (timeoutTestError) Error() string   { return "i/o timeout" }
func (timeoutTestError) Timeout() bool   { return true }
func (timeoutTestError) Temporary() bool { return false }

// TestClassifyFetchErrorContract 锁定 server 错误分类矩阵：每种 provider/传输
// 失败都必须映射到准确 HTTP 状态、可操作提示与真实上游状态码，不能全部落成 502。
func TestClassifyFetchErrorContract(t *testing.T) {
	wrappedRate429 := fmt.Errorf("%w: github returned HTTP 429", provider.ErrRateLimited)
	wrappedRate403 := fmt.Errorf("%w: github returned HTTP 403 (rate limit)", provider.ErrRateLimited)
	wrappedSSRF := fmt.Errorf("%w: http://127.0.0.1/o/repo", provider.ErrHostNotAllowed)
	wrappedEncoding := fmt.Errorf("%w: github streamed with Content-Encoding=br", provider.ErrUnsupportedEncoding)

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   int
		wantMsg    string
	}{
		{"nil is ok", nil, 200, 0, ""},
		{"auth required", fmt.Errorf("wrap: %w", provider.ErrAuthRequired), 401, 0, "authentication required"},
		{"not found", provider.ErrNotFound, 404, 0, "file not found"},
		{"ssrf blocked", wrappedSSRF, 403, 0, "SSRF"},
		{"too large", provider.ErrTooLarge, 413, 0, "size limit"},
		{"local host rate limit", provider.ErrRateLimited, 429, 0, "rate limit exceeded for this host"},
		{"upstream 429 rate limit", wrappedRate429, 429, 429, "HTTP 429"},
		{"upstream 403 rate limit", wrappedRate403, 429, 403, "HTTP 403"},
		{"upstream 419", provider.ErrUpstream419, 502, 419, "419"},
		{"unsupported encoding", wrappedEncoding, 502, 0, "Content-Encoding=br"},
		{"status 408 timeout", &provider.StatusError{Provider: "github", Status: 408}, 504, 408, "timed out"},
		{"status 504 timeout", &provider.StatusError{Provider: "github", Status: 504}, 504, 504, "timed out"},
		{"status 500", &provider.StatusError{Provider: "gitea", Status: 500}, 502, 500, "HTTP 500"},
		{"status 503", &provider.StatusError{Provider: "gitea", Status: 503}, 502, 503, "HTTP 503"},
		{"status 429", &provider.StatusError{Provider: "github", Status: 429}, 429, 429, "HTTP 429"},
		{"status 413", &provider.StatusError{Provider: "github", Status: 413}, 413, 413, "HTTP 413"},
		{"status 404", &provider.StatusError{Provider: "github", Status: 404}, 404, 404, "HTTP 404"},
		{"status 400 default", &provider.StatusError{Provider: "github", Status: 400}, 502, 400, "HTTP 400"},
		{"status empty provider", &provider.StatusError{Status: 502}, 502, 502, "upstream provider"},
		{"context deadline", fmt.Errorf("fetch: %w", context.DeadlineExceeded), 504, 0, "timed out"},
		{"context canceled", context.Canceled, 408, 0, "canceled by client"},
		{"net timeout", &url.Error{Op: "Get", URL: "https://example.invalid", Err: timeoutTestError{}}, 504, 0, "timed out"},
		{"proxy failure", errors.New("proxyconnect tcp: dial tcp: refused"), 502, 0, "proxy"},
		{"generic failure", errors.New("boom"), 502, 0, "upstream request failed: boom"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := classifyFetchError(tc.err)
			if info.Status != tc.wantStatus {
				t.Errorf("status = %d, want %d (err=%v)", info.Status, tc.wantStatus, tc.err)
			}
			if info.UpstreamCode != tc.wantCode {
				t.Errorf("upstream code = %d, want %d", info.UpstreamCode, tc.wantCode)
			}
			if tc.wantMsg != "" && !strings.Contains(info.Message, tc.wantMsg) {
				t.Errorf("message = %q, want it to contain %q", info.Message, tc.wantMsg)
			}
		})
	}
}

// TestTextPageErrorInfoKeepsTextCacheSemantics 文本预览错误分类要保留磁盘缓存
// 专属的 413/503，其余仍交给统一分类。
func TestTextPageErrorInfoKeepsTextCacheSemantics(t *testing.T) {
	if got := textPageErrorInfo(cache.ErrTextTooLarge); got.Status != 413 {
		t.Errorf("text cache too large status = %d, want 413", got.Status)
	}
	if got := textPageErrorInfo(cache.ErrTextBusy); got.Status != 503 {
		t.Errorf("text cache busy status = %d, want 503", got.Status)
	}
	if got := textPageErrorInfo(errors.New("unknown")); got.Status != 502 {
		t.Errorf("unknown text error status = %d, want 502", got.Status)
	}
}
