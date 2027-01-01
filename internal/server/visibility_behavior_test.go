package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

// persistDirToggle 通过临时将 state 所在目录改名，触发真实 fileStore.Save 失败
// （在 root/容器环境下同样稳定生效，不依赖 chmod 权限语义）。
type persistDirToggle struct {
	mu          sync.Mutex
	stateDir    string
	blockedDir  string
	stateFile   string
	blockedFile string
	failing     bool
}

func newPersistDirToggle(t *testing.T) *persistDirToggle {
	t.Helper()
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir stateDir: %v", err)
	}
	blockedDir := filepath.Join(base, "state.blocked")
	pt := &persistDirToggle{
		stateDir:    stateDir,
		blockedDir:  blockedDir,
		stateFile:   filepath.Join(stateDir, "state.json"),
		blockedFile: filepath.Join(blockedDir, "state.json"),
	}
	t.Cleanup(func() {
		_ = pt.SetFail(false)
	})
	return pt
}

func (p *persistDirToggle) SetFail(fail bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if fail == p.failing {
		return nil
	}
	if fail {
		if err := os.Rename(p.stateDir, p.blockedDir); err != nil {
			return err
		}
		p.failing = true
		return nil
	}
	if err := os.Rename(p.blockedDir, p.stateDir); err != nil {
		return err
	}
	p.failing = false
	return nil
}

func (p *persistDirToggle) ReadDiskHidden(pathID string) (bool, error) {
	p.mu.Lock()
	target := p.stateFile
	if p.failing {
		target = p.blockedFile
	}
	p.mu.Unlock()

	raw, err := os.ReadFile(target)
	if err != nil {
		return false, err
	}
	var sf struct {
		Sites []struct {
			PathID string `json:"pathid"`
			Hidden bool   `json:"hidden"`
		} `json:"sites"`
	}
	if err := json.Unmarshal(raw, &sf); err != nil {
		return false, err
	}
	for _, s := range sf.Sites {
		if s.PathID == pathID {
			return s.Hidden, nil
		}
	}
	return false, os.ErrNotExist
}

// testOwnerToken 是visibility 契约测试中 demo 站点的所有权凭据明文。
const testOwnerToken = "test-owner-token-0123456789abcdefghijklmn"

func newVisibilityTestServer(t *testing.T, stateFile string, password string) (*gin.Engine, *registry.Registry) {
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
	if _, err := reg.RegisterOwned("https://github.com/example/demo.git", "demo", "main", "github", nil, true, hashOwnerToken(testOwnerToken)); err != nil {
		t.Fatalf("RegisterOwned: %v", err)
	}
	prov := provider.NewManager(5*time.Second, "", "", nil, nil, 1<<20, 100, "")
	srv := New(reg, prov, cache.New(time.Minute, 16), render.New(), testBaseURL, password)
	return srv.SetupRoutes(), reg
}

// TestSetHiddenAPIContract 验证 PATCH /api/sites/:pathid/hidden 的响应契约：
// 成功必须返回布尔值 hidden；拒绝或写盘回滚必须返回可识别的 code 与 unchanged 标记（写盘回滚附带当前 hidden）。
func TestSetHiddenAPIContract(t *testing.T) {
	t.Run("success persists and returns boolean hidden", func(t *testing.T) {
		pt := newPersistDirToggle(t)
		r, reg := newVisibilityTestServer(t, pt.stateFile, "")

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/sites/demo/hidden", strings.NewReader(`{"hidden":false}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Gitweb-Owner-Token", testOwnerToken)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("content-type = %q, want application/json", ct)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		gotHidden, ok := body["hidden"].(bool)
		if !ok || gotHidden != false {
			t.Fatalf("body = %#v, want hidden=false boolean", body)
		}
		site, err := reg.Get("demo")
		if err != nil || site.Hidden {
			t.Fatalf("registry site = %+v, err = %v, want hidden=false", site, err)
		}
		diskHidden, err := pt.ReadDiskHidden("demo")
		if err != nil || diskHidden {
			t.Fatalf("disk hidden = %v, err = %v, want false", diskHidden, err)
		}
	})

	t.Run("missing hidden boolean rejected as invalid_request unchanged", func(t *testing.T) {
		r, reg := newVisibilityTestServer(t, "", "")

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/sites/demo/hidden", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body["code"] != "invalid_request" || body["unchanged"] != true {
			t.Fatalf("body = %#v, want code=invalid_request unchanged=true", body)
		}
		site, _ := reg.Get("demo")
		if !site.Hidden {
			t.Fatalf("site.Hidden changed to false on invalid request")
		}
	})

	t.Run("unknown site rejected as site_not_found unchanged", func(t *testing.T) {
		r, _ := newVisibilityTestServer(t, "", "")

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/sites/missing/hidden", strings.NewReader(`{"hidden":false}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body=%s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body["code"] != "site_not_found" || body["unchanged"] != true {
			t.Fatalf("body = %#v, want code=site_not_found unchanged=true", body)
		}
	})

	t.Run("unauthenticated request rejected with auth_required", func(t *testing.T) {
		r, reg := newVisibilityTestServer(t, "", "secret-pass")

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/sites/demo/hidden", strings.NewReader(`{"hidden":false}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Gitweb-Owner-Token", testOwnerToken)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body["code"] != "auth_required" {
			t.Fatalf("body = %#v, want code=auth_required", body)
		}
		site, _ := reg.Get("demo")
		if !site.Hidden {
			t.Fatalf("site.Hidden changed on unauthenticated request")
		}
	})

	t.Run("persist failure rolls back and returns persist_failed with rolled-back hidden", func(t *testing.T) {
		pt := newPersistDirToggle(t)
		r, reg := newVisibilityTestServer(t, pt.stateFile, "")
		if err := pt.SetFail(true); err != nil {
			t.Fatalf("SetFail(true): %v", err)
		}

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/sites/demo/hidden", strings.NewReader(`{"hidden":false}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Gitweb-Owner-Token", testOwnerToken)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body["code"] != "persist_failed" || body["unchanged"] != true || body["hidden"] != true {
			t.Fatalf("body = %#v, want code=persist_failed unchanged=true hidden=true", body)
		}
		site, _ := reg.Get("demo")
		if !site.Hidden {
			t.Fatalf("site.Hidden = false, want rolled back to true")
		}
		listW := httptest.NewRecorder()
		r.ServeHTTP(listW, httptest.NewRequest(http.MethodGet, "/api/sites?q=demo", nil))
		var listResp struct {
			Total int `json:"total"`
		}
		if err := json.Unmarshal(listW.Body.Bytes(), &listResp); err != nil {
			t.Fatalf("unmarshal list: %v", err)
		}
		if listResp.Total != 0 {
			t.Fatalf("public list total = %d, want 0", listResp.Total)
		}
	})
}

// TestVisibilityControllerBehavior 通过 Node.js 直接运行生产脚本 web/static/js/visibility.js，
// 对接真实 httptest.Server + 文件持久化 Registry，验证网关 524/HTML 500/非约定 JSON 500/
// 504/403/缺失布尔 hidden 的 200/断连/连续失败手动重试/服务端明确回滚等全部行为场景。
func TestVisibilityControllerBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	pt := newPersistDirToggle(t)
	r, reg := newVisibilityTestServer(t, pt.stateFile, "")

	r.POST("/__test/reset", func(c *gin.Context) {
		var req struct {
			Hidden   bool `json:"hidden"`
			FailSave bool `json:"fail_save"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := pt.SetFail(false); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if err := reg.SetHidden("demo", req.Hidden); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if err := pt.SetFail(req.FailSave); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.POST("/__test/fail-save", func(c *gin.Context) {
		var req struct {
			Fail bool `json:"fail"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := pt.SetFail(req.Fail); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET("/__test/state", func(c *gin.Context) {
		site, err := reg.Get("demo")
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		diskHidden, err := pt.ReadDiskHidden("demo")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"mem_hidden":  site.Hidden,
			"disk_hidden": diskHidden,
		})
	})

	ts := httptest.NewServer(r)
	defer ts.Close()

	authR, _ := newVisibilityTestServer(t, "", "secret-pass")
	authTS := httptest.NewServer(authR)
	defer authTS.Close()

	visJSPath, err := filepath.Abs(filepath.Join("..", "..", "web", "static", "js", "visibility.js"))
	if err != nil {
		t.Fatalf("abs visibility.js: %v", err)
	}

	script := `
const assert = require('node:assert/strict');
const { createVisibilityController } = require(process.env.VIS_JS);

const BASE = process.env.BASE_URL;
const AUTH_BASE = process.env.AUTH_BASE_URL;

function makeClassList() {
  const set = new Set();
  return {
    toggle(name, force) {
      if (force === undefined) {
        if (set.has(name)) { set.delete(name); return false; }
        set.add(name); return true;
      }
      if (force) set.add(name); else set.delete(name);
      return Boolean(force);
    },
    contains(name) { return set.has(name); }
  };
}

function makeHarness({ initialHidden = true, fetchImpl, lang = 'en' }) {
  let currentLang = lang;
  const attrs = new Map();
  const hiddenToggle = {
    checked: !initialHidden,
    indeterminate: false,
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); }
  };
  const hiddenLabel = { textContent: '' };
  const hiddenWrap = { classList: makeClassList() };
  const retryBtn = { hidden: true, disabled: false };
  const toasts = { error: [], success: [] };
  const siteInfo = {
    pathID: 'demo',
    hidden: initialHidden,
    hiddenConfirmed: true,
    desiredHidden: initialHidden
  };
  const controller = createVisibilityController({
    siteInfo,
    hiddenToggle,
    hiddenLabel,
    hiddenWrap,
    retryBtn,
    getLang: () => currentLang,
    toast: {
      error: (m) => toasts.error.push(m),
      success: (m) => toasts.success.push(m)
    },
    getOwnerToken: () => process.env.OWNER_TOKEN,
    fetch: fetchImpl
  });
  controller.syncUI();
  return {
    siteInfo, hiddenToggle, hiddenLabel, hiddenWrap, retryBtn, toasts, controller,
    setLang(l) { currentLang = l; controller.updateLabel(); },
    clickPublic() { hiddenToggle.checked = true; return controller.onToggleChange(); },
    clickHidden() { hiddenToggle.checked = false; return controller.onToggleChange(); }
  };
}

function fakeResponse(status, contentType, body) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers(contentType ? { 'content-type': contentType } : {}),
    async json() { return JSON.parse(body); }
  };
}

async function resetServer(hidden, failSave = false) {
  const res = await fetch(BASE + '/__test/reset', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ hidden, fail_save: failSave })
  });
  assert.equal(res.status, 200);
}

async function setFailSave(fail) {
  const res = await fetch(BASE + '/__test/fail-save', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ fail })
  });
  assert.equal(res.status, 200);
}

async function readServerState() {
  const [st, list] = await Promise.all([
    fetch(BASE + '/__test/state').then(r => r.json()),
    fetch(BASE + '/api/sites?q=demo').then(r => r.json())
  ]);
  return { memHidden: st.mem_hidden, diskHidden: st.disk_hidden, total: list.total };
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

async function runQueuedHideAfterGatewayAnomaly(name, firstResponseFactory) {
  await resetServer(true, false);
  const calls = [];
  const gate = deferred();
  const firstEntered = deferred();

  const h = makeHarness({
    initialHidden: true,
    fetchImpl: async (url, init) => {
      const payload = JSON.parse(init.body);
      calls.push(payload.hidden);
      if (calls.length === 1) {
        const realResp = await fetch(BASE + url, init);
        const realData = await realResp.json();
        assert.equal(realResp.status, 200);
        assert.equal(realData.hidden, false);
        firstEntered.resolve();
        await gate.promise;
        return firstResponseFactory();
      }
      return fetch(BASE + url, init);
    }
  });

  const p1 = h.clickPublic();
  await firstEntered.promise;
  h.clickHidden();
  assert.deepEqual(calls, [false], name + ': expected only first PATCH in flight');
  assert.equal(h.hiddenToggle.checked, false, name + ': expected queued hide');

  gate.resolve();
  await p1;

  const st = await readServerState();
  assert.deepEqual(calls, [false, true], name + ': must replay queued hidden=true');
  assert.equal(st.memHidden, true, name + ': memHidden');
  assert.equal(st.diskHidden, true, name + ': diskHidden');
  assert.equal(st.total, 0, name + ': search total');
  assert.equal(h.siteInfo.hiddenConfirmed, true, name + ': hiddenConfirmed');
  assert.equal(h.siteInfo.hidden, true, name + ': siteInfo.hidden');
  assert.equal(h.hiddenToggle.checked, false, name + ': toggle checked');
  assert.equal(h.hiddenToggle.indeterminate, false, name + ': toggle indeterminate');
  assert.equal(h.retryBtn.hidden, true, name + ': retryBtn hidden');
  assert.equal(h.hiddenLabel.textContent, 'Hidden (link only)', name + ': label');
  assert.deepEqual(h.toasts.error, [], name + ': no error toast');
}

(async () => {
  await runQueuedHideAfterGatewayAnomaly('gateway_524_html', () =>
    fakeResponse(524, 'text/html', '<h1>Upstream response unavailable</h1>'));
  await runQueuedHideAfterGatewayAnomaly('gateway_500_html', () =>
    fakeResponse(500, 'text/html', '<h1>Internal Server Error</h1>'));
  await runQueuedHideAfterGatewayAnomaly('gateway_500_generic_json', () =>
    fakeResponse(500, 'application/json', JSON.stringify({ error: 'upstream proxy error' })));
  await runQueuedHideAfterGatewayAnomaly('gateway_504_html', () =>
    fakeResponse(504, 'text/html', '<h1>Gateway Timeout</h1>'));
  await runQueuedHideAfterGatewayAnomaly('gateway_403_html', () =>
    fakeResponse(403, 'text/html', '<h1>WAF Blocked</h1>'));
  await runQueuedHideAfterGatewayAnomaly('gateway_404_html', () =>
    fakeResponse(404, 'text/html', '<h1>Not Found</h1>'));
  await runQueuedHideAfterGatewayAnomaly('gateway_429_json', () =>
    fakeResponse(429, 'application/json', JSON.stringify({ error: 'rate limited' })));
  await runQueuedHideAfterGatewayAnomaly('ok_200_missing_hidden', () =>
    fakeResponse(200, 'application/json', JSON.stringify({ status: 'ok' })));
  await runQueuedHideAfterGatewayAnomaly('ok_200_string_hidden', () =>
    fakeResponse(200, 'application/json', JSON.stringify({ hidden: 'false' })));
  await runQueuedHideAfterGatewayAnomaly('ok_200_html', () =>
    fakeResponse(200, 'text/html', '<html><body>Login</body></html>'));
  await runQueuedHideAfterGatewayAnomaly('network_abort', () => {
    throw new TypeError('Failed to fetch');
  });

  // 2. 200 缺失布尔 hidden（单次点击从公开切隐藏）：绝不以请求值伪造成功，进入未确认态并支持重试恢复
  {
    await resetServer(false, false);
    const calls = [];
    let allowReal = false;
    const h = makeHarness({
      initialHidden: false,
      fetchImpl: async (url, init) => {
        calls.push(JSON.parse(init.body).hidden);
        if (!allowReal) {
          return fakeResponse(200, 'application/json', JSON.stringify({}));
        }
        return fetch(BASE + url, init);
      }
    });
    await h.clickHidden();
    assert.deepEqual(calls, [true, true], 'single click missing boolean hidden must auto-retry once');
    assert.equal(h.siteInfo.hiddenConfirmed, false);
    assert.equal(h.hiddenToggle.indeterminate, true);
    assert.equal(h.hiddenToggle.checked, true, 'must never display as hidden when unconfirmed');
    assert.equal(h.hiddenLabel.textContent, 'Status unconfirmed');
    assert.equal(h.retryBtn.hidden, false);
    assert.equal(h.toasts.error.length, 1);

    h.setLang('zh');
    assert.equal(h.hiddenLabel.textContent, '状态未确认');
    h.controller.syncOnOpen();
    assert.equal(h.hiddenToggle.indeterminate, true);
    assert.equal(h.retryBtn.hidden, false);

    allowReal = true;
    await h.controller.retry();
    assert.deepEqual(calls, [true, true, true]);
    assert.equal(h.siteInfo.hiddenConfirmed, true);
    assert.equal(h.siteInfo.hidden, true);
    assert.equal(h.hiddenToggle.checked, false);
    assert.equal(h.hiddenToggle.indeterminate, false);
    assert.equal(h.retryBtn.hidden, true);
    assert.equal(h.hiddenLabel.textContent, '隐藏（仅直链访问）');
    const st = await readServerState();
    assert.equal(st.diskHidden, true);
    assert.equal(st.total, 0);
  }

  // 3. 连续网关 524 / HTML 500 / 504 导致排队与自动重试均失败 -> 显示状态未确认，重开保持，手动重试成功
  for (const [label, status] of [['repeated_524', 524], ['repeated_html_500', 500], ['repeated_504', 504]]) {
    await resetServer(true, false);
    const calls = [];
    const gate = deferred();
    const firstEntered = deferred();
    let gatewayBroken = true;
    const h = makeHarness({
      initialHidden: true,
      fetchImpl: async (url, init) => {
        calls.push(JSON.parse(init.body).hidden);
        if (calls.length === 1) {
          const realResp = await fetch(BASE + url, init);
          assert.equal(realResp.status, 200);
          firstEntered.resolve();
          await gate.promise;
          return fakeResponse(status, 'text/html', '<h1>Gateway error</h1>');
        }
        if (gatewayBroken) {
          return fakeResponse(status, 'text/html', '<h1>Gateway error</h1>');
        }
        return fetch(BASE + url, init);
      }
    });
    const p1 = h.clickPublic();
    await firstEntered.promise;
    h.clickHidden();
    gate.resolve();
    await p1;

    assert.deepEqual(calls, [false, true, true], label + ': queued hide + 1 auto-retry');
    assert.equal(h.siteInfo.hiddenConfirmed, false, label + ': must be unconfirmed');
    assert.equal(h.hiddenToggle.indeterminate, true, label + ': indeterminate');
    assert.equal(h.hiddenToggle.checked, true, label + ': must not show hidden');
    assert.equal(h.hiddenLabel.textContent, 'Status unconfirmed', label + ': label');
    assert.equal(h.retryBtn.hidden, false, label + ': retry visible');
    assert.equal(h.toasts.error.length, 1, label + ': error toast');

    h.controller.syncOnOpen();
    assert.equal(h.hiddenToggle.indeterminate, true, label + ': syncOnOpen keeps unconfirmed');
    assert.equal(h.retryBtn.hidden, false, label + ': syncOnOpen keeps retry');

    gatewayBroken = false;
    await h.controller.retry();
    const st = await readServerState();
    assert.equal(st.diskHidden, true, label + ': disk hidden after manual retry');
    assert.equal(st.total, 0, label + ': total 0 after manual retry');
    assert.equal(h.siteInfo.hiddenConfirmed, true, label + ': confirmed after retry');
    assert.equal(h.hiddenToggle.checked, false, label + ': hidden after retry');
    assert.equal(h.retryBtn.hidden, true, label + ': retry hidden after retry');
  }

  // 4. 真实服务端写盘失败明确回滚 -> 保持原状态（隐藏）、不自动重试、无重试按钮、弹错误提示
  {
    await resetServer(true, true);
    const calls = [];
    const h = makeHarness({
      initialHidden: true,
      fetchImpl: async (url, init) => {
        calls.push(JSON.parse(init.body).hidden);
        return fetch(BASE + url, init);
      }
    });
    await h.clickPublic();
    assert.deepEqual(calls, [false], 'definite rollback must not auto-retry');
    assert.equal(h.siteInfo.hiddenConfirmed, true);
    assert.equal(h.siteInfo.hidden, true);
    assert.equal(h.hiddenToggle.checked, false);
    assert.equal(h.hiddenToggle.indeterminate, false);
    assert.equal(h.hiddenLabel.textContent, 'Hidden (link only)');
    assert.equal(h.retryBtn.hidden, true);
    assert.equal(h.toasts.error.length, 1);
    assert.match(h.toasts.error[0], /failed to save site visibility/);
    const st = await readServerState();
    assert.equal(st.memHidden, true);
    assert.equal(st.diskHidden, true);
    assert.equal(st.total, 0);
  }

  // 5. 先未确认（公开落盘后网关返回 524），随后真实服务端写盘失败返回 500 persist_failed -> 保持未确认态，绝不回退误显隐藏
  {
    await resetServer(true, false);
    const calls = [];
    const gate = deferred();
    const firstEntered = deferred();
    const h = makeHarness({
      initialHidden: true,
      fetchImpl: async (url, init) => {
        calls.push(JSON.parse(init.body).hidden);
        if (calls.length === 1) {
          const realResp = await fetch(BASE + url, init);
          assert.equal(realResp.status, 200);
          await setFailSave(true);
          firstEntered.resolve();
          await gate.promise;
          return fakeResponse(524, 'text/html', '<h1>Timeout</h1>');
        }
        return fetch(BASE + url, init);
      }
    });
    const p1 = h.clickPublic();
    await firstEntered.promise;
    h.clickHidden();
    gate.resolve();
    await p1;

    assert.deepEqual(calls, [false, true]);
    assert.equal(h.siteInfo.hiddenConfirmed, false, 'must stay unconfirmed when server is still public');
    assert.equal(h.hiddenToggle.indeterminate, true);
    assert.equal(h.hiddenToggle.checked, true, 'must not show hidden');
    assert.equal(h.hiddenLabel.textContent, 'Status unconfirmed');
    assert.equal(h.retryBtn.hidden, false);

    await setFailSave(false);
    await h.controller.retry();
    const st = await readServerState();
    assert.equal(st.diskHidden, true);
    assert.equal(st.total, 0);
    assert.equal(h.siteInfo.hiddenConfirmed, true);
    assert.equal(h.hiddenToggle.checked, false);
    assert.equal(h.retryBtn.hidden, true);
  }

  // 6. 真实服务端 401 auth_required 明确拒绝 -> 保留原确认值，不重试
  {
    const calls = [];
    const h = makeHarness({
      initialHidden: true,
      fetchImpl: async (url, init) => {
        calls.push(JSON.parse(init.body).hidden);
        return fetch(AUTH_BASE + url, init);
      }
    });
    await h.clickPublic();
    assert.deepEqual(calls, [false]);
    assert.equal(h.siteInfo.hiddenConfirmed, true);
    assert.equal(h.siteInfo.hidden, true);
    assert.equal(h.hiddenToggle.checked, false);
    assert.equal(h.retryBtn.hidden, true);
    assert.equal(h.toasts.error.length, 1);
    assert.match(h.toasts.error[0], /authentication required/);
  }

  console.log('ALL_VISIBILITY_BEHAVIOR_SCENARIOS_PASSED');
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(cmd.Environ(),
		"VIS_JS="+visJSPath,
		"BASE_URL="+ts.URL,
		"AUTH_BASE_URL="+authTS.URL,
		"OWNER_TOKEN="+testOwnerToken,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("visibility behavior test failed: %v\noutput:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "ALL_VISIBILITY_BEHAVIOR_SCENARIOS_PASSED") {
		t.Fatalf("unexpected node output:\n%s", out.String())
	}
}
