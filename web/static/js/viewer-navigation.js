/* URL helpers for the repository viewer. No upstream requests originate here. */
const GitViewerNavigation = (() => {
    const encodePath = path => path.split('/').map(encodeURIComponent).join('/');
    const validRef = ref => /^[a-zA-Z0-9._/-]{1,200}$/.test(ref) && !ref.includes('..') &&
        !ref.endsWith('.lock') && ref.split('/').every(part => part && !part.startsWith('.') && !part.endsWith('.'));
    const validSegment = part => part !== '.' && part !== '..' && !/[\/\\\u0000-\u001f\u007f]/.test(part);

    function read(url, root, defaultRef) {
        const ref = (url.searchParams.get('ref') || '').trim();
        let path = null;
        if (url.pathname.startsWith(root)) {
            try {
                // The server also decodes the path once. Encoded separators are equivalent to slashes.
                const decoded = decodeURIComponent(url.pathname.slice(root.length));
                if (!decoded || decoded.replace(/\/$/, '').split('/').every(part => part && validSegment(part))) path = decoded;
            } catch (_) { /* malformed URL */ }
        }
        return { path, ref: validRef(ref) ? ref : defaultRef, hash: url.hash, explicit: url.searchParams.get('view') === '1' };
    }

    function pageURL(base, root, target, defaultRef) {
        const url = new URL(base);
        url.pathname = root + encodePath(target.path);
        const previousRef = url.searchParams.get('ref');
        if (target.ref !== defaultRef || previousRef !== null) {
            if (previousRef !== target.ref) url.searchParams.set('ref', target.ref);
        }
        if (target.path || target.explicit) url.searchParams.set('view', '1');
        else url.searchParams.delete('view');
        // A README may set link query parameters but never replace the view mode or ref.
        if (target.query) {
            for (const key of new Set(target.query.keys())) {
                if (['ref', 'view', 'raw', 'embed', 'preview', 'page', 'per_page'].includes(key)) continue;
                url.searchParams.delete(key);
                for (const value of target.query.getAll(key)) url.searchParams.append(key, value);
            }
        }
        url.hash = target.hash || '';
        return url;
    }

    function relativePath(encoded, file) {
        const segments = encoded.startsWith('/') ? [] : file.split('/').slice(0, -1);
        for (const value of encoded.split('/')) {
            const part = decodeURIComponent(value);
            if (!part || part === '.') continue;
            if (part === '..') {
                if (!segments.length) return null;
                segments.pop();
            } else if (validSegment(part)) segments.push(part);
            else return null;
        }
        return segments.join('/') + (segments.length && /(?:\/|\/(?:\.|\.\.))$/.test(encoded) ? '/' : '');
    }

    function forgeTarget(url, repo, provider, knownRefs) {
        // Permit an HTTPS upgrade of the configured HTTP repository, but not a downgrade.
        if (url.host !== repo.host || (url.protocol !== repo.protocol && url.protocol !== 'https:')) return null;
        const repoPath = decodeURIComponent(repo.pathname).replace(/\/+$/, '').replace(/\.git$/, '');
        const pathname = url.pathname.replace(/\/+$/, '');
        const parts = pathname.split('/');
        const root = repoPath.split('/');
        const prefix = parts.slice(0, root.length).map(decodeURIComponent).join('/');
        const identity = provider === 'github' ? p => p.toLowerCase() : p => p;
        if (identity(prefix.replace(/\.git$/, '')) !== identity(repoPath)) return null;
        if (parts.length === root.length) return { path: '' };
        if (prefix.endsWith('.git')) return null;
        let tail = parts.slice(root.length);
        let kind;
        if (provider === 'gitea') {
            if (!['src', 'raw'].includes(tail[0]) || !['branch', 'tag', 'commit'].includes(tail[1])) return null;
            kind = tail[0] === 'raw' ? 'raw' : 'src';
            tail = tail.slice(2);
        } else {
            if (provider === 'gitlab') {
                if (tail[0] !== '-') return null;
                tail = tail.slice(1);
            }
            kind = tail.shift();
            if (!['blob', 'tree', 'raw'].includes(kind)) return null;
        }
        tail = tail.map(decodeURIComponent);
        const joined = tail.join('/');
        // Prefer the longest known ref over interpreting its remaining segments as a filename.
        const known = [...knownRefs].filter(validRef).sort((a, b) => b.length - a.length)
            .find(ref => joined === ref || joined.startsWith(ref + '/'));
        const ref = known || tail[0];
        if (!validRef(ref)) return null;
        const path = joined.slice(ref.length).replace(/^\//, '');
        if (!path.split('/').every(validSegment)) return null;
        return { ref, path: kind === 'tree' && path ? path + '/' : path };
    }

    function resolveLink(href, { file, ref, repoURL, provider, knownRefs }) {
        if (!href || !(href = href.trim()) || /[\\\u0000-\u001f\u007f]/.test(href)) return null;
        try {
            if (!/^[a-z][a-z\d+.-]*:|^\/\//i.test(href)) {
                const pathEnd = href.search(/[?#]/);
                const encoded = pathEnd < 0 ? href : href.slice(0, pathEnd);
                const path = encoded ? relativePath(encoded, file) : file;
                if (path === null) return null;
                const parsed = new URL((pathEnd < 0 ? '' : href.slice(pathEnd)) || '.', 'https://repo.invalid/');
                return { path, ref, hash: parsed.hash, query: parsed.searchParams };
            }
            const repo = new URL(repoURL);
            const url = new URL(href, repo);
            if (url.protocol === 'mailto:') return { external: url.href };
            if (!['https:', 'http:'].includes(url.protocol) || url.username || url.password) return null;
            const target = forgeTarget(url, repo, provider, knownRefs);
            return target ? { path: target.path, ref: target.ref || ref, hash: url.hash, query: url.searchParams } : { external: url.href };
        } catch (_) {
            return null;
        }
    }

    // Try the rendered ID first, then Unicode, punctuation-stripped forge slugs
    // from heading text. Duplicate heading slugs use the usual -1, -2 suffixes.
    function findAnchor(root, hash) {
        if (!hash) return null;
        let id;
        try { id = decodeURIComponent(hash.slice(1)); } catch (_) { return null; }
        const headings = root.querySelectorAll('h1,h2,h3,h4,h5,h6');
        const exact = Array.from(headings).find(heading => heading.id === id);
        if (exact) return exact;
        const used = new Set();
        for (const heading of headings) {
            const base = heading.textContent.trim().toLowerCase().replace(/[^\p{L}\p{N}\p{M}\s_-]/gu, '').replace(/\s/g, '-');
            if (!base) continue;
            let slug = base;
            for (let suffix = 1; used.has(slug); suffix++) slug = base + '-' + suffix;
            if (slug === id) return heading;
            used.add(slug);
        }
        return null;
    }

    return { encodePath, validRef, read, pageURL, resolveLink, findAnchor };
})();
