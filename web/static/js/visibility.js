// gitweb 站点可见性切换控制器：串行提交 PATCH /api/sites/:pathid/hidden，
// 仅在接口明确返回布尔值 hidden 时确认成功，仅在接口明确返回可识别的拒绝或回滚
// 响应时保留原确认值；其余异常响应（524、HTML/非约定 500、504、其他 4xx/5xx、
// 缺失布尔 hidden 的 200、网络错误）一律按未确认处理并重发最后选择。
(function (root, factory) {
    const api = factory();
    if (typeof module === 'object' && module.exports) {
        module.exports = api;
    }
    if (root) {
        root.GitwebVisibility = api;
    }
})(typeof globalThis !== 'undefined' ? globalThis : this, function () {
    const JSON_CONTENT_TYPE_RE = /\bapplication\/(?:[\w.+-]+\+)?json\b/i;

    async function parseVisibilityResponse(resp) {
        if (!resp || typeof resp.json !== 'function') {
            return null;
        }
        const contentType = resp.headers && typeof resp.headers.get === 'function'
            ? (resp.headers.get('content-type') || '')
            : '';
        if (!JSON_CONTENT_TYPE_RE.test(contentType)) {
            return null;
        }
        try {
            const parsed = await resp.json();
            return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? parsed : null;
        } catch (_) {
            return null;
        }
    }

    function isDefiniteRollbackResponse(resp, data) {
        if (!resp || resp.ok || !data || typeof data !== 'object') {
            return false;
        }
        if (typeof data.error !== 'string' || !data.error.trim()) {
            return false;
        }
        if (resp.status === 401 && data.code === 'auth_required') {
            return true;
        }
        if (data.unchanged !== true) {
            return false;
        }
        if (resp.status === 500) {
            // 服务端写盘失败回滚时必须明确给出 persist_failed 与布尔值 hidden
            return data.code === 'persist_failed' && typeof data.hidden === 'boolean';
        }
        if (resp.status === 400 && data.code === 'invalid_request') {
            return true;
        }
        if (resp.status === 404 && data.code === 'site_not_found') {
            return true;
        }
        if (resp.status === 403 && (data.code === 'owner_required' || data.code === 'owner_mismatch')) {
            return true;
        }
        if (resp.status === 410 && data.code === 'owner_window_expired') {
            return true;
        }
        return false;
    }

    function classifyVisibilityResponse(resp, data) {
        if (resp && resp.ok && data && typeof data.hidden === 'boolean') {
            return { kind: 'confirmed', hidden: data.hidden };
        }
        if (isDefiniteRollbackResponse(resp, data)) {
            const out = { kind: 'rejected', error: data.error.trim() };
            if (typeof data.hidden === 'boolean') {
                out.hidden = data.hidden;
            }
            return out;
        }
        const reason = data && typeof data.error === 'string' && data.error.trim()
            ? data.error.trim()
            : (resp && resp.ok ? 'Invalid visibility response' : ('HTTP ' + (resp ? resp.status : 'unknown')));
        return { kind: 'unconfirmed', error: reason };
    }

    function createVisibilityController(opts) {
        const siteInfo = opts.siteInfo;
        const hiddenToggle = opts.hiddenToggle;
        const hiddenLabel = opts.hiddenLabel;
        const hiddenWrap = opts.hiddenWrap;
        const retryBtn = opts.retryBtn;
        const getLang = opts.getLang;
        const toastApi = opts.toast;
        const fetchFn = opts.fetch;
        // 所有权凭据仅随改删请求的请求头发送，不进入 URL、localStorage 共享字段或日志。
        const getOwnerToken = typeof opts.getOwnerToken === 'function' ? opts.getOwnerToken : null;

        let hiddenSaving = false;
        let pendingHidden = null;

        function updateLabel() {
            if (!hiddenLabel) return;
            const saving = Boolean(hiddenToggle && hiddenToggle.getAttribute('aria-busy') === 'true');
            const unconfirmed = !siteInfo.hiddenConfirmed;
            if (hiddenWrap && hiddenWrap.classList) {
                hiddenWrap.classList.toggle('is-unconfirmed', unconfirmed);
            }
            if (retryBtn) {
                retryBtn.hidden = !unconfirmed;
                retryBtn.disabled = saving;
            }
            const lang = getLang();
            if (unconfirmed) {
                hiddenLabel.textContent = lang === 'zh' ? '状态未确认' : 'Status unconfirmed';
                return;
            }
            const isPublic = hiddenToggle ? hiddenToggle.checked : !siteInfo.hidden;
            const publicText = lang === 'zh' ? '公开（出现在站点列表）' : 'Public (listed in sites)';
            const hiddenText = lang === 'zh' ? '隐藏（仅直链访问）' : 'Hidden (link only)';
            hiddenLabel.textContent = isPublic ? publicText : hiddenText;
        }

        function syncUI() {
            if (!hiddenToggle) return;
            if (!siteInfo.hiddenConfirmed) {
                // 提交结果未知：进入 indeterminate 未确认态，绝不误显为“隐藏”
                hiddenToggle.checked = true;
                hiddenToggle.indeterminate = true;
                hiddenToggle.setAttribute('data-visibility-state', 'unconfirmed');
            } else {
                hiddenToggle.indeterminate = false;
                hiddenToggle.checked = !siteInfo.hidden;
                hiddenToggle.setAttribute('data-visibility-state', siteInfo.hidden ? 'hidden' : 'public');
            }
            updateLabel();
        }

        function syncOnOpen() {
            if (!hiddenToggle) return;
            if (hiddenSaving) {
                hiddenToggle.indeterminate = !siteInfo.hiddenConfirmed;
                hiddenToggle.checked = siteInfo.hiddenConfirmed ? !siteInfo.desiredHidden : true;
                updateLabel();
            } else {
                syncUI();
            }
        }

        async function flushUpdates() {
            if (hiddenSaving || !hiddenToggle) return;
            hiddenSaving = true;
            hiddenToggle.setAttribute('aria-busy', 'true');
            updateLabel();
            let anySaved = false;
            let lastError = null;
            let retriedTarget = null;
            try {
                while (pendingHidden !== null) {
                    const hidden = pendingHidden;
                    pendingHidden = null;
                    if (siteInfo.hiddenConfirmed && hidden === siteInfo.hidden) {
                        lastError = null;
                        continue;
                    }
                    let resp;
                    try {
                        const headers = { 'Content-Type': 'application/json' };
                        const ownerToken = getOwnerToken ? getOwnerToken() : '';
                        if (ownerToken) headers['X-Gitweb-Owner-Token'] = ownerToken;
                        resp = await fetchFn('/api/sites/' + siteInfo.pathID + '/hidden', {
                            method: 'PATCH',
                            headers,
                            body: JSON.stringify({ hidden })
                        });
                    } catch (err) {
                        // 网络异常/响应中断：请求可能已在服务端落盘，标记未确认并重发最后选择
                        siteInfo.hiddenConfirmed = false;
                        lastError = err instanceof Error ? err : new Error(String(err || 'Network error'));
                        updateLabel();
                        if (pendingHidden !== null) {
                            retriedTarget = null;
                            continue;
                        }
                        if (retriedTarget !== hidden) {
                            retriedTarget = hidden;
                            pendingHidden = hidden;
                            continue;
                        }
                        break;
                    }

                    const data = await parseVisibilityResponse(resp);
                    const outcome = classifyVisibilityResponse(resp, data);

                    if (outcome.kind === 'confirmed') {
                        siteInfo.hidden = outcome.hidden;
                        siteInfo.hiddenConfirmed = true;
                        if (pendingHidden === null) {
                            siteInfo.desiredHidden = outcome.hidden;
                        }
                        retriedTarget = null;
                        anySaved = true;
                        lastError = null;
                        continue;
                    }

                    if (outcome.kind === 'rejected') {
                        lastError = new Error(outcome.error);
                        if (siteInfo.hiddenConfirmed && typeof outcome.hidden === 'boolean') {
                            siteInfo.hidden = outcome.hidden;
                        }
                        if (pendingHidden !== null) {
                            retriedTarget = null;
                            continue;
                        }
                        if (siteInfo.hiddenConfirmed) {
                            siteInfo.desiredHidden = siteInfo.hidden;
                        }
                        break;
                    }

                    // 其余异常响应（网关 524、HTML/非约定 500、504、其他 4xx/5xx、缺失布尔 hidden 的 200）
                    // 一律按未确认处理：保留未确认态，继续发送队列中的最后选择或自动重试一次。
                    siteInfo.hiddenConfirmed = false;
                    lastError = new Error(outcome.error);
                    updateLabel();
                    if (pendingHidden !== null) {
                        retriedTarget = null;
                        continue;
                    }
                    if (retriedTarget !== hidden) {
                        retriedTarget = hidden;
                        pendingHidden = hidden;
                        continue;
                    }
                    break;
                }
            } finally {
                hiddenSaving = false;
                hiddenToggle.removeAttribute('aria-busy');
            }
            if (pendingHidden !== null) {
                return flushUpdates();
            }
            syncUI();
            const lang = getLang();
            if (!siteInfo.hiddenConfirmed) {
                const reason = lastError ? lastError.message : (lang === 'zh' ? '网络异常' : 'Network error');
                toastApi.error(lang === 'zh'
                    ? '可见性状态未确认（' + reason + '），请重试'
                    : 'Visibility status unconfirmed (' + reason + '). Please retry');
            } else if (lastError) {
                toastApi.error(lang === 'zh' ? '更新失败: ' + lastError.message : 'Failed: ' + lastError.message);
            } else if (anySaved) {
                toastApi.success(lang === 'zh' ? '已更新' : 'Updated');
            }
        }

        function onToggleChange() {
            if (!hiddenToggle) return null;
            hiddenToggle.indeterminate = false;
            const hidden = !hiddenToggle.checked;
            siteInfo.desiredHidden = hidden;
            updateLabel();
            pendingHidden = hidden;
            return flushUpdates();
        }

        function retry() {
            pendingHidden = siteInfo.desiredHidden;
            return flushUpdates();
        }

        function isSaving() {
            return hiddenSaving;
        }

        return {
            updateLabel,
            syncUI,
            syncOnOpen,
            onToggleChange,
            retry,
            isSaving
        };
    }

    return {
        parseVisibilityResponse,
        isDefiniteRollbackResponse,
        classifyVisibilityResponse,
        createVisibilityController
    };
});
