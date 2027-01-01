(function() {
    let currentLang = (() => {
        try {
            return localStorage.getItem('lang') ||
                   (navigator.language.startsWith('zh') ? 'zh' : 'en');
        } catch (_) {
            return navigator.language.startsWith('zh') ? 'zh' : 'en';
        }
    })();

    function L(en, zh) { return currentLang === 'zh' ? zh : en; }

    // =========================================================
    //  共享工具：HTML 转义 + 站点卡片渲染
    //  站点字段（git_url / ref）来自公开注册接口，写入 innerHTML 前必须转义。
    //  显式替换而非 div.textContent 技巧：后者不转义单引号，无法覆盖属性上下文。
    // =========================================================
    function escapeHtml(s) {
        return String(s == null ? '' : s)
            .replace(/&/g, '&amp;')
            .replace(/</g, '&lt;')
            .replace(/>/g, '&gt;')
            .replace(/"/g, '&quot;')
            .replace(/'/g, '&#39;');
    }

    // =========================================================
    //  本地持久化：仅保存 UI 偏好与所有权凭据（按 origin 隔离）
    //  - 所有权凭据只用于本浏览器的改删与 mine=1 请求，不写入 URL/共享字段；
    //  - 所有读写都做类型/长度校验与 try/catch 兜底，坏值回落到默认行为。
    // =========================================================
    const OWNER_TOKENS_KEY = 'gitweb_owner_tokens';
    const SITE_TOKENS_KEY = 'gitweb_owner_site_tokens';
    const UI_PREFS_KEY = 'gitweb_index_ui';
    const OWNER_TOKEN_RE = /^[A-Za-z0-9_-]{22,128}$/;
    const OWNER_TOKENS_MAX = 20;
    const SEARCH_MAX_LEN = 200;
    const PAGE_MAX = 10000;

    function loadOwnerTokens() {
        try {
            const raw = JSON.parse(localStorage.getItem(OWNER_TOKENS_KEY) || '[]');
            if (!Array.isArray(raw)) return [];
            return raw.slice(0, OWNER_TOKENS_MAX).filter(t => typeof t === 'string' && OWNER_TOKEN_RE.test(t));
        } catch (_) {
            return [];
        }
    }

    function saveOwnerTokens(tokens) {
        try {
            localStorage.setItem(OWNER_TOKENS_KEY, JSON.stringify(tokens.slice(0, OWNER_TOKENS_MAX)));
        } catch (_) { /* Storage unavailable: keep in-memory state only. */ }
    }

    function rememberOwnerToken(token) {
        if (typeof token !== 'string' || !OWNER_TOKEN_RE.test(token)) return;
        const list = loadOwnerTokens().filter(t => t !== token);
        list.unshift(token);
        saveOwnerTokens(list);
    }

    function loadUIPrefs() {
        const fallback = { overlayOpen: false, page: 0, q: '' };
        try {
            const raw = JSON.parse(localStorage.getItem(UI_PREFS_KEY) || 'null');
            if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return fallback;
            const page = Number.isInteger(raw.page) && raw.page >= 0 && raw.page <= PAGE_MAX ? raw.page : 0;
            const q = typeof raw.q === 'string' ? raw.q.slice(0, SEARCH_MAX_LEN) : '';
            return { overlayOpen: raw.overlayOpen === true, page: page, q: q };
        } catch (_) {
            return fallback;
        }
    }

    function saveUIPrefs(patch) {
        const cur = loadUIPrefs();
        const next = Object.assign(cur, patch);
        const clean = {
            overlayOpen: next.overlayOpen === true,
            page: Number.isInteger(next.page) && next.page >= 0 && next.page <= PAGE_MAX ? next.page : 0,
            q: typeof next.q === 'string' ? next.q.slice(0, SEARCH_MAX_LEN) : ''
        };
        try {
            localStorage.setItem(UI_PREFS_KEY, JSON.stringify(clean));
        } catch (_) { /* Storage unavailable: keep defaults. */ }
    }

    // pathid -> token 映射，供 viewer 页的可见性开关携带同一凭据（仅本浏览器可读）
    function saveSiteTokens(map) {
        const clean = {};
        let count = 0;
        Object.keys(map).forEach(pid => {
            const t = map[pid];
            if (count >= 100 || !OWNER_TOKEN_RE.test(t || '')) return;
            clean[pid] = t;
            count++;
        });
        try { localStorage.setItem(SITE_TOKENS_KEY, JSON.stringify(clean)); } catch (_) {}
    }

    // 本浏览器的站点所有权与管理能力：pathid -> { token, git_url, ref, hidden, editable, deletable, expires_at }
    let ownedSites = {};

    async function loadOwnedSites() {
        const tokens = loadOwnerTokens();
        const next = {};
        for (const token of tokens) {
            try {
                const resp = await fetch('/api/sites?mine=1', { headers: { 'X-Gitweb-Owner-Token': token } });
                if (!resp.ok) continue;
                const data = await resp.json();
                (data.sites || []).forEach(s => {
                    if (!s || typeof s.pathid !== 'string') return;
                    next[s.pathid] = {
                        token: token,
                        git_url: s.git_url || '',
                        ref: s.ref || '',
                        hidden: s.hidden === true,
                        editable: s.editable === true,
                        deletable: s.deletable === true,
                        expires_at: s.expires_at || ''
                    };
                });
            } catch (_) { /* Ignore unreachable token; other tokens may still work. */ }
        }
        ownedSites = next;
        const tokenMap = {};
        Object.keys(next).forEach(pid => { tokenMap[pid] = next[pid].token; });
        saveSiteTokens(tokenMap);
    }

    function ownedHiddenList(query) {
        const q = (query || '').trim().toLowerCase();
        return Object.keys(ownedSites)
            .filter(pid => ownedSites[pid].hidden)
            .filter(pid => {
                if (!q) return true;
                const o = ownedSites[pid];
                return pid.toLowerCase().includes(q)
                    || o.git_url.toLowerCase().includes(q)
                    || o.ref.toLowerCase().includes(q);
            })
            .map(pid => {
                const o = ownedSites[pid];
                return { pathid: pid, git_url: o.git_url, ref: o.ref, hidden: true };
            });
    }

    function manageActionsHTML(s) {
        const own = ownedSites[s.pathid];
        if (!own) return '';
        if (!own.editable) {
            return '<span class="site-expired-badge">' + escapeHtml(L('12h edit window expired', '12h 可改窗口已过期')) + '</span>';
        }
        return '<button type="button" class="site-manage-btn" data-manage="edit" data-pathid="' + escapeHtml(s.pathid) + '">'
            + escapeHtml(L('Edit', '编辑')) + '</button>'
            + '<button type="button" class="site-manage-btn danger" data-manage="delete" data-pathid="' + escapeHtml(s.pathid) + '">'
            + escapeHtml(L('Delete', '删除')) + '</button>';
    }

    function siteCard(s) {
        const actions = manageActionsHTML(s);
        return '<div class="site-card-item">'
            + '<a class="site-card" href="/' + escapeHtml(s.pathid) + '/">'
            + '<div class="site-card-head"><span class="pathid">' + escapeHtml(s.pathid) + '</span>'
            + '<svg class="open-arrow" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M7 17L17 7"/><path d="M8 7h9v9"/></svg></div>'
            + '<span class="git-url">' + escapeHtml(s.git_url) + '</span>'
            + '<span class="ref-chip"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="6" cy="6" r="2.5"/><circle cx="6" cy="18" r="2.5"/><circle cx="18" cy="6" r="2.5"/><path d="M6 8.5v7"/><path d="M6 12h6a3 3 0 0 0 3-3V8.5"/></svg>'
            + escapeHtml(s.ref) + '</span></a>'
            + (actions ? '<div class="site-card-actions">' + actions + '</div>' : '')
            + '</div>';
    }

    function initLang() {
        applyLang(currentLang);

        const langToggle = document.getElementById('lang-toggle');
        if (langToggle) {
            langToggle.textContent = currentLang === 'en' ? '中文' : 'EN';
            langToggle.addEventListener('click', () => {
                currentLang = currentLang === 'en' ? 'zh' : 'en';
                try { localStorage.setItem('lang', currentLang); } catch (_) { /* Keep the current page language. */ }
                langToggle.textContent = currentLang === 'en' ? '中文' : 'EN';
                applyLang(currentLang);
                loadSites();
                refreshOverlay();
            });
        }
    }

    function applyLang(lang) {
        document.documentElement.setAttribute('lang', lang === 'zh' ? 'zh-CN' : 'en');
        document.querySelectorAll('[data-en][data-zh]').forEach(el => {
            const text = lang === 'zh' ? el.getAttribute('data-zh') : el.getAttribute('data-en');
            if (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA') {
                el.placeholder = text;
            } else {
                el.textContent = text;
            }
        });

        // title 提示翻译（如高级选项 summary 只剩图标，文字走 title）
        document.querySelectorAll('[data-en-title][data-zh-title]').forEach(el => {
            const text = lang === 'zh' ? el.getAttribute('data-zh-title') : el.getAttribute('data-en-title');
            el.title = text;
            // 纯图标按钮的可访问名来自 aria-label，不同步会让读屏停在初始语言上
            if (el.hasAttribute('aria-label')) el.setAttribute('aria-label', text);
        });

        const mainInput = document.getElementById('git_url');
        if (mainInput) {
            const placeholder = lang === 'zh' ?
                mainInput.getAttribute('data-placeholder-zh') :
                mainInput.getAttribute('data-placeholder-en');
            mainInput.placeholder = placeholder;
        }

        GitTheme.sync();
    }

    function initForm() {
        const form = document.getElementById('register-form');
        if (!form) return;

        form.addEventListener('submit', async (e) => {
            e.preventDefault();

            const formData = new FormData(form);
            const pathidInput = formData.get('pathid');
            // 复选框勾选 = 公开显示（hidden=false）；未勾选 = 隐藏（hidden=true）
            const showInList = document.getElementById('hidden-toggle').checked;
            const payload = {
                git_url: formData.get('git_url'),
                pathid: pathidInput && pathidInput.trim() !== '' ? pathidInput.trim() : undefined,
                ref: formData.get('ref') || 'main',
                hidden: !showInList
            };

            try {
                const response = await fetch('/api/sites', {
                    method: 'POST',
                    headers: {
                        'Content-Type': 'application/json',
                    },
                    body: JSON.stringify(payload)
                });

                const result = await response.json();
                const resultDiv = document.getElementById('result');

                if (response.ok) {
                    // 服务端下发所有权凭据，仅保存在本浏览器（按 origin 的 localStorage），
                    // 页面/URL/日志不携带；后续改删与 mine=1 请求才放到请求头。
                    if (result.owner_token) rememberOwnerToken(result.owner_token);
                    resultDiv.className = 'success';
                    resultDiv.innerHTML = `
                        <p><strong>${currentLang === 'zh' ? '✓ 注册成功' : '✓ Registration successful'}</strong></p>
                        <p><strong>Path ID:</strong> <a href="/${escapeHtml(result.pathid)}/">${escapeHtml(result.pathid)}</a></p>
                        <p><strong>URL:</strong> <a href="${escapeHtml(result.url)}">${escapeHtml(result.url)}</a></p>
                    `;
                    document.getElementById('git_url').value = '';
                    document.getElementById('pathid').value = '';
                    await loadOwnedSites();
                    loadSites();
                    refreshOverlay();
                    toast.success(currentLang === 'zh' ? '注册成功' : 'Registration successful');
                } else {
                    resultDiv.className = 'error';
                    resultDiv.innerHTML = `<strong>${currentLang === 'zh' ? '✗ 错误' : '✗ Error'}:</strong> ${escapeHtml(result.error)}`;
                    toast.error((currentLang === 'zh' ? '注册失败' : 'Registration failed') + ': ' + (result.error || response.status));
                }

                resultDiv.style.display = 'block';
            } catch (error) {
                const resultDiv = document.getElementById('result');
                resultDiv.className = 'error';
                resultDiv.innerHTML = `<strong>${currentLang === 'zh' ? '✗ 网络错误' : '✗ Network error'}:</strong> ${escapeHtml(error.message)}`;
                resultDiv.style.display = 'block';
                toast.error((currentLang === 'zh' ? '网络错误' : 'Network error') + ': ' + error.message);
            }
        });
    }

    // =========================================================
    //  编辑 / 删除（仅 12h 窗口内且归属匹配的站点）
    // =========================================================
    function ownerErrorText(status, data) {
        const code = data && data.code;
        if (code === 'owner_window_expired' || status === 410) {
            return L('12h edit/delete window has expired', '已超过 12 小时可修改时间窗口');
        }
        if (code === 'owner_required' || code === 'owner_mismatch' || status === 403) {
            return L('Only the creator can modify this site', '只有创建者可以修改该站点');
        }
        if (code === 'invalid_request' || status === 400) {
            return (data && data.error) || L('Invalid input', '输入不合法');
        }
        return (data && data.error) || ('HTTP ' + status);
    }

    function removeOwnedSite(pathid) {
        if (!ownedSites[pathid]) return;
        delete ownedSites[pathid];
        const tokens = loadOwnerTokens();
        const remaining = tokens.filter(t => {
            return Object.keys(ownedSites).some(pid => ownedSites[pid].token === t);
        });
        if (remaining.length !== tokens.length) saveOwnerTokens(remaining);
    }

    function markOwnedExpired(pathid) {
        if (!ownedSites[pathid]) return;
        ownedSites[pathid].editable = false;
        ownedSites[pathid].deletable = false;
    }

    const editBackdrop = () => document.getElementById('site-edit-backdrop');

    function openEditDialog(pathid) {
        const own = ownedSites[pathid];
        const backdrop = editBackdrop();
        if (!own || !backdrop) return;
        if (!own.editable) {
            toast.error(L('12h edit/delete window has expired', '已超过 12 小时可修改时间窗口'));
            loadSites();
            return;
        }
        document.getElementById('site-edit-pathid').value = pathid;
        document.getElementById('site-edit-giturl').value = own.git_url;
        document.getElementById('site-edit-ref').value = own.ref;
        document.getElementById('site-edit-public').checked = !own.hidden;
        backdrop.hidden = false;
        document.getElementById('site-edit-giturl').focus();
    }

    function closeEditDialog() {
        const backdrop = editBackdrop();
        if (backdrop) backdrop.hidden = true;
    }

    async function submitEditForm(e) {
        e.preventDefault();
        const pathid = document.getElementById('site-edit-pathid').value;
        const own = ownedSites[pathid];
        if (!own) { closeEditDialog(); return; }
        const gitURL = document.getElementById('site-edit-giturl').value.trim();
        const ref = document.getElementById('site-edit-ref').value.trim();
        const hidden = !document.getElementById('site-edit-public').checked;
        try {
            const resp = await fetch('/api/sites/' + encodeURIComponent(pathid), {
                method: 'PATCH',
                headers: {
                    'Content-Type': 'application/json',
                    'X-Gitweb-Owner-Token': own.token
                },
                body: JSON.stringify({ git_url: gitURL, ref: ref, hidden: hidden })
            });
            let data = null;
            try { data = await resp.json(); } catch (_) { data = null; }
            if (!resp.ok) {
                if (resp.status === 410) { markOwnedExpired(pathid); await loadOwnedSites(); }
                toast.error(ownerErrorText(resp.status, data));
                closeEditDialog();
                loadSites();
                refreshOverlay();
                return;
            }
            closeEditDialog();
            toast.success(L('Site updated', '已保存修改'));
            await loadOwnedSites();
            loadSites();
            refreshOverlay();
        } catch (err) {
            toast.error(L('Network error', '网络错误') + ': ' + (err && err.message ? err.message : err));
        }
    }

    async function deleteOwnedSite(pathid) {
        const own = ownedSites[pathid];
        if (!own) return;
        const ok = window.confirm(L('Delete site "' + pathid + '"? This cannot be undone.',
            '确定删除站点「' + pathid + '」吗？删除后不可恢复。'));
        if (!ok) return;
        try {
            const resp = await fetch('/api/sites/' + encodeURIComponent(pathid), {
                method: 'DELETE',
                headers: { 'X-Gitweb-Owner-Token': own.token }
            });
            let data = null;
            try { data = await resp.json(); } catch (_) { data = null; }
            if (!resp.ok) {
                if (resp.status === 410) { markOwnedExpired(pathid); await loadOwnedSites(); }
                toast.error(ownerErrorText(resp.status, data));
                loadSites();
                refreshOverlay();
                return;
            }
            removeOwnedSite(pathid);
            toast.success(L('Site deleted', '已删除'));
            await loadOwnedSites();
            loadSites();
            refreshOverlay();
        } catch (err) {
            toast.error(L('Network error', '网络错误') + ': ' + (err && err.message ? err.message : err));
        }
    }

    function initManageActions() {
        document.addEventListener('click', (e) => {
            const btn = e.target.closest('[data-manage]');
            if (!btn) return;
            e.preventDefault();
            e.stopPropagation();
            const pathid = btn.getAttribute('data-pathid');
            if (!pathid) return;
            if (btn.getAttribute('data-manage') === 'edit') openEditDialog(pathid);
            else if (btn.getAttribute('data-manage') === 'delete') deleteOwnedSite(pathid);
        });
        const form = document.getElementById('site-edit-form');
        if (form) form.addEventListener('submit', submitEditForm);
        const cancel = document.getElementById('site-edit-cancel');
        if (cancel) cancel.addEventListener('click', closeEditDialog);
        const backdrop = editBackdrop();
        if (backdrop) {
            backdrop.addEventListener('click', (e) => { if (e.target === backdrop) closeEditDialog(); });
        }
        document.addEventListener('keydown', (e) => {
            const b = editBackdrop();
            if (e.key === 'Escape' && b && !b.hidden) closeEditDialog();
        });
    }

    // 首页最近站点：从服务端只取最近 12 条，按视口宽度决定展示数量，
    // 窄屏保持原有 3 条密度，桌面大屏扩充到 6/8/12 条。
    const RECENT_FETCH_LIMIT = 12;
    let recentSites = [];

    function recentVisibleCount() {
        const w = window.innerWidth || document.documentElement.clientWidth || 1024;
        if (w <= 768) return 3;
        if (w < 1100) return 6;
        if (w < 1500) return 8;
        return RECENT_FETCH_LIMIT;
    }

    function renderRecent() {
        const sitesGrid = document.getElementById('sites-list');
        const sitesTitle = document.getElementById('sites-title');
        if (!sitesGrid) return;
        if (recentSites.length === 0) return;
        const recent = recentSites.slice(0, recentVisibleCount());
        sitesGrid.innerHTML = recent.map(siteCard).join('');
        sitesGrid.style.display = 'grid';
        if (sitesTitle) sitesTitle.style.display = 'block';
    }

    async function loadSites() {
        try {
            const response = await fetch('/api/sites?limit=' + RECENT_FETCH_LIMIT);
            if (!response.ok) return;

            const data = await response.json();
            recentSites = (data.sites || [])
                .slice()
                .sort((a, b) => (b.created_at || '').localeCompare(a.created_at || ''));
            renderRecent();
        } catch (error) {
            console.error('Failed to load sites:', error);
        }
    }

    // =========================================================
    //  站点列表浮层：入口按钮 → 打开面板 → 搜索 + 翻页
    //  打开/关闭、当前页、搜索词持久化到本地（关键 UI 偏好，不含凭据）。
    // =========================================================
    let overlayApi = { open: async () => {}, close: () => {}, refresh: () => {} };

    (function initSitesOverlay() {
        const entryBtn = document.getElementById('sites-entry-btn');
        const overlay = document.getElementById('sites-overlay');
        const backdrop = document.getElementById('sites-overlay-backdrop');
        const closeBtn = document.getElementById('sites-panel-close');
        const filterInp = document.getElementById('sites-filter');
        const listEl = document.getElementById('sites-panel-list');
        const mineEl = document.getElementById('sites-panel-mine');
        const emptyEl = document.getElementById('sites-panel-empty');
        const pagerEl = document.getElementById('sites-panel-pager');
        const prevBtn = document.getElementById('pager-prev');
        const nextBtn = document.getElementById('pager-next');
        const pagerInput = document.getElementById('pager-input');
        const pagerTotal = document.getElementById('pager-total');
        if (!entryBtn || !overlay) return;

        const PER_PAGE = 5;
        let page = 0, totalPages = 1, requestSeq = 0;

        function renderMineSection() {
            if (!mineEl) return;
            const hiddenSites = ownedHiddenList(filterInp.value || '');
            if (hiddenSites.length === 0) {
                mineEl.style.display = 'none';
                mineEl.innerHTML = '';
                return;
            }
            mineEl.style.display = 'block';
            mineEl.innerHTML = '<div class="sites-panel-mine-title">'
                + escapeHtml(L('Hidden sites created here', '本机创建的隐藏站点')) + '</div>'
                + '<div class="sites-grid">' + hiddenSites.map(siteCard).join('') + '</div>';
        }

        function renderPage(sites, totalPagesValue) {
            totalPages = totalPagesValue;
            renderMineSection();
            if (sites.length === 0) {
                if (Object.keys(ownedSites).some(pid => ownedSites[pid].hidden) && mineEl && mineEl.style.display !== 'none') {
                    emptyEl.style.display = 'none';
                    listEl.style.display = 'none';
                    pagerEl.style.display = 'none';
                    return;
                }
                listEl.innerHTML = '';
                listEl.style.display = 'none';
                emptyEl.style.display = 'block';
                pagerEl.style.display = 'none';
                return;
            }
            emptyEl.style.display = 'none';
            listEl.style.display = 'block';
            listEl.innerHTML = '<div class="sites-grid">' + sites.map(siteCard).join('') + '</div>';
            prevBtn.disabled = page <= 0;
            nextBtn.disabled = page >= totalPages - 1;
            if (pagerInput) pagerInput.value = String(page + 1);
            if (pagerTotal) pagerTotal.textContent = String(totalPages);
            pagerEl.style.display = 'flex';
        }

        async function loadPage() {
            const seq = ++requestSeq;
            const q = (filterInp.value || '').trim();
            const params = new URLSearchParams();
            params.set('limit', String(PER_PAGE));
            params.set('offset', String(page * PER_PAGE));
            if (q) params.set('q', q);
            let data;
            try {
                const resp = await fetch('/api/sites?' + params.toString());
                if (!resp.ok) return;
                data = await resp.json();
            } catch (e) {
                console.error('sites overlay:', e);
                return;
            }
            if (seq !== requestSeq) return;
            const sites = data.sites || [];
            const total = typeof data.total === 'number' ? data.total : sites.length;
            const pages = Math.max(1, Math.ceil(total / PER_PAGE));
            if (page >= pages) {
                page = pages - 1;
                return loadPage();
            }
            saveUIPrefs({ page: page, q: q });
            renderPage(sites, pages);
        }

        function goToPage(n) {
            if (n < 1 || n > totalPages || n - 1 === page) return false;
            page = n - 1;
            loadPage();
            return true;
        }

        function jumpFromInput() {
            const raw = (pagerInput.value || '').trim();
            if (!/^\d+$/.test(raw)) return false;
            const n = parseInt(raw, 10);
            if (n < 1 || n > totalPages) return false;
            if (n - 1 !== page) {
                page = n - 1;
                loadPage();
            }
            return true;
        }

        prevBtn.addEventListener('click', function(){ if(page>0){page--;loadPage();} });
        nextBtn.addEventListener('click', function(){ if(page<totalPages-1){page++;loadPage();} });
        filterInp.addEventListener('input', function(){
            page = 0;
            saveUIPrefs({ page: 0, q: (filterInp.value || '').slice(0, SEARCH_MAX_LEN) });
            loadPage();
        });
        if (pagerInput) {
            pagerInput.addEventListener('input', function(){ jumpFromInput(); });
            pagerInput.addEventListener('keydown', function(event){
                if (event.key === 'Enter') {
                    event.preventDefault();
                    if (!jumpFromInput()) pagerInput.value = String(page + 1);
                }
            });
            pagerInput.addEventListener('blur', function(){
                jumpFromInput();
                pagerInput.value = String(page + 1);
            });
        }

        async function open() {
            overlay.style.display = 'flex';
            entryBtn.setAttribute('aria-expanded', 'true');
            saveUIPrefs({ overlayOpen: true });
            page = 0;
            const saved = loadUIPrefs();
            if (saved.page > 0) page = saved.page;
            if (!filterInp.value && saved.q) filterInp.value = saved.q;
            await loadPage();
        }

        function close() {
            overlay.style.display = 'none';
            entryBtn.setAttribute('aria-expanded', 'false');
            saveUIPrefs({ overlayOpen: false, page: page, q: (filterInp.value || '').trim() });
        }

        async function restore() {
            const saved = loadUIPrefs();
            if (!saved.overlayOpen) return;
            overlay.style.display = 'flex';
            entryBtn.setAttribute('aria-expanded', 'true');
            if (saved.q) filterInp.value = saved.q;
            page = saved.page;
            await loadPage();
        }

        function refresh() {
            if (overlay.style.display === 'none') return;
            loadPage();
        }

        entryBtn.addEventListener('click', open);
        backdrop.addEventListener('click', close);
        closeBtn.addEventListener('click', close);
        document.addEventListener('keydown', (e) => {
            if (e.key === 'Escape' && overlay.style.display !== 'none') close();
        });

        overlayApi = { open: open, close: close, refresh: refresh, restore: restore };
    })();

    function refreshOverlay() {
        if (overlayApi && typeof overlayApi.refresh === 'function') overlayApi.refresh();
    }

    // =========================================================
    //  底部应用简介：箭头点击展开/收起
    // =========================================================
    (function initAbout() {
        const toggle = document.getElementById('about-toggle');
        const panel = document.getElementById('about-panel');
        if (!toggle || !panel) return;

        toggle.addEventListener('click', () => {
            const open = toggle.getAttribute('aria-expanded') === 'true';
            if (open) {
                panel.hidden = true;
                toggle.setAttribute('aria-expanded', 'false');
            } else {
                panel.hidden = false;
                toggle.setAttribute('aria-expanded', 'true');
            }
        });
    })();

    document.addEventListener('DOMContentLoaded', async () => {
        initLang();
        initForm();
        initManageActions();
        if (document.getElementById('sites-list')) {
            await loadOwnedSites();
            loadSites();
            if (overlayApi && typeof overlayApi.restore === 'function') overlayApi.restore();
            let resizeTimer;
            window.addEventListener('resize', () => {
                clearTimeout(resizeTimer);
                resizeTimer = setTimeout(renderRecent, 80);
            });
        }
    });
})();
