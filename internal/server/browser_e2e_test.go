package server

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fimreal/gitweb/web"
	"golang.org/x/net/websocket"
)

// findHeadlessBrowser 查找可用于浏览器交互测试的无头浏览器。
// 可用 GITWEB_BROWSER 指定；找不到时测试跳过（CI 无浏览器环境不阻塞）。
func findHeadlessBrowser() (bin string, extraEnv []string) {
	if p := os.Getenv("GITWEB_BROWSER"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	candidates := []string{
		"chrome-headless-shell", "chromium", "chromium-browser",
		"google-chrome", "google-chrome-stable",
		"/var/tmp/chrome-headless/chrome-headless-shell-linux64/chrome-headless-shell",
	}
	for _, c := range candidates {
		p, err := exec.LookPath(c)
		if err != nil {
			if _, statErr := os.Stat(c); statErr != nil {
				continue
			}
			p = c
		}
		env := []string{}
		if strings.Contains(p, "/var/tmp/chrome-headless/") {
			if _, err := os.Stat("/var/tmp/chrome-libs"); err == nil {
				env = append(env, "LD_LIBRARY_PATH=/var/tmp/chrome-libs")
			}
			if _, err := os.Stat("/var/tmp/qest-fonts.conf"); err == nil {
				env = append(env, "FONTCONFIG_FILE=/var/tmp/qest-fonts.conf")
			}
		}
		return p, env
	}
	return "", nil
}

type cdpConn struct {
	ws     *websocket.Conn
	mu     sync.Mutex
	nextID int
}

func (c *cdpConn) call(method string, params map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := websocket.JSON.Send(c.ws, msg); err != nil {
		return nil, err
	}
	for {
		var resp struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := websocket.JSON.Receive(c.ws, &resp); err != nil {
			return nil, err
		}
		if resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

func (c *cdpConn) eval(expr string) (json.RawMessage, error) {
	raw, err := c.call("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
		"userGesture":   true,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.ExceptionDetails != nil {
		return nil, fmt.Errorf("page exception: %s", out.ExceptionDetails.Text)
	}
	return out.Result.Value, nil
}

func (c *cdpConn) evalBool(expr string) bool {
	v, err := c.eval(expr)
	if err != nil {
		return false
	}
	return string(v) == "true"
}

func (c *cdpConn) evalString(expr string) string {
	v, err := c.eval(expr)
	if err != nil {
		return ""
	}
	var s string
	_ = json.Unmarshal(v, &s)
	return s
}

func (c *cdpConn) waitFor(t *testing.T, expr, desc string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c.evalBool(expr) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s (%s); active=%s", desc, expr, c.evalString(`(document.activeElement && (document.activeElement.id || document.activeElement.tagName)) || 'none'`))
}

func (c *cdpConn) dispatchKey(key string, shift bool) error {
	code := key
	vk := 0
	switch key {
	case "Tab":
		vk = 9
	case "Escape":
		vk = 27
	}
	mod := 0
	if shift {
		mod = 8
	}
	base := map[string]any{"key": key, "code": code, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk, "modifiers": mod}
	if _, err := c.call("Input.dispatchKeyEvent", mergeParams(map[string]any{"type": "rawKeyDown"}, base)); err != nil {
		return err
	}
	_, err := c.call("Input.dispatchKeyEvent", mergeParams(map[string]any{"type": "keyUp"}, base))
	return err
}

func mergeParams(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func (c *cdpConn) clickAt(t *testing.T, x, y float64) {
	t.Helper()
	if _, err := c.call("Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": x, "y": y,
	}); err != nil {
		t.Fatalf("mouseMoved: %v", err)
	}
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		if _, err := c.call("Input.dispatchMouseEvent", map[string]any{
			"type": typ, "x": x, "y": y, "button": "left", "clickCount": 1,
		}); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
	}
	time.Sleep(80 * time.Millisecond)
}

// centerOfSelector 返回匹配元素中心点坐标（含可见性检查）。
func (c *cdpConn) centerOfSelector(t *testing.T, sel string) (float64, float64) {
	t.Helper()
	v, err := c.eval(fmt.Sprintf(`(function(){
		const el = document.querySelector(%q);
		if (!el) return null;
		const r = el.getBoundingClientRect();
		if (r.width <= 0 || r.height <= 0) return null;
		return { x: r.left + r.width / 2, y: r.top + r.height / 2 };
	})()`, sel))
	if err != nil {
		t.Fatalf("centerOfSelector %s: %v", sel, err)
	}
	var pos struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if err := json.Unmarshal(v, &pos); err != nil || (pos.X == 0 && pos.Y == 0) {
		t.Fatalf("element %s not visible (raw=%s err=%v)", sel, string(v), err)
	}
	return pos.X, pos.Y
}

// TestHomepageEditDialogBrowserE2E 用真实无头浏览器验证评审指出的交互路径：
// 从站点列表浮层点编辑 → 弹层在列表之上（取消按钮可被命中）→ 焦点陷阱 →
// Esc 只关闭最上层（弹层）并关闭后恢复焦点 → 取消 → 保存生效；
// 同时验证 80 个汉字搜索被按 UTF-8 字节截断、服务端 400 时提示并清理筛选。
// 未找到浏览器时跳过。
func TestHomepageEditDialogBrowserE2E(t *testing.T) {
	bin, extraEnv := findHeadlessBrowser()
	if bin == "" {
		t.Skip("no headless browser available (set GITWEB_BROWSER to enable)")
	}

	r, _ := ownerTestServer(t, "")
	tpl, err := web.LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	r.SetHTMLTemplate(tpl)
	staticFS, err := fs.Sub(web.Static, "static")
	if err != nil {
		t.Fatalf("static fs: %v", err)
	}
	r.StaticFS("/static", http.FS(staticFS))
	ts := httptest.NewServer(r)
	defer ts.Close()

	// 先建一个站点（服务端需要），其 owner_token 由浏览器内的创建流程获取并存储。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	profileDir := t.TempDir()
	args := []string{
		"--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
		"--hide-scrollbars", "--window-size=1280,900",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-allow-origins=*",
		"--user-data-dir=" + profileDir,
		"about:blank",
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(append(os.Environ(), extraEnv...), "HOME="+profileDir)
	var logBuf strings.Builder
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("browser output:\n%s", logBuf.String())
		}
	}()

	// 等待 DevTools HTTP 端点就绪。
	var wsURL string
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("http://127.0.0.1:%d/json/new?about:blank", port), nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			var target struct {
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&target)
			resp.Body.Close()
			if target.WebSocketDebuggerURL != "" {
				wsURL = target.WebSocketDebuggerURL
				break
			}
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	if wsURL == "" {
		t.Skipf("headless browser did not expose DevTools endpoint; output:\n%s", logBuf.String())
	}

	ws, err := websocket.Dial(wsURL, "", "http://127.0.0.1/")
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer ws.Close()
	cdp := &cdpConn{ws: ws}
	if _, err := cdp.call("Runtime.enable", nil); err != nil {
		t.Fatalf("Runtime.enable: %v", err)
	}
	if _, err := cdp.call("Page.enable", nil); err != nil {
		t.Fatalf("Page.enable: %v", err)
	}
	if _, err := cdp.call("Page.navigate", map[string]any{"url": ts.URL + "/"}); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	cdp.waitFor(t, `document.readyState === 'complete' && !!document.getElementById('sites-entry-btn')`, "index loaded", 15*time.Second)

	// 通过真实创建接口准备站点并保存凭据到本浏览器 localStorage。
	setupExpr := `(async () => {
		const resp = await fetch('/api/sites', {
			method: 'POST',
			headers: {'Content-Type': 'application/json'},
			body: JSON.stringify({git_url: 'https://github.com/example/e2e.git', pathid: 'e2e', ref: 'main', hidden: false})
		});
		const data = await resp.json();
		if (!resp.ok || !data.owner_token) throw new Error('seed failed: ' + resp.status + ' ' + JSON.stringify(data));
		GitwebSiteManage.saveOwnerTokens(null, [data.owner_token]);
		GitwebSiteManage.loadOwnerTokens(null)[0] = data.owner_token;
		return data.pathid;
	})()`
	if v, err := cdp.eval(setupExpr); err != nil {
		t.Fatalf("seed site: %v", err)
	} else if strings.Trim(string(v), `"`) != "e2e" {
		t.Fatalf("seed site returned %s", string(v))
	}
	if _, err := cdp.call("Page.navigate", map[string]any{"url": ts.URL + "/"}); err != nil {
		t.Fatalf("reload: %v", err)
	}
	cdp.waitFor(t, `document.readyState === 'complete' && !!document.querySelector('#sites-list [data-manage="edit"]')`, "recent list manage entry", 15*time.Second)

	// 打开站点列表浮层，从浮层列表点编辑（复现层级遮挡场景）。
	if _, err := cdp.eval(`(function(){ document.getElementById('sites-entry-btn').click(); return true; })()`); err != nil {
		t.Fatalf("open overlay: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('sites-overlay').style.display !== 'none' && !!document.querySelector('#sites-panel-list [data-manage="edit"]')`, "overlay list manage entry", 10*time.Second)

	if _, err := cdp.eval(`(function(){
		window.__trigger = document.querySelector('#sites-panel-list [data-manage="edit"]');
		window.__trigger.click();
		return true;
	})()`); err != nil {
		t.Fatalf("click edit: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('site-edit-backdrop').hidden === false`, "edit dialog opened", 5*time.Second)

	if got := cdp.evalString(`document.activeElement && document.activeElement.id`); got != "site-edit-giturl" {
		t.Fatalf("initial focus = %q, want site-edit-giturl", got)
	}

	// 取消按钮必须真实可被命中（层级高于列表浮层）。
	cx, cy := cdp.centerOfSelector(t, "#site-edit-cancel")
	hitExpr := fmt.Sprintf(`(function(){
		const el = document.elementFromPoint(%f, %f);
		const btn = document.getElementById('site-edit-cancel');
		return !!(el && (el === btn || btn.contains(el)));
	})()`, cx, cy)
	if !cdp.evalBool(hitExpr) {
		t.Fatalf("cancel button is covered at (%v,%v); elementFromPoint=%s", cx, cy,
			cdp.evalString(`(function(){ const el=document.elementFromPoint(`+fmt.Sprintf("%f,%f", cx, cy)+`); return el ? (el.tagName + '#' + el.id + '.' + el.className) : 'null'; })()`))
	}

	// 焦点陷阱：Tab / Shift+Tab 只在弹层控件间循环，不逃到列表卡片。
	focusInDialog := `(function(){
		const a = document.activeElement;
		const d = document.querySelector('.site-edit-dialog');
		return !!(a && d && d.contains(a));
	})()`
	for i := 0; i < 6; i++ {
		if err := cdp.dispatchKey("Tab", false); err != nil {
			t.Fatalf("dispatch Tab: %v", err)
		}
		if !cdp.evalBool(focusInDialog) {
			t.Fatalf("Tab #%d escaped dialog; active=%s", i+1, cdp.evalString(`document.activeElement && (document.activeElement.id || document.activeElement.className)`))
		}
	}
	for i := 0; i < 3; i++ {
		if err := cdp.dispatchKey("Tab", true); err != nil {
			t.Fatalf("dispatch Shift+Tab: %v", err)
		}
		if !cdp.evalBool(focusInDialog) {
			t.Fatalf("Shift+Tab #%d escaped dialog; active=%s", i+1, cdp.evalString(`document.activeElement && (document.activeElement.id || document.activeElement.className)`))
		}
	}

	// Esc 只关闭最上层（弹层）：浮层保持打开，焦点回到触发按钮。
	if err := cdp.dispatchKey("Escape", false); err != nil {
		t.Fatalf("dispatch Escape: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('site-edit-backdrop').hidden === true`, "dialog closed by Escape", 5*time.Second)
	if !cdp.evalBool(`document.getElementById('sites-overlay').style.display !== 'none'`) {
		t.Fatal("Escape closed the underlying sites overlay instead of only the topmost dialog")
	}
	if !cdp.evalBool(`document.activeElement === window.__trigger`) {
		t.Fatal("focus was not restored to the edit trigger after Escape")
	}
	if err := cdp.dispatchKey("Escape", false); err != nil {
		t.Fatalf("dispatch Escape 2: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('sites-overlay').style.display === 'none'`, "overlay closed by Escape after dialog closed", 5*time.Second)

	// 取消：真实点击取消按钮，弹层关闭、浮层保持、焦点恢复、服务端未改动。
	// 等 open() 的 list 请求完成（重渲染）后再取新的触发按钮，避免点到将被替换的旧节点。
	if _, err := cdp.eval(`(function(){
		if (!window.__fetchWrapped) {
			window.__fetchWrapped = true;
			const orig = window.fetch.bind(window);
			window.__realFetch = orig;
			window.fetch = function(url, init) {
				const p = orig(url, init);
				if (typeof url === 'string' && url.indexOf('/api/sites?limit=') === 0) {
					p.then(function(){ window.__listDone = (window.__listDone || 0) + 1; }, function(){});
				}
				return p;
			};
		}
		window.__listDone = 0;
		document.getElementById('sites-entry-btn').click();
		return true;
	})()`); err != nil {
		t.Fatalf("reopen overlay: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('sites-overlay').style.display !== 'none' && (window.__listDone || 0) >= 1 && !!document.querySelector('#sites-panel-list [data-manage="edit"]')`, "overlay reopened", 10*time.Second)
	time.Sleep(100 * time.Millisecond)
	if _, err := cdp.eval(`(function(){
		window.__trigger2 = document.querySelector('#sites-panel-list [data-manage="edit"]');
		window.__trigger2.click();
		return true;
	})()`); err != nil {
		t.Fatalf("click edit 2: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('site-edit-backdrop').hidden === false`, "edit dialog reopened", 5*time.Second)
	// 修改输入但不保存，取消后服务端应保持原值。
	if _, err := cdp.eval(`(function(){
		document.getElementById('site-edit-ref').value = 'cancelled-branch';
		return true;
	})()`); err != nil {
		t.Fatalf("set ref: %v", err)
	}
	ccx, ccy := cdp.centerOfSelector(t, "#site-edit-cancel")
	cdp.clickAt(t, ccx, ccy)
	cdp.waitFor(t, `document.getElementById('site-edit-backdrop').hidden === true`, "dialog closed by cancel click", 5*time.Second)
	if !cdp.evalBool(`document.activeElement === window.__trigger2`) {
		t.Fatalf("focus was not restored to the edit trigger after cancel; active=%s triggerConnected=%s",
			cdp.evalString(`(function(){ const a=document.activeElement; return a ? (a.tagName + '#' + a.id + '.' + a.className + ' pid=' + a.getAttribute('data-pathid')) : 'none'; })()`),
			cdp.evalString(`String(!!window.__trigger2 && window.__trigger2.isConnected)`))
	}
	if !cdp.evalBool(`document.getElementById('sites-overlay').style.display !== 'none'`) {
		t.Fatal("cancel click closed the underlying overlay")
	}
	refAfterCancel := cdp.evalString(`fetch('/api/sites?mine=1', {headers: {'X-Gitweb-Owner-Token': GitwebSiteManage.loadOwnerTokens(null)[0]}}).then(r => r.json()).then(d => d.sites[0].ref)`)
	if refAfterCancel != "main" {
		t.Fatalf("ref after cancel = %q, want main (cancel must not save)", refAfterCancel)
	}

	// 保存：修改表单后真实点击保存按钮，服务端生效、弹层关闭、焦点回到同站点编辑入口。
	if _, err := cdp.eval(`(function(){
		document.querySelector('#sites-panel-list [data-manage="edit"]').click();
		return true;
	})()`); err != nil {
		t.Fatalf("click edit 3: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('site-edit-backdrop').hidden === false`, "edit dialog for save", 5*time.Second)
	if _, err := cdp.eval(`(function(){
		document.getElementById('site-edit-ref').value = 'e2e-dev';
		document.getElementById('site-edit-public').checked = true;
		return true;
	})()`); err != nil {
		t.Fatalf("set form: %v", err)
	}
	sx, sy := cdp.centerOfSelector(t, `#site-edit-form button[type="submit"]`)
	cdp.clickAt(t, sx, sy)
	cdp.waitFor(t, `document.getElementById('site-edit-backdrop').hidden === true`, "dialog closed by save", 5*time.Second)
	cdp.waitFor(t, `fetch('/api/sites?mine=1', {headers: {'X-Gitweb-Owner-Token': GitwebSiteManage.loadOwnerTokens(null)[0]}}).then(r => r.json()).then(d => d.sites[0].ref === 'e2e-dev')`, "PATCH persisted on server", 10*time.Second)
	cdp.waitFor(t, `document.activeElement && document.activeElement.getAttribute('data-manage') === 'edit' && document.activeElement.getAttribute('data-pathid') === 'e2e'`, "focus restored to edit trigger after save", 10*time.Second)

	// 搜索：输入 80 个汉字（240 字节）应被按 200 字节截断，且不触发 400。
	if _, err := cdp.eval(`(function(){
		const inp = document.getElementById('sites-filter');
		inp.value = '汉字'.repeat(80);
		inp.dispatchEvent(new Event('input', {bubbles: true}));
		return true;
	})()`); err != nil {
		t.Fatalf("input long search: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	inBytesExpr := `(function(){
		const inp = document.getElementById('sites-filter');
		const q = inp.value || '';
		return GitwebSiteManage.utf8Bytes(q);
	})()`
	v, err := cdp.eval(inBytesExpr)
	if err != nil {
		t.Fatalf("measure search bytes: %v", err)
	}
	if string(v) != "198" {
		t.Fatalf("search input utf8 bytes = %s, want 198 (truncated from 240)", string(v))
	}
	if cdp.evalBool(`document.getElementById('sites-overlay').style.display === 'none'`) {
		t.Fatal("overlay closed unexpectedly during search")
	}

	// 服务端 400 时：提示并清理失效筛选（模拟一次被拒的搜索请求）。
	if _, err := cdp.eval(`(function(){
		window.__origFetch = window.fetch;
		let once = true;
		window.fetch = function(url, init) {
			if (once && typeof url === 'string' && url.indexOf('/api/sites?') === 0 && url.indexOf('q=') >= 0) {
				once = false;
				return Promise.resolve(new Response(JSON.stringify({error: 'q is too long'}), {status: 400, headers: {'Content-Type': 'application/json'}}));
			}
			return window.__origFetch.apply(this, arguments);
		};
		const inp = document.getElementById('sites-filter');
		inp.value = '触发400';
		inp.dispatchEvent(new Event('input', {bubbles: true}));
		return true;
	})()`); err != nil {
		t.Fatalf("simulate 400: %v", err)
	}
	cdp.waitFor(t, `document.getElementById('sites-filter').value === ''`, "invalid search filter cleared after 400", 5*time.Second)
	cdp.waitFor(t, `!!document.querySelector('.toast-error .toast-text')`, "error toast shown after 400", 5*time.Second)
	if _, err := cdp.eval(`(function(){ window.fetch = window.__origFetch || window.__realFetch || window.fetch; return true; })()`); err != nil {
		t.Fatalf("restore fetch: %v", err)
	}
}
