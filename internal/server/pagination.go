package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"

	"github.com/fimreal/gitweb/internal/cache"
	"github.com/fimreal/gitweb/internal/provider"
	"github.com/fimreal/gitweb/internal/registry"
	"github.com/gin-gonic/gin"
)

// RunCacheJanitor is tied to the application's shutdown context.
func (s *Server) RunCacheJanitor(ctx context.Context) {
	go s.cache.RunJanitor(ctx)
	s.textCache.RunJanitor(ctx)
}

func (s *Server) Close() { s.textCache.Close() }

func (s *Server) handleTextPage(c *gin.Context, site *registry.Site, ref, filepath string, auth *provider.Auth, key, preview string) {
	page, err := paginationValue(c.Query("page"), 1, 1<<30)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page"})
		return
	}
	perPage, err := paginationValue(c.Query("per_page"), 1000, 5000)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid per_page"})
		return
	}
	text, f, err := s.textCache.Load(c.Request.Context(), key, func() (io.ReadCloser, error) {
		stream, err := s.provider.FetchStream(context.Background(), site.Provider, site.GitURL, ref, filepath, auth)
		if err != nil {
			return nil, err
		}
		return stream.Body, nil
	})
	if err != nil {
		status, message := textPageError(err)
		if status == http.StatusGatewayTimeout || errors.Is(err, provider.ErrUpstream419) {
			c.Header("X-Gitweb-Upstream-Error", strconv.Itoa(status))
		}
		c.JSON(status, gin.H{"error": message})
		return
	}
	defer f.Close()
	// Bound concurrent page and JSON buffers without limiting shared cache fills.
	select {
	case s.textPageSlots <- struct{}{}:
		defer func() { <-s.textPageSlots }()
	default:
		c.Header("Retry-After", "1")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "text preview is busy, please retry"})
		return
	}
	c.Header("Cache-Control", "private, no-store")
	// Small previews retain their local paging, without a second network request.
	if preview != "" && page == 1 && text.Size <= 256<<10 {
		data, err := io.ReadAll(f)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read cached text"})
			return
		}
		if preview == "source" {
			c.Data(http.StatusOK, "text/plain; charset=utf-8", data)
		} else {
			html, err := s.renderer.Render(filepath, data)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "render failed"})
				return
			}
			c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(html))
		}
		return
	}
	total := (text.Lines + perPage - 1) / perPage
	page = min(page, total)
	start := (page - 1) * perPage
	end := min(start+perPage, text.Lines)
	content, truncated, err := text.Page(f, start, end)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read cached text page"})
		return
	}
	// Source pages are always JSON strings. The browser creates text nodes so
	// neither Markdown blocks nor repository HTML can become partial DOM markup.
	c.Header("X-Gitweb-Text-Page", "1")
	c.JSON(http.StatusOK, gin.H{
		"content": content, "page": page, "per_page": perPage, "total_lines": text.Lines,
		"total_pages": total, "start_line": start + 1, "end_line": end,
		"size": text.Size, "headings": text.Headings, "truncated": truncated,
	})
}

func paginationValue(value string, fallback, maxValue int) (int, error) {
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, err
	}
	return int(max(1, min(int64(maxValue), n))), nil
}

func textPageError(err error) (int, string) {
	switch {
	case errors.Is(err, provider.ErrAuthRequired):
		return http.StatusUnauthorized, "authentication required"
	case errors.Is(err, provider.ErrNotFound):
		return http.StatusNotFound, "file not found"
	case errors.Is(err, cache.ErrTextTooLarge):
		return http.StatusRequestEntityTooLarge, "file exceeds the text preview disk limit (128 MiB)"
	case errors.Is(err, provider.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, "file exceeds cache.max_file_size"
	case errors.Is(err, provider.ErrRateLimited):
		return http.StatusTooManyRequests, "upstream rate limit exceeded"
	case errors.Is(err, provider.ErrUpstream419):
		return http.StatusBadGateway, "upstream raw service or proxy returned HTTP 419"
	case errors.Is(err, cache.ErrTextBusy):
		return http.StatusServiceUnavailable, "text preview cache is busy, please retry"
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return http.StatusGatewayTimeout, "upstream download timed out, check fetch.timeout and the repository service"
	}
	if errors.Is(err, context.Canceled) {
		return http.StatusRequestTimeout, "request canceled"
	}
	return http.StatusBadGateway, "failed to download upstream file"
}
