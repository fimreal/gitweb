package server

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/fimreal/gitweb/internal/cache"
	"github.com/fimreal/gitweb/internal/provider"
	"github.com/fimreal/gitweb/internal/registry"
	"github.com/fimreal/gitweb/internal/render"
	"github.com/gin-gonic/gin"
)

// RunCacheJanitor is tied to the application's shutdown context.
func (s *Server) RunCacheJanitor(ctx context.Context) {
	go s.cache.RunJanitor(ctx)
	s.textCache.RunJanitor(ctx)
}

func (s *Server) Close() { s.textCache.Close() }

func isPlainTextReadingExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".txt", ".text", ".log", ".rst", ".asciidoc", ".adoc":
		return true
	default:
		return false
	}
}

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
	ext := strings.ToLower(path.Ext(filepath))
	plainText := isPlainTextReadingExt(ext) && s.renderer.Kind(filepath) == render.KindText
	reading := plainText && preview == "auto"
	text, f, err := s.textCache.Load(c.Request.Context(), key, plainText, func() (io.ReadCloser, error) {
		stream, err := s.provider.FetchStream(context.Background(), site.Provider, site.GitURL, ref, filepath, auth)
		if err != nil {
			return nil, err
		}
		return stream.Body, nil
	})
	if err != nil {
		info := textPageErrorInfo(err)
		log.Printf("[fetch-error] status=%d upstream=%d err=%v", info.Status, info.UpstreamCode, err)
		if info.UpstreamCode != 0 {
			c.Header("X-Gitweb-Upstream-Error", strconv.Itoa(info.UpstreamCode))
		}
		if errors.Is(err, provider.ErrRateLimited) || errors.Is(err, cache.ErrTextBusy) {
			c.Header("Retry-After", "1")
		}
		c.JSON(info.Status, gin.H{"error": info.Message})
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
	if preview != "" && page == 1 && text.Size <= 256<<10 && !reading {
		data, err := io.ReadAll(f)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read cached text"})
			return
		}
		if preview == "source" {
			c.Data(http.StatusOK, "text/plain; charset=utf-8", data)
		} else {
			html, err := s.renderer.RenderViewer(filepath, data)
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
	headings := text.Headings
	if reading {
		headings = mergePlainTextHeadings(text.Headings, text.Chapters)
	}
	c.Header("X-Gitweb-Text-Page", "1")
	c.JSON(http.StatusOK, gin.H{
		"content": content, "page": page, "per_page": perPage, "total_lines": text.Lines,
		"total_pages": total, "start_line": start + 1, "end_line": end,
		"size": text.Size, "headings": headings, "truncated": truncated,
	})
}

func mergePlainTextHeadings(headings, chapters []cache.Heading) []cache.Heading {
	merged := make([]cache.Heading, 0, min(len(headings)+len(chapters), cache.MaxHeadings))
	for _, entry := range headings {
		merged = append(merged, entry)
	}
	for _, entry := range chapters {
		entry.Chapter = true
		merged = append(merged, entry)
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].Line < merged[j].Line })
	result := make([]cache.Heading, 0, min(len(merged), cache.MaxHeadings))
	seen := make(map[int]struct{}, cache.MaxHeadings)
	for _, entry := range merged {
		if _, ok := seen[entry.Line]; ok {
			continue
		}
		seen[entry.Line] = struct{}{}
		result = append(result, entry)
		if len(result) == cache.MaxHeadings {
			break
		}
	}
	return result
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

func textPageErrorInfo(err error) fetchErrorInfo {
	switch {
	case errors.Is(err, cache.ErrTextTooLarge):
		return fetchErrorInfo{Status: http.StatusRequestEntityTooLarge, Message: "file exceeds the text preview disk limit (128 MiB)"}
	case errors.Is(err, cache.ErrTextBusy):
		return fetchErrorInfo{Status: http.StatusServiceUnavailable, Message: "text preview cache is busy, please retry"}
	}
	return classifyFetchError(err)
}
