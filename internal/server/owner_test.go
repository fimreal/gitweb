package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fimreal/gitweb/internal/cache"
	"github.com/fimreal/gitweb/internal/provider"
	"github.com/fimreal/gitweb/internal/registry"
	"github.com/fimreal/gitweb/internal/render"
	"github.com/gin-gonic/gin"
)

// ownerTestServer 构建带持久化的测试服务，便于验证 12h 窗口与重启后的窗口判定。
func ownerTestServer(t *testing.T, stateFile string) (*gin.Engine, *registry.Registry) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard

	reg := registry.New()
	if stateFile != "" {
		if err := reg.EnablePersistence(stateFile); err != nil {
			t.Fatalf("EnablePersistence: %v", err)
		}
	}
	prov := provider.NewManager(5*time.Second, "", "", nil, nil, 1<<20, 100, "")
	srv := New(reg, prov, cache.New(time.Minute, 16), render.New(), testBaseURL, "")
	return srv.SetupRoutes(), reg
}

func registerOwnedForTest(t *testing.T, r *gin.Engine, pathID string, hidden bool) (string, string) {
	t.Helper()
	body := fmt.Sprintf(`{"git_url":"https://github.com/example/%s.git","pathid":"%s","ref":"main","hidden":%t}`, pathID, pathID, hidden)
	code, resp := postSite(t, r, body, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/sites %s: status %d body %v", pathID, code, resp)
	}
	token, _ := resp["owner_token"].(string)
	if token == "" {
		t.Fatalf("POST /api/sites %s: missing owner_token in %v", pathID, resp)
	}
	return token, resp["pathid"].(string)
}

func authReq(r *gin.Engine, method, target, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Gitweb-Owner-Token", token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestCreateSiteReturnsOwnerTokenAndStoresOnlyHash 验证接口契约：
// POST 返回高熵 owner_token；state 文件只落 SHA-256 哈希，不落明文；默认列表不泄露敏感字段。
func TestCreateSiteReturnsOwnerTokenAndStoresOnlyHash(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	r, _ := ownerTestServer(t, stateFile)

	token, pathID := registerOwnedForTest(t, r, "alpha", true)
	if len(token) < 32 {
		t.Fatalf("owner_token len = %d, want high-entropy >=32", len(token))
	}

	raw, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	disk := string(raw)
	if strings.Contains(disk, token) {
		t.Fatal("plaintext owner_token persisted to state file")
	}
	if !strings.Contains(disk, hashOwnerToken(token)) {
		t.Fatalf("state file missing sha256 owner_hash")
	}

	// 默认 GET /api/sites 仍只返回公开站点，且不泄露 owner_hash / owner_token。
	code, resp := getJSON(t, r, "/api/sites")
	if code != http.StatusOK {
		t.Fatalf("GET /api/sites: status %d", code)
	}
	if total, _ := resp["total"].(float64); total != 0 {
		t.Fatalf("hidden site leaked into public list: total=%v", resp["total"])
	}

	// mine=1 需要 token；token 匹配后返回隐藏站点与管理字段。
	w := authReq(r, http.MethodGet, "/api/sites?mine=1", "", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("mine=1 without token: status %d, want 403", w.Code)
	}
	w = authReq(r, http.MethodGet, "/api/sites?mine=1", "", token)
	if w.Code != http.StatusOK {
		t.Fatalf("mine=1: status %d body %s", w.Code, w.Body.String())
	}
	var mine struct {
		Sites []map[string]any `json:"sites"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &mine); err != nil {
		t.Fatalf("unmarshal mine: %v", err)
	}
	if mine.Total != 1 || len(mine.Sites) != 1 {
		t.Fatalf("mine=1 total=%d sites=%d, want 1", mine.Total, len(mine.Sites))
	}
	item := mine.Sites[0]
	if item["pathid"] != pathID || item["hidden"] != true {
		t.Fatalf("mine=1 item = %v", item)
	}
	if item["editable"] != true || item["deletable"] != true {
		t.Fatalf("mine=1 management fields = %v, want editable/deletable true", item)
	}
	if _, ok := item["expires_at"].(string); !ok {
		t.Fatalf("mine=1 missing expires_at: %v", item)
	}
	for _, forbidden := range []string{"owner_token", "owner_hash"} {
		if _, ok := item[forbidden]; ok {
			t.Fatalf("mine=1 leaked %q", forbidden)
		}
	}

	// 错误 token 的 mine=1 看不到别人的站点。
	w = authReq(r, http.MethodGet, "/api/sites?mine=1", "", "wrong-token-wrong-token-wrong-token-wrong")
	if w.Code != http.StatusOK {
		t.Fatalf("mine=1 wrong token: status %d", w.Code)
	}
	var other struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &other); err != nil || other.Total != 0 {
		t.Fatalf("mine=1 wrong token total=%d err=%v, want 0", other.Total, err)
	}
}

// TestOwnerOnlyEditAndDeleteWithinWindow 验证归属与 12h 窗口在服务端强制生效：
// 窗口内创建者可改删；无凭据/他人凭据 403；配置预置站点 403；超窗 410。
func TestOwnerOnlyEditAndDeleteWithinWindow(t *testing.T) {
	r, reg := ownerTestServer(t, "")
	token, pathID := registerOwnedForTest(t, r, "mine", false)
	otherToken, otherID := registerOwnedForTest(t, r, "other", false)
	_ = otherID

	// PATCH /api/sites/:pathid 修改 git_url / ref / hidden，并落盘到内存。
	w := authReq(r, http.MethodPatch, "/api/sites/"+pathID,
		`{"git_url":"https://github.com/example/renamed","ref":"dev","hidden":true}`, token)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH own site: status %d body %s", w.Code, w.Body.String())
	}
	site, err := reg.Get(pathID)
	if err != nil {
		t.Fatalf("Get after patch: %v", err)
	}
	if site.GitURL != "https://github.com/example/renamed" || site.Ref != "dev" || !site.Hidden {
		t.Fatalf("patched site = %+v", site)
	}

	// 他人凭据 / 无凭据 / 缺 token 均 403，且不改动站点。
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"no token", ""},
		{"other token", otherToken},
		{"wrong token", "not-the-right-token-not-the-right-token-1234"},
	} {
		w := authReq(r, http.MethodPatch, "/api/sites/"+pathID, `{"ref":"hacked"}`, tc.token)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s PATCH: status %d, want 403 body %s", tc.name, w.Code, w.Body.String())
		}
		w = authReq(r, http.MethodDelete, "/api/sites/"+pathID, "", tc.token)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s DELETE: status %d, want 403", tc.name, w.Code)
		}
		w = authReq(r, http.MethodPatch, "/api/sites/"+pathID+"/hidden", `{"hidden":false}`, tc.token)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s PATCH hidden: status %d, want 403", tc.name, w.Code)
		}
	}
	if site, _ := reg.Get(pathID); site.Ref != "dev" {
		t.Fatalf("rejected requests mutated site: %+v", site)
	}

	// 非法字段 400。
	if w := authReq(r, http.MethodPatch, "/api/sites/"+pathID, `{"ref":"<img src=x>"}`, token); w.Code != http.StatusBadRequest {
		t.Errorf("invalid ref PATCH: status %d, want 400", w.Code)
	}
	if w := authReq(r, http.MethodPatch, "/api/sites/"+pathID, `{}`, token); w.Code != http.StatusBadRequest {
		t.Errorf("empty PATCH: status %d, want 400", w.Code)
	}

	// 配置预置站点（无 owner_hash）不可经此路径改删，即便带任意 token。
	if _, err := reg.Register("https://github.com/example/preset.git", "preset", "main", "github", nil, false); err != nil {
		t.Fatalf("register preset: %v", err)
	}
	if w := authReq(r, http.MethodPatch, "/api/sites/preset", `{"ref":"dev"}`, token); w.Code != http.StatusForbidden {
		t.Errorf("preset PATCH: status %d, want 403", w.Code)
	}
	if w := authReq(r, http.MethodPatch, "/api/sites/preset/hidden", `{"hidden":true}`, token); w.Code != http.StatusForbidden {
		t.Errorf("preset PATCH hidden: status %d, want 403", w.Code)
	}
	if w := authReq(r, http.MethodDelete, "/api/sites/preset", "", token); w.Code != http.StatusForbidden {
		t.Errorf("preset DELETE: status %d, want 403", w.Code)
	}
	if _, err := reg.Get("preset"); err != nil {
		t.Fatalf("preset site removed by rejected request: %v", err)
	}

	// 窗口内创建者可删自己的站点。
	w = authReq(r, http.MethodDelete, "/api/sites/"+pathID, "", token)
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE own site: status %d body %s", w.Code, w.Body.String())
	}
	if _, err := reg.Get(pathID); err == nil {
		t.Fatal("site still exists after DELETE")
	}
}

// TestOwnerWindowExpiredAfterRestart 验证重启后按持久化的 CreatedAt 判定：
// 12h 内仍可改删；超过 12h 返回 410 owner_window_expired，mine=1 标记 editable/deletable=false。
func TestOwnerWindowExpiredAfterRestart(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	token := "persisted-owner-token-0123456789abcdefghijk"
	oldToken := "expired-owner-token-0123456789abcdefghijkl"
	records := []map[string]any{
		{
			"pathid":     "fresh",
			"git_url":    "https://github.com/example/fresh.git",
			"ref":        "main",
			"provider":   "github",
			"created_at": time.Now().Add(-11*time.Hour - 50*time.Minute).Format(time.RFC3339Nano),
			"owner_hash": hashOwnerToken(token),
		},
		{
			"pathid":     "stale",
			"git_url":    "https://github.com/example/stale.git",
			"ref":        "main",
			"provider":   "github",
			"created_at": time.Now().Add(-12*time.Hour - time.Minute).Format(time.RFC3339Nano),
			"owner_hash": hashOwnerToken(oldToken),
		},
	}
	payload, _ := json.Marshal(map[string]any{"version": 1, "sites": records})
	if err := os.WriteFile(stateFile, payload, 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}

	// 冷启动加载 state（模拟重启），不重新 Register，CreatedAt 保持持久化值。
	r, _ := ownerTestServer(t, stateFile)

	// 11h50m 的新记录仍可改删。
	if w := authReq(r, http.MethodPatch, "/api/sites/fresh", `{"ref":"v2"}`, token); w.Code != http.StatusOK {
		t.Fatalf("fresh PATCH after restart: status %d body %s", w.Code, w.Body.String())
	}

	// 超过 12h 的记录所有改删路径返回 410 owner_window_expired。
	for _, tc := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodPatch, "/api/sites/stale", `{"ref":"v2"}`},
		{http.MethodPatch, "/api/sites/stale/hidden", `{"hidden":true}`},
		{http.MethodDelete, "/api/sites/stale", ""},
	} {
		w := authReq(r, tc.method, tc.target, tc.body, oldToken)
		if w.Code != http.StatusGone {
			t.Fatalf("%s %s: status %d want 410 body %s", tc.method, tc.target, w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal 410: %v", err)
		}
		if body["code"] != "owner_window_expired" {
			t.Fatalf("%s %s: code = %v, want owner_window_expired", tc.method, tc.target, body["code"])
		}
	}

	// mine=1 对超窗记录给出 editable/deletable=false 与明确 expires_at。
	w := authReq(r, http.MethodGet, "/api/sites?mine=1", "", oldToken)
	if w.Code != http.StatusOK {
		t.Fatalf("mine=1 expire: status %d", w.Code)
	}
	var mine struct {
		Sites []map[string]any `json:"sites"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &mine); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(mine.Sites) != 1 {
		t.Fatalf("mine=1 expire sites = %d, want 1", len(mine.Sites))
	}
	if mine.Sites[0]["editable"] != false || mine.Sites[0]["deletable"] != false {
		t.Fatalf("expired site management fields = %v, want false", mine.Sites[0])
	}
	if _, ok := mine.Sites[0]["expires_at"].(string); !ok {
		t.Fatalf("expired site missing expires_at")
	}
}

// TestOwnerWindowFixedClockBoundary 用可注入时钟覆盖恰好 12h 及前后 1ns：
// 恰好 12h 允许改删，12h+1ns 返回 410，mine=1 同步给出 editable/deletable=false。
func TestOwnerWindowFixedClockBoundary(t *testing.T) {
	base := time.Unix(1700000000, 0)
	r, reg := ownerTestServer(t, "")
	reg.SetClock(func() time.Time { return base })
	token, pathID := registerOwnedForTest(t, r, "bound", false)

	check := func(offset time.Duration, wantPatch int) {
		t.Helper()
		reg.SetClock(func() time.Time { return base.Add(offset) })
		w := authReq(r, http.MethodPatch, "/api/sites/"+pathID, `{"ref":"dev"}`, token)
		if w.Code != wantPatch {
			t.Fatalf("at +%v PATCH status %d, want %d body %s", offset, w.Code, wantPatch, w.Body.String())
		}
		if wantPatch == http.StatusGone {
			if w := authReq(r, http.MethodDelete, "/api/sites/"+pathID, "", token); w.Code != http.StatusGone {
				t.Fatalf("at +%v DELETE status %d, want 410", offset, w.Code)
			}
			if w := authReq(r, http.MethodPatch, "/api/sites/"+pathID+"/hidden", `{"hidden":true}`, token); w.Code != http.StatusGone {
				t.Fatalf("at +%v PATCH hidden status %d, want 410", offset, w.Code)
			}
		}
	}

	check(12*time.Hour-time.Nanosecond, http.StatusOK)
	check(12*time.Hour, http.StatusOK)

	// mine=1 在截止时间点仍为可管理，超过 1ns 后变为不可管理。
	reg.SetClock(func() time.Time { return base.Add(12 * time.Hour) })
	if w := authReq(r, http.MethodGet, "/api/sites?mine=1", "", token); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"editable":true`) {
		t.Fatalf("mine=1 at exactly 12h: status %d body %s", w.Code, w.Body.String())
	}
	check(12*time.Hour+time.Nanosecond, http.StatusGone)
	if w := authReq(r, http.MethodGet, "/api/sites?mine=1", "", token); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"editable":false`) {
		t.Fatalf("mine=1 after 12h: status %d body %s", w.Code, w.Body.String())
	}
}

// TestConcurrentOwnerHTTPWrites 并发混合合法/越权改删：不允许出现 5xx 或越权写入成功，
// 删除后站点不再存在。
func TestConcurrentOwnerHTTPWrites(t *testing.T) {
	r, _ := ownerTestServer(t, "")
	token, pathID := registerOwnedForTest(t, r, "race", false)
	const workers = 12
	var wg sync.WaitGroup
	bad := make(chan string, workers*4)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if w := authReq(r, http.MethodPatch, "/api/sites/"+pathID, `{"ref":"ok"}`, token); w.Code != http.StatusOK && w.Code != http.StatusNotFound {
				bad <- fmt.Sprintf("valid PATCH status %d", w.Code)
			}
			if w := authReq(r, http.MethodPatch, "/api/sites/"+pathID, `{"ref":"hack"}`, fmt.Sprintf("bad-token-%d", i)); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
				bad <- fmt.Sprintf("wrong owner PATCH status %d", w.Code)
			}
			if w := authReq(r, http.MethodPatch, "/api/sites/"+pathID+"/hidden", `{"hidden":false}`, token); w.Code != http.StatusOK && w.Code != http.StatusNotFound {
				bad <- fmt.Sprintf("valid hidden PATCH status %d", w.Code)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		time.Sleep(300 * time.Microsecond)
		if w := authReq(r, http.MethodDelete, "/api/sites/"+pathID, "", token); w.Code != http.StatusOK && w.Code != http.StatusNotFound {
			bad <- fmt.Sprintf("valid DELETE status %d", w.Code)
		}
	}()
	close(start)
	wg.Wait()
	close(bad)
	for msg := range bad {
		t.Error(msg)
	}
	if w := authReq(r, http.MethodDelete, "/api/sites/"+pathID, "", token); w.Code != http.StatusNotFound {
		t.Fatalf("site still exists after concurrent delete: DELETE status %d", w.Code)
	}
}
