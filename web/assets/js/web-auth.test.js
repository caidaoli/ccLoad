const test = require('node:test');
const assert = require('node:assert/strict');

const WebAuth = require('./web-auth.js');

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
  const navKeys = ['index', 'channels', 'tokens', 'stats', 'trend', 'logs', 'model-test', 'settings'];
  assert.deepEqual(WebAuth.filterNavigation(navKeys, 'api_token'), [
    'index', 'stats', 'trend', 'logs'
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
  const request = t.mock.method(globalThis, 'fetch', async (url, options) => {
    assert.equal(url, '/refresh');
    assert.equal(options.headers['X-CCLoad-Refresh'], '1');
    return { ok: true, json: async () => ({ data: { token: 'new', expiresIn: 3600, refreshable: true } }) };
  });
  const rotate = () => WebAuth.refreshSession(storage, 'old');
  assert.deepEqual(await Promise.all([rotate(), rotate()]), ['new', 'new']);
  assert.equal(Number(storage.getItem('ccload_token_expiry')), Date.now() + 3_600_000);
  assert.equal(await rotate(), 'new');
  assert.equal(request.mock.callCount(), 1);
  WebAuth.clearWebSession(storage);
  assert.equal(await rotate(), null);
});
