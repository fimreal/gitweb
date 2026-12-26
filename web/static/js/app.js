(function() {
    let currentLang = (() => {
        try {
            return localStorage.getItem('lang') ||
                   (navigator.language.startsWith('zh') ? 'zh' : 'en');
        } catch (_) {
            return navigator.language.startsWith('zh') ? 'zh' : 'en';
        }
    })();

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

    function siteCard(s) {
        return '<a class="site-card" href="/' + escapeHtml(s.pathid) + '/">'
            + '<div class="site-card-head"><span class="pathid">' + escapeHtml(s.pathid) + '</span>'
            + '<svg class="open-arrow" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M7 17L17 7"/><path d="M8 7h9v9"/></svg></div>'
            + '<span class="git-url">' + escapeHtml(s.git_url) + '</span>'
            + '<span class="ref-chip"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="6" cy="6" r="2.5"/><circle cx="6" cy="18" r="2.5"/><circle cx="18" cy="6" r="2.5"/><path d="M6 8.5v7"/><path d="M6 12h6a3 3 0 0 0 3-3V8.5"/></svg>'
            + escapeHtml(s.ref) + '</span></a>';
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
                    resultDiv.className = 'success';
                    resultDiv.innerHTML = `
                        <p><strong>${currentLang === 'zh' ? '✓ 注册成功！' : '✓ Registration successful!'}</strong></p>
                        <p><strong>Path ID:</strong> <a href="/${escapeHtml(result.pathid)}/">${escapeHtml(result.pathid)}</a></p>
                        <p><strong>URL:</strong> <a href="${escapeHtml(result.url)}">${escapeHtml(result.url)}</a></p>
                    `;
                    document.getElementById('git_url').value = '';
                    document.getElementById('pathid').value = '';
                    loadSites();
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
    // =========================================================
    (function initSitesOverlay() {
        const entryBtn = document.getElementById('sites-entry-btn');
        const overlay = document.getElementById('sites-overlay');
        const backdrop = document.getElementById('sites-overlay-backdrop');
        const closeBtn = document.getElementById('sites-panel-close');
        const filterInp = document.getElementById('sites-filter');
        const listEl = document.getElementById('sites-panel-list');
        const emptyEl = document.getElementById('sites-panel-empty');
        const pagerEl = document.getElementById('sites-panel-pager');
        const prevBtn = document.getElementById('pager-prev');
        const nextBtn = document.getElementById('pager-next');
        const pagerInput = document.getElementById('pager-input');
        const pagerTotal = document.getElementById('pager-total');
        if (!entryBtn || !overlay) return;

        const PER_PAGE = 5;
        let page = 0, totalPages = 1, requestSeq = 0;

        function renderPage(sites, totalPagesValue) {
            totalPages = totalPagesValue;
            if (sites.length === 0) {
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
        filterInp.addEventListener('input', function(){ page = 0; loadPage(); });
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
            page = 0;
            await loadPage();
        }

        function close() { overlay.style.display = 'none'; }
        entryBtn.addEventListener('click', open);
        backdrop.addEventListener('click', close);
        closeBtn.addEventListener('click', close);
    })();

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

    document.addEventListener('DOMContentLoaded', () => {
        initLang();
        initForm();
        if (document.getElementById('sites-list')) {
            loadSites();
            let resizeTimer;
            window.addEventListener('resize', () => {
                clearTimeout(resizeTimer);
                resizeTimer = setTimeout(renderRecent, 80);
            });
        }
    });
})();
