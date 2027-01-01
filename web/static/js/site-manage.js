// gitweb 首页记录管理模块：所有权凭据本地存储、UTF-8 字节长度校验与编辑弹层交互。
// 与 visibility.js 一样做成 UMD，便于 Node.js 直接运行生产脚本做行为测试；
// 弹层控制器以注入元素/回调的方式工作，不依赖真实 DOM 也能验证焦点陷阱与 Esc 层级。
(function (root, factory) {
    const api = factory();
    if (typeof module === 'object' && module.exports) {
        module.exports = api;
    }
    if (root) {
        root.GitwebSiteManage = api;
    }
})(typeof globalThis !== 'undefined' ? globalThis : this, function () {
    const OWNER_TOKENS_KEY = 'gitweb_owner_tokens';
    const SITE_TOKENS_KEY = 'gitweb_owner_site_tokens';
    const UI_PREFS_KEY = 'gitweb_index_ui';
    const OWNER_TOKEN_RE = /^[A-Za-z0-9_-]{22,128}$/;
    // 凭据上限放宽：只有已确认无任何站点的凭据才会被清理，
    // 仍在 12h 窗口内的记录不会因为创建数量多而被静默丢弃。
    const MAX_OWNER_TOKENS = 100;
    const MAX_SITE_TOKEN_ENTRIES = 200;
    const SEARCH_MAX_BYTES = 200; // 与服务端 GET /api/sites?q= 的 200 字节校验一致
    const PAGE_MAX = 10000;

    function storeOf(storage) {
        try {
            if (storage) return storage;
            if (typeof localStorage !== 'undefined') return localStorage;
        } catch (_) { /* Storage unavailable. */ }
        return null;
    }

    // ---------- UTF-8 字节长度：与 Go 的 len(q) 口径一致 ----------
    function utf8CharBytes(cp) {
        if (cp <= 0x7f) return 1;
        if (cp <= 0x7ff) return 2;
        if (cp <= 0xffff) return 3;
        return 4;
    }

    function utf8Bytes(str) {
        let n = 0;
        for (const ch of String(str == null ? '' : str)) {
            n += utf8CharBytes(ch.codePointAt(0));
        }
        return n;
    }

    function truncateToUtf8Bytes(str, maxBytes) {
        const s = String(str == null ? '' : str);
        if (!Number.isFinite(maxBytes) || maxBytes <= 0) return '';
        if (utf8Bytes(s) <= maxBytes) return s;
        let out = '';
        let n = 0;
        for (const ch of s) {
            const size = utf8CharBytes(ch.codePointAt(0));
            if (n + size > maxBytes) break;
            out += ch;
            n += size;
        }
        return out;
    }

    // ---------- 所有权凭据存储（仅本浏览器 origin） ----------
    function loadOwnerTokens(storage) {
        const store = storeOf(storage);
        if (!store) return [];
        try {
            const raw = JSON.parse(store.getItem(OWNER_TOKENS_KEY) || '[]');
            if (!Array.isArray(raw)) return [];
            const out = [];
            for (const t of raw) {
                if (typeof t === 'string' && OWNER_TOKEN_RE.test(t) && out.indexOf(t) === -1) out.push(t);
            }
            return out.slice(0, MAX_OWNER_TOKENS * 2);
        } catch (_) {
            return [];
        }
    }

    function saveOwnerTokens(storage, tokens) {
        const store = storeOf(storage);
        const clean = [];
        (tokens || []).forEach(t => {
            if (typeof t === 'string' && OWNER_TOKEN_RE.test(t) && clean.indexOf(t) === -1) clean.push(t);
        });
        const kept = clean.slice(0, MAX_OWNER_TOKENS);
        if (store) {
            try { store.setItem(OWNER_TOKENS_KEY, JSON.stringify(kept)); } catch (_) { /* Keep in-memory only. */ }
        }
        return kept;
    }

    // rememberOwnerToken 在超出上限时只淘汰「当前不拥有可管理站点」的旧凭据；
    // activeTokens 传入仍在 12h 窗口内/仍有站点归属的凭据，避免静默丢弃仍可管理的记录。
    function rememberOwnerToken(storage, token, activeTokens) {
        if (typeof token !== 'string' || !OWNER_TOKEN_RE.test(token)) return loadOwnerTokens(storage);
        const list = loadOwnerTokens(storage).filter(t => t !== token);
        list.unshift(token);
        if (list.length > MAX_OWNER_TOKENS) {
            const active = activeTokens instanceof Set
                ? activeTokens
                : new Set(Array.isArray(activeTokens) ? activeTokens : []);
            for (let i = list.length - 1; i >= 0 && list.length > MAX_OWNER_TOKENS; i--) {
                if (!active.has(list[i])) list.splice(i, 1);
            }
        }
        return saveOwnerTokens(storage, list);
    }

    // pruneOwnerTokens 只清理服务端已确认名下没有任何站点（含隐藏/过期）的孤儿凭据。
    function pruneOwnerTokens(storage, orphanTokens) {
        const drop = new Set(Array.isArray(orphanTokens) ? orphanTokens : []);
        if (drop.size === 0) return loadOwnerTokens(storage);
        const kept = loadOwnerTokens(storage).filter(t => !drop.has(t));
        return saveOwnerTokens(storage, kept);
    }

    function saveSiteTokens(storage, map) {
        const store = storeOf(storage);
        const clean = {};
        let count = 0;
        Object.keys(map || {}).forEach(pid => {
            const t = map[pid];
            if (count >= MAX_SITE_TOKEN_ENTRIES || pid.length > 64 || !OWNER_TOKEN_RE.test(t || '')) return;
            clean[pid] = t;
            count++;
        });
        if (store) {
            try { store.setItem(SITE_TOKENS_KEY, JSON.stringify(clean)); } catch (_) { /* ignore */ }
        }
        return clean;
    }

    function ownerTokenForPathid(storage, pathid) {
        const store = storeOf(storage);
        if (!store) return '';
        try {
            const map = JSON.parse(store.getItem(SITE_TOKENS_KEY) || 'null');
            if (!map || typeof map !== 'object' || Array.isArray(map)) return '';
            const t = map[pathid];
            return typeof t === 'string' && OWNER_TOKEN_RE.test(t) ? t : '';
        } catch (_) {
            return '';
        }
    }

    // ---------- 首页 UI 偏好（浮层开关/页码/搜索词） ----------
    function loadUIPrefs(storage) {
        const fallback = { overlayOpen: false, page: 0, q: '' };
        const store = storeOf(storage);
        if (!store) return fallback;
        try {
            const raw = JSON.parse(store.getItem(UI_PREFS_KEY) || 'null');
            if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return fallback;
            const page = Number.isInteger(raw.page) && raw.page >= 0 && raw.page <= PAGE_MAX ? raw.page : 0;
            const q = typeof raw.q === 'string' ? truncateToUtf8Bytes(raw.q, SEARCH_MAX_BYTES) : '';
            return { overlayOpen: raw.overlayOpen === true, page: page, q: q };
        } catch (_) {
            return fallback;
        }
    }

    function saveUIPrefs(storage, patch) {
        const cur = loadUIPrefs(storage);
        const next = Object.assign(cur, patch || {});
        const clean = {
            overlayOpen: next.overlayOpen === true,
            page: Number.isInteger(next.page) && next.page >= 0 && next.page <= PAGE_MAX ? next.page : 0,
            q: typeof next.q === 'string' ? truncateToUtf8Bytes(next.q, SEARCH_MAX_BYTES) : ''
        };
        const store = storeOf(storage);
        if (store) {
            try { store.setItem(UI_PREFS_KEY, JSON.stringify(clean)); } catch (_) { /* Keep defaults. */ }
        }
        return clean;
    }

    // ---------- 编辑弹层错误分类与文案 ----------
    function classifyOwnerError(status, data) {
        const code = data && typeof data === 'object' ? data.code : '';
        if (status === 410 || code === 'owner_window_expired') return { kind: 'expired' };
        if (status === 403 || code === 'owner_required' || code === 'owner_mismatch') return { kind: 'forbidden' };
        if (status === 400 || code === 'invalid_request') return { kind: 'invalid', detail: data && data.error };
        if (status === 404 || code === 'site_not_found') return { kind: 'missing' };
        return { kind: 'error', detail: data && data.error ? data.error : ('HTTP ' + status) };
    }

    function ownerErrorMessage(status, data, lang) {
        const zh = lang === 'zh';
        const info = classifyOwnerError(status, data);
        if (info.kind === 'expired') return zh ? '已超过 12 小时可修改时间窗口' : '12h edit/delete window has expired';
        if (info.kind === 'forbidden') return zh ? '只有创建者可以修改该站点' : 'Only the creator can modify this site';
        if (info.kind === 'invalid') return info.detail || (zh ? '输入不合法' : 'Invalid input');
        if (info.kind === 'missing') return zh ? '站点不存在' : 'Site not found';
        return info.detail || ('HTTP ' + status);
    }

    // ---------- 编辑弹层控制器 ----------
    // elements: { backdrop, dialog, pathIDInput, gitUrlInput, refInput, publicCheckbox, cancelBtn }
    // 职责：打开/关闭弹层、焦点陷阱、Esc 仅关闭最上层弹层、关闭后恢复焦点、提交 PATCH。
    function createEditDialogController(opts) {
        const el = opts.elements || {};
        const getSite = opts.getSite || (() => null);
        const getLang = opts.getLang || (() => 'en');
        const fetchFn = opts.fetch;
        const toast = opts.toast || { error() {}, success() {} };
        const onSaved = opts.onSaved || (() => {});
        const onExpired = opts.onExpired || (() => {});
        const getOwnerToken = opts.getOwnerToken || (entry => entry && entry.token);
        const getActiveElement = opts.activeElement || (() => null);

        let openState = false;
        let submitting = false;
        let restoreTarget = null;

        function isOpen() { return openState; }

        function focusEl(node) {
            if (node && typeof node.focus === 'function') {
                try { node.focus(); } catch (_) { /* ignore */ }
            }
        }

        function focusableList() {
            if (el.dialog && typeof el.dialog.querySelectorAll === 'function' && !opts.focusables) {
                const nodes = Array.prototype.slice.call(el.dialog.querySelectorAll(
                    'input:not([type="hidden"]):not([disabled]), button:not([disabled]), select:not([disabled]), textarea:not([disabled]), a[href]'
                ));
                if (nodes.length) return nodes;
            }
            if (opts.focusables) return opts.focusables();
            return [el.gitUrlInput, el.refInput, el.publicCheckbox, el.cancelBtn, el.submitBtn].filter(Boolean);
        }

        function open(entry, trigger) {
            if (!entry || !el.backdrop) return false;
            if (!entry.editable) {
                toast.error(ownerErrorMessage(410, { code: 'owner_window_expired' }, getLang()));
                onExpired(entry.pathid);
                return false;
            }
            restoreTarget = trigger && typeof trigger.focus === 'function' ? trigger : null;
            el.pathIDInput.value = entry.pathid;
            el.gitUrlInput.value = entry.git_url || '';
            el.refInput.value = entry.ref || '';
            el.publicCheckbox.checked = !entry.hidden;
            el.backdrop.hidden = false;
            openState = true;
            submitting = false;
            focusEl(el.gitUrlInput);
            return true;
        }

        function close(restoreFocus) {
            if (el.backdrop) el.backdrop.hidden = true;
            openState = false;
            submitting = false;
            if (restoreFocus !== false && restoreTarget) {
                const target = restoreTarget;
                restoreTarget = null;
                focusEl(target);
            } else if (restoreFocus === false) {
                restoreTarget = null;
            }
        }

        function cancel() {
            if (!openState) return false;
            close(true);
            return true;
        }

        // handleKeydown 由入口统一分发：返回 true 表示事件已被最上层弹层消费。
        function handleKeydown(event) {
            if (!openState || !event) return false;
            if (event.key === 'Escape') {
                if (typeof event.preventDefault === 'function') event.preventDefault();
                if (typeof event.stopPropagation === 'function') event.stopPropagation();
                cancel();
                return true;
            }
            if (event.key !== 'Tab') return false;
            const list = focusableList();
            if (!list.length) return false;
            if (typeof event.preventDefault === 'function') event.preventDefault();
            const current = getActiveElement();
            let idx = list.indexOf(current);
            if (idx === -1) idx = event.shiftKey ? 0 : list.length - 1;
            const next = event.shiftKey
                ? (idx - 1 + list.length) % list.length
                : (idx + 1) % list.length;
            focusEl(list[next]);
            return true;
        }

        async function submit() {
            if (!openState || submitting) return;
            const pathid = el.pathIDInput.value;
            const entry = getSite(pathid);
            if (!entry) { close(true); return; }
            const gitURL = String(el.gitUrlInput.value || '').trim();
            const ref = String(el.refInput.value || '').trim();
            const hidden = !el.publicCheckbox.checked;
            const token = getOwnerToken(entry) || '';
            submitting = true;
            let resp;
            try {
                resp = await fetchFn('/api/sites/' + encodeURIComponent(pathid), {
                    method: 'PATCH',
                    headers: {
                        'Content-Type': 'application/json',
                        'X-Gitweb-Owner-Token': token
                    },
                    body: JSON.stringify({ git_url: gitURL, ref: ref, hidden: hidden })
                });
            } catch (err) {
                submitting = false;
                toast.error((getLang() === 'zh' ? '网络错误' : 'Network error') + ': ' + (err && err.message ? err.message : err));
                return;
            }
            submitting = false;
            let data = null;
            try { data = await resp.json(); } catch (_) { data = null; }
            if (!resp.ok) {
                const info = classifyOwnerError(resp.status, data);
                toast.error(ownerErrorMessage(resp.status, data, getLang()));
                if (info.kind === 'expired') {
                    close(true);
                    onExpired(pathid);
                    return;
                }
                if (info.kind === 'invalid') return; // 保留弹层便于修正输入
                close(true);
                return;
            }
            close(true);
            toast.success(getLang() === 'zh' ? '已保存修改' : 'Site updated');
            await onSaved(pathid, {
                git_url: data && typeof data.git_url === 'string' ? data.git_url : gitURL,
                ref: data && typeof data.ref === 'string' ? data.ref : ref,
                hidden: data && typeof data.hidden === 'boolean' ? data.hidden : hidden
            });
        }

        return {
            open: open,
            close: close,
            cancel: cancel,
            isOpen: isOpen,
            handleKeydown: handleKeydown,
            submit: submit
        };
    }

    return {
        OWNER_TOKENS_KEY: OWNER_TOKENS_KEY,
        SITE_TOKENS_KEY: SITE_TOKENS_KEY,
        UI_PREFS_KEY: UI_PREFS_KEY,
        OWNER_TOKEN_RE: OWNER_TOKEN_RE,
        MAX_OWNER_TOKENS: MAX_OWNER_TOKENS,
        SEARCH_MAX_BYTES: SEARCH_MAX_BYTES,
        utf8Bytes: utf8Bytes,
        truncateToUtf8Bytes: truncateToUtf8Bytes,
        loadOwnerTokens: loadOwnerTokens,
        saveOwnerTokens: saveOwnerTokens,
        rememberOwnerToken: rememberOwnerToken,
        pruneOwnerTokens: pruneOwnerTokens,
        saveSiteTokens: saveSiteTokens,
        ownerTokenForPathid: ownerTokenForPathid,
        loadUIPrefs: loadUIPrefs,
        saveUIPrefs: saveUIPrefs,
        classifyOwnerError: classifyOwnerError,
        ownerErrorMessage: ownerErrorMessage,
        createEditDialogController: createEditDialogController
    };
});
