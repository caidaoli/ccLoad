(function (root, factory) {
  const api = factory();
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  if (root) root.WebAuth = api;
})(typeof window !== 'undefined' ? window : globalThis, function () {
  const TOKEN_KEY = 'ccload_token';
  const EXPIRY_KEY = 'ccload_token_expiry';
  const REFRESH_KEY = 'ccload_refreshable';
  const ROLE_KEY = 'ccload_web_role';
  const API_TOKEN_ROLE = 'api_token';
  const API_TOKEN_NAV = new Set(['index', 'stats', 'trend', 'logs']);

  function buildLoginPayload(mode, credential) {
    if (mode === API_TOKEN_ROLE) return { mode, token: credential };
    return { mode: 'admin', password: credential };
  }

  function storeWebSession(storage, data, now = Date.now()) {
    if (data.refreshable) storage.setItem(REFRESH_KEY, '1');
    else storage.removeItem(REFRESH_KEY);
    storage.removeItem('ccload_api_token');
    storage.setItem(TOKEN_KEY, data.token);
    storage.setItem(EXPIRY_KEY, now + Number(data.expiresIn || 0) * 1000);
    storage.setItem(ROLE_KEY, data.role || 'admin');
  }

  function clearWebSession(storage) {
    storage.removeItem(REFRESH_KEY);
    storage.removeItem(TOKEN_KEY);
    storage.removeItem(EXPIRY_KEY);
    storage.removeItem(ROLE_KEY);
    storage.removeItem('ccload_api_token');
  }

  let refreshing;

  /**
   * @brief 合并并发续期，跨标签页获得锁后重新检查凭据，避免重复消费同一 Cookie。
   * @param storage 浏览器本地存储
   * @param previous 触发续期的访问凭据
   * @return 新访问凭据，无法续期时为空；临时错误不清除登录状态。
   */
  function refreshSession(storage, previous) {
    if (!storage.getItem(REFRESH_KEY)) return null;
    if (refreshing) return refreshing;
    const rotate = async () => {
      const current = storage.getItem(TOKEN_KEY);
      if (current !== previous) return current;
      const response = await fetch('/refresh', { method: 'POST', headers: { 'X-CCLoad-Refresh': '1' } });
      if (response.status === 401) return null;
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      const { data } = await response.json();
      if (storage.getItem(TOKEN_KEY) !== previous) return storage.getItem(TOKEN_KEY);
      storeWebSession(storage, data);
      return data.token;
    };
    const locks = globalThis.navigator?.locks;
    refreshing = (locks ? locks.request('ccload-refresh', rotate) : rotate()).finally(() => { refreshing = null; });
    return refreshing;
  }

  function getWebRole(storage) {
    return storage.getItem(ROLE_KEY) || 'admin';
  }

  function isAPITokenRole(storage) {
    return getWebRole(storage) === API_TOKEN_ROLE;
  }

  function canShowChannels(role, session) {
    return role !== API_TOKEN_ROLE || session?.show_channels === true;
  }

  function filterNavigation(navKeys, role) {
    if (role !== API_TOKEN_ROLE) return [...navKeys];
    return navKeys.filter((key) => API_TOKEN_NAV.has(key));
  }

  function getSafeRedirectPath(redirect, origin) {
    if (!redirect || typeof redirect !== 'string') return '/web/index.html';
    const candidate = redirect.trim();
    if (!candidate.startsWith('/') || candidate.startsWith('//')) return '/web/index.html';
    try {
      const url = new URL(candidate, origin);
      if (url.origin !== origin) return '/web/index.html';
      return `${url.pathname}${url.search}${url.hash}`;
    } catch (_) {
      return '/web/index.html';
    }
  }

  return {
    TOKEN_KEY,
    EXPIRY_KEY,
    REFRESH_KEY,
    refreshSession,
    ROLE_KEY,
    buildLoginPayload,
    storeWebSession,
    clearWebSession,
    getWebRole,
    isAPITokenRole,
    filterNavigation,
    canShowChannels,
    getSafeRedirectPath
  };
});
