package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSiteManageModuleBehavior 通过 Node.js 直接运行生产脚本 web/static/js/site-manage.js，
// 对接真实 httptest.Server，验证：
//  1. 搜索词按 UTF-8 字节限制（200 字节），80 个汉字被安全截断且不拆字；
//  2. 凭据存储上限不会静默丢弃仍拥有可管理站点的凭据，孤儿凭据才会被清理；
//  3. 编辑弹层从列表打开→焦点陷阱→Esc/取消→焦点恢复，以及保存 PATCH 带凭据请求头并生效；
//  4. 过期/非法输入的错误分支与弹层开关行为。
func TestSiteManageModuleBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	r, _ := ownerTestServer(t, "")
	body := `{"git_url":"https://github.com/example/mod.git","pathid":"mod","ref":"main","hidden":false}`
	code, resp := postSite(t, r, body, nil)
	if code != http.StatusCreated {
		t.Fatalf("seed site: status %d body %v", code, resp)
	}
	token, _ := resp["owner_token"].(string)
	if token == "" {
		t.Fatalf("seed site missing owner_token: %v", resp)
	}
	ts := httptest.NewServer(r)
	defer ts.Close()

	modJSPath, err := filepath.Abs(filepath.Join("..", "..", "web", "static", "js", "site-manage.js"))
	if err != nil {
		t.Fatalf("abs site-manage.js: %v", err)
	}

	script := `
const assert = require('node:assert/strict');
const SM = require(process.env.MOD_JS);

const BASE = process.env.BASE_URL;
const TOKEN = process.env.OWNER_TOKEN;

// ---------- 1. UTF-8 字节限制 ----------
{
  const zh = '汉字'.repeat(80); // 80 个汉字 = 240 字节
  assert.equal(SM.utf8Bytes('abc'), 3);
  assert.equal(SM.utf8Bytes('汉字'), 6);
  assert.equal(SM.utf8Bytes('😀'), 4);
  assert.equal(SM.truncateToUtf8Bytes('abc', 200), 'abc');
  assert.equal(SM.truncateToUtf8Bytes('a'.repeat(300), 200).length, 200);
  const cut = SM.truncateToUtf8Bytes(zh, SM.SEARCH_MAX_BYTES);
  assert.ok(SM.utf8Bytes(cut) <= 200, 'truncated query must be <= 200 bytes');
  assert.equal(SM.utf8Bytes(cut), 198);
  assert.equal(cut.length, 66);
  assert.ok(!cut.includes('\uFFFD'), 'must not split multi-byte chars');
}

// ---------- 2. 凭据存储与 UI 偏好 ----------
function makeStorage(initial) {
  const data = Object.assign({}, initial || {});
  return {
    getItem(k) { return Object.prototype.hasOwnProperty.call(data, k) ? data[k] : null; },
    setItem(k, v) { data[k] = String(v); },
    removeItem(k) { delete data[k]; },
    dump() { return data; }
  };
}
{
  const st = makeStorage();
  const t = n => 'tok_' + String(n).padStart(6, '0') + '_abcdefghijklmnopqrstuvwxyz0123456789'.slice(0, 12);
  // 20 个旧凭据：最旧的一个仍有可管理站点（active），其余为不活跃旧凭据；
  // 再加新凭据使总数超过旧上限 20，但未超过新上限 100，且活跃凭据绝不能静默丢弃。
  const tokens = [];
  for (let i = 0; i < 20; i++) tokens.push(t(i));
  SM.saveOwnerTokens(st, tokens);
  assert.equal(SM.loadOwnerTokens(st).length, 20);
  SM.rememberOwnerToken(st, t(99), [t(0)]);
  const after = SM.loadOwnerTokens(st);
  assert.ok(after.includes(t(0)), 'oldest still-active token must be kept');
  assert.ok(after.includes(t(99)), 'new token must be kept');
  assert.equal(after[0], t(99), 'new token is first');

  // 达到硬上限 100 时，只淘汰不活跃的旧凭据，保留活跃凭据。
  const atCap = [];
  for (let i = 0; i < SM.MAX_OWNER_TOKENS; i++) atCap.push(t(i + 100));
  SM.saveOwnerTokens(st, atCap);
  // 让最后（最旧）的凭据成为活跃项，新增一项超过上限。
  const activeOldest = atCap[atCap.length - 1];
  SM.rememberOwnerToken(st, t(999), [activeOldest, t(999)]);
  const capped = SM.loadOwnerTokens(st);
  assert.equal(capped.length, SM.MAX_OWNER_TOKENS);
  assert.ok(capped.includes(activeOldest), 'active oldest token survives cap eviction');
  assert.ok(capped.includes(t(999)), 'new token survives cap eviction');

  // 孤儿凭据（服务端确认名下无站点）可被清理。
  SM.pruneOwnerTokens(st, [t(999)]);
  assert.ok(!SM.loadOwnerTokens(st).includes(t(999)), 'orphan token pruned');
  assert.ok(SM.loadOwnerTokens(st).includes(activeOldest), 'active token not pruned');

  // UI 偏好：恢复时 80 个汉字按 200 字节截断，页码/开关做类型校验。
  const st2 = makeStorage({
    gitweb_index_ui: JSON.stringify({ overlayOpen: true, page: 3, q: '汉字'.repeat(80) })
  });
  const prefs = SM.loadUIPrefs(st2);
  assert.equal(prefs.overlayOpen, true);
  assert.equal(prefs.page, 3);
  assert.ok(SM.utf8Bytes(prefs.q) <= 200);
  assert.equal(SM.utf8Bytes(prefs.q), 198);
  SM.saveUIPrefs(st2, { q: '汉字'.repeat(80) });
  const saved = JSON.parse(st2.getItem('gitweb_index_ui'));
  assert.ok(SM.utf8Bytes(saved.q) <= 200);
  const bad = makeStorage({ gitweb_index_ui: '{"overlayOpen":"yes","page":-5,"q":42}' });
  assert.deepEqual(SM.loadUIPrefs(bad), { overlayOpen: false, page: 0, q: '' });
}

// ---------- 3. 编辑弹层交互（真实 server） ----------
function makeEl(tag) {
  return {
    tag,
    hidden: false,
    value: '',
    checked: false,
    focused: false,
    focus() { activeElement = this; this.focused = true; },
    querySelectorAll() { return []; }
  };
}
let activeElement = null;
const trigger = makeEl('button');
const elements = {
  backdrop: makeEl('div'),
  dialog: makeEl('div'),
  pathIDInput: makeEl('input'),
  gitUrlInput: makeEl('input'),
  refInput: makeEl('input'),
  publicCheckbox: makeEl('input'),
  cancelBtn: makeEl('button'),
  submitBtn: makeEl('button')
};
elements.backdrop.hidden = true;
const focusables = [elements.gitUrlInput, elements.refInput, elements.publicCheckbox, elements.cancelBtn, elements.submitBtn];
elements.dialog.querySelectorAll = () => focusables;

const toasts = { error: [], success: [] };
const calls = [];
const events = { saved: [], expired: [] };
let entry = {
  pathid: 'mod',
  token: TOKEN,
  git_url: 'https://github.com/example/mod',
  ref: 'main',
  hidden: false,
  editable: true
};
const controller = SM.createEditDialogController({
  elements,
  getSite: pid => (pid === entry.pathid ? entry : null),
  getLang: () => 'en',
  fetch: (url, init) => {
    calls.push({ url, init });
    return fetch(BASE + url, init);
  },
  toast: { error: m => toasts.error.push(m), success: m => toasts.success.push(m) },
  getOwnerToken: e => e.token,
  activeElement: () => activeElement,
  onSaved: async (pid, patch) => { events.saved.push({ pid, patch }); Object.assign(entry, patch); },
  onExpired: pid => events.expired.push(pid)
});

function key(k, shift) {
  return { key: k, shiftKey: !!shift, prevented: false, stopped: false,
    preventDefault() { this.prevented = true; },
    stopPropagation() { this.stopped = true; } };
}

(async () => {
  // 3.1 从列表卡片打开：弹层可见、焦点进入对话框首个输入框
  const opened = controller.open(entry, trigger);
  assert.equal(opened, true);
  assert.equal(controller.isOpen(), true);
  assert.equal(elements.backdrop.hidden, false);
  assert.equal(elements.pathIDInput.value, 'mod');
  assert.equal(elements.gitUrlInput.value, 'https://github.com/example/mod');
  assert.equal(elements.gitUrlInput, activeElement);

  // 3.2 焦点陷阱：Tab 只在对话框内循环，Shift+Tab 反向环绕，绝不逃到列表按钮
  let ev = key('Tab', false);
  assert.equal(controller.handleKeydown(ev), true);
  assert.equal(ev.prevented, true);
  assert.equal(activeElement, elements.refInput);
  ev = key('Tab', true);
  controller.handleKeydown(ev);
  assert.equal(activeElement, elements.gitUrlInput);
  ev = key('Tab', true);
  controller.handleKeydown(ev);
  assert.equal(activeElement, elements.submitBtn, 'shift+Tab from first wraps to last');
  ev = key('Tab', false);
  controller.handleKeydown(ev);
  assert.equal(activeElement, elements.gitUrlInput, 'Tab from last wraps to first');
  assert.ok(focusables.includes(activeElement), 'focus stays inside dialog');
  assert.notEqual(activeElement, trigger);

  // 3.3 Esc 只关闭弹层并恢复焦点到触发按钮，不发送请求
  const beforeCalls = calls.length;
  ev = key('Escape', false);
  assert.equal(controller.handleKeydown(ev), true);
  assert.equal(ev.prevented, true);
  assert.equal(ev.stopped, true);
  assert.equal(controller.isOpen(), false);
  assert.equal(elements.backdrop.hidden, true);
  assert.equal(activeElement, trigger, 'focus restored to trigger after Escape');
  assert.equal(calls.length, beforeCalls);

  // 3.4 取消：关闭并恢复焦点
  controller.open(entry, trigger);
  assert.equal(activeElement, elements.gitUrlInput);
  controller.cancel();
  assert.equal(controller.isOpen(), false);
  assert.equal(activeElement, trigger, 'focus restored to trigger after cancel');

  // 3.5 保存：改值提交 PATCH，带 X-Gitweb-Owner-Token，服务端生效
  controller.open(entry, trigger);
  elements.gitUrlInput.value = 'https://github.com/example/mod2';
  elements.refInput.value = 'dev';
  elements.publicCheckbox.checked = false;
  await controller.submit();
  assert.equal(controller.isOpen(), false);
  assert.equal(activeElement, trigger, 'focus restored to trigger after save');
  assert.equal(toasts.success.length, 1);
  const patchCall = calls[calls.length - 1];
  assert.equal(patchCall.init.method, 'PATCH');
  assert.equal(patchCall.init.headers['X-Gitweb-Owner-Token'], TOKEN);
  assert.equal(events.saved.length, 1);
  assert.equal(events.saved[0].patch.ref, 'dev');
  assert.equal(events.saved[0].patch.hidden, true);

  const mine = await fetch(BASE + '/api/sites?mine=1', { headers: { 'X-Gitweb-Owner-Token': TOKEN } }).then(r => r.json());
  assert.equal(mine.sites.length, 1);
  assert.equal(mine.sites[0].ref, 'dev');
  assert.equal(mine.sites[0].hidden, true);
  assert.equal(mine.sites[0].git_url, 'https://github.com/example/mod2');

  // 3.6 非法输入（ref 含 HTML）：保持弹层打开并提示错误
  controller.open(entry, trigger);
  elements.refInput.value = '<img src=x>';
  const errBefore = toasts.error.length;
  await controller.submit();
  assert.equal(controller.isOpen(), true, 'invalid input keeps dialog open');
  assert.equal(toasts.error.length, errBefore + 1);
  assert.match(toasts.error[toasts.error.length - 1], /invalid ref/i);
  controller.cancel();

  // 3.7 无权限/凭据错误：关闭弹层并提示
  entry.token = 'wrong-token-wrong-token-wrong-token-wrong-wrong';
  controller.open(entry, trigger);
  elements.refInput.value = 'main';
  await controller.submit();
  assert.equal(controller.isOpen(), false);
  assert.match(toasts.error[toasts.error.length - 1], /creator/i);
  entry.token = TOKEN;

  // 3.8 已过期站点不允许打开编辑弹层
  const expired = Object.assign({}, entry, { editable: false });
  const expiredOpen = controller.open(expired, trigger);
  assert.equal(expiredOpen, false);
  assert.equal(controller.isOpen(), false);
  assert.equal(events.expired.length, 1);
  assert.match(toasts.error[toasts.error.length - 1], /12h/);

  console.log('ALL_SITE_MANAGE_SCENARIOS_PASSED');
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(cmd.Environ(),
		"MOD_JS="+modJSPath,
		"BASE_URL="+ts.URL,
		"OWNER_TOKEN="+token,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("site-manage behavior test failed: %v\noutput:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "ALL_SITE_MANAGE_SCENARIOS_PASSED") {
		t.Fatalf("unexpected node output:\n%s", out.String())
	}
}
