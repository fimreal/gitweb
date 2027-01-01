package registry

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultMaxSites 是注册表记录总数（含隐藏站点）的默认上限。
const DefaultMaxSites = 500

// OwnerWindow 是首页新增站点允许改删的时间窗（自 CreatedAt 起 12 小时）。
// 服务端对修改/删除请求同时校验归属凭据哈希与这个时间窗。
const OwnerWindow = 12 * time.Hour

var (
	ErrDuplicatePathID    = errors.New("pathid already exists")
	ErrNotFound           = errors.New("site not found")
	ErrSiteLimitReached   = errors.New("site limit reached")
	ErrPersistFailed      = errors.New("failed to persist state")
	ErrOwnerRequired      = errors.New("owner token required")
	ErrOwnerMismatch      = errors.New("owner token does not match")
	ErrOwnerWindowExpired = errors.New("owner edit window expired")
)

type Auth struct {
	Type     string
	Token    string
	Username string
	Password string
}

type Site struct {
	PathID    string
	GitURL    string
	Ref       string
	Auth      *Auth
	Provider  string
	CreatedAt time.Time
	Views     int64 // 站点被打开（viewer 页面）的次数；内存累加，防抖落盘
	Hidden    bool  // 创建时可指定，后续可通过 SetHidden 修改。true=不进公开 /api/sites 列表，直链 /{pathid}/ 仍可访问
	// OwnerHash 是首页创建站点时下发凭据的 SHA-256 十六进制哈希（不存明文、不进日志）。
	// 为空表示配置预置站点或旧记录，不可经修改/删除接口变更。
	OwnerHash string
}

type Registry struct {
	persistMu  sync.Mutex // 串行化快照生成与落盘，避免旧快照覆盖更新后的状态；加锁顺序恒为 persistMu -> mu
	mu         sync.RWMutex
	sites      map[string]*Site
	store      Store // nil = 纯内存（New() 默认）；非 nil 时 Register/Remove/SetHidden 原子落盘
	viewsDirty bool  // 浏览数有未落盘的累加；由 flush goroutine 定时写盘
	stopCh     chan struct{}
	maxSites   int // 站点记录总数上限（含隐藏站点）；<=0 视为使用默认值
	// authOverlay 是请求期凭据覆盖表（pathid → 凭据），由调用方从 config 的 sites[].auth 构建。
	// 只在站点自身没带凭据时生效，且永不落盘：state 只存路由数据，重启后由启动流程重新灌入。
	authOverlay map[string]*Auth
	// now 可注入时钟（默认 time.Now），用于测试 12h 窗口边界。读写均受 r.mu 保护。
	now func() time.Time
	// testHookBeforeOwnerCheck 仅测试使用：在写锁内、归属/窗口核对前调用，用于构造并发时序。
	testHookBeforeOwnerCheck func()
}

func New() *Registry {
	return &Registry{
		sites:    make(map[string]*Site),
		maxSites: DefaultMaxSites,
		now:      time.Now,
	}
}

// SetClock 注入时钟（nil 恢复 time.Now）。测试用于固定 12h 窗口边界。
func (r *Registry) SetClock(now func() time.Time) {
	r.mu.Lock()
	if now == nil {
		now = time.Now
	}
	r.now = now
	r.mu.Unlock()
}

// nowTime 返回当前时钟读数；调用方须持有 r.mu（读锁或写锁）。
func (r *Registry) nowTime() time.Time {
	if r.now == nil {
		return time.Now()
	}
	return r.now()
}

// Now 返回当前时钟读数，供上层计算 expires_at/editable 时与窗口判定保持同一时钟。
func (r *Registry) Now() time.Time {
	r.mu.RLock()
	fn := r.now
	r.mu.RUnlock()
	if fn == nil {
		return time.Now()
	}
	return fn()
}

// SetMaxSites 设置站点记录总数上限（含隐藏站点）。n<=0 时回落到默认 500。
// 仅限制后续 Register；不会删除已加载的记录。
func (r *Registry) SetMaxSites(n int) {
	if n <= 0 {
		n = DefaultMaxSites
	}
	r.mu.Lock()
	r.maxSites = n
	r.mu.Unlock()
}

// MaxSites 返回当前站点记录总数上限。
func (r *Registry) MaxSites() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.maxSites <= 0 {
		return DefaultMaxSites
	}
	return r.maxSites
}

// EnablePersistence 校验 path 所在目录可写、加载 state 文件到内存（保留各站点 CreatedAt），
// 并挂上 store，使后续 Register/Remove 原子落盘。文件不存在视为空状态（非错误）。
// 应在启动时、注册 config 预置站点之前调用一次。
// 目录不可写会直接返回错误：调用方据此拒绝启动，而不是带着一个永远写不进去的 store 继续服务。
func (r *Registry) EnablePersistence(path string) error {
	st := newFileStore(path)
	if err := st.Probe(); err != nil {
		return err
	}
	records, err := st.Load()
	if err != nil {
		return err
	}
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	for _, rec := range records {
		// state 是首次注册时已校验过的可信数据，直接灌入 map，
		// 绕过 Register 以免加载本身触发 save、且避免重置 CreatedAt。
		r.sites[rec.PathID] = &Site{
			PathID:    rec.PathID,
			GitURL:    rec.GitURL,
			Ref:       rec.Ref,
			Provider:  rec.Provider,
			CreatedAt: rec.CreatedAt,
			Views:     rec.Views,
			Hidden:    rec.Hidden,
			OwnerHash: rec.OwnerHash,
		}
	}
	r.store = st
	stopCh := make(chan struct{})
	r.stopCh = stopCh
	// 防抖落盘：浏览数累加只置 dirty，由该 goroutine 每 5 秒 flush 一次，
	// 避免每次打开 viewer 都写盘。Close/Flush 时再确保写一次。
	// 把通道作为参数传入，避免 goroutine 与 Close 对 r.stopCh 的并发读写。
	go r.viewsFlushLoop(5*time.Second, stopCh)
	r.mu.Unlock()
	return nil
}

// viewsFlushLoop 周期性把未落盘的浏览数写盘，直到 Close 关闭 stop。
func (r *Registry) viewsFlushLoop(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			r.Flush()
		case <-stop:
			return
		}
	}
}

// Flush 立即把 dirty 的浏览数落盘（若 store 存在）。幂等。
// 与 Register/Remove/SetHidden 共享 persistMu，串行化快照生成与写盘，
// 防止旧浏览量快照覆盖期间已提交的注册、删除或隐藏状态变更。
func (r *Registry) Flush() {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	dirty := r.viewsDirty
	store := r.store
	if !dirty || store == nil {
		r.mu.Unlock()
		return
	}
	r.viewsDirty = false
	snap := r.snapshot()
	r.mu.Unlock()

	if err := store.Save(snap); err != nil {
		r.mu.Lock()
		r.viewsDirty = true
		r.mu.Unlock()
		log.Printf("registry: failed to persist views: %v", err)
	}
}

// Close 停止 flush goroutine 并最后落盘一次。应在进程退出前调用。
func (r *Registry) Close() {
	r.mu.Lock()
	stop := r.stopCh
	r.stopCh = nil
	r.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	r.Flush()
}

// IncrementViews 把某站点的浏览数 +1（内存累加，置 dirty，不立即写盘）。
// 站点不存在时静默忽略。
func (r *Registry) IncrementViews(pathID string) {
	r.mu.Lock()
	if s, ok := r.sites[pathID]; ok {
		s.Views++
		r.viewsDirty = true
	}
	r.mu.Unlock()
}

// snapshot 返回当前所有站点的落盘记录。调用方须持有 r.mu。
func (r *Registry) snapshot() []stateRecord {
	records := make([]stateRecord, 0, len(r.sites))
	for _, s := range r.sites {
		records = append(records, stateRecord{
			PathID:    s.PathID,
			GitURL:    s.GitURL,
			Ref:       s.Ref,
			Provider:  s.Provider,
			CreatedAt: s.CreatedAt,
			Views:     s.Views,
			Hidden:    s.Hidden,
			OwnerHash: s.OwnerHash,
		})
	}
	return records
}

// HasGitURL 报告是否已有站点使用该 gitURL（用于空 pathid 预置站点的去重）。
func (r *Registry) HasGitURL(gitURL string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, s := range r.sites {
		if s.GitURL == gitURL {
			return true
		}
	}
	return false
}

// reservedPrefixes 是不可用作 pathid 的前缀，避免与路由保留路径冲突。
var reservedPrefixes = map[string]bool{
	"api": true, "static": true, "healthz": true,
}

func (r *Registry) Register(gitURL, pathID, ref string, providerType string, auth *Auth, hidden bool) (*Site, error) {
	return r.RegisterOwned(gitURL, pathID, ref, providerType, auth, hidden, "")
}

// RegisterOwned 与 Register 相同，但额外记录首页创建记录的所有权哈希（ownerHash）。
// ownerHash 为空等价于 Register（配置预置站点无归属，不可经改删接口变更）。
func (r *Registry) RegisterOwned(gitURL, pathID, ref string, providerType string, auth *Auth, hidden bool, ownerHash string) (*Site, error) {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	if ref == "" {
		ref = "main"
	} else if !IsValidRef(ref) {
		return nil, errors.New("invalid ref: must be 1-200 chars of [a-zA-Z0-9._/-], no \"..\", no leading/trailing \"/\" or \".\" in each segment, no trailing \".lock\"")
	}

	if pathID == "" {
		pathID = generatePathID()
	} else if !IsValidPathID(pathID) {
		return nil, errors.New("invalid pathid: must be 1-32 chars of [a-zA-Z0-9_-]")
	} else if reservedPrefixes[pathID] {
		return nil, errors.New("pathid is reserved")
	}

	if _, exists := r.sites[pathID]; exists {
		return nil, ErrDuplicatePathID
	}

	if limit := r.maxSites; limit > 0 && len(r.sites) >= limit {
		return nil, fmt.Errorf("%w: maximum %d sites allowed", ErrSiteLimitReached, limit)
	}

	site := &Site{
		PathID:    pathID,
		GitURL:    gitURL,
		Ref:       ref,
		Provider:  providerType,
		Auth:      cloneAuth(auth),
		CreatedAt: r.nowTime(),
		Hidden:    hidden,
		OwnerHash: ownerHash,
	}

	r.sites[pathID] = site

	if r.store != nil {
		if err := r.store.Save(r.snapshot()); err != nil {
			delete(r.sites, pathID)
			log.Printf("registry: failed to persist state: %v", err)
			return nil, fmt.Errorf("%w: %w", ErrPersistFailed, err)
		}
		r.viewsDirty = false
	}

	return cloneSite(site, site.Auth), nil
}

// SetAuthOverlay 设置请求期凭据覆盖表（pathid → 凭据），nil 表示清空。
// 覆盖只在 Get 返回的站点自身 Auth == nil 时生效，且不写回 map、不进 snapshot：
// state 从不保存凭据，重启后由调用方按 config 重新构建这张表。
// 传入的 map 与凭据会被深复制：overlay 是只读承诺，调用方之后修改自己那份
// （轮换 token、复用 map 变量）不能改变 registry 内部已生效的凭据。
func (r *Registry) SetAuthOverlay(overlay map[string]*Auth) {
	var copied map[string]*Auth
	if overlay != nil {
		copied = make(map[string]*Auth, len(overlay))
		for pathID, auth := range overlay {
			copied[pathID] = cloneAuth(auth)
		}
	}
	r.mu.Lock()
	r.authOverlay = copied
	r.mu.Unlock()
}

// cloneAuth 复制一份凭据。Auth 值小但含字符串字段，浅拷贝结构体即可与来源断开；
// 返回独立指针，任一侧修改都不会波及另一侧。
func cloneAuth(auth *Auth) *Auth {
	if auth == nil {
		return nil
	}
	cp := *auth
	return &cp
}

// clonePublicSite 复制站点的公开字段快照（不含 Auth），避免将内部可变 *Site
// 暴露给锁外调用方引发数据竞争或意外修改。
func clonePublicSite(s *Site) *Site {
	return &Site{
		PathID:    s.PathID,
		GitURL:    s.GitURL,
		Ref:       s.Ref,
		Provider:  s.Provider,
		CreatedAt: s.CreatedAt,
		Views:     s.Views,
		Hidden:    s.Hidden,
		OwnerHash: s.OwnerHash,
	}
}

// cloneSite 复制站点字段并附加深复制后的 Auth。
func cloneSite(s *Site, auth *Auth) *Site {
	cp := clonePublicSite(s)
	cp.Auth = cloneAuth(auth)
	return cp
}

func (r *Registry) Get(pathID string) (*Site, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	site, ok := r.sites[pathID]
	if !ok {
		return nil, ErrNotFound
	}
	auth := site.Auth
	if auth == nil {
		if overlay, ok := r.authOverlay[pathID]; ok {
			// 返回副本：map 里的站点保持「注册时什么样就是什么样」，
			// 否则 overlay 会变成一次隐式写状态，后续 Save 的语义也跟着含糊。
			// Auth 也要复制：调用方改返回值里的 token 不得改到全局 overlay。
			auth = overlay
		}
	}
	return cloneSite(site, auth), nil
}

// ListPublic 返回未标记为隐藏的站点独立快照，用于公开的 /api/sites 列表。
// 隐藏站点仍可用 Get + 直链访问，只是不进公开列表。
func (r *Registry) ListPublic() []*Site {
	r.mu.RLock()
	defer r.mu.RUnlock()

	sites := make([]*Site, 0, len(r.sites))
	for _, s := range r.sites {
		if !s.Hidden {
			sites = append(sites, clonePublicSite(s))
		}
	}
	return sites
}

// ListPublicPage 返回公开站点中按创建时间倒序（同时间按 pathid 升序）的一页独立快照，
// 以及匹配查询条件的公开站点总数。query 为空表示不筛选；匹配 pathid / git_url /
// ref / provider（大小写不敏感）。隐藏站点在分页与计数前即被排除。
func (r *Registry) ListPublicPage(offset, limit int, query string) ([]*Site, int) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	q := strings.ToLower(strings.TrimSpace(query))
	matched := make([]*Site, 0, len(r.sites))
	for _, s := range r.sites {
		if s.Hidden {
			continue
		}
		if q != "" &&
			!strings.Contains(strings.ToLower(s.PathID), q) &&
			!strings.Contains(strings.ToLower(s.GitURL), q) &&
			!strings.Contains(strings.ToLower(s.Ref), q) &&
			!strings.Contains(strings.ToLower(s.Provider), q) {
			continue
		}
		matched = append(matched, s)
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].PathID < matched[j].PathID
	})
	total := len(matched)
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 0
	}
	if offset >= total {
		return []*Site{}, total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := make([]*Site, end-offset)
	for i, s := range matched[offset:end] {
		page[i] = clonePublicSite(s)
	}
	return page, total
}

func (r *Registry) Remove(pathID string) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	prev, ok := r.sites[pathID]
	if !ok {
		return ErrNotFound
	}
	delete(r.sites, pathID)

	if r.store != nil {
		if err := r.store.Save(r.snapshot()); err != nil {
			r.sites[pathID] = prev
			log.Printf("registry: failed to persist state: %v", err)
			return fmt.Errorf("%w: %w", ErrPersistFailed, err)
		}
		r.viewsDirty = false
	}

	return nil
}

// SetHidden 切换站点的公开/隐藏状态。hidden=true 时站点不进入 /api/sites 列表，
// 但直链 /{pathid}/ 仍可访问。变更后立即落盘；落盘失败时回滚内存状态并返回错误，
// 同时保留尚未落盘的浏览量 dirty 标记以便后续重试。
func (r *Registry) SetHidden(pathID string, hidden bool) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	site, ok := r.sites[pathID]
	if !ok {
		return ErrNotFound
	}
	prev := site.Hidden
	site.Hidden = hidden

	if r.store != nil {
		if err := r.store.Save(r.snapshot()); err != nil {
			site.Hidden = prev
			log.Printf("registry: failed to persist state: %v", err)
			return fmt.Errorf("%w: %w", ErrPersistFailed, err)
		}
		r.viewsDirty = false
	}

	return nil
}

// ListByOwnerHash 返回归属哈希匹配的站点（含隐藏站点），按创建时间倒序。
func (r *Registry) ListByOwnerHash(ownerHash string) []*Site {
	r.mu.RLock()
	defer r.mu.RUnlock()

	matched := make([]*Site, 0)
	if ownerHash == "" {
		return matched
	}
	for _, s := range r.sites {
		if s.OwnerHash == ownerHash {
			matched = append(matched, clonePublicSite(s))
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].PathID < matched[j].PathID
	})
	return matched
}

// SitePatch 描述可经 PATCH /api/sites/:pathid 修改的字段；nil 表示不改。
type SitePatch struct {
	GitURL   *string
	Ref      *string
	Hidden   *bool
	Provider *string
}

// checkOwnerLocked 在持有写锁时按当前记录核对归属哈希与 12h 窗口。
// ownerHash 为空表示请求未携带凭据。调用方须持有 r.mu 写锁。
func (r *Registry) checkOwnerLocked(site *Site, ownerHash string) error {
	if r.testHookBeforeOwnerCheck != nil {
		r.testHookBeforeOwnerCheck()
	}
	if ownerHash == "" {
		return ErrOwnerRequired
	}
	if site.OwnerHash == "" || subtle.ConstantTimeCompare([]byte(ownerHash), []byte(site.OwnerHash)) != 1 {
		return ErrOwnerMismatch
	}
	if r.nowTime().Sub(site.CreatedAt) > OwnerWindow {
		return ErrOwnerWindowExpired
	}
	return nil
}

// UpdateOwned 在同一写锁内定位当前记录、核对归属哈希与 12h 截止时间，
// 通过后修改可改字段并落盘。落盘失败时回滚内存并返回错误。
// 不修改 CreatedAt/OwnerHash，保证窗口与归属在修改后仍以首次创建记录为准。
func (r *Registry) UpdateOwned(pathID, ownerHash string, patch SitePatch) (*Site, error) {
	if patch.Ref != nil && !IsValidRef(*patch.Ref) {
		return nil, errors.New("invalid ref: must be 1-200 chars of [a-zA-Z0-9._/-], no \"..\", no leading/trailing \"/\" or \".\" in each segment, no trailing \".lock\"")
	}
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	site, ok := r.sites[pathID]
	if !ok {
		return nil, ErrNotFound
	}
	if err := r.checkOwnerLocked(site, ownerHash); err != nil {
		return nil, err
	}
	prev := *site
	if patch.GitURL != nil {
		site.GitURL = *patch.GitURL
	}
	if patch.Ref != nil {
		site.Ref = *patch.Ref
	}
	if patch.Hidden != nil {
		site.Hidden = *patch.Hidden
	}
	if patch.Provider != nil {
		site.Provider = *patch.Provider
	}

	if r.store != nil {
		if err := r.store.Save(r.snapshot()); err != nil {
			*site = prev
			log.Printf("registry: failed to persist state: %v", err)
			return nil, fmt.Errorf("%w: %w", ErrPersistFailed, err)
		}
		r.viewsDirty = false
	}
	return clonePublicSite(site), nil
}

// SetHiddenOwned 在同一写锁内核对归属与 12h 窗口后切换站点公开/隐藏状态。
// 窗口判定、归属核对、修改与落盘原子完成，避免校验旧快照后写入新记录。
func (r *Registry) SetHiddenOwned(pathID, ownerHash string, hidden bool) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	site, ok := r.sites[pathID]
	if !ok {
		return ErrNotFound
	}
	if err := r.checkOwnerLocked(site, ownerHash); err != nil {
		return err
	}
	prev := site.Hidden
	site.Hidden = hidden

	if r.store != nil {
		if err := r.store.Save(r.snapshot()); err != nil {
			site.Hidden = prev
			log.Printf("registry: failed to persist state: %v", err)
			return fmt.Errorf("%w: %w", ErrPersistFailed, err)
		}
		r.viewsDirty = false
	}
	return nil
}

// RemoveOwned 在同一写锁内核对归属与 12h 窗口后删除站点并落盘。
func (r *Registry) RemoveOwned(pathID, ownerHash string) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	site, ok := r.sites[pathID]
	if !ok {
		return ErrNotFound
	}
	if err := r.checkOwnerLocked(site, ownerHash); err != nil {
		return err
	}
	prev := *site
	delete(r.sites, pathID)

	if r.store != nil {
		if err := r.store.Save(r.snapshot()); err != nil {
			r.sites[pathID] = &prev
			log.Printf("registry: failed to persist state: %v", err)
			return fmt.Errorf("%w: %w", ErrPersistFailed, err)
		}
		r.viewsDirty = false
	}
	return nil
}

func generatePathID() string {
	b := make([]byte, 5)
	rand.Read(b)
	encoded := base32.StdEncoding.EncodeToString(b)
	encoded = strings.ToLower(encoded)
	encoded = strings.ReplaceAll(encoded, "=", "")
	if len(encoded) > 8 {
		encoded = encoded[:8]
	}
	return encoded
}

// IsValidPathID 校验自定义 pathid：字符集 [a-zA-Z0-9_-]、长度 1~32。
// 保留路径前缀（/api、/static、/healthz 等）由调用方在注册前检查，避免与保留前缀冲突。
func IsValidPathID(pathID string) bool {
	if len(pathID) == 0 || len(pathID) > 32 {
		return false
	}
	for _, r := range pathID {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// refMaxLen 是 ref 允许的最大长度。真实分支名与标签名远小于此值，
// 上限用于挡住把整段 HTML 当作 ref 提交的请求。
const refMaxLen = 200

// IsValidRef 校验 git ref（分支名 / 标签名 / 完整或缩写 commit SHA）。
//
// 规则取自 git check-ref-format 的保守子集，并额外收紧为字符白名单：ref 既会被
// 拼进上游 Git API 的 URL，又会经 /api/sites 回显到前端 DOM，而站点注册是公开的，
// 因此必须排除 < > " ' & 空格 等 HTML 与 URL 元字符，而不是仅依赖调用方转义。
func IsValidRef(ref string) bool {
	if ref == "" || len(ref) > refMaxLen {
		return false
	}
	for _, r := range ref {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' || r == '/') {
			return false
		}
	}
	// check-ref-format: 不允许 ".." 段分隔符。
	if strings.Contains(ref, "..") {
		return false
	}
	// check-ref-format: 首尾不得为 "/"，且不得出现连续 "/"。
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return false
	}
	// check-ref-format: 不得以 ".lock" 结尾；每个 "/" 分隔段不得以 "." 开头或结尾。
	if strings.HasSuffix(ref, ".lock") {
		return false
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") {
			return false
		}
	}
	return true
}
