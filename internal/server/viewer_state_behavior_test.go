package server

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"github.com/fimreal/gitweb/web"
)

// TestViewerUIPrefsPerRepoBehavior 从生产模板 web/templates/viewer.html 抽出真实的
// UI 偏好存储函数，在 Node 中验证：
//  1. 清空存储后 A 仓库最小化再展开（minimized:false），首次打开 B 仓库不会自动展开；
//     A 与 B 的偏好互不影响，同一 pathID 换绑仓库指纹后也不串；
//  2. 旧全局键 gitweb_tree_start_expanded 只被第一个打开的站点+仓库迁移一次并立即删除，
//     之后首次打开其它仓库不会继承自动展开；已有新键时不覆盖新键；
//  3. 损坏/越界存储值退回默认值。
func TestViewerUIPrefsPerRepoBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	tplBytes, err := web.Templates.ReadFile("templates/viewer.html")
	if err != nil {
		t.Fatalf("read viewer.html: %v", err)
	}
	tpl := string(tplBytes)
	start := strings.Index(tpl, "function repoKeyFor(url) {")
	end := strings.Index(tpl, "function ownerTokenForSite() {")
	if start < 0 || end <= start {
		t.Fatalf("cannot locate viewer storage helpers (start=%d end=%d)", start, end)
	}
	src := tpl[start:end]
	// 生产代码里还有 POS_KEY/loadPos 片段在下方，这里只抽 UI 偏好部分。
	if stop := strings.Index(src, "const POS_KEY"); stop >= 0 {
		src = src[:stop]
	}

	script := `
const assert = require('node:assert/strict');

function makeStorage() {
  const data = {};
  return {
    getItem(k) { return Object.prototype.hasOwnProperty.call(data, k) ? data[k] : null; },
    setItem(k, v) { data[k] = String(v); },
    removeItem(k) { delete data[k]; },
    keys() { return Object.keys(data); }
  };
}

function makeStore(pathID, gitURL, localStorage) {
` + src + `
  return { loadViewerUI, saveViewerUI, VIEWER_UI_KEY, VIEWER_REPO_KEY };
}

// startsExpanded 对应启动逻辑：const startExpanded = savedUIStart.minimized === false;
const startsExpanded = ui => ui.minimized === false;

// ---------- 1. 清空存储后 A 最小化再展开，首次打开 B 不自动展开 ----------
{
  const st = makeStorage();
  const A = makeStore('repoA', 'https://github.com/example/repoA.git', st);
  const B = makeStore('repoB', 'https://github.com/example/repoB.git', st);

  assert.deepEqual(A.loadViewerUI(), { tab: 'files', minimized: null });
  assert.equal(startsExpanded(A.loadViewerUI()), false);
  A.saveViewerUI({ minimized: true });
  assert.equal(JSON.parse(st.getItem(A.VIEWER_UI_KEY)).minimized, true);

  // 再展开（最小化按钮切换）→ 只写 A 自己的键。
  A.saveViewerUI({ minimized: false });
  assert.equal(A.loadViewerUI().minimized, false);
  assert.deepEqual(B.loadViewerUI(), { tab: 'files', minimized: null });
  assert.equal(startsExpanded(B.loadViewerUI()), false, 'first open of B must not auto-expand from A');
  assert.equal(st.keys().some(k => k === 'gitweb_tree_start_expanded'), false);

  // 同一站点换绑仓库：仓库指纹不同，偏好隔离。
  const A2 = makeStore('repoA', 'https://github.com/example/other.git', st);
  assert.notEqual(A2.VIEWER_UI_KEY, A.VIEWER_UI_KEY);
  assert.deepEqual(A2.loadViewerUI(), { tab: 'files', minimized: null });
  assert.equal(startsExpanded(A2.loadViewerUI()), false);

  // 同仓库不同 pathID（不同站点）：也隔离。
  const AClone = makeStore('repoA2', 'https://github.com/example/repoA.git', st);
  assert.notEqual(AClone.VIEWER_UI_KEY, A.VIEWER_UI_KEY);
  assert.deepEqual(AClone.loadViewerUI(), { tab: 'files', minimized: null });

  // tab 偏好同样只作用于 A。
  A.saveViewerUI({ tab: 'toc' });
  assert.equal(A.loadViewerUI().tab, 'toc');
  assert.equal(B.loadViewerUI().tab, 'files');
}

// ---------- 2. 旧全局键只迁移一次并删除 ----------
{
  const st = makeStorage();
  st.setItem('gitweb_tree_start_expanded', '1');
  const A = makeStore('repoA', 'https://github.com/example/repoA.git', st);
  const B = makeStore('repoB', 'https://github.com/example/repoB.git', st);

  const aPref = A.loadViewerUI();
  assert.equal(aPref.minimized, false, 'legacy expanded=1 migrates to first opened repo');
  assert.equal(st.getItem('gitweb_tree_start_expanded'), null, 'legacy key removed');
  assert.ok(st.getItem(A.VIEWER_UI_KEY));

  const bPref = B.loadViewerUI();
  assert.equal(bPref.minimized, null, 'B must not inherit legacy global expansion');
  assert.equal(startsExpanded(bPref), false);
  assert.equal(st.getItem(B.VIEWER_UI_KEY), null);
}

// ---------- 3. 已存在新键时旧键只清理不覆盖 ----------
{
  const st = makeStorage();
  const A = makeStore('repoA', 'https://github.com/example/repoA.git', st);
  A.saveViewerUI({ tab: 'toc', minimized: true });
  st.setItem('gitweb_tree_start_expanded', '1');

  const aPref = A.loadViewerUI();
  assert.equal(aPref.tab, 'toc');
  assert.equal(aPref.minimized, true, 'existing per-repo pref must win over legacy key');
  assert.equal(st.getItem('gitweb_tree_start_expanded'), null);
  const B = makeStore('repoB', 'https://github.com/example/repoB.git', st);
  assert.equal(startsExpanded(B.loadViewerUI()), false);
  assert.equal(st.getItem('gitweb_tree_start_expanded'), null);
}

// ---------- 4. 旧键值为 0/非法或存储损坏时兜底 ----------
{
  const st = makeStorage();
  st.setItem('gitweb_tree_start_expanded', '0');
  const A = makeStore('repoA', 'https://github.com/example/repoA.git', st);
  assert.deepEqual(A.loadViewerUI(), { tab: 'files', minimized: null });
  assert.equal(st.getItem('gitweb_tree_start_expanded'), null);

  const bad = makeStorage();
  const B = makeStore('repoA', 'https://github.com/example/repoA.git', bad);
  bad.setItem(B.VIEWER_UI_KEY, '{not json');
  assert.deepEqual(B.loadViewerUI(), { tab: 'files', minimized: null });
  bad.setItem(B.VIEWER_UI_KEY, JSON.stringify({ tab: 'evil', minimized: 'yes' }));
  assert.deepEqual(B.loadViewerUI(), { tab: 'files', minimized: null });
  bad.setItem(B.VIEWER_UI_KEY, JSON.stringify({ tab: 'toc', minimized: false }));
  assert.deepEqual(B.loadViewerUI(), { tab: 'toc', minimized: false });
}

console.log('ALL_VIEWER_UI_PREF_SCENARIOS_PASSED');
`

	cmd := exec.Command(nodeBin, "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("viewer UI pref behavior test failed: %v\noutput:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "ALL_VIEWER_UI_PREF_SCENARIOS_PASSED") {
		t.Fatalf("unexpected node output:\n%s", out.String())
	}
}
