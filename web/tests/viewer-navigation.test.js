const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const code = fs.readFileSync(__dirname + '/../static/js/viewer-navigation.js', 'utf8') + '\nthis.nav = GitViewerNavigation;';
const context = { URL, decodeURIComponent, encodeURIComponent };
vm.runInNewContext(code, context);
const nav = context.nav;

test('deep paths round-trip decoded segments, query ref, and anchor', () => {
    const target = nav.read(new URL('https://viewer.test/demo/docs/a%20b.md?ref=feature/x&view=1#heading'), '/demo/', 'main');
    assert.equal(target.path, 'docs/a b.md');
    assert.equal(target.ref, 'feature/x');
    assert.equal(nav.pageURL('https://viewer.test/demo/?ref=feature/x', '/demo/', target, 'main').href,
        'https://viewer.test/demo/docs/a%20b.md?ref=feature%2Fx&view=1#heading');
});

test('relative markdown links resolve and reject repository-root traversal', () => {
    assert.equal(nav.resolveLink('../asset%20one.png', { file: 'docs/guide.md', ref: 'main', repoURL: 'https://host/o/r', provider: 'gitea', knownRefs: ['main'] }).path, 'asset one.png');
    assert.equal(nav.resolveLink('../../../../escape', { file: 'docs/guide.md', ref: 'main', repoURL: 'https://host/o/r', provider: 'gitea', knownRefs: ['main'] }), null);
});

test('forge links honor longest ref and external protocols remain inert', () => {
    const opts = { file: 'README.md', ref: 'main', repoURL: 'https://host/o/r', provider: 'gitea', knownRefs: ['release/v1'] };
    assert.deepEqual(JSON.parse(JSON.stringify(nav.resolveLink('https://host/o/r/src/branch/release/v1/docs/a.md', opts))), { path: 'docs/a.md', ref: 'release/v1', hash: '', query: {} });
    assert.equal(nav.resolveLink('javascript:alert(1)', opts), null);
    assert.equal(nav.resolveLink('https://evil.test/o/r/src/branch/main/a', opts).external, 'https://evil.test/o/r/src/branch/main/a');
});

test('findAnchor locates literal IDs or forge-style Unicode and numbered anchors', () => {
    const heading = { id: '1-', textContent: '1. 中文！' };
    const other = { id: 'heading', textContent: '使用说明' };
    const duplicate = { id: 'heading-1', textContent: '使用说明' };
    const root = { querySelectorAll: () => [heading, other, duplicate] };
    assert.equal(nav.findAnchor(root, '#1-'), heading);
    assert.equal(nav.findAnchor(root, '#1-' + encodeURIComponent('中文')), heading);
    assert.equal(nav.findAnchor(root, '#' + encodeURIComponent('使用说明') + '-1'), duplicate);
    assert.equal(nav.findAnchor(root, '#%E0%A4'), null);
    assert.equal(nav.findAnchor(root, '#['), null);
});

test('repository root and directory links are explicit deep links', () => {
    const opts = { file: 'docs/guide.md', ref: 'main', repoURL: 'https://host/o/r', provider: 'gitea', knownRefs: ['main'] };
    const target = nav.resolveLink('../', opts);
    assert.equal(target.path, '');
    assert.equal(nav.resolveLink('./', opts).path, 'docs/');
    const url = nav.pageURL('https://viewer.test/demo/docs/guide.md?view=1&theme=dark', '/demo/', { ...target, explicit: true }, 'main');
    assert.equal(url.href, 'https://viewer.test/demo/?view=1&theme=dark');
    assert.equal(nav.read(url, '/demo/', 'main').explicit, true);
    assert.equal(nav.read(new URL('https://viewer.test/demo/%ZZ?view=1'), '/demo/', 'main').path, null);
});

// Exercise the template's navigation controller with a minimal in-memory history.
// Content loading and DOM layout are out of scope for this test.
test('startup replaces once, clicks push once, and popstate/reload only restore', async () => {
    const template = fs.readFileSync(__dirname + '/../templates/viewer.html', 'utf8');
    const section = template.slice(template.indexOf('    function readViewerURL()'), template.indexOf('    function attachMarkdownLinks('));
    const entries = ['https://viewer.test/demo/?color=blue'];
    const location = { href: entries[0] };
    let index = 0;
    const history = {
        replaceState: (_, __, url) => { entries[index] = location.href = url; },
        pushState: (_, __, url) => { entries.splice(++index, entries.length, url); location.href = url; },
    };
    const treeLoads = [];
    const area = { replaceChildren: child => { area.message = child.textContent; } };
    const chip = {};
    const sandbox = { ...context, GitViewerNavigation: nav, location, history, treeLoads, document: {
        getElementById: id => id === 'branch-name' ? chip : area,
        querySelectorAll: () => [], createElement: () => ({}),
    } };
    vm.runInNewContext(`
        const viewerRoot = '/demo/', defaultRef = 'main', currentLang = 'en';
        let currentRef = 'main', currentPath = '', selectedDirectory = null;
        let treeReady, allFiles = [], navigationID = 0, fileLoadID = 0;
        const contentCache = { clear: () => {} };
        const clearReadingChrome = () => {}, renderFilteredTree = () => {};
        const loadFile = path => { currentPath = path; };
        const autoOpenDefault = () => 'README.md';
        async function loadFileTree() {
            treeLoads.push(currentRef);
            allFiles = (currentRef === 'main' ? ['README.md', 'docs/a b.md'] : ['branch.md']).map(path => ({ path }));
            return true;
        }
        ${section}
        this.restore = (startup = false) => {
            const target = readViewerURL();
            return navigateViewer(target, { autoDefault: startup && !target.explicit });
        };
        this.click = target => navigateViewer(target, { historyMode: 'push' });
        this.selection = () => selectedDirectory ?? currentPath;
    `, sandbox);
    area.querySelector = () => null;
    const pop = async delta => { location.href = entries[index += delta]; await sandbox.restore(); };
    await sandbox.restore(true);
    assert.equal(entries.length, 1);
    assert.match(location.href, /README\.md\?color=blue&view=1$/);
    await sandbox.click({ path: 'README.md', ref: 'main', hash: '#title' });
    await sandbox.click({ path: 'docs/a b.md', ref: 'main', hash: '#details' });
    assert.equal(entries.length, 3);
    await pop(-1);
    assert.equal(sandbox.selection(), 'README.md');
    assert.match(location.href, /#title$/);
    await pop(1);
    const fileURL = location.href;
    await sandbox.restore(true);
    assert.equal(location.href, fileURL);
    assert.equal(sandbox.selection(), 'docs/a b.md');
    assert.equal(entries.length, 3);
    await sandbox.click({ path: 'docs/', ref: 'main' });
    await sandbox.restore(true);
    assert.equal(sandbox.selection(), 'docs');
    await sandbox.click({ path: 'branch.md', ref: 'other' });
    assert.equal(chip.textContent, 'other');
    assert.equal(sandbox.selection(), 'branch.md');
    await pop(-1);
    assert.equal(sandbox.selection(), 'docs');
    assert.deepEqual(treeLoads, ['main', 'other', 'main']);
    await sandbox.click({ path: 'unknown.md', ref: 'main' });
    assert.equal(area.message, 'File or folder not found');
});
