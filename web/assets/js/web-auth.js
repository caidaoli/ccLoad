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
  const API_TOKEN_NAV = new Set(['index', 'stats', 'trend', 'traffic', 'logs']);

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
   * @brief 打开仅用于刷新协调的 IndexedDB 空库，并返回本次打开是否升级了版本。
   * @param version 请求的库版本，省略时打开当前版本
   * @return 数据库连接和版本升级标记
   */
  function openRefreshLock(version) {
    return new Promise((resolve, reject) => {
      const request = globalThis.indexedDB.open('ccload-refresh-lock', version);
      let upgraded = false;
      request.onupgradeneeded = () => { upgraded = true; };
      request.onsuccess = () => resolve({ db: request.result, upgraded });
      request.onerror = () => reject(request.error);
    });
  }

  /**
   * @brief 串行执行使用管理员刷新 Cookie 的操作。
   * @param operate 获得跨标签页锁后执行的操作
   * @return 操作结果；浏览器无法提供互斥时拒绝请求
   * @note IndexedDB 只有在旧连接全部关闭后才能升级，持有升级后的连接直到操作结束。
   */
  async function withRefreshLock(operate) {
    const locks = globalThis.navigator?.locks;
    if (locks) return locks.request('ccload-refresh', operate);
    if (!globalThis.indexedDB) throw new Error('Session refresh coordination unavailable');

    for (;;) {
      const { db: current } = await openRefreshLock();
      const version = current.version + 1;
      current.close();
      let connection;
      try {
        connection = await openRefreshLock(version);
      } catch (error) {
        if (error.name === 'VersionError') continue;
        throw error;
      }
      const { db, upgraded } = connection;
      try {
        if (upgraded) return await operate();
      } finally {
        db.close();
      }
    }
  }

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
    refreshing = withRefreshLock(rotate).finally(() => { refreshing = null; });
    return refreshing;
  }

  /**
   * @brief 吊销当前网页会话后清除本地登录状态；管理员登出和续期串行使用刷新 Cookie。
   * @param storage 浏览器本地存储
   * @return 登出完成；请求失败时拒绝并保留本地凭据供重试
   * @note 无法获得跨标签页锁时仍允许发起一次登出。
   */
  async function logout(storage) {
    let started = false;
    const revoke = async () => {
      started = true;
      const token = storage.getItem(TOKEN_KEY);
      if (token) {
        const url = storage.getItem(REFRESH_KEY) ? '/refresh/logout' : '/logout';
        const response = await fetch(url, {
          method: 'POST',
          headers: { Authorization: `Bearer ${token}`, 'X-CCLoad-Refresh': '1' }
        });
        if (!response.ok) throw new Error(`HTTP ${response.status}`);
        if (storage.getItem(TOKEN_KEY) !== token) return;
      }
      clearWebSession(storage);
    };
    if (!storage.getItem(REFRESH_KEY)) return revoke();
    try {
      return await withRefreshLock(revoke);
    } catch (error) {
      if (started) throw error;
      return revoke();
    }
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
    logout,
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
