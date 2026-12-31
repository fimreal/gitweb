const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const code = fs.readFileSync(__dirname + '/viewer-navigation.js', 'utf8') + '\nthis.nav = GitViewerNavigation;';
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
