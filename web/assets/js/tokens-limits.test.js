const test = require('node:test');
const assert = require('node:assert/strict');
const { buildRpmLimitPayload } = require('./tokens.js');

test('RPM payload distinguishes omitted limits from explicit disabling', () => {
  assert.deepEqual(buildRpmLimitPayload(), {});
  assert.deepEqual(buildRpmLimitPayload(null), {});
  assert.deepEqual(buildRpmLimitPayload(''), { rpm_limit: 0 });
  assert.deepEqual(buildRpmLimitPayload('0'), { rpm_limit: 0 });
  assert.deepEqual(buildRpmLimitPayload(' 60 '), { rpm_limit: 60 });
});

test('RPM payload rejects negative, fractional and non-finite limits', () => {
  for (const value of ['-1', '0.5', 'NaN', 'Infinity', 'abc', '9007199254740992']) {
    assert.throws(() => buildRpmLimitPayload(value), RangeError);
  }
});

/**
 * @brief 在假 DOM 中加载令牌页并执行页面交互
 * @param respond 按请求 URL 返回模拟响应
 * @param run 接收页面动作、DOM、请求和未保存状态的交互脚本；
 *            元素的 listeners 记录 addEventListener 注册的处理器
 */
async function withTokensPage(respond, run) {
  const elements = new Map();
  const makeElement = () => ({
    value: '', checked: false, innerHTML: '', style: {}, dataset: {}, listeners: {},
    classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
    addEventListener(type, listener) { this.listeners[type] = listener; },
    setAttribute() {}, removeAttribute() {}, appendChild() {}, focus() {}
  });
  const document = {
    addEventListener() {}, querySelectorAll() { return []; },
    createElement: makeElement,
    getElementById(id) {
      if (id === 'tpl-token-expiry-options') return null;
      if (!elements.has(id)) elements.set(id, makeElement());
      return elements.get(id);
    }
  };
  const requests = [];
  const notifications = [];
  let bootstrap;
  let actions;
  let changes;
  let inputs;
  let checkFormChanges;
  const window = {
    t: key => key,
    renderModelRows(viewport, list, count, createRow) {
      list.rowCount = count;
      list.rowAt = createRow;
    },
    i18n: { onLocaleChange() {} },
    initPageBootstrap(config) { bootstrap = config.run; },
    initSavedDateRangeFilter() {},
    initDelegatedActions(config) {
      ({ click: actions, change: changes, input: inputs } = config);
    },
    guardUnsavedChanges(check) {
      checkFormChanges = check;
      return () => { checkFormChanges = null; };
    },
    showNotification(message) { notifications.push(message); },
    formatCost: String
  };
  const fetchDataWithAuth = async (url, options = {}) => {
    requests.push({ url, options });
    return respond(url);
  };
  const globals = {
    window, document, fetchDataWithAuth, escapeHtml: String,
    TemplateEngine: { render: makeElement },
    TokenExpiry: require('./token-expiry.js')
  };
  const previous = new Map(Object.keys(globals).map(key => [key, global[key]]));
  const modulePath = require.resolve('./tokens.js');
  delete require.cache[modulePath];
  Object.assign(global, globals);
  try {
    require(modulePath);
    bootstrap();
    await new Promise(resolve => setImmediate(resolve));
    await run({ actions, changes, inputs, document, requests, notifications,
      hasUnsavedChanges: () => checkFormChanges?.() ?? false });
    await new Promise(resolve => setImmediate(resolve));
  } finally {
    delete require.cache[modulePath];
    for (const [key, value] of previous) {
      if (value === undefined) delete global[key];
      else global[key] = value;
    }
  }
}

/**
 * @brief 通过列表行按钮打开令牌编辑面板
 * @param document 页面 DOM
 * @param id 令牌 ID
 */
function openTokenEditor(document, id) {
  const editButton = { classList: { contains: name => name === 'btn-edit' }, closest: () => ({ dataset: { tokenId: String(id) } }) };
  document.getElementById('tokens-container').listeners.click({ target: { closest: () => editButton } });
}

test('create and edit forms submit RPM limits and reject invalid limits before a request', async () => {
  await withTokensPage(() => ({ token: 'new-token', tokens: [] }), async ({ actions, document, requests, notifications }) => {
    actions['show-create-modal']();
    document.getElementById('tokenDescription').value = 'test token';
    document.getElementById('tokenRPMLimit').value = '30';
    await actions['create-token']();
    const create = requests.find(request => request.options.method === 'POST');
    assert.equal(create.url, '/admin/auth-tokens');
    assert.equal(JSON.parse(create.options.body).rpm_limit, 30);

    document.getElementById('editTokenId').value = '7';
    document.getElementById('editTokenDescription').value = 'edited token';
    document.getElementById('editTokenExpiry').value = 'never';
    document.getElementById('editRPMLimit').value = '0';
    await actions['update-token']();
    const update = requests.find(request => request.options.method === 'PUT');
    assert.equal(update.url, '/admin/auth-tokens/7');
    assert.equal(JSON.parse(update.options.body).rpm_limit, 0);

    const submitted = requests.filter(request => ['POST', 'PUT'].includes(request.options.method)).length;
    document.getElementById('tokenRPMLimit').value = '-1';
    await actions['create-token']();
    document.getElementById('editRPMLimit').value = '1.5';
    await actions['update-token']();
    assert.equal(requests.filter(request => ['POST', 'PUT'].includes(request.options.method)).length, submitted);
    assert.ok(notifications.includes('tokens.msg.rpmLimitInteger'));
  });
});

test('token forms save privacy overrides and can restore the global setting', async () => {
  const tokens = [
    { id: 7, description: 'override', privacy_mode: 'off' },
    { id: 8, description: 'legacy' }
  ];
  await withTokensPage(() => ({ token: 'new-token', tokens }), async ({ actions, document, requests, hasUnsavedChanges }) => {
    const submittedMode = (method) => {
      const request = requests.filter(request => request.options.method === method).at(-1);
      return JSON.parse(request.options.body).privacy_mode;
    };

    actions['show-create-modal']();
    const createMode = document.getElementById('tokenPrivacyMode');
    assert.equal(createMode.value, '');
    assert.equal(hasUnsavedChanges(), false);
    createMode.value = 'on';
    assert.equal(hasUnsavedChanges(), true);
    document.getElementById('tokenDescription').value = 'new';
    await actions['create-token']();
    assert.equal(submittedMode('POST'), 'on');
    actions['close-token-result-modal']();

    actions['show-create-modal']();
    assert.equal(createMode.value, '');
    document.getElementById('tokenDescription').value = 'default';
    await actions['create-token']();
    assert.equal(submittedMode('POST'), '');
    actions['close-token-result-modal']();

    openTokenEditor(document, 7);
    const editMode = document.getElementById('editTokenPrivacyMode');
    assert.equal(editMode.value, 'off');
    assert.equal(hasUnsavedChanges(), false);
    actions['close-edit-modal']();

    openTokenEditor(document, 8);
    assert.equal(editMode.value, '');
    editMode.value = 'off';
    await actions['update-token']();
    assert.equal(submittedMode('PUT'), 'off');

    openTokenEditor(document, 7);
    editMode.value = '';
    assert.equal(hasUnsavedChanges(), true);
    await actions['update-token']();
    assert.equal(submittedMode('PUT'), '');
  });
});

test('channel and model pickers offer only enabled channels and models', async () => {
  const channels = [
    { id: 1, name: 'live', enabled: true, models: [{ model: 'live-model' }, { model: 'paused-model', disabled: true }] },
    { id: 2, name: 'off', enabled: false, models: [{ model: 'off-model' }] }
  ];
  const respond = url => (url === '/admin/channels' ? channels : { tokens: [] });
  const pickAll = async ({ actions, changes }, kind) => {
    await actions[`show-${kind}-select-modal`]();
    changes[`toggle-select-all-${kind}s`]({ checked: true });
    actions[`confirm-${kind}-selection`]();
  };
  const update = async (page) => {
    const { actions, document, requests } = page;
    document.getElementById('editTokenId').value = '7';
    document.getElementById('editTokenExpiry').value = 'never';
    await actions['update-token']();
    return JSON.parse(requests.filter(request => request.options.method === 'PUT').at(-1).options.body);
  };

  // Without a channel restriction the model list spans every enabled channel.
  await withTokensPage(respond, async (page) => {
    await pickAll(page, 'model');
    assert.deepEqual((await update(page)).allowed_models, ['live-model']);
  });
  // The channel picker hides disabled channels.
  await withTokensPage(respond, async (page) => {
    await pickAll(page, 'channel');
    assert.deepEqual((await update(page)).allowed_channel_ids, [1]);
  });
  // Saved restrictions on disabled channels and models stay listed and are kept on save.
  const saved = { id: 7, description: 'saved', allowed_models: ['paused-model', 'off-model'], allowed_channel_ids: [2] };
  const respondSaved = url => (url === '/admin/channels' ? channels : { tokens: [saved] });
  await withTokensPage(respondSaved, async (page) => {
    const { document } = page;
    openTokenEditor(document, 7);
    assert.match(document.getElementById('allowedModelsList').innerHTML, /paused-model[\s\S]*off-model/);
    assert.match(document.getElementById('allowedChannelsList').innerHTML, /off/);
    await pickAll(page, 'channel');
    await pickAll(page, 'model');
    const body = await update(page);
    assert.deepEqual(body.allowed_models, ['live-model', 'off-model', 'paused-model']);
    assert.deepEqual(body.allowed_channel_ids, [1, 2]);
  });
});

test('model restriction mode switches without dropping stored models, including unavailable ones', async () => {
  const legacy = { id: 7, description: 'legacy', allowed_models: ['unavailable'] };
  const blocked = { id: 8, description: 'blocked', allowed_models: ['missing'], model_restriction_mode: 'deny' };
  const respond = url => (url === '/admin/channels' ? [] : { tokens: [legacy, blocked] });
  await withTokensPage(respond, async ({ actions, document, requests }) => {
    const save = async () => {
      await actions['update-token']();
      const update = requests.filter(request => request.options.method === 'PUT').at(-1);
      const { allowed_models, model_restriction_mode } = JSON.parse(update.options.body);
      return { allowed_models, model_restriction_mode };
    };

    openTokenEditor(document, 7);
    assert.deepEqual(await save(), { allowed_models: ['unavailable'], model_restriction_mode: 'allow' });

    openTokenEditor(document, 7);
    actions['set-model-restriction-mode']({ dataset: { mode: 'deny' } });
    assert.equal(document.getElementById('allowedModelsHint').textContent, 'tokens.modelHintDeny');
    assert.equal(document.getElementById('editAllowedModelsCount').textContent, 1);
    assert.deepEqual(await save(), { allowed_models: ['unavailable'], model_restriction_mode: 'deny' });

    openTokenEditor(document, 8);
    assert.equal(document.getElementById('allowedModelsHint').textContent, 'tokens.modelHintDeny');
    actions['clear-allowed-models']();
    assert.equal(document.getElementById('editAllowedModelsCount').textContent, 0);
    assert.deepEqual(await save(), { allowed_models: [], model_restriction_mode: 'deny' });
  });
});

test('model picker applies Shift ranges and bulk toggles to the current search results', async () => {
  const models = ['a-1', 'a-2', 'a-3', 'b-1', 'b-2', 'c-1'].map(model => ({ model }));
  const respond = url => (url === '/admin/channels'
    ? [{ id: 1, enabled: true, models }]
    : { tokens: [{ id: 7, description: 'token' }] });
  await withTokensPage(respond, async ({ actions, changes, inputs, document, requests }) => {
    openTokenEditor(document, 7);
    await actions['show-model-select-modal']();
    const search = document.getElementById('modelSearchInput');
    const filter = (value) => {
      search.value = value;
      inputs['filter-available-models'](search);
    };
    const select = (model, checked, shiftKey = false) => {
      actions['toggle-model-for-add']({ dataset: { model }, checked }, { shiftKey });
    };

    filter('b-');
    changes['toggle-select-all-models']({ checked: true });
    filter('a-');
    select('a-1', true);
    select('a-3', true, true);
    assert.equal(document.getElementById('selectedModelsCount').textContent, 5);
    filter('b-2');
    changes['toggle-select-all-models']({ checked: false });
    filter('a-');
    select('a-2', false);
    select('a-3', false, true);
    assert.equal(document.getElementById('selectedModelsCount').textContent, 2);

    actions['confirm-model-selection']();
    await actions['update-token']();
    const update = requests.find(request => request.options.method === 'PUT');
    assert.deepEqual(JSON.parse(update.options.body).allowed_models, ['a-1', 'b-1']);
  });
});

test('300 个渠道的令牌候选按完整匹配集全选，收窄搜索后保留屏外选中状态', async () => {
  const channels = Array.from({ length: 300 }, (_, i) => ({
    id: i + 1, enabled: true, name: i ? `channel-${i}` : '444',
    models: Array.from({ length: i < 3 ? 2400 - i * 100 : 100 + i * 137 % 401 }, (_, j) => ({
      model: `provider-${i % 48}/gpt-model-${String(j).padStart(4, '0')}`
    }))
  }));
  const respond = url => url === '/admin/channels' ? channels : { tokens: [{ id: 7, description: 'token' }] };
  await withTokensPage(respond, async ({ actions, changes, inputs, document }) => {
    openTokenEditor(document, 7);
    await actions['show-model-select-modal']();
    const list = document.getElementById('availableModelsContainer');
    assert.equal(list.rowCount, 27624);
    inputs['filter-available-models']({ value: 'PROVIDER-0/' });
    assert.equal(list.rowCount, 2400);
    changes['toggle-select-all-models']({ checked: true });
    inputs['filter-available-models']({ value: 'model-2399' });
    assert.equal(list.rowCount, 1);
    assert.match(list.rowAt(0).innerHTML, /checked/);
    changes['toggle-select-all-models']({ checked: false });
    assert.equal(document.getElementById('selectedModelsCount').textContent, 2399);
  });
});

test('token editor and model picker share the pending channel preload and retry empty results', async () => {
  let resolveChannels;
  const respond = url => url === '/admin/channels'
    ? new Promise(resolve => { resolveChannels = resolve; })
    : { tokens: [{ id: 7, description: 'token' }] };
  await withTokensPage(respond, async ({ actions, document, requests }) => {
    const channelRequests = () => requests.filter(request => request.url === '/admin/channels').length;
    openTokenEditor(document, 7);
    const first = actions['show-model-select-modal']();
    assert.equal(channelRequests(), 1);
    resolveChannels([]);
    await first;
    actions['close-model-select-modal']();
    const retry = actions['show-model-select-modal']();
    assert.equal(channelRequests(), 2);
    resolveChannels([{ id: 1, enabled: true, models: [{ model: 'restored' }] }]);
    await retry;
    assert.equal(document.getElementById('availableModelsContainer').rowCount, 1);
  });
});
