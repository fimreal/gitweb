package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fimreal/gitweb/internal/cache"
	"github.com/fimreal/gitweb/internal/provider"
	"github.com/fimreal/gitweb/internal/registry"
	"github.com/fimreal/gitweb/internal/render"
	"github.com/gin-gonic/gin"
)

// viewerCSP 是 viewer 页面下发的严格 CSP：
// 限制脚本来源为同源 + 本页一次性 nonce（用于内联启动脚本），防止用户仓库 HTML
// 的脚本逃逸；图片允许任意源与 data/blob；frame-src 允许同源 iframe（承载用户 HTML）。
// nonce 每次请求随机生成，仅本页内联脚本可用。
func viewerCSP(nonce string) string {
	return "default-src 'self'; script-src 'self' 'nonce-" + nonce + "'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob: *; connect-src 'self'; frame-src 'self'"
}

// newNonce 生成 16 字节随机 base64url nonce，用于 CSP 内联脚本放行。
func newNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

type Server struct {
	registry       *registry.Registry
	provider       *provider.Manager
	cache          *cache.Cache
	textCache      *cache.TextStore
	textPageSlots  chan struct{}
	renderer       *render.Renderer
	baseURL        string
	password       string
	sessions       sync.Map
	sessionExpiry  time.Duration
	loginFailures  sync.Map
	loginRateLimit time.Duration
	loginMaxFails  int
}

type sessionEntry struct {
	expiresAt time.Time
}

type loginFailEntry struct {
	count        int
	lockoutUntil time.Time
}

// loginFailGracePeriod 是登录失败条目在锁定过期后仍保留的宽限期。
// 期间条目不再阻塞登录，但保留计数用于"连续失败才锁定"的判定；
// 超过宽限期未再失败则被清理 goroutine 删除，避免 sync.Map 无限增长。
const loginFailGracePeriod = time.Hour

func New(reg *registry.Registry, prov *provider.Manager, c *cache.Cache, rend *render.Renderer, baseURL string, password string) *Server {
	s := &Server{
		registry:       reg,
		provider:       prov,
		cache:          c,
		textCache:      c.NewTextStore(),
		textPageSlots:  make(chan struct{}, 8),
		renderer:       rend,
		baseURL:        baseURL,
		password:       password,
		sessionExpiry:  30 * 24 * time.Hour,
		loginRateLimit: 5 * time.Minute,
		loginMaxFails:  10,
	}
	// 仅在启用密码层时启动登录失败条目的过期清理，避免 sync.Map 无限增长。
	if password != "" {
		go s.cleanLoginFailures()
	}
	return s
}

// cleanLoginFailures 定期清理过期的登录失败条目。
// 与进程同生命周期，无需显式停止（进程退出即终止）。
func (s *Server) cleanLoginFailures() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		cutoff := time.Now().Add(-loginFailGracePeriod)
		s.loginFailures.Range(func(key, val interface{}) bool {
			entry := val.(*loginFailEntry)
			// 锁定已过期且超过宽限期未再失败 → 删除
			if entry.lockoutUntil.Before(cutoff) {
				s.loginFailures.Delete(key)
			}
			return true
		})
	}
}

func (s *Server) SetupRoutes() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()

	r.Use(s.authMiddleware())

	r.GET("/healthz", s.handleHealth)
	r.GET("/login", s.handleLoginPage)
	r.POST("/login", s.handleLoginSubmit)
	r.POST("/logout", s.handleLogout)

	r.GET("/", s.handleIndex)

	api := r.Group("/api")
	{
		api.POST("/sites", s.handleRegisterSite)
		api.GET("/sites", s.handleListSites)
		api.DELETE("/sites/:pathid", s.handleDeleteSite)
		api.PATCH("/sites/:pathid", s.handlePatchSite)
		api.POST("/sites/:pathid/refresh", s.handleRefreshSite)
		api.GET("/sites/:pathid/tree", s.handleGetTree)
		api.GET("/sites/:pathid/branches", s.handleListBranches)
		api.GET("/sites/:pathid/refs", s.handleSearchRefs)
		api.PATCH("/sites/:pathid/hidden", s.handleSetHidden)
	}

	// 根路径和 ?view=1 深链接共用 viewer；原文件地址仍返回文件内容。
	r.GET("/:pathid/*filepath", s.handleSiteFile)

	return r
}

// isPublicPath 返回不需要登录就能访问的路径。仅在 s.password != "" 时生效。
func isPublicPath(p string) bool {
	if p == "/login" || p == "/logout" || p == "/healthz" {
		return true
	}
	return strings.HasPrefix(p, "/static/")
}

// loginCookieName 是登录会话 cookie 的名称。
const loginCookieName = "gitweb_auth"

// repoAuthCookieName 是 viewer 私有仓库凭据 cookie 的前缀。
// 前端在保存凭据时同步写到 localStorage + cookie，浏览器导航（地址栏直接访问
// /<pathid>/<file>）会自动带 cookie，后端从中恢复 Authorization 头。
const repoAuthCookieName = "gitweb_repo_auth"

// isSecureRequest 根据请求判断是否应下发 Secure cookie。
// 优先看 X-Forwarded-Proto，其次看 c.Request.TLS。
func isSecureRequest(c *gin.Context) bool {
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		return proto == "https"
	}
	return c.Request.TLS != nil
}

// authMiddleware 校验登录会话；未通过则重定向到 /login。
// 仅在 s.password != "" 时生效。
func (s *Server) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.password == "" || isPublicPath(c.Request.URL.Path) || s.checkLogin(c) {
			c.Next()
			return
		}
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "authentication required",
				"code":  "auth_required",
			})
			return
		}
		redirect := c.Request.URL.RequestURI()
		c.Redirect(http.StatusFound, "/login?redirect="+base64.RawURLEncoding.EncodeToString([]byte(redirect)))
		c.Abort()
	}
}

// checkLogin 校验会话 cookie 是否有效（存在于 sessions map 且未过期）。
func (s *Server) checkLogin(c *gin.Context) bool {
	if s.password == "" {
		return true
	}
	token, err := c.Cookie(loginCookieName)
	if err != nil || token == "" {
		return false
	}
	v, ok := s.sessions.Load(token)
	if !ok {
		return false
	}
	entry := v.(sessionEntry)
	if time.Now().After(entry.expiresAt) {
		s.sessions.Delete(token)
		return false
	}
	return true
}

// safeRedirect 校验 redirect 目标是否为本地路径，防止开放重定向。
// 仅允许以单个 / 开头的相对路径，拒绝 //host、/\\host、http:// 等外部跳转。
func safeRedirect(redirect string) string {
	if redirect == "" {
		return "/"
	}
	if !strings.HasPrefix(redirect, "/") {
		return "/"
	}
	if strings.HasPrefix(redirect, "//") || strings.HasPrefix(redirect, "/\\") {
		return "/"
	}
	return redirect
}

// generateSessionToken 生成 32 字节随机 base64url token。
func generateSessionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// handleLoginPage 渲染登录页。若有 redirect query 则带回到表单 hidden 字段。
func (s *Server) handleLoginPage(c *gin.Context) {
	if s.password == "" {
		c.Redirect(http.StatusFound, "/")
		return
	}
	redirect := c.Query("redirect")
	if redirect != "" {
		if raw, err := base64.RawURLEncoding.DecodeString(redirect); err == nil {
			redirect = safeRedirect(string(raw))
		} else {
			redirect = "/"
		}
	}
	c.HTML(http.StatusOK, "login.html", gin.H{
		"BaseURL":  s.baseURL,
		"Redirect": redirect,
		"Error":    false,
	})
}

// handleLoginSubmit 校验密码并签发会话 cookie，成功则重定向到 redirect 或 /。
func (s *Server) handleLoginSubmit(c *gin.Context) {
	if s.password == "" {
		c.Redirect(http.StatusFound, "/")
		return
	}
	ip := c.ClientIP()
	if locked, until := s.isLoginLocked(ip); locked {
		c.HTML(http.StatusTooManyRequests, "login.html", gin.H{
			"BaseURL":  s.baseURL,
			"Redirect": safeRedirect(c.PostForm("redirect")),
			"Error":    true,
			"Locked":   true,
			"LockSec":  int(time.Until(until).Seconds()) + 1,
		})
		return
	}
	pw := c.PostForm("password")
	redirect := safeRedirect(c.PostForm("redirect"))
	if subtle.ConstantTimeCompare([]byte(pw), []byte(s.password)) == 1 {
		token, err := generateSessionToken()
		if err != nil {
			c.HTML(http.StatusInternalServerError, "login.html", gin.H{
				"BaseURL":  s.baseURL,
				"Redirect": redirect,
				"Error":    true,
			})
			return
		}
		s.sessions.Store(token, sessionEntry{
			expiresAt: time.Now().Add(s.sessionExpiry),
		})
		s.resetLoginFailures(ip)
		c.SetSameSite(http.SameSiteLaxMode)
		maxAge := int(s.sessionExpiry.Seconds())
		c.SetCookie(loginCookieName, token, maxAge, "/", "", isSecureRequest(c), true)
		c.Redirect(http.StatusFound, redirect)
		return
	}
	s.recordLoginFailure(ip)
	c.HTML(http.StatusUnauthorized, "login.html", gin.H{
		"BaseURL":  s.baseURL,
		"Redirect": redirect,
		"Error":    true,
	})
}

// handleLogout 清除会话后回到登录页（若已设 password；否则直接回首页）。
func (s *Server) handleLogout(c *gin.Context) {
	if s.password != "" {
		if token, err := c.Cookie(loginCookieName); err == nil && token != "" {
			s.sessions.Delete(token)
		}
		c.SetCookie(loginCookieName, "", -1, "/", "", isSecureRequest(c), true)
		c.Redirect(http.StatusFound, "/login")
	} else {
		c.Redirect(http.StatusFound, "/")
	}
}

// isLoginLocked 检查 IP 是否在登录锁定窗口内。
func (s *Server) isLoginLocked(ip string) (bool, time.Time) {
	v, ok := s.loginFailures.Load(ip)
	if !ok {
		return false, time.Time{}
	}
	entry := v.(*loginFailEntry)
	if time.Now().Before(entry.lockoutUntil) {
		return true, entry.lockoutUntil
	}
	return false, time.Time{}
}

// recordLoginFailure 记录一次登录失败，达到阈值则进入锁定。
func (s *Server) recordLoginFailure(ip string) {
	v, _ := s.loginFailures.LoadOrStore(ip, &loginFailEntry{})
	entry := v.(*loginFailEntry)
	if time.Now().After(entry.lockoutUntil) {
		entry.count = 0
	}
	entry.count++
	if entry.count >= s.loginMaxFails {
		entry.lockoutUntil = time.Now().Add(s.loginRateLimit)
	}
}

// resetLoginFailure 登录成功后清除该 IP 的失败计数。
func (s *Server) resetLoginFailures(ip string) {
	s.loginFailures.Delete(ip)
}

func (s *Server) handleIndex(c *gin.Context) {
	c.HTML(http.StatusOK, "index.html", gin.H{
		"BaseURL": s.baseURL,
	})
}

func (s *Server) handleHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// ownerTokenHeader 是修改/删除/查询自己站点时携带所有权凭据的请求头。
const ownerTokenHeader = "X-Gitweb-Owner-Token"

// generateOwnerToken 生成 32 字节随机凭据（base64url，43 字符）。明文只出现在
// POST /api/sites 的响应 JSON 里，服务端只落 SHA-256 哈希，不写日志。
func generateOwnerToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashOwnerToken 返回所有权凭据的 SHA-256 十六进制哈希。
func hashOwnerToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ownerExpiresAt 返回站点可改删时间窗的截止时间（CreatedAt + 12h）。
func ownerExpiresAt(site *registry.Site) time.Time {
	return site.CreatedAt.Add(registry.OwnerWindow)
}

// ownerEditable 报告站点在 now 时刻是否处于可改删窗口内。
func ownerEditable(site *registry.Site, now time.Time) bool {
	return now.Sub(site.CreatedAt) <= registry.OwnerWindow
}

// requireSiteOwner 校验请求方对站点的归属与 12h 时间窗。
// 未通过时已写回 403（无归属/凭据错误）或 410（超出 12h 窗口）响应，返回 false。
// 401（登录层）之外不改动原有错误响应结构；带 unchanged 便于前端确定回滚。
func (s *Server) requireSiteOwner(c *gin.Context, site *registry.Site) bool {
	token := strings.TrimSpace(c.GetHeader(ownerTokenHeader))
	if token == "" {
		c.JSON(http.StatusForbidden, gin.H{
			"error":     "owner token required: site can only be modified by its creator",
			"code":      "owner_required",
			"unchanged": true,
		})
		return false
	}
	if site.OwnerHash == "" {
		c.JSON(http.StatusForbidden, gin.H{
			"error":     "site has no owner: only sites created from the home page form can be modified",
			"code":      "owner_mismatch",
			"unchanged": true,
		})
		return false
	}
	if subtle.ConstantTimeCompare([]byte(hashOwnerToken(token)), []byte(site.OwnerHash)) != 1 {
		c.JSON(http.StatusForbidden, gin.H{
			"error":     "owner token does not match this site",
			"code":      "owner_mismatch",
			"unchanged": true,
		})
		return false
	}
	if !ownerEditable(site, time.Now()) {
		c.JSON(http.StatusGone, gin.H{
			"error":      "site can no longer be modified: 12h window expired",
			"code":       "owner_window_expired",
			"unchanged":  true,
			"expires_at": ownerExpiresAt(site).Format(time.RFC3339),
		})
		return false
	}
	return true
}

func (s *Server) handleRegisterSite(c *gin.Context) {
	var req struct {
		GitURL string `json:"git_url"`
		PathID string `json:"pathid"`
		Ref    string `json:"ref"`
		Hidden bool   `json:"hidden"`
		// 注：注册不再带凭据。私有仓库凭据在访问时运行时输入，存浏览器 sessionStorage。
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}

	if req.GitURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "git_url is required"})
		return
	}

	// IdentifyProvider 只做域名识别，对任意包含已知域名的字符串都会命中，
	// 不能替代 URL 合法性校验。
	if !isHTTPSGitURL(req.GitURL) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "git_url must be a plain http(s) URL with a host and no userinfo"})
		return
	}

	providerType := s.provider.IdentifyProvider(req.GitURL)
	if providerType == "" {
		// 自托管实例探测失败常见原因：域名解析到私网 IP 被 SSRF 拦截。
		// 给一个更可操作的提示，而不是泛泛的 "unsupported"。
		if hint := s.provider.SsrfHint(req.GitURL); hint != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported git provider: " + hint})
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported git provider"})
		}
		return
	}

	gitURL := req.GitURL
	ref := req.Ref

	// 对 GitHub，标准化浏览器 URL（支持 /tree/{ref}/path 形式）
	if providerType == "github" {
		if normalizedURL, extractedRef, err := provider.NormalizeGitHubURL(req.GitURL); err == nil {
			gitURL = normalizedURL
			if ref == "" {
				ref = extractedRef
			}
		}
	}

	ownerToken, err := generateOwnerToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create owner credential"})
		return
	}
	site, err := s.registry.RegisterOwned(gitURL, req.PathID, ref, providerType, nil, req.Hidden, hashOwnerToken(ownerToken))
	if err != nil {
		if errors.Is(err, registry.ErrSiteLimitReached) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, registry.ErrPersistFailed) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save site"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"pathid":      site.PathID,
		"url":         fmt.Sprintf("%s/%s/", s.requestBaseURL(c), site.PathID),
		"owner_token": ownerToken,
		"expires_at":  ownerExpiresAt(site).Format(time.RFC3339),
	})
}

// handleListSites 返回公开站点的服务端分页结果（按创建时间倒序）。
// 查询参数：limit（1..maxSitesPageLimit，默认 defaultSitesPageLimit）、offset（>=0，默认 0）、
// q（匹配 pathid/git_url/ref/provider，大小写不敏感）。隐藏站点永不出现在响应中。
// 响应同时带 total/offset/limit，前端据此分页，不再一次性拉全量。
func (s *Server) handleListSites(c *gin.Context) {
	if c.Query("mine") == "1" {
		s.handleListMySites(c)
		return
	}
	limit, err := sitesQueryInt(c.Query("limit"), defaultSitesPageLimit, 1, maxSitesPageLimit)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit"})
		return
	}
	offset, err := sitesQueryInt(c.Query("offset"), 0, 0, 1_000_000)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid offset"})
		return
	}
	q := strings.TrimSpace(c.Query("q"))
	if len(q) > 200 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "q is too long"})
		return
	}
	sites, total := s.registry.ListPublicPage(offset, limit, q)
	result := make([]gin.H, len(sites))
	for i, site := range sites {
		result[i] = gin.H{
			"pathid":     site.PathID,
			"git_url":    site.GitURL,
			"ref":        site.Ref,
			"provider":   site.Provider,
			"created_at": site.CreatedAt,
			"views":      site.Views,
		}
	}
	c.JSON(http.StatusOK, gin.H{"sites": result, "total": total, "offset": offset, "limit": limit})
}

// handleListMySites 处理 GET /api/sites?mine=1：按请求头 token 的哈希返回该凭据
// 名下的全部站点（含隐藏站点），并附带 editable/deletable/expires_at 管理字段。
// 未携带 token 时 403 owner_required，不泄露任何站点信息。
func (s *Server) handleListMySites(c *gin.Context) {
	token := strings.TrimSpace(c.GetHeader(ownerTokenHeader))
	if token == "" {
		c.JSON(http.StatusForbidden, gin.H{
			"error": "owner token required for mine=1",
			"code":  "owner_required",
		})
		return
	}
	now := time.Now()
	sites := s.registry.ListByOwnerHash(hashOwnerToken(token))
	result := make([]gin.H, len(sites))
	for i, site := range sites {
		editable := ownerEditable(site, now)
		result[i] = gin.H{
			"pathid":     site.PathID,
			"git_url":    site.GitURL,
			"ref":        site.Ref,
			"provider":   site.Provider,
			"created_at": site.CreatedAt,
			"views":      site.Views,
			"hidden":     site.Hidden,
			"editable":   editable,
			"deletable":  editable,
			"expires_at": ownerExpiresAt(site).Format(time.RFC3339),
		}
	}
	c.JSON(http.StatusOK, gin.H{"sites": result, "total": len(result)})
}

const (
	defaultSitesPageLimit = 100
	maxSitesPageLimit     = 500
)

func sitesQueryInt(raw string, fallback, minValue, maxValue int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	if n < int64(minValue) || n > int64(maxValue) {
		return 0, errors.New("out of range")
	}
	return int(n), nil
}

func (s *Server) handleDeleteSite(c *gin.Context) {
	pathID := c.Param("pathid")
	site, err := s.registry.Get(pathID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "site not found", "code": "site_not_found"})
		return
	}
	if !s.requireSiteOwner(c, site) {
		return
	}
	if err := s.registry.Remove(pathID); err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save site state"})
		return
	}
	s.cache.Invalidate(pathID + ":")
	s.textCache.Invalidate(pathID + ":")
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

func (s *Server) handleRefreshSite(c *gin.Context) {
	pathID := c.Param("pathid")
	if _, err := s.registry.Get(pathID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	s.cache.Invalidate(pathID + ":")
	s.textCache.Invalidate(pathID + ":")
	c.JSON(http.StatusOK, gin.H{"status": "refreshed"})
}

func (s *Server) handleSetHidden(c *gin.Context) {
	pathID := c.Param("pathid")
	var req struct {
		Hidden *bool `json:"hidden"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Hidden == nil {
		msg := "missing required boolean field: hidden"
		if err != nil {
			msg = err.Error()
		}
		c.JSON(http.StatusBadRequest, gin.H{
			"error":     msg,
			"code":      "invalid_request",
			"unchanged": true,
		})
		return
	}
	site, getErr := s.registry.Get(pathID)
	if getErr != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":     "site not found",
			"code":      "site_not_found",
			"unchanged": true,
		})
		return
	}
	if !s.requireSiteOwner(c, site) {
		return
	}
	if err := s.registry.SetHidden(pathID, *req.Hidden); err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{
				"error":     "site not found",
				"code":      "site_not_found",
				"unchanged": true,
			})
			return
		}
		resp := gin.H{
			"error":     "failed to save site visibility",
			"code":      "persist_failed",
			"unchanged": true,
		}
		if site, getErr := s.registry.Get(pathID); getErr == nil {
			resp["hidden"] = site.Hidden
		}
		c.JSON(http.StatusInternalServerError, resp)
		return
	}
	c.JSON(http.StatusOK, gin.H{"hidden": *req.Hidden})
}

// handlePatchSite 处理 PATCH /api/sites/:pathid：在 12h 窗口内由创建者修改
// git_url / ref / hidden 等可改字段（至少提供一个）。预置站点、他人站点、超窗站点
// 分别在 requireSiteOwner 内被 403/410 拒绝。
func (s *Server) handlePatchSite(c *gin.Context) {
	pathID := c.Param("pathid")
	var req struct {
		GitURL *string `json:"git_url"`
		Ref    *string `json:"ref"`
		Hidden *bool   `json:"hidden"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request", "code": "invalid_request"})
		return
	}
	if req.GitURL == nil && req.Ref == nil && req.Hidden == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no updatable field provided: git_url, ref or hidden", "code": "invalid_request"})
		return
	}
	site, err := s.registry.Get(pathID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "site not found", "code": "site_not_found"})
		return
	}
	if !s.requireSiteOwner(c, site) {
		return
	}

	patch := registry.SitePatch{Ref: req.Ref, Hidden: req.Hidden}
	if req.GitURL != nil {
		gitURL := strings.TrimSpace(*req.GitURL)
		if gitURL == "" || !isHTTPSGitURL(gitURL) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "git_url must be a plain http(s) URL with a host and no userinfo", "code": "invalid_request"})
			return
		}
		providerType := s.provider.IdentifyProvider(gitURL)
		if providerType == "" {
			msg := "unsupported git provider"
			if hint := s.provider.SsrfHint(gitURL); hint != "" {
				msg += ": " + hint
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": msg, "code": "invalid_request"})
			return
		}
		if providerType == "github" {
			if normalizedURL, _, normErr := provider.NormalizeGitHubURL(gitURL); normErr == nil {
				gitURL = normalizedURL
			}
		}
		patch.GitURL = &gitURL
		patch.Provider = &providerType
	}
	if req.Ref != nil && !registry.IsValidRef(*req.Ref) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ref", "code": "invalid_request"})
		return
	}

	updated, err := s.registry.Update(pathID, patch)
	if err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "site not found", "code": "site_not_found"})
			return
		}
		if errors.Is(err, registry.ErrPersistFailed) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save site state", "code": "persist_failed"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": "invalid_request"})
		return
	}
	s.cache.Invalidate(pathID + ":")
	s.textCache.Invalidate(pathID + ":")
	c.JSON(http.StatusOK, gin.H{
		"pathid":   updated.PathID,
		"git_url":  updated.GitURL,
		"ref":      updated.Ref,
		"provider": updated.Provider,
		"hidden":   updated.Hidden,
	})
}

func (s *Server) handleGetTree(c *gin.Context) {
	pathID := c.Param("pathid")

	site, err := s.registry.Get(pathID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "site not found"})
		return
	}

	// 凭据从请求头透传（运行时输入，存浏览器 sessionStorage），仅用于当前请求，不写入缓存或持久化存储。
	auth := authFromHeader(c, site.Auth)

	// ?ref= 用于 viewer 临时切换分支：覆盖 site.Ref，但不写入 state。
	ref := effectiveRef(c, site.Ref)

	tree, err := s.provider.FetchTree(c.Request.Context(), site.Provider, site.GitURL, ref, auth)
	if err != nil {
		writeProviderJSONError(c, err, "failed to fetch tree")
		return
	}

	filtered := provider.FilterRenderableFiles(tree, s.renderer.IsRenderable)
	c.JSON(http.StatusOK, gin.H{"files": filtered})
}

// handleListBranches 列出仓库分支，供 viewer 临时切换分支下拉使用。
func (s *Server) handleListBranches(c *gin.Context) {
	pathID := c.Param("pathid")

	site, err := s.registry.Get(pathID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "site not found"})
		return
	}

	auth := authFromHeader(c, site.Auth)

	branches, err := s.provider.ListBranches(c.Request.Context(), site.Provider, site.GitURL, auth)
	if err != nil {
		writeProviderJSONError(c, err, "failed to list branches")
		return
	}
	c.JSON(http.StatusOK, gin.H{"branches": branches, "current": site.Ref})
}

// refQueryMaxLen 是「切换 ref」搜索关键字的最大长度：关键字只用于上游 API 的
// 前缀/关键字过滤，超长没有意义，且会被裸拼进上游 URL，先在这里截断口径。
const refQueryMaxLen = 100

// validRefQuery 校验引用搜索关键字。允许空串（表示「列出默认分支」）与 ref 字符集；
// 关键字会被各 provider 拼进上游 URL 的查询串，拒绝 ".." 与斜杠连写等异常形态，
// 与 registry.IsValidRef 的口径保持一致，避免把任意串透传给上游。
func validRefQuery(q string) bool {
	if len(q) > refQueryMaxLen {
		return false
	}
	for _, r := range q {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' || r == '/') {
			return false
		}
	}
	return !strings.Contains(q, "..")
}

// handleSearchRefs 按关键字过滤分支/tag，供 viewer 的「切换 ref」下拉边输边筛。
//
// 过滤发生在服务端与上游：前端只拿当前关键字的结果，不预取全量 ref 列表。
// limit 默认 30、上限 100，truncated 告诉前端「还有更多」。
func (s *Server) handleSearchRefs(c *gin.Context) {
	pathID := c.Param("pathid")

	site, err := s.registry.Get(pathID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "site not found"})
		return
	}

	query := strings.TrimSpace(c.Query("q"))
	if !validRefQuery(query) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ref query"})
		return
	}

	limit := 30
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit"})
			return
		}
		limit = n
	}

	auth := authFromHeader(c, site.Auth)

	// 用请求自带的 context：前端 AbortController 掐断请求时，上游查询也跟着取消。
	refs, truncated, err := s.provider.SearchRefs(c.Request.Context(), site.Provider, site.GitURL, auth, query, limit)
	if err != nil {
		writeProviderJSONError(c, err, "failed to search refs")
		return
	}
	if refs == nil {
		refs = []provider.Ref{} // 空结果序列化成 []，别让前端拿到 null
	}
	c.JSON(http.StatusOK, gin.H{"refs": refs, "truncated": truncated, "current": site.Ref})
}

// effectiveRef 解析 viewer 临时切换分支用的 ?ref= 覆盖值。
//
// 只接受 registry.IsValidRef 通过的 ref：该值会被 provider 用 fmt.Sprintf 裸拼进
// 上游 URL（provider.go:180/283/350 —— filepath 走了 url.PathEscape，ref 没有），
// 未校验时 ?ref=../../other-owner/other-repo/main/x 可借同一个 allow_hosts 白名单
// host 越权读取其他仓库。非法值回落到站点自身配置的默认 ref，而不是报错——
// 回落值是注册时已校验过的安全值。
func effectiveRef(c *gin.Context, defaultRef string) string {
	if r := strings.TrimSpace(c.Query("ref")); r != "" {
		if !registry.IsValidRef(r) {
			log.Printf("[ref-rejected] pathid=%s ref=%q", c.Param("pathid"), r)
			return defaultRef
		}
		return r
	}
	return defaultRef
}

func (s *Server) handleSiteFile(c *gin.Context) {
	pathID := c.Param("pathid")
	filepath := strings.TrimPrefix(c.Param("filepath"), "/")

	site, err := s.registry.Get(pathID)
	if err != nil {
		c.HTML(http.StatusNotFound, "error.html", gin.H{
			"Code":    404,
			"Message": "Site not found",
		})
		return
	}

	// raw/embed retain priority on the existing file endpoint. Gin has already
	// decoded URL.Path; do not unescape filepath a second time.
	raw := c.Query("raw") == "1"
	embed := c.Query("embed") == "1"
	ref := effectiveRef(c, site.Ref)
	if filepath == "" || (c.Query("view") == "1" && !raw && !embed) {
		nonce, err := newNonce()
		if err != nil {
			c.HTML(http.StatusInternalServerError, "error.html", gin.H{
				"Code":    500,
				"Message": "failed to generate nonce",
			})
			return
		}
		// 浏览数 +1（内存累计，防抖落盘）
		s.registry.IncrementViews(pathID)
		c.Header("Content-Security-Policy", viewerCSP(nonce))
		c.HTML(http.StatusOK, "viewer.html", gin.H{
			"PathID":        pathID,
			"GitURL":        site.GitURL,
			"Ref":           ref,
			"DefaultRef":    site.Ref,
			"Provider":      site.Provider,
			"CreatedAt":     site.CreatedAt,
			"HasPresetAuth": site.Auth != nil, // 预置了凭据（私有仓库预置）；运行时注册恒为 false
			"RepoName":      repoNameFromURL(site.GitURL),
			"Views":         site.Views + 1, // +1 包含本次访问
			"Nonce":         nonce,
			"Hidden":        site.Hidden,
		})
		return
	}

	// 凭据从请求头透传（运行时输入），仅用于当前请求，不写入缓存或持久化存储；只有其哈希指纹参与缓存键隔离。
	auth := authFromHeader(c, site.Auth)

	// 缓存键必须隔离凭据：私有仓库一旦被带凭据抓取过，匿名访客若与它共享
	// pathid:ref:filepath 就会在 TTL 内直接命中缓存拿到内容。键里只放凭据的
	// 截断 sha256 指纹（provider.AuthFingerprint，与 Fetch 的 singleflight 合并键
	// 同一实现），匿名与各凭据互不命中；凭据原文既不进键、也不进缓存 value
	// （value 始终只是文件字节或渲染片段）。
	// raw 模式缓存的是原始字节，和非 raw 的渲染片段不同，需单独缓存。
	cacheKey := fmt.Sprintf("%s:%s:%s:%s", pathID, ref, filepath, provider.AuthFingerprint(auth))
	kind := s.renderer.Kind(filepath)
	safePreview := !raw && !embed && c.Query("preview") == "auto" && (kind == render.KindMarkdown || kind == render.KindText)
	if safePreview {
		cacheKey = "viewer-preview:" + cacheKey
	}
	if !raw && !embed {
		preview := c.Query("preview")
		source := preview == "source"
		paging := c.Request.URL.Query().Has("page") || c.Request.URL.Query().Has("per_page")
		if (kind == render.KindText && (paging || preview == "auto" || source)) ||
			((kind == render.KindMarkdown || kind == render.KindHTML) && ((paging && preview != "auto") || source)) {
			// Use unambiguous fields for the disk cache and its singleflight key.
			key := fmt.Sprintf("%s:%q:%q:%q:%s", pathID, site.GitURL, ref, filepath, provider.AuthFingerprint(auth))
			s.handleTextPage(c, site, ref, filepath, auth, key, preview)
			return
		}
		raw = source
	}
	if raw {
		cacheKey += ":raw"
	}
	if cached, ok := s.cache.Get(cacheKey); ok && (!embed || raw) {
		if raw {
			c.Data(http.StatusOK, "text/plain; charset=utf-8", cached)
		} else {
			s.serveContent(c, filepath, cached)
		}
		return
	}

	// 透传类文件边收边转，浏览器于是能按真实字节数画进度。md/txt 需要整体渲染、embed
	// 需要套模板，拿不到流式收益，仍走下面的缓冲路径（前端只剩时间兜底）。
	if streamable(kind, raw, embed) {
		st, err := s.provider.FetchStream(c.Request.Context(), site.Provider, site.GitURL, ref, filepath, auth)
		if err != nil {
			s.serveFetchError(c, err)
			return
		}
		defer st.Body.Close()
		s.streamToClient(c, cacheKey, contentTypeFor(kind, raw, filepath), st)
		return
	}

	content, err := s.provider.Fetch(context.Background(), site.Provider, site.GitURL, ref, filepath, auth)
	if err != nil {
		s.serveFetchError(c, err)
		return
	}

	// raw 模式：对文本类文件（HTML/MD/Text/代码）以 text/plain 返回原始字节。
	// 图片/二进制不受 raw 影响（源码无意义），走正常流程。
	if raw {
		switch kind {
		case render.KindHTML, render.KindMarkdown, render.KindText:
			s.cache.Set(cacheKey, content)
			c.Data(http.StatusOK, "text/plain; charset=utf-8", content)
			return
		}
	}

	// embed 模式：返回独立渲染页面（分享链接用），只渲染文件内容，无 viewer chrome。
	// HTML 文件本身已是完整页面，直接透传；其余类型渲染后套 embed 模板。
	if embed {
		filename := path.Base(filepath)
		data := gin.H{"PathID": pathID, "RepoName": repoNameFromURL(site.GitURL), "Ref": ref, "Filename": filename}
		switch kind {
		case render.KindHTML:
			c.Header("Content-Security-Policy", "sandbox; script-src 'none'")
			c.Data(http.StatusOK, "text/html; charset=utf-8", content)
			return
		case render.KindImage:
			imgURL := url.URL{Path: "/" + pathID + "/" + filepath, RawQuery: url.Values{"ref": {ref}}.Encode()}
			data["ImageURL"] = imgURL.String()
		case render.KindMarkdown, render.KindText:
			rendered, err := s.renderer.RenderViewer(filepath, content)
			if err != nil {
				c.HTML(http.StatusInternalServerError, "error.html", gin.H{
					"Code": 500, "Message": "Render failed: " + err.Error(),
				})
				return
			}
			data["Content"] = rendered
		default:
			s.serveContent(c, filepath, content)
			return
		}
		c.Header("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data: https: http:; base-uri 'none'; form-action 'none'")
		c.HTML(http.StatusOK, "embed.html", data)
		return
	}

	// 二进制/图片/HTML：直接缓存原始字节并透传；md/txt：缓存渲染片段。
	switch kind {
	case render.KindMarkdown, render.KindText:
		render := s.renderer.Render
		if safePreview {
			render = s.renderer.RenderViewer
		}
		rendered, err := render(filepath, content)
		if err != nil {
			c.HTML(http.StatusInternalServerError, "error.html", gin.H{
				"Code":    500,
				"Message": "Render failed: " + err.Error(),
			})
			return
		}
		s.cache.Set(cacheKey, []byte(rendered))
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(rendered))
	default:
		// KindHTML / KindImage / KindBinary / KindUnsupported：透传原始字节
		s.cache.Set(cacheKey, content)
		s.serveContent(c, filepath, content)
	}
}

// cacheContentMaxBytes 是流式响应回填缓存的单文件上限。大文件本来就很少在同一次会话里
// 打开第二次，却会把缓存挤满，超限的文件只透传、不缓存。
const cacheContentMaxBytes = cache.MaxItemBytes

// streamable 判定该响应能否边收边转发。判据是「字节最终原样交给浏览器」：
// 需要服务端整体渲染（md/txt）或需要套模板（embed）的都做不到。
// raw 命中的文本类同样是原样透传（只是 Content-Type 换成 text/plain），所以可流式。
func streamable(kind render.Kind, raw, embed bool) bool {
	if embed {
		return false
	}
	if raw {
		return true
	}
	switch kind {
	case render.KindHTML, render.KindImage, render.KindBinary, render.KindUnsupported:
		return true
	default:
		return false
	}
}

// contentTypeFor 与 serveContent 的 Content-Type 判定保持一致，否则流式与缓冲两条
// 路径会给同一个文件发出不同的头。
func contentTypeFor(kind render.Kind, raw bool, filepath string) string {
	if raw {
		switch kind {
		case render.KindHTML, render.KindMarkdown, render.KindText:
			return "text/plain; charset=utf-8"
		}
	}
	switch kind {
	case render.KindHTML:
		return "text/html; charset=utf-8"
	case render.KindImage:
		return contentTypeForImage(filepath)
	default:
		return "application/octet-stream"
	}
}

// streamToClient 把上游字节泵给客户端，同时攒一份副本用于回填缓存。
// 每写一块必须 Flush：net/http 默认把响应攒在自己的缓冲里，不 Flush 就是最后一次性发出
// —— 浏览器看到的又只剩「0% 直接跳 100%」，前面所有流式改动全部白做。
// 缓存只在两个条件同时成立时写：干净读到 EOF、且全程没超过 cacheContentMaxBytes。
// 半截 body 一旦进缓存，下一个用户会拿到一份静默损坏的文件内容。
func (s *Server) streamToClient(c *gin.Context, cacheKey, contentType string, st *provider.Stream) {
	// Content-Length 必须在 WriteHeader 之前写，写出去就改不了了。
	if st.ContentLength >= 0 {
		c.Header("Content-Length", strconv.FormatInt(st.ContentLength, 10))
	}
	c.Header("Content-Type", contentType)
	c.Writer.WriteHeader(http.StatusOK)

	chunk := make([]byte, 32*1024)
	var buf []byte
	buffered := true
	for {
		n, rerr := st.Body.Read(chunk)
		if n > 0 {
			if buffered {
				if int64(len(buf)+n) <= cacheContentMaxBytes {
					buf = append(buf, chunk[:n]...)
				} else {
					buf, buffered = nil, false
				}
			}
			if _, werr := c.Writer.Write(chunk[:n]); werr != nil {
				log.Printf("[stream-abort] key=%s err=%v", cacheKey, werr)
				return
			}
			c.Writer.Flush()
		}
		if rerr != nil {
			if rerr != io.EOF {
				log.Printf("[stream-error] key=%s err=%v", cacheKey, rerr)
				return
			}
			break
		}
	}
	if buffered {
		s.cache.Set(cacheKey, buf)
	}
}

// serveContent 按文件类型设置 Content-Type 并返回原始字节。
func (s *Server) serveContent(c *gin.Context, filepath string, content []byte) {
	switch s.renderer.Kind(filepath) {
	case render.KindHTML:
		c.Data(http.StatusOK, "text/html; charset=utf-8", content)
	case render.KindImage:
		c.Data(http.StatusOK, contentTypeForImage(filepath), content)
	case render.KindText, render.KindMarkdown:
		// 走到这里说明是缓存命中的片段
		c.Data(http.StatusOK, "text/html; charset=utf-8", content)
	default:
		c.Data(http.StatusOK, "application/octet-stream", content)
	}
}

func (s *Server) serveFetchError(c *gin.Context, err error) {
	info := classifyFetchError(err)
	log.Printf("[fetch-error] status=%d upstream=%d err=%v", info.Status, info.UpstreamCode, err)
	if info.UpstreamCode != 0 {
		c.Header("X-Gitweb-Upstream-Error", strconv.Itoa(info.UpstreamCode))
	}
	if errors.Is(err, provider.ErrAuthRequired) {
		// 401 让前端探测到并弹出凭据输入框
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	if errors.Is(err, provider.ErrRateLimited) {
		c.Header("Retry-After", "1")
		c.JSON(info.Status, gin.H{"error": info.Message})
		return
	}
	if errors.Is(err, provider.ErrNotFound) {
		c.HTML(http.StatusNotFound, "error.html", gin.H{
			"Code":    404,
			"Message": "File not found",
		})
		return
	}
	if errors.Is(err, provider.ErrTooLarge) {
		c.HTML(http.StatusRequestEntityTooLarge, "error.html", gin.H{
			"Code":    413,
			"Message": "File too large",
		})
		return
	}
	c.HTML(info.Status, "error.html", gin.H{
		"Code":    info.Status,
		"Message": info.Message,
	})
}

// writeProviderJSONError responds to JSON API endpoints with the classified
// provider error status and a message that names the failing layer.
func writeProviderJSONError(c *gin.Context, err error, action string) {
	info := classifyFetchError(err)
	log.Printf("[provider-api-error] action=%s status=%d upstream=%d err=%v", action, info.Status, info.UpstreamCode, err)
	if info.UpstreamCode != 0 {
		c.Header("X-Gitweb-Upstream-Error", strconv.Itoa(info.UpstreamCode))
	}
	message := action + ": " + info.Message
	if errors.Is(err, provider.ErrAuthRequired) {
		message = "authentication required"
	}
	if errors.Is(err, provider.ErrRateLimited) {
		c.Header("Retry-After", "1")
	}
	c.JSON(info.Status, gin.H{"error": message})
}

// authFromHeader 从请求的 Authorization 头解析凭据，用于私有仓库运行时鉴权。
// 支持的形式：
//   - "Bearer <token>" / "token <token>"：token 鉴权
//   - "PRIVATE-TOKEN: <token>"（GitLab 风格，单独头）
//   - "Basic <base64(user:pass)>"：账号密码
//
// 若请求未带凭据但站点预置了凭据（配置文件 sites.auth），回退到预置凭据。
// 凭据只用于本次请求，不暂存、不落盘、不进日志。
func authFromHeader(c *gin.Context, fallback *registry.Auth) *provider.Auth {
	a := &provider.Auth{}

	if h := c.GetHeader("Authorization"); h != "" {
		switch {
		case strings.HasPrefix(h, "Bearer "):
			a.Type = "token"
			a.Token = strings.TrimPrefix(h, "Bearer ")
		case strings.HasPrefix(h, "token "):
			a.Type = "token"
			a.Token = strings.TrimPrefix(h, "token ")
		case strings.HasPrefix(h, "Basic "):
			if raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(h, "Basic ")); err == nil {
				if parts := strings.SplitN(string(raw), ":", 2); len(parts) == 2 {
					a.Type = "basic"
					a.Username = parts[0]
					a.Password = parts[1]
				}
			}
		}
	}
	if a.Type == "" {
		if pt := c.GetHeader("PRIVATE-TOKEN"); pt != "" {
			a.Type = "token"
			a.Token = pt
		}
	}

	// 兜底1：从 cookie 恢复 viewer 端保存的私有仓库凭据。
	// 浏览器地址栏直接访问 /<pathid>/<file> 时无法发 Authorization 头，
	// 但同源请求会自动带 cookie，这里从中恢复鉴权。
	if a.Type == "" {
		if v, err := c.Cookie(repoAuthCookieName + "_" + c.Param("pathid")); err == nil && v != "" {
			decodeCookieAuth(v, a)
		}
	}

	if a.Type == "" && fallback != nil {
		return &provider.Auth{
			Type:     fallback.Type,
			Token:    fallback.Token,
			Username: fallback.Username,
			Password: fallback.Password,
		}
	}
	if a.Type == "" {
		return nil
	}
	return a
}

// decodeCookieAuth 从 cookie 值（base64 编码的 JSON {"type":"token","token":"...","username":"...","password":"..."}）
// 解析出 auth 到 a。失败时保持 a 不变。
func decodeCookieAuth(v string, a *provider.Auth) {
	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return
	}
	var parsed struct {
		Type     string `json:"type"`
		Token    string `json:"token"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return
	}
	a.Type = parsed.Type
	a.Token = parsed.Token
	a.Username = parsed.Username
	a.Password = parsed.Password
}

// requestBaseURL 基于当前请求推导「访问本服务的根 URL」。
// 优先采用反代头（X-Forwarded-Proto / X-Forwarded-Host），否则回退到请求本身的
// scheme + Host 头。这样从 192.168.x.x、localhost 或公网域名访问时，返回的链接
// host 都与用户实际访问的一致，而非配置里固定的 baseURL。
//
// 反代头不可信：该返回值会进入 POST /api/sites 的 url 字段，再由前端写进 innerHTML
// 与 href 属性。因此 scheme 只允许 http/https，host 必须通过 isValidAuthorityHost；
// 任一不合法即整体回落到配置的 baseURL。
// s.baseURL 仅在请求头缺失或不合法时兜底。
func (s *Server) requestBaseURL(c *gin.Context) string {
	scheme := c.GetHeader("X-Forwarded-Proto")
	if scheme == "" {
		if c.Request.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	if scheme != "http" && scheme != "https" {
		return strings.TrimRight(s.baseURL, "/")
	}
	host := c.GetHeader("X-Forwarded-Host")
	if host == "" {
		host = c.Request.Host
	}
	if !isValidAuthorityHost(host) {
		return strings.TrimRight(s.baseURL, "/")
	}
	return scheme + "://" + host
}

// isHTTPSGitURL 校验注册提交的 git_url：必须是可解析的 http/https URL、host 合法、
// 不含 userinfo 与空白。拒绝 userinfo 是必要的——https://github.com@evil.com/ 会让
// IdentifyProvider 因命中 "github.com" 而识别成功，实际请求却发往 evil.com。
func isHTTPSGitURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Host == "" {
		return false
	}
	return isValidAuthorityHost(u.Host)
}

// isValidAuthorityHost 判定 host 是否为合法 URL authority：hostname[:port] 或
// IPv6 字面量 [::1][:port]。采用字符白名单而非 url.Parse，因为 Go 的 url.Parse
// 并不拒绝 host 中的 " 与 > 等字符，挡不住 HTML 元字符注入。
func isValidAuthorityHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	name, port := host, ""
	if strings.HasPrefix(host, "[") {
		end := strings.Index(host, "]")
		if end < 0 || net.ParseIP(host[1:end]) == nil {
			return false
		}
		name = host[:end+1]
		if rest := host[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return false
			}
			port = rest[1:]
		}
	} else if i := strings.Index(host, ":"); i >= 0 && !strings.Contains(host[i+1:], ":") {
		name, port = host[:i], host[i+1:]
	}
	if name == "" {
		return false
	}
	bracketed := strings.HasPrefix(host, "[")
	for _, r := range name {
		alnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if alnum || r == '-' || r == '.' || r == '_' {
			continue
		}
		// ':' '[' ']' 仅属于括号形式的 IPv6 字面量，挡住 "::1]" 这类畸形值。
		if !bracketed || (r != ':' && r != '[' && r != ']') {
			return false
		}
	}
	// 每个 DNS label 都不得以 '-' 开头或结尾。
	if !bracketed {
		for _, label := range strings.Split(name, ".") {
			if label == "" {
				return false
			}
			if label[0] == '-' || label[len(label)-1] == '-' {
				return false
			}
		}
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// repoNameFromURL 从 git URL 解析出 owner/repo 作为显示名。
func repoNameFromURL(gitURL string) string {
	parts := strings.Split(strings.Trim(gitURL, "/"), "/")
	if len(parts) < 2 {
		return gitURL
	}
	// 形如 https://github.com/owner/repo -> ["https:", "", "github.com", "owner", "repo"]
	// 取最后两段
	owner := parts[len(parts)-2]
	repo := strings.TrimSuffix(parts[len(parts)-1], ".git")
	return owner + "/" + repo
}

func contentTypeForImage(filepath string) string {
	switch strings.ToLower(filepath[strings.LastIndex(filepath, "."):]) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	default:
		return "application/octet-stream"
	}
}
