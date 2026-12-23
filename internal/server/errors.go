package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/fimreal/gitweb/internal/provider"
)

// fetchErrorInfo is the HTTP-facing classification of a provider error.
// UpstreamCode is the real upstream status when one is known (for the
// X-Gitweb-Upstream-Error diagnostic header); it is 0 for local errors.
type fetchErrorInfo struct {
	Status       int
	Message      string
	UpstreamCode int
}

// classifyFetchError turns a provider error into an accurate HTTP status and
// an actionable message. The point is that upstream 5xx, auth rejection,
// timeouts, rate limiting, SSRF blocks, encoding/size guards and unknown
// transport failures no longer collapse into one indistinguishable 502.
func classifyFetchError(err error) fetchErrorInfo {
	if err == nil {
		return fetchErrorInfo{Status: 200}
	}

	if errors.Is(err, provider.ErrAuthRequired) {
		return fetchErrorInfo{Status: 401, Message: "authentication required"}
	}
	if errors.Is(err, provider.ErrNotFound) {
		return fetchErrorInfo{Status: 404, Message: "file not found"}
	}
	if errors.Is(err, provider.ErrHostNotAllowed) {
		// 403 rather than 502: this is an explicit policy rejection, and the
		// message names the allow/deny knob the operator needs to change.
		return fetchErrorInfo{Status: 403, Message: err.Error()}
	}
	if errors.Is(err, provider.ErrTooLarge) {
		return fetchErrorInfo{Status: 413, Message: "file exceeds the configured size limit"}
	}
	if errors.Is(err, provider.ErrRateLimited) {
		switch {
		case strings.Contains(err.Error(), "HTTP 429"):
			return fetchErrorInfo{Status: 429, Message: "upstream rate limit exceeded (HTTP 429), please retry later", UpstreamCode: 429}
		case strings.Contains(err.Error(), "HTTP 403"):
			return fetchErrorInfo{Status: 429, Message: "upstream API rate limit exceeded (HTTP 403), please retry later", UpstreamCode: 403}
		}
		return fetchErrorInfo{Status: 429, Message: "rate limit exceeded for this host, please try again later"}
	}
	if errors.Is(err, provider.ErrUpstream419) {
		return fetchErrorInfo{Status: 502, Message: "upstream raw service or proxy returned HTTP 419", UpstreamCode: 419}
	}
	if errors.Is(err, provider.ErrUnsupportedEncoding) {
		return fetchErrorInfo{Status: 502, Message: err.Error()}
	}

	var statusErr *provider.StatusError
	if errors.As(err, &statusErr) {
		upstream := statusErr.Provider
		code := statusErr.Status
		if upstream == "" {
			upstream = "provider"
		}
		switch {
		case code == 408 || code == 504:
			return fetchErrorInfo{
				Status:       504,
				Message:      fmt.Sprintf("upstream %s timed out (HTTP %d)", upstream, code),
				UpstreamCode: code,
			}
		case code >= 500:
			return fetchErrorInfo{
				Status:       502,
				Message:      fmt.Sprintf("upstream %s failed with HTTP %d", upstream, code),
				UpstreamCode: code,
			}
		case code == 429:
			return fetchErrorInfo{
				Status:       429,
				Message:      fmt.Sprintf("upstream %s rate limited the request (HTTP 429), please retry later", upstream),
				UpstreamCode: 429,
			}
		case code == 413:
			return fetchErrorInfo{
				Status:       413,
				Message:      fmt.Sprintf("upstream %s rejected the file as too large (HTTP 413)", upstream),
				UpstreamCode: 413,
			}
		case code == 404:
			return fetchErrorInfo{
				Status:       404,
				Message:      fmt.Sprintf("not found on upstream %s (HTTP 404)", upstream),
				UpstreamCode: 404,
			}
		default:
			return fetchErrorInfo{
				Status:       502,
				Message:      fmt.Sprintf("upstream %s rejected the request with HTTP %d", upstream, code),
				UpstreamCode: code,
			}
		}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return fetchErrorInfo{Status: 504, Message: "upstream download timed out, check fetch.timeout and the repository service"}
	}
	if errors.Is(err, context.Canceled) {
		return fetchErrorInfo{Status: 408, Message: "request canceled by client"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fetchErrorInfo{Status: 504, Message: "upstream download timed out, check fetch.timeout and the repository service"}
	}
	if strings.Contains(err.Error(), "proxyconnect") || strings.Contains(strings.ToLower(err.Error()), "proxy") {
		return fetchErrorInfo{Status: 502, Message: "upstream request via configured proxy failed: " + err.Error()}
	}
	return fetchErrorInfo{Status: 502, Message: "upstream request failed: " + err.Error()}
}
