const test = require('node:test');
const assert = require('node:assert/strict');

test('shared clipboard copy preserves click activation when native Clipboard API is blocked', async () => {
  const previousGlobals = new Map();
  const setGlobal = (key, value) => {
    previousGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  const noop = () => {};
  const classList = { add: noop, remove: noop, toggle: noop, contains: () => false };
  const element = () => ({
    style: { setProperty: noop },
    dataset: {},
    classList,
    appendChild: noop,
    removeChild: noop,
    replaceChildren: noop,
    setAttribute: noop,
    getAttribute: () => null,
    addEventListener: noop,
    querySelectorAll: () => [],
    querySelector: () => null,
    closest: () => null
  });
  let userActivation = true;
  let selectedText = '';
  const body = element();
  let copyHost = null;
  const modal = {
    ...element(),
    appendChild() { copyHost = 'dialog'; },
    removeChild: noop
  };

  setGlobal('window', {
    location: { pathname: '/', search: '', href: '' },
    addEventListener: noop,
    dispatchEvent: noop,
    matchMedia: () => ({ matches: false, addEventListener: noop })
  });
  setGlobal('localStorage', { getItem: () => null, setItem: noop, removeItem: noop });
  setGlobal('document', {
    addEventListener: noop,
    querySelectorAll: selector => selector === 'dialog[open]' ? [modal] : [],
    querySelector: () => null,
    getElementById: () => null,
    createElement: () => ({
      ...element(),
      value: '',
      select() { selectedText = this.value; }
    }),
    execCommand: (command) => command === 'copy' && userActivation,
    body,
    documentElement: element()
  });
  setGlobal('navigator', {
    clipboard: {
      writeText: async () => {
        userActivation = false;
        throw new Error('clipboard permission denied');
      }
    }
  });
  setGlobal('CustomEvent', function CustomEvent() {});

  try {
    delete require.cache[require.resolve('./ui.js')];
    require('./ui.js');

    await global.window.copyToClipboard('debug request');

    assert.equal(selectedText, 'debug request');
    assert.equal(copyHost, 'dialog');
  } finally {
    delete require.cache[require.resolve('./ui.js')];
    for (const [key, descriptor] of previousGlobals) {
      if (descriptor === undefined) delete global[key];
      else Object.defineProperty(global, key, descriptor);
    }
  }
});

test('debug log copy works when the native Clipboard API is unavailable', async () => {
  const previousWindow = global.window;
  const previousDocument = global.document;
  const previousLocalStorage = Object.getOwnPropertyDescriptor(global, 'localStorage');
  const previousNavigator = Object.getOwnPropertyDescriptor(global, 'navigator');
  const previousSetTimeout = global.setTimeout;
  const listeners = {};
  let copiedText = '';

  const copyButton = {
    dataset: { copyTarget: 'debugReqRaw' },
    textContent: 'Copy',
    classList: {
      add() {},
      remove() {}
    }
  };
  const rawRequest = {
    _rawText: 'POST /v1/messages\n\n{"model":"test"}',
    textContent: 'rendered request'
  };

  global.window = {
    t: (key) => key,
    initPageBootstrap() {},
    addEventListener() {},
    copyToClipboard: async (text) => {
      copiedText = text;
    }
  };
  global.document = {
    addEventListener: (type, handler) => {
      listeners[type] = handler;
    },
    getElementById: (id) => id === 'debugReqRaw' ? rawRequest : null,
    querySelectorAll: () => []
  };
  Object.defineProperty(global, 'localStorage', {
    configurable: true,
    value: { getItem: () => null }
  });
  Object.defineProperty(global, 'navigator', {
    configurable: true,
    value: {}
  });
  global.setTimeout = (handler) => {
    handler();
    return 0;
  };

  try {
    delete require.cache[require.resolve('./logs.js')];
    require('./logs.js');

    listeners.click({
      target: {
        closest: (selector) => selector === '#debugLogModal .upstream-copy-btn' ? copyButton : null
      }
    });
    await Promise.resolve();

    assert.equal(copiedText, rawRequest._rawText);
  } finally {
    delete require.cache[require.resolve('./logs.js')];
    if (previousWindow === undefined) delete global.window;
    else global.window = previousWindow;
    if (previousDocument === undefined) delete global.document;
    else global.document = previousDocument;
    if (previousLocalStorage === undefined) delete global.localStorage;
    else Object.defineProperty(global, 'localStorage', previousLocalStorage);
    if (previousNavigator === undefined) delete global.navigator;
    else Object.defineProperty(global, 'navigator', previousNavigator);
    global.setTimeout = previousSetTimeout;
  }
});

/**
 * @brief 在浏览器桩环境中加载日志页并等待已获取日志完成渲染。
 * @param options 日志数据、筛选、权限与语言设置。
 * @param assertions 对日志页面的请求和渲染结果进行断言。
 */
async function withLoadedLogsPage(options, assertions) {
  const previousGlobals = new Map();
  const setGlobal = (key, value) => {
    previousGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  const {
    isTokenRole = false,
    showChannels = false,
    logSource = 'proxy',
    entries = [],
    elements: extraElements = {},
    locale
  } = options;
  const localeScripts = ['../locales/zh-CN.js', '../locales/en.js', './i18n.js'];
  let escapeHtml = (value) => String(value ?? '');
  if (locale) withUiFormatters(ui => { escapeHtml = ui.escapeHtml; });
  const windowListeners = {};
  const requestedURLs = [];
  const sourceGroup = { hidden: false };
  const sourceSelect = {
    value: logSource,
    parentElement: sourceGroup,
    closest: (selector) => selector === '.filter-group' ? sourceGroup : null
  };
  const tbody = {
    innerHTML: '',
    appendChild() {},
    closest: () => null,
    insertBefore() {},
    querySelector: () => null,
    querySelectorAll: () => []
  };
  const elements = {
    tbody,
    f_hours: { value: 'today' },
    f_log_source: sourceSelect,
    f_auth_token: { value: '' },
    ...extraElements
  };
  const restoredFilters = {
    range: 'today',
    authToken: '',
    model: '',
    channelName: '',
    logSource,
    status: ''
  };

  setGlobal('window', {
    t: (key, params) => {
      if (key === 'logs.sourceCheckinBadge') return '签到';
      return params ? `${key} ${Object.values(params).join(' ')}` : key;
    },
    initPageBootstrap() {},
    addEventListener: (type, handler) => {
      windowListeners[type] = handler;
    },
    FilterState: {
      load: () => restoredFilters,
      restore: () => ({ ...restoredFilters })
    },
    FilterQuery: {
      buildRequestParams: (values, _fields, options) => {
        const params = new URLSearchParams(options.baseParams);
        params.set('log_source', values.logSource);
        return params;
      }
    },
    loadAuthTokensIntoSelect: async () => [],
    applyFilterControlValues: (values) => {
      sourceSelect.value = values.logSource;
    },
    readFilterControlValues: () => ({ range: 'today', clientProtocol: '', authToken: '' }),
    getDurationTimingColor: () => '',
    calculateCacheHitRate: () => null,
    getCacheHitRateColor: () => '',
    isAPITokenRole: () => isTokenRole,
    shouldHideChannels: () => isTokenRole && !showChannels
  });
  setGlobal('document', {
    addEventListener() {},
    getElementById: (id) => elements[id] || null,
    querySelector: () => null,
    querySelectorAll: () => [],
    documentElement: {}
  });
  setGlobal('localStorage', { getItem: key => key === 'ccload_locale' ? locale ?? null : null });
  setGlobal('location', { search: '', pathname: '/web/logs.html' });
  setGlobal('TemplateEngine', { render: () => null });
  setGlobal('escapeHtml', escapeHtml);
  setGlobal('calculateTokenSpeed', () => null);
  setGlobal('getCostDisplayInfo', (standardCost, effectiveCost) => ({standardCost, effectiveCost, hasMultiplier: false}));
  setGlobal('formatCost', value => '$' + value);
  setGlobal('fetchDataWithAuth', async (url) => {
    if (url.startsWith('/dashboard/models?')) return { models: [], channels: [] };
    throw new Error(`unexpected fetchDataWithAuth call: ${url}`);
  });
  setGlobal('fetchAPIWithAuth', async (url) => {
    if (!url.startsWith('/dashboard/logs?')) {
      throw new Error(`unexpected fetchAPIWithAuth call: ${url}`);
    }
    requestedURLs.push(url);
    return { success: true, count: entries.length, data: entries };
  });
  setGlobal('fetchAPIWithAuthRaw', async (url) => {
    requestedURLs.push(url);
    return { res: { status: 404 }, payload: { success: false } };
  });

  try {
    if (locale) localeScripts.forEach(script => require(script));
    delete require.cache[require.resolve('./logs.js')];
    const logs = require('./logs.js');
    await windowListeners.pageshow({ persisted: true });
    await new Promise(resolve => setImmediate(resolve));
    await assertions({ logs, requestedURLs, sourceGroup, sourceSelect, tbody });
  } finally {
    if (locale) localeScripts.forEach(script => delete require.cache[require.resolve(script)]);
    delete require.cache[require.resolve('./logs.js')];
    for (const [key, descriptor] of previousGlobals) {
      if (descriptor === undefined) delete global[key];
      else Object.defineProperty(global, key, descriptor);
    }
  }
}

test('admins can select checkin logs when scheduled model detection is disabled', async () => {
  await withLoadedLogsPage({ logSource: 'checkin' }, ({ sourceGroup, sourceSelect }) => {
    assert.equal(sourceGroup.hidden, false);
    assert.equal(sourceSelect.value, 'checkin');
  });
});

test('API token sessions cannot select management log sources', async () => {
  await withLoadedLogsPage({ isTokenRole: true, logSource: 'checkin' }, ({ sourceGroup, sourceSelect }) => {
    assert.equal(sourceGroup.hidden, true);
    assert.equal(sourceSelect.value, 'proxy');
  });
});

test('checkin log filter is sent unchanged in the dashboard request', async () => {
  await withLoadedLogsPage({ logSource: 'checkin' }, ({ requestedURLs }) => {
    assert.equal(requestedURLs.length, 1);
    const requestURL = new URL(requestedURLs[0], 'http://localhost');
    assert.deepEqual(requestURL.searchParams.getAll('log_source'), ['checkin']);
  });
});

test('model filter options contain request models but not redirected models', async () => {
  await withLoadedLogsPage({
    entries: [{
      time: Date.now(),
      model: 'requested-model',
      actual_model: 'redirected-model',
      status_code: 200,
      duration: 0,
      log_source: 'proxy'
    }]
  }, () => {
    assert.deepEqual(global.window.availableLogsModels, ['requested-model']);
  });
});

test('channelless count_tokens logs link to their debug-log entry', async () => {
  await withLoadedLogsPage({
    logSource: 'count_tokens',
    entries: [{
      id: 42,
      time: Date.now(),
      model: 'claude-sonnet-5-5',
      status_code: 200,
      duration: 0.2,
      log_source: 'count_tokens'
    }]
  }, ({ tbody }) => {
    assert.match(tbody.innerHTML, /debug-log-link has-upstream-detail[^>]*data-log-id="42"/);
  });
});

test('privacy block logs display the original message with HTML escaping in both languages', async () => {
  const blocked = 'local: request blocked by privacy policy';
  const messages = [
    `${blocked}: PRIVATE_KEY, API_KEY, CUSTOM_TOKEN`,
    blocked,
    `${blocked}: <custom>"`,
    'upstream: request blocked by privacy policy: API_KEY'
  ];
  const entries = messages.map(message => ({
    time: Date.now(), status_code: 400, duration: 0, log_source: 'proxy', message
  }));
  const expected = [messages[0], blocked, `${blocked}: &lt;custom&gt;&quot;`, messages[3]];
  for (const locale of ['zh-CN', 'en']) {
    await withLoadedLogsPage({ entries, locale }, ({ tbody }) => {
      const rendered = [...tbody.innerHTML.matchAll(/logs-message-text[^>]* title="([^"]*)">([^<]*)<\/span>/g)]
        .map(([, title, label]) => [title, label]);
      assert.deepEqual(rendered, expected.map(message => [message, message]));
    });
  }
});

test('token channel visibility also controls actual model text and hover', async () => {
  for (const [isTokenRole, showChannels] of [[true, false], [true, true], [false, false]]) {
    for (const models of [
      { actual_model: 'private-forwarded-model' },
      { response_model: 'private-response-model' },
      { actual_model: 'private-forwarded-model', response_model: 'private-response-model' },
      { actual_model: 'private-forwarded-model', response_model: 'requested-model' }
    ]) {
      await withLoadedLogsPage({
        isTokenRole,
        showChannels,
        entries: [{
          time: Date.now(), model: 'requested-model', ...models,
          thinking_effort: 'high', reasoning_tokens: 123,
          status_code: 200, duration: 0, log_source: 'proxy'
        }]
      }, ({ tbody }) => {
        const html = tbody.innerHTML;
        assert.match(html, /requested-model/);
        if (isTokenRole && !showChannels) {
          assert.doesNotMatch(html, /private-forwarded-model|private-response-model|logs\.titleForwardedModel|logs\.titleResponseModel/);
        } else {
          assert.match(html, /logs\.titleForwardedModel/);
          if (models.actual_model) assert.match(html, /logs\.titleForwardedModel private-forwarded-model/);
          if (models.response_model) assert.ok(html.includes(`logs.titleResponseModel ${models.response_model}`));
        }
      });
    }
  }
});

// 在最小浏览器桩环境中加载 ui.js，把挂到 window 上的格式化函数交给 fn 断言
function withUiFormatters(fn) {
  const previousGlobals = new Map();
  const setGlobal = (key, value) => {
    previousGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  const noop = () => {};
  const element = () => ({
    style: { setProperty: noop },
    dataset: {},
    classList: { add: noop, remove: noop, toggle: noop, contains: () => false },
    appendChild: noop,
    setAttribute: noop,
    getAttribute: () => null,
    addEventListener: noop,
    querySelectorAll: () => [],
    querySelector: () => null
  });
  setGlobal('window', {
    location: { pathname: '/', search: '', href: '' },
    addEventListener: noop,
    dispatchEvent: noop,
    matchMedia: () => ({ matches: false, addEventListener: noop })
  });
  setGlobal('localStorage', { getItem: () => null, setItem: noop, removeItem: noop });
  setGlobal('document', {
    addEventListener: noop,
    querySelectorAll: () => [],
    querySelector: () => null,
    getElementById: () => null,
    createElement: element,
    body: element(),
    documentElement: element()
  });
  setGlobal('CustomEvent', function CustomEvent() {});

  try {
    delete require.cache[require.resolve('./ui.js')];
    require('./ui.js');
    fn(global.window);
  } finally {
    delete require.cache[require.resolve('./ui.js')];
    for (const [key, descriptor] of previousGlobals) {
      if (descriptor === undefined) delete global[key];
      else Object.defineProperty(global, key, descriptor);
    }
  }
}

test('small request costs keep significant digits instead of rounding to $0.000', () => {
  withUiFormatters(({ formatCost }) => {
    assert.equal(formatCost(0.0002), '$0.0002');
    assert.equal(formatCost(0.00012345), '$0.00012');
    assert.equal(formatCost(0.005), '$0.005');
    assert.equal(formatCost(0.0000004), '<$0.000001');
    assert.equal(formatCost(1.23456), '$1.235');
    assert.equal(formatCost(0), '$0');
    assert.equal(formatCost(0.0002, 2), '$0.00');
  });
});

test('compact numbers carry into the next unit instead of showing 1000.0K', () => {
  withUiFormatters(({ formatNumber }) => {
    assert.equal(formatNumber(999), '999');
    assert.equal(formatNumber(999949), '999.9K');
    assert.equal(formatNumber(999999), '1.0M');
    assert.equal(formatNumber(43900000), '43.9M');
    assert.equal(formatNumber(999999999), '1.0B');
    assert.equal(formatNumber(1532200000), '1.5B');
    assert.equal(formatNumber(2500000000000), '2500.0B');
    assert.equal(formatNumber('abc'), '0');
  });
});

test('cache hit rate includes cache creation and stays unknown without cache reads', () => {
  withUiFormatters(({ calculateCacheHitRate }) => {
    assert.equal(calculateCacheHitRate(10, 85, 5), 0.85);
    assert.equal(calculateCacheHitRate(100, 0, 20), null);
  });
});

test('reasoning logs show a level change on the model badge and the judgment in the message', async () => {
  const business = (client, sent, extra = {}) => ({time: Date.now(), model: 'business', thinking_effort: sent, status_code: 200, duration: 0, log_source: 'proxy',
    reasoning_decision: {status: 'decided', trigger: 'user_input', client_effort: client, suggested_effort: sent, confidence: 0.6, ...extra}});
  for (const isTokenRole of [false, true]) {
    await withLoadedLogsPage({isTokenRole, entries: [
      {...business('xhigh', 'low', {decision_channel_id: 1507, decision_model: 'private-judge', decision_id: 'corr-1', context_truncated: true}), reasoning_tokens: 72},
      business('', 'high'),
      business('max', 'xhigh'),
      business('medium', 'medium'),
      {time: Date.now(), model: 'judge', status_code: 200, duration: 0, log_source: 'proxy', client_protocol: 'system_one',
        reasoning_decision: {status: 'decided', suggested_effort: 'xhigh', confidence: 0.554, duration_ms: 12, cost_unknown: true}},
      {time: Date.now(), model: 'judge', status_code: 504, duration: 0, log_source: 'proxy', client_protocol: 'system_one',
        reasoning_decision: {status: 'fallback', reason: 'timeout'}}]}, ({tbody}) => {
      const badges = [...tbody.innerHTML.matchAll(/<sup[^>]*>(.*?)<\/sup>/g)].map(match => match[1].replace(/<[^>]+>/g, ''));
      assert.deepEqual(badges, ['xhigh→low 72', 'high', 'max→xhigh', 'medium']);
      assert.doesNotMatch(tbody.innerHTML, /logs\.reasoning\.changed/);
      assert.match(tbody.innerHTML, /logs.reasoning.judged xhigh(logs.reasoning.confidence 0.55)?/);
      assert.match(tbody.innerHTML, /logs.reasoning.failed timeout/);
      assert.match(tbody.innerHTML, /logs.costUnknown/);
      assert.doesNotMatch(tbody.innerHTML, /private-judge|1507|corr-1|truncated|user_input/);
    });
  }
});

test('unknown decision cost does not replace known business request cost', async () => {
  await withLoadedLogsPage({entries: [{time: Date.now(), model: 'business', status_code: 200, duration: 0, cost: 0.25, log_source: 'proxy', reasoning_decision: {cost_unknown: true}}]}, ({tbody}) => {
    assert.doesNotMatch(tbody.innerHTML, /logs.costUnknown/);
    assert.match(tbody.innerHTML, /0.25/);
  });
});

test('narrow desktop hides IP and token columns by default while explicit choices persist', () => {
  const previousGlobals = new Map();
  const setGlobal = (key, value) => {
    if (!previousGlobals.has(key)) previousGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  const noop = () => {};
  const storage = new Map();
  const loadPage = (narrow) => {
    const styles = [];
    const menuItems = [];
    const element = () => {
      const listeners = {};
      return {
        dataset: {},
        addEventListener: (type, handler) => { listeners[type] = handler; },
        click: () => listeners.click({ preventDefault: noop, stopPropagation: noop })
      };
    };
    const list = { set innerHTML(_) { menuItems.length = 0; }, appendChild: item => menuItems.push(item) };
    setGlobal('window', {
      t: key => key,
      initPageBootstrap: noop,
      addEventListener: noop,
      matchMedia: query => ({ matches: narrow && query.includes('max-width: 1439px'), addEventListener: noop })
    });
    setGlobal('document', {
      addEventListener: noop,
      getElementById: id => id === 'colToggleList' ? list : null,
      querySelector: () => null,
      querySelectorAll: () => [],
      createElement: element,
      head: { appendChild: style => styles.push(style) }
    });
    setGlobal('localStorage', {
      getItem: key => storage.get(key) ?? null,
      setItem: (key, value) => storage.set(key, value),
      removeItem: key => storage.delete(key)
    });
    delete require.cache[require.resolve('./logs.js')];
    const logs = require('./logs.js');
    logs.applyColVisibility();
    logs.renderColToggleMenu();
    const hiddenColumns = () => [...styles[0].textContent.matchAll(/\.logs-table \.logs-col-([\w-]+) \{ display: none !important; \}/g)].map(m => m[1]);
    const toggle = key => menuItems.find(item => item.dataset.colKey === key).click();
    return { hiddenColumns, toggle };
  };

  try {
    let page = loadPage(true);
    assert.deepEqual(page.hiddenColumns(), ['ip', 'token-desc']);

    page.toggle('ip');
    assert.deepEqual(page.hiddenColumns(), ['token-desc']);
    assert.deepEqual(JSON.parse(storage.get('ccload_logs_columns')), { ip: true });

    page.toggle('ip');
    assert.deepEqual(page.hiddenColumns(), ['ip', 'token-desc']);
    assert.equal(storage.has('ccload_logs_columns'), false);

    storage.set('ccload_logs_columns', JSON.stringify({ ip: true, cost: false }));
    page = loadPage(true);
    assert.deepEqual(page.hiddenColumns(), ['token-desc', 'cost']);
    page = loadPage(false);
    assert.deepEqual(page.hiddenColumns(), ['cost']);
  } finally {
    delete require.cache[require.resolve('./logs.js')];
    for (const [key, descriptor] of previousGlobals) {
      if (descriptor === undefined) delete global[key];
      else Object.defineProperty(global, key, descriptor);
    }
  }
});

test('token speed subtracts first byte only for fast streams without reasoning tokens', () => {
  withUiFormatters(({ calculateTokenSpeed }) => {
    // 无推理、首字 ≤ 3 秒：扣除首字 → 654 / (8 - 2)
    assert.equal(calculateTokenSpeed(654, 8, 2, 0), 109);
    // 无推理但首字 > 3 秒：视为首字前有隐藏生成，按总耗时 → 654 / 27
    assert.equal(calculateTokenSpeed(654, 27, 25, 0), 654 / 27);
    // 含推理：隐藏推理在首字前生成，按总耗时 → 654 / 27
    assert.equal(calculateTokenSpeed(654, 27, 25, 516), 654 / 27);
    // 扣除首字后不足 1 秒时用总耗时
    assert.equal(calculateTokenSpeed(10, 1.5, 1, 0), 10 / 1.5);
    assert.equal(calculateTokenSpeed(0, 5, 1, 0), null);
  });
});

test('traffic volumes, rates and bandwidth peaks use 1000-based units and peaks count bits', () => {
  withUiFormatters(({ formatTrafficBytes, formatTrafficRate, formatTrafficPeak }) => {
    assert.equal(formatTrafficBytes(0), '0 KB');
    assert.equal(formatTrafficBytes(40), '<0.1 KB');
    assert.equal(formatTrafficBytes(1500), '1.5 KB');
    assert.equal(formatTrafficBytes(999999), '1.0 MB');
    assert.equal(formatTrafficBytes(2_340_000_000), '2.34 GB');
    assert.equal(formatTrafficBytes(5_600_000_000_000), '5.60 TB');

    assert.equal(formatTrafficRate(0), '0 KB/s');
    assert.equal(formatTrafficRate(12_300), '12.3 KB/s');
    assert.equal(formatTrafficRate(4_500_000), '4.5 MB/s');
    assert.equal(formatTrafficRate(2_000_000_000), '2000.0 MB/s');

    // 1 MB/s = 8 Mbps
    assert.equal(formatTrafficPeak(0), '0 Mbps');
    assert.equal(formatTrafficPeak(100), '<0.01 Mbps');
    assert.equal(formatTrafficPeak(1_000_000), '8.00 Mbps');
    assert.equal(formatTrafficPeak(125_000_000), '1.00 Gbps');
  });
});

test('log traffic totals cover both sides only when the client side was recorded', () => {
  const previousWindow = global.window;
  const previousDocument = global.document;
  global.window = { addEventListener() {}, initPageBootstrap() {} };
  global.document = { addEventListener() {} };
  delete require.cache[require.resolve('./logs.js')];
  try {
    const { describeLogTraffic } = require('./logs.js');

    assert.deepEqual(describeLogTraffic({ client_in: 100, client_out: 200, upstream_in: 30, upstream_out: 40 }), {
      state: 'full',
      client: { in: 100, out: 200 },
      upstream: { in: 30, out: 40 },
      total: { in: 130, out: 240 }
    });
    // 非最终日志：客户端收发量记在本次请求的最后一条日志上，合计只能含上游侧
    assert.deepEqual(describeLogTraffic({ upstream_in: 30, upstream_out: 40 }), {
      state: 'upstream_only',
      client: null,
      upstream: { in: 30, out: 40 },
      total: { in: 30, out: 40 }
    });
    // 旧日志或未计量
    assert.deepEqual(describeLogTraffic({}), { state: 'none', client: null, upstream: null, total: null });
    // 判档与测试日志没有客户端侧，记为 0 而不是缺失
    assert.equal(describeLogTraffic({ client_in: 0, client_out: 0, upstream_in: 3, upstream_out: 4 }).state, 'full');
  } finally {
    delete require.cache[require.resolve('./logs.js')];
    global.window = previousWindow;
    global.document = previousDocument;
  }
});

test('API token sessions can open the detail of their own log entries', async () => {
  const element = () => ({ style: {}, dataset: {} });
  const modalClasses = new Set();
  const elements = {
    debugLogModal: {
      classList: { add: name => modalClasses.add(name) },
      querySelector: () => ({ classList: { toggle() {} } }),
      querySelectorAll: () => []
    },
    debugLogLoading: element(),
    debugLogError: element(),
    debugLogContent: element(),
    debugLogTraffic: element(),
    debugLogTitleText: element()
  };
  await withLoadedLogsPage({
    isTokenRole: true,
    elements,
    entries: [{
      id: 7, channel_id: 3, time: Date.now(), model: 'm', status_code: 200, duration: 0.2, log_source: 'proxy', message: 'ok',
      client_in: 11, client_out: 22, upstream_in: 33, upstream_out: 44
    }]
  }, async ({ logs, tbody, requestedURLs }) => {
    global.window.formatTrafficBytes = bytes => `${bytes} B`;
    const logId = Number(tbody.innerHTML.match(/data-log-id="(\d+)"/)?.[1]);
    await logs.showDebugLogModal(logId, NaN);

    assert.ok(modalClasses.has('show'));
    assert.equal(elements.debugLogTraffic.hidden, false);
    for (const bytes of [11, 22, 33, 44]) {
      assert.ok(elements.debugLogTraffic.innerHTML.includes(`${bytes} B`), `missing ${bytes} B`);
    }
    assert.deepEqual(requestedURLs.filter(url => url.startsWith('/admin/debug-logs')), []);
  });
});
