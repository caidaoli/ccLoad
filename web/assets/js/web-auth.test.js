const test = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { runInNewContext } = require('node:vm');

const WebAuth = require('./web-auth.js');

function loadWebAuth(globals) {
  const window = {};
  runInNewContext(readFileSync(require.resolve('./web-auth.js'), 'utf8'), { window, ...globals });
  return window.WebAuth;
}

// IDB open requests run in order. Upgrades wait for earlier connections to close.
function sharedIndexedDB() {
  const pending = [];
  const connections = new Set();
  let scheduled = false;
  let version = 0;

  function schedule() {
    if (scheduled || pending.length === 0) return;
    scheduled = true;
    setImmediate(() => {
      scheduled = false;
      const { requestedVersion, request } = pending[0];
      const nextVersion = requestedVersion ?? (version || 1);
      if (nextVersion > version && connections.size) return;
      pending.shift();
      if (nextVersion < version) {
        request.error = new DOMException('Outdated database version', 'VersionError');
        request.onerror();
      } else {
        const db = {
          version: nextVersion,
          close() {
            connections.delete(db);
            schedule();
          }
        };
        connections.add(db);
        request.result = db;
        if (nextVersion > version) {
          version = nextVersion;
          request.onupgradeneeded();
        }
        request.onsuccess();
      }
      schedule();
    });
  }

  return {
    open(_name, requestedVersion) {
      const request = {};
      pending.push({ requestedVersion, request });
      schedule();
      return request;
    }
  };
}

function memoryStorage() {
  const values = new Map();
  return {
    getItem(key) { return values.has(key) ? values.get(key) : null; },
    setItem(key, value) { values.set(key, String(value)); },
    removeItem(key) { values.delete(key); },
    keys() { return [...values.keys()].sort(); }
  };
}

async function captureChannelReadURLs(role) {
  const urls = [];
  const storage = memoryStorage();
  storage.setItem('ccload_web_role', role);
  const globals = {
    window: { WebAuth, t: key => key, showError: () => {} },
    localStorage: storage,
    filters: {
      search: 'any', searchExact: false, status: 'enabled', authType: 'codex_oauth',
      model: 'claude-opus-5', modelExact: true
    },
    channelsReadURL: (adminPath, dashboardPath) => (
      WebAuth.isAPITokenRole(storage) ? dashboardPath : adminPath
    ),
    channels: [],
    channelsTotalCount: 0,
    channelsTotalPages: 1,
    channelsCurrentPage: 1,
    channelsPageSize: 20,
    channelsSort: { key: 'priority', order: 'desc' },
    allAvailableChannelNames: [],
    allAvailableModels: [],
    channelStatsRange: 'today',
    channelStatsById: {},
    fetchAPIWithAuth: async (url) => {
      urls.push(url);
      return { success: true, data: [{ name: 'anyrouter' }], count: 1 };
    },
    fetchDataWithAuth: async (url) => {
      urls.push(url);
      if (url.includes('filter-options')) {
        return {
          channel_names: ['anyrouter', 'luoqianyi', 'other-channel'],
          models: ['claude-opus-5', 'gpt-5.4']
        };
      }
      return { stats: [] };
    },
    filterChannels: () => {},
    updateChannelsPagination: () => {},
    updateModelOptions: () => {},
    updateChannelNameOptions: () => {}
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }

  const modulePath = require.resolve('./channels-data.js');
  delete require.cache[modulePath];
  try {
    const channelsData = require('./channels-data.js');
    await channelsData.loadChannels('all');
    await channelsData.loadChannelsFilterOptions('enabled');
    await channelsData.loadChannelStats('today');
    return {
      urls,
      channelNames: [...global.allAvailableChannelNames],
      models: [...global.allAvailableModels]
    };
  } finally {
    delete require.cache[modulePath];
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
}

test('buildLoginPayload separates administrator password and API token', () => {
  assert.deepEqual(WebAuth.buildLoginPayload('admin', 'secret'), {
    mode: 'admin',
    password: 'secret'
  });
  assert.deepEqual(WebAuth.buildLoginPayload('api_token', 'sk-owner'), {
    mode: 'api_token',
    token: 'sk-owner'
  });
});

test('storeWebSession never persists submitted API token', () => {
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, {
    token: 'random-web-session',
    expiresIn: 3600,
    role: 'api_token'
  }, 1000);

  assert.deepEqual(storage.keys(), [
    'ccload_token',
    'ccload_token_expiry',
    'ccload_web_role'
  ]);
  assert.equal(storage.getItem('ccload_token'), 'random-web-session');
  assert.equal(storage.getItem('ccload_web_role'), 'api_token');
  assert.equal(storage.getItem('ccload_api_token'), null);
});

test('navigation excludes administrative pages for API token role', () => {
  const navKeys = ['index', 'channels', 'tokens', 'stats', 'trend', 'traffic', 'logs', 'model-test', 'settings'];
  assert.deepEqual(WebAuth.filterNavigation(navKeys, 'api_token'), [
    'index', 'stats', 'trend', 'traffic', 'logs'
  ]);
  assert.deepEqual(WebAuth.filterNavigation(navKeys, 'admin'), navKeys);
});

test('channel data uses endpoints allowed for the current web role', async () => {
  const apiTokenResult = await captureChannelReadURLs('api_token');
  const apiTokenURLs = apiTokenResult.urls;
  assert.deepEqual(apiTokenURLs.map(url => url.split('?')[0]), [
    '/dashboard/channels',
    '/dashboard/channels/filter-options',
    '/dashboard/stats'
  ]);
  assert.ok(apiTokenURLs.every(url => !url.includes('auth_token_id=')));

  const adminResult = await captureChannelReadURLs('admin');
  const adminURLs = adminResult.urls;
  assert.deepEqual(adminURLs.map(url => url.split('?')[0]), [
    '/admin/channels',
    '/admin/channels/filter-options',
    '/dashboard/stats'
  ]);
  for (const url of [...apiTokenURLs, ...adminURLs].filter(value => value.includes('/channels/filter-options'))) {
    const params = new URL(url, 'http://localhost').searchParams;
    assert.equal(params.has('search'), false);
    assert.equal(params.has('status'), false);
    assert.equal(params.has('model'), false);
    assert.equal(params.has('auth_type'), false);
  }
  for (const url of [...apiTokenURLs, ...adminURLs].filter(value => /\/channels\?/.test(value))) {
    assert.equal(new URL(url, 'http://localhost').searchParams.get('auth_type'), 'codex_oauth');
  }
  assert.deepEqual(adminResult.channelNames, ['anyrouter', 'luoqianyi', 'other-channel']);
  assert.deepEqual(adminResult.models, ['claude-opus-5', 'gpt-5.4']);
});

test('login redirect stays on the current origin', () => {
  const origin = 'https://dashboard.example';
  assert.equal(WebAuth.getSafeRedirectPath('/web/logs.html?range=today#latest', origin), '/web/logs.html?range=today#latest');
  assert.equal(WebAuth.getSafeRedirectPath('https://evil.example/steal', origin), '/web/index.html');
  assert.equal(WebAuth.getSafeRedirectPath('//evil.example/steal', origin), '/web/index.html');
  assert.equal(WebAuth.getSafeRedirectPath('javascript:alert(1)', origin), '/web/index.html');
});


test('channel visibility only restricts API Token sessions and defaults to hidden', () => {
  assert.equal(WebAuth.canShowChannels('admin', { show_channels: false }), true);
  assert.equal(WebAuth.canShowChannels('api_token', undefined), false);
  assert.equal(WebAuth.canShowChannels('api_token', { show_channels: false }), false);
  assert.equal(WebAuth.canShowChannels('api_token', { show_channels: true }), true);
});


test('hidden-channel requests discard stale and manually supplied channel filters', () => {
  const fs = require('node:fs');
  const vm = require('node:vm');
  const window = { shouldHideChannels: () => true };
  vm.runInNewContext(fs.readFileSync(require.resolve('./filter-query.js'), 'utf8'), { window, URLSearchParams });
  const fields = [
    { key: 'channelName', queryKey: 'channel_name_like' },
    { key: 'model', queryKey: 'model' }
  ];
  const values = { channelName: 'private', model: 'test-model' };
  const options = { baseParams: { channel_id: 7, channel_name: 'private-exact' } };
  const hidden = window.FilterQuery.buildRequestParams(values, fields, options);
  assert.equal(hidden.toString(), 'model=test-model');
  window.shouldHideChannels = () => false;
  const visible = window.FilterQuery.buildRequestParams(values, fields, options);
  assert.equal(visible.get('channel_id'), '7');
  assert.equal(visible.get('channel_name'), 'private-exact');
  assert.equal(visible.get('channel_name_like'), 'private');
});

test('admin login waits for the second factor before storing the session', async () => {
  const storage = memoryStorage();
  const elements = new Map();
  const element = id => {
    if (!elements.has(id)) elements.set(id, {
      classList: { add() {}, remove() {}, toggle() {} }, dataset: {}, style: {},
      focus() {}, addEventListener(name, handler) { this[name] = handler; }
    });
    return elements.get(id);
  };
  const requests = [];
  const context = {
    window: { WebAuth, location: { search: '' }, t: key => key },
    document: { getElementById: element, querySelectorAll: () => [], addEventListener() {} },
    localStorage: storage, URLSearchParams, setTimeout() {},
    fetchAPI: async (_, { body }) => {
      requests.push(JSON.parse(body));
      return { success: true, data: requests.length === 1 ? { totpRequired: true } :
        { token: 'access', expiresIn: 86400 } };
    }
  };
  require('node:vm').runInNewContext(require('node:fs').readFileSync(require.resolve('./login.js'), 'utf8'), context);
  const submit = () => element('login-form').submit({ preventDefault() {} });
  element('password').value = 'secret';
  await submit();
  assert.equal(element('totp-code').required, true);
  assert.deepEqual(storage.keys(), []);
  element('totp-code').value = '012345';
  await submit();
  assert.deepEqual(requests[1], { mode: 'admin', password: 'secret', code: '012345' });
  assert.equal(storage.getItem(WebAuth.TOKEN_KEY), 'access');
  assert.equal(element('totp-code').value, '');
});

test('concurrent refreshes rotate once and late 401s use the new access token', async (t) => {
  t.mock.method(Date, 'now', () => 1_700_000_000_000);
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, { token: 'old', expiresIn: 1, refreshable: true });
  const fetch = t.mock.fn(async (url, options) => {
    assert.equal(url, '/refresh');
    assert.equal(options.headers['X-CCLoad-Refresh'], '1');
    return { ok: true, json: async () => ({ data: { token: 'new', expiresIn: 3600, refreshable: true } }) };
  });
  const tab = loadWebAuth({ navigator: { locks: { request: (_, operate) => operate() } }, fetch, Date });
  const rotate = () => tab.refreshSession(storage, 'old');
  assert.deepEqual(await Promise.all([rotate(), rotate()]), ['new', 'new']);
  assert.equal(Number(storage.getItem('ccload_token_expiry')), Date.now() + 3_600_000);
  assert.equal(await rotate(), 'new');
  assert.equal(fetch.mock.callCount(), 1);
  WebAuth.clearWebSession(storage);
  assert.equal(await rotate(), null);
});

test('tabs without Web Locks share one refresh request', { timeout: 2000 }, async (t) => {
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, { token: 'old', expiresIn: 1, refreshable: true });
  const indexedDB = sharedIndexedDB();
  const fetch = t.mock.fn(async () => {
    await new Promise(resolve => setImmediate(resolve));
    return { ok: true, json: async () => ({ data: { token: 'new', expiresIn: 3600, refreshable: true } }) };
  });
  const first = loadWebAuth({ indexedDB, fetch });
  const second = loadWebAuth({ indexedDB, fetch });

  assert.deepEqual(await Promise.all([
    first.refreshSession(storage, 'old'),
    second.refreshSession(storage, 'old')
  ]), ['new', 'new']);
  assert.equal(storage.getItem(WebAuth.TOKEN_KEY), 'new');
  assert.equal(fetch.mock.callCount(), 1);
});

test('a failed refresh releases the IndexedDB lock for another tab', { timeout: 2000 }, async (t) => {
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, { token: 'old', expiresIn: 1, refreshable: true });
  const indexedDB = sharedIndexedDB();
  const first = loadWebAuth({ indexedDB, fetch: async () => ({ ok: false, status: 503 }) });
  const fetch = t.mock.fn(async () => ({
    ok: true, json: async () => ({ data: { token: 'new', expiresIn: 3600, refreshable: true } })
  }));
  const second = loadWebAuth({ indexedDB, fetch });

  await assert.rejects(first.refreshSession(storage, 'old'), { message: 'HTTP 503' });
  assert.equal(storage.getItem(WebAuth.TOKEN_KEY), 'old');
  assert.equal(await second.refreshSession(storage, 'old'), 'new');
  assert.equal(fetch.mock.callCount(), 1);
});

test('a tab without either cross-tab lock cannot send a refresh request', async (t) => {
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, { token: 'old', expiresIn: 1, refreshable: true });
  const fetch = t.mock.fn();
  const tab = loadWebAuth({ fetch });

  await assert.rejects(tab.refreshSession(storage, 'old'), { message: 'Session refresh coordination unavailable' });
  assert.equal(storage.getItem(WebAuth.TOKEN_KEY), 'old');
  assert.equal(fetch.mock.callCount(), 0);
});

test('API Token logout revokes the access token and clears the local session', async (t) => {
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, { token: 'api-session', expiresIn: 3600, role: 'api_token' });
  const fetch = t.mock.fn(async (url, options) => {
    assert.equal(url, '/logout');
    assert.equal(options.method, 'POST');
    assert.equal(options.headers.Authorization, 'Bearer api-session');
    assert.equal(options.headers['X-CCLoad-Refresh'], '1');
    return { ok: true };
  });

  await loadWebAuth({ fetch }).logout(storage);
  assert.deepEqual(storage.keys(), []);
  assert.equal(fetch.mock.callCount(), 1);
});

test('administrator logout in another tab waits for refresh and revokes the new access token', { timeout: 2000 }, async (t) => {
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, { token: 'old', expiresIn: 1, refreshable: true });
  const indexedDB = sharedIndexedDB();
  const started = Promise.withResolvers();
  const response = Promise.withResolvers();
  const refresher = loadWebAuth({ indexedDB, fetch: () => {
    started.resolve();
    return response.promise;
  } });
  const fetch = t.mock.fn(async (url, options) => {
    assert.equal(url, '/refresh/logout');
    assert.equal(options.method, 'POST');
    assert.equal(options.headers.Authorization, 'Bearer new');
    assert.equal(options.headers['X-CCLoad-Refresh'], '1');
    return { ok: true };
  });
  const other = loadWebAuth({ indexedDB, fetch });

  const refreshing = refresher.refreshSession(storage, 'old');
  await started.promise;
  const loggingOut = other.logout(storage);
  response.resolve({ ok: true, json: async () => ({ data: { token: 'new', expiresIn: 3600, refreshable: true } }) });
  await Promise.all([refreshing, loggingOut]);
  assert.deepEqual(storage.keys(), []);
  assert.equal(fetch.mock.callCount(), 1);
});

test('administrator logout still revokes the session when the lock is unavailable', async (t) => {
  const unavailable = {
    'without either lock API': {},
    'when a Web Lock cannot be acquired': { navigator: { locks: { request: async () => { throw new Error('Lock denied'); } } } },
    'when IndexedDB cannot be opened': { indexedDB: { open() { throw new Error('Storage denied'); } } }
  };
  for (const [name, globals] of Object.entries(unavailable)) {
    await t.test(name, async (t) => {
      const storage = memoryStorage();
      WebAuth.storeWebSession(storage, { token: 'admin-session', expiresIn: 3600, refreshable: true });
      const fetch = t.mock.fn(async (url, options) => {
        assert.equal(url, '/refresh/logout');
        assert.equal(options.method, 'POST');
        assert.equal(options.headers.Authorization, 'Bearer admin-session');
        assert.equal(options.headers['X-CCLoad-Refresh'], '1');
        return { ok: true };
      });

      await loadWebAuth({ ...globals, fetch }).logout(storage);
      assert.deepEqual(storage.keys(), []);
      assert.equal(fetch.mock.callCount(), 1);
    });
  }
});

test('failed administrator logout makes one request and retains the local session for retry', { timeout: 2000 }, async (t) => {
  const storage = memoryStorage();
  WebAuth.storeWebSession(storage, { token: 'admin-session', expiresIn: 3600, refreshable: true });
  let response = { ok: false, status: 503 };
  const fetch = t.mock.fn(async () => response);
  const tab = loadWebAuth({ indexedDB: sharedIndexedDB(), fetch });

  await assert.rejects(tab.logout(storage), { message: 'HTTP 503' });
  assert.equal(fetch.mock.callCount(), 1);
  assert.equal(storage.getItem(WebAuth.TOKEN_KEY), 'admin-session');
  assert.equal(storage.getItem(WebAuth.REFRESH_KEY), '1');
  response = { ok: true };
  await tab.logout(storage);
  assert.equal(fetch.mock.callCount(), 2);
  assert.deepEqual(storage.keys(), []);
});
