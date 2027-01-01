const test = require('node:test');
const assert = require('node:assert/strict');
// 与页面相同，编辑器使用公共认证能力判断。
global.isCredentialChannelAuthType = require('./channels-render.js').isCredentialChannelAuthType;

const {
  normalizeInlineKeyRow,
  updateInlineKey,
  pruneKeyAllowedModels,
  selectModelFetchKeyEntries,
  countConfiguredInlineKeys,
  openKeyModelScopeModal,
  closeKeyModelScopeModal,
  confirmKeyModelScope,
  detectKeyModelScope,
  initKeyModelScopeModalEvents,
  setVisibleKeyModelScopeChecked,
  updateKeyModelScopeSelectionCount,
  canFetchInlineKeyRate,
  toggleKeyDisabled
} = require('./channels-keys.js');
const { applyURLStats, normalizeInlineURLConfigs } = require('./channels-urls.js');
const { isOpenCodeChannel } = require('./channels-render.js');
const ModelEntryParser = require('./model-entry-parser.js');

/**
 * @brief 为模型发现请求安装当前渠道编辑草稿及网络替身。
 * @param rows 当前 Key 草稿。
 * @param states Key 冷却和禁用状态。
 * @param onFetch 发现请求的响应替身。
 * @param onError 错误提示回调。
 * @param onWarning 警告提示回调。
 * @param channelId 已保存渠道 ID，null 表示新建渠道。
 * @param authType 当前渠道认证类型。
 * @param proxyURL 当前代理地址草稿。
 * @param customRules 当前未保存的请求改写规则，null 表示未配置。
 * @return 恢复原有全局状态的函数。
 */
function installFetchModelsGlobals({ rows, states, onFetch, onError, onWarning, channelId = null, authType = 'api_key', proxyURL = '', customRules = null }) {
	const globals = {
		window: {
			t: key => key,
      showError: onError,
      showWarning: onWarning,
      collectCustomRulesForSubmit: () => customRules
    },
    document: {
      querySelector: () => null,
      getElementById: id => id === 'channelProxyURL' ? { value: proxyURL } : null
    },
    getValidInlineURLConfigs: () => [{ url: 'https://upstream.test', exact: false, protocols: ['openai'] }],
    getInlineKeyRows: () => rows,
    currentChannelKeyCooldowns: states,
    editingChannelId: channelId,
    editingChannelAuthType: authType,
    selectModelFetchKeyEntries,
    countConfiguredInlineKeys,
    isOpenCodeChannel,
    fetchAPIWithAuth: onFetch,
    console: { ...console, error: () => {} }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return () => {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  };
}

function loadChannelsModals() {
  const modulePath = require.resolve('./channels-modals.js');
  delete require.cache[modulePath];
  return require(modulePath);
}

function loadFetchModelsFromAPI() {
  return loadChannelsModals().fetchModelsFromAPI;
}

test('倍率获取只对定义了受支持管理类型的 API Key 渠道可见', () => {
  const previousWindow = Object.getOwnPropertyDescriptor(global, 'window');
  const previousAuthType = Object.getOwnPropertyDescriptor(global, 'editingChannelAuthType');
  try {
    global.window = { getManagementAccountRateConfig: () => ({ profile: 'new_api' }) };
    global.editingChannelAuthType = 'api_key';
    assert.equal(canFetchInlineKeyRate(), true);

    global.window.getManagementAccountRateConfig = () => null;
    assert.equal(canFetchInlineKeyRate(), false, '未定义管理类型必须隐藏');

    global.window.getManagementAccountRateConfig = () => ({ profile: 'sub2api' });
    global.editingChannelAuthType = 'codex_oauth';
    assert.equal(canFetchInlineKeyRate(), false, 'OAuth 渠道必须隐藏');
  } finally {
    if (previousWindow) Object.defineProperty(global, 'window', previousWindow);
    else delete global.window;
    if (previousAuthType) Object.defineProperty(global, 'editingChannelAuthType', previousAuthType);
    else delete global.editingChannelAuthType;
  }
});

test('inline Key rows preserve and normalize model scopes', () => {
  assert.deepEqual(normalizeInlineKeyRow({
    api_key: ' sk-test ',
    note: ' primary ',
    allowed_models: [' GPT-5 ', 'gpt-5', '', 'Claude-4']
  }), {
    api_key: 'sk-test',
    note: 'primary',
    allowed_models: ['GPT-5', 'Claude-4'],
    model_scope_auto: false,
    priority: 0, weight: 0, cost_multiplier: 1
  });
  assert.deepEqual(normalizeInlineKeyRow('legacy-key').allowed_models, []);
  assert.equal(normalizeInlineKeyRow('legacy-key').model_scope_auto, false);
  assert.equal(normalizeInlineKeyRow({ model_scope_auto: true }).model_scope_auto, true);
  assert.equal(normalizeInlineKeyRow({ model_scope_auto: false }).model_scope_auto, false);
  assert.equal(normalizeInlineKeyRow({ model_scope_auto: 'true' }).model_scope_auto, false);
  assert.equal(normalizeInlineKeyRow({ api_key: 'sk-free', cost_multiplier: 0 }).cost_multiplier, 0);
  assert.equal(normalizeInlineKeyRow({ api_key: 'sk-bad', cost_multiplier: -3 }).cost_multiplier, 1);
  assert.equal(normalizeInlineKeyRow({ api_key: 'sk-nan', cost_multiplier: 'abc' }).cost_multiplier, 1);
});

test('editing Key credentials clears automatic model detection only when the credential changes', () => {
  let dirtyCount = 0;
  const hiddenInput = { value: 'sk-original' };
  const row = {
    api_key: 'sk-original', note: 'primary', allowed_models: ['logical'],
    detected_models: ['upstream'], model_scope_auto: true
  };
  const globals = {
    inlineKeyTableData: [structuredClone(row)],
    editingChannelAuthType: 'api_key',
    document: { getElementById: id => id === 'channelApiKey' ? hiddenInput : null },
    markChannelFormDirty: () => { dirtyCount++; }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  try {
    updateInlineKey(0, ' sk-original ');
    assert.deepEqual(global.inlineKeyTableData[0], row);
    assert.equal(dirtyCount, 0);

    updateInlineKey(0, ' sk-replacement ');
    assert.equal(global.inlineKeyTableData[0].api_key, 'sk-replacement');
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, false);
    assert.equal(global.inlineKeyTableData[0].detected_models, undefined);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, ['logical']);
    assert.equal(global.inlineKeyTableData[0].note, 'primary');
    assert.equal(hiddenInput.value, 'sk-replacement');
    assert.equal(dirtyCount, 1);
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
});

test('filling and clearing a second Key updates whether the editor can sort Keys', () => {
  const sortButton = { disabled: true };
  const globals = {
    inlineKeyTableData: [{ api_key: 'sk-first' }, { api_key: '' }],
    editingChannelAuthType: 'api_key',
    document: { getElementById: id => id === 'sortKeysBtn' ? sortButton : null },
    markChannelFormDirty: () => {}
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  try {
    updateInlineKey(1, ' sk-second ');
    assert.equal(sortButton.disabled, false);

    updateInlineKey(1, '  ');
    assert.equal(sortButton.disabled, true);
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
});

test('removing configured models prunes every restricted Key scope', () => {
  const rows = [
    { api_key: 'sk-primary', model_scope_auto: true, allowed_models: ['GPT-5', 'claude-opus'] },
    { api_key: 'sk-unrestricted', allowed_models: [] }
  ];

  assert.deepEqual(pruneKeyAllowedModels(rows, [{ model: 'gpt-5' }]), [
    { api_key: 'sk-primary', note: '', model_scope_auto: true, allowed_models: ['GPT-5'], priority: 0, weight: 0, cost_multiplier: 1 },
    { api_key: 'sk-unrestricted', note: '', model_scope_auto: false, allowed_models: [], priority: 0, weight: 0, cost_multiplier: 1 }
  ]);
  assert.deepEqual(pruneKeyAllowedModels(
    [{ api_key: 'sk-thinking', allowed_models: ['gpt-5'] }],
    [{ model: 'gpt-5(max)' }]
  ), [{ api_key: 'sk-thinking', note: '', model_scope_auto: false, allowed_models: ['gpt-5'], priority: 0, weight: 0, cost_multiplier: 1 }]);
  assert.deepEqual(pruneKeyAllowedModels(rows, []), [
    { api_key: 'sk-primary', note: '', model_scope_auto: true, allowed_models: [], model_scope_empty: true, priority: 0, weight: 0, cost_multiplier: 1 },
    { api_key: 'sk-unrestricted', note: '', model_scope_auto: false, allowed_models: [], priority: 0, weight: 0, cost_multiplier: 1 }
  ]);
});

test('single and batch model deletion use the same Key scope reconciliation', () => {
  const globals = {
    redirectTableData: [{ model: 'gpt-5' }, { model: 'claude-opus' }, { model: 'qwen3' }],
    selectedModelIndices: new Set([1, 2]),
    inlineKeyTableData: [{ api_key: 'sk-scoped', allowed_models: ['gpt-5', 'claude-opus', 'qwen3'] }]
  };
  globals.syncInlineKeyModelScopesWithConfiguredModels = () => {
    globals.inlineKeyTableData = pruneKeyAllowedModels(globals.inlineKeyTableData, globals.redirectTableData);
    global.inlineKeyTableData = globals.inlineKeyTableData;
  };

  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  try {
    const { deleteRedirectModelsAtIndices } = loadChannelsModals();
    assert.equal(deleteRedirectModelsAtIndices([1]), true);
    assert.deepEqual(global.redirectTableData, [{ model: 'gpt-5' }, { model: 'qwen3' }]);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, ['gpt-5', 'qwen3']);
    assert.deepEqual([...global.selectedModelIndices], [1]);

    assert.equal(deleteRedirectModelsAtIndices([0, 1, 99]), true);
    assert.deepEqual(global.redirectTableData, []);
    assert.deepEqual(global.inlineKeyTableData, [{
      api_key: 'sk-scoped',
      note: '',
      allowed_models: [],
      model_scope_empty: true,
      model_scope_auto: false,
      priority: 0, weight: 0, cost_multiplier: 1
    }]);
    assert.deepEqual([...global.selectedModelIndices], []);
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
});

test('directly enabling a scope-auto-disabled Key clears the stale editor marker', async () => {
  const calls = [];
  const notifications = [];
  const globals = {
    window: {
      t: key => key,
      showNotification: (...args) => notifications.push(args)
    },
    editingChannelAuthType: 'api_key',
    editingChannelId: 42,
    channelFormDirty: false,
    currentChannelKeyCooldowns: [{ key_index: 0, disabled: true }],
    inlineKeyTableData: [{ api_key: 'scope-empty-key', model_scope_empty: true }],
    console: { ...console, error: () => {} },
    fetchDataWithAuth: async (url, options) => {
      calls.push({ url, options });
      return options ? { ok: true } : [];
    }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }

  try {
    await toggleKeyDisabled(0);
    assert.equal(calls.length, 2);
    assert.equal(calls[0].url, '/admin/channels/42/key-enable');
    assert.equal(JSON.parse(calls[0].options.body).key_index, 0);
    assert.equal(global.inlineKeyTableData[0].model_scope_empty, undefined);
    assert.equal(notifications.at(-1)[1], 'success');
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
});

test('manually disabling a scope-auto-disabled Key clears the stale editor marker', async () => {
  const calls = [];
  const notifications = [];
  const globals = {
    window: {
      t: key => key,
      showNotification: (...args) => notifications.push(args)
    },
    editingChannelAuthType: 'api_key',
    editingChannelId: 42,
    channelFormDirty: false,
    currentChannelKeyCooldowns: [{ key_index: 0, disabled: false }],
    inlineKeyTableData: [{ api_key: 'scope-empty-key', model_scope_empty: true }],
    console: { ...console, error: () => {} },
    fetchDataWithAuth: async (url, options) => {
      calls.push({ url, options });
      return options ? { ok: true } : [];
    }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }

  try {
    await toggleKeyDisabled(0);
    assert.equal(calls[0].url, '/admin/channels/42/key-disable');
    assert.equal(global.inlineKeyTableData[0].model_scope_empty, undefined);
    assert.equal(notifications.at(-1)[1], 'success');
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
});

test('model fetch excludes empty scopes by default even without a disabled flag', () => {
  const rows = [{ api_key: 'scope-empty-key', model_scope_empty: true }];
  assert.deepEqual(selectModelFetchKeyEntries(rows, []), []);
  assert.deepEqual(selectModelFetchKeyEntries(rows, [{ key_index: 0, disabled: false }]), []);
});

test('fetchModelsFromAPI includes scope-auto-disabled keys and preserves duplicate Key rows', async () => {
  let requestBody;
  const restore = installFetchModelsGlobals({
    rows: [
      { api_key: 'scope-empty-key', model_scope_empty: true },
      { api_key: 'manual-off-key' },
      { api_key: 'enabled-key' },
      { api_key: 'enabled-key' }
    ],
    states: [
      { key_index: 0, disabled: true },
      { key_index: 1, disabled: true },
      { key_index: 2, disabled: false },
      { key_index: 3, disabled: false }
    ],
    onFetch: async (_url, options) => {
      requestBody = JSON.parse(options.body);
      return { success: false, error: 'stop after request capture' };
    },
    onError: () => {}
  });

  try {
    await loadFetchModelsFromAPI()();
  } finally {
    restore();
  }

  assert.deepEqual(requestBody.api_keys, ['enabled-key', 'enabled-key', 'scope-empty-key']);
  assert.equal(requestBody.per_key, true);
});

test('Key model scope master checkbox reflects and changes visible models', () => {
  const allowAll = { checked: false };
  const toggleAll = { checked: false, indeterminate: false, disabled: false };
  const count = { textContent: '' };
  const status = { textContent: '', classList: { toggle() {} } };
  const list = { setAttribute() {} };
  const labels = [{ hidden: false }, { hidden: true }, { hidden: false }];
  const checkboxes = labels.map((label, index) => ({
    checked: index !== 2,
    disabled: true,
    closest: () => label
  }));
  const previousWindow = Object.getOwnPropertyDescriptor(global, 'window');
  const previousDocument = Object.getOwnPropertyDescriptor(global, 'document');
  Object.defineProperty(global, 'window', {
    configurable: true,
    writable: true,
    value: { t: (_key, values) => `${values.selected}/${values.total}` }
  });
  Object.defineProperty(global, 'document', {
    configurable: true,
    writable: true,
    value: {
      getElementById: id => ({
        keyModelScopeAll: allowAll,
        keyModelScopeToggleAll: toggleAll,
        keyModelScopeSelectionCount: count,
        keyModelScopeStatus: status,
        keyModelScopeList: list
      })[id] || null,
      querySelectorAll: selector => selector.includes('input[name="keyAllowedModel"]') ? checkboxes : []
    }
  });

  try {
    updateKeyModelScopeSelectionCount();
    assert.equal(toggleAll.checked, false);
    assert.equal(toggleAll.indeterminate, true);
    assert.equal(toggleAll.disabled, false);

    assert.equal(setVisibleKeyModelScopeChecked(false), true);
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [false, true, false]);
    assert.equal(toggleAll.checked, false);
    assert.equal(toggleAll.indeterminate, false);

    assert.equal(setVisibleKeyModelScopeChecked(true), true);
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [true, true, true]);
    assert.equal(toggleAll.checked, true);
    assert.equal(toggleAll.indeterminate, false);

    allowAll.checked = true;
    updateKeyModelScopeSelectionCount();
    assert.equal(toggleAll.disabled, true);
  } finally {
    if (previousWindow) Object.defineProperty(global, 'window', previousWindow);
    else delete global.window;
    if (previousDocument) Object.defineProperty(global, 'document', previousDocument);
    else delete global.document;
  }
});

test('Escape closes only the topmost Key model scope modal', () => {
  const makeClassList = initial => {
    const classes = new Set(initial);
    return {
      add: (...names) => names.forEach(name => classes.add(name)),
      remove: (...names) => names.forEach(name => classes.delete(name)),
      contains: name => classes.has(name)
    };
  };
  const keyModelScopeModal = {
    dataset: {},
    classList: makeClassList(['show']),
    querySelectorAll: () => [],
    querySelector: () => null,
    addEventListener() {},
    setAttribute() {}
  };
  const channelModal = {
    classList: makeClassList(['show']),
    removeAttribute() {}
  };
  let keydownHandler;
  const previousDocument = Object.getOwnPropertyDescriptor(global, 'document');
  Object.defineProperty(global, 'document', {
    configurable: true,
    writable: true,
    value: {
      activeElement: null,
      getElementById: id => ({ keyModelScopeModal, channelModal })[id] || null,
      querySelectorAll: () => [],
      addEventListener(type, handler, capture) {
        if (type === 'keydown') {
          assert.equal(capture, true);
          keydownHandler = handler;
        }
      }
    }
  });

  try {
    initKeyModelScopeModalEvents();
    assert.equal(typeof keydownHandler, 'function');
    let prevented = false;
    let stopped = false;
    keydownHandler({
      key: 'Escape',
      preventDefault() { prevented = true; },
      stopPropagation() { stopped = true; }
    });

    assert.equal(keyModelScopeModal.classList.contains('show'), false);
    assert.equal(channelModal.classList.contains('show'), true);
    assert.equal(prevented, true);
    assert.equal(stopped, true);
  } finally {
    if (previousDocument) Object.defineProperty(global, 'document', previousDocument);
    else delete global.document;
  }
});

test('per-Key model detection handles stale sessions, model variants, redirect misses, and illegal model names', async () => {
  const listEvents = {};
  const allowAllEvents = {};
  const checkboxes = [];
  const makeClassList = () => ({
    add() {},
    remove() {},
    toggle() {}
  });
  const list = {
    replaceChildren() { checkboxes.length = 0; },
    appendChild(label) { checkboxes.push(label.children[0]); },
    setAttribute() {},
    addEventListener(name, handler) { listEvents[name] = handler; }
  };
  const modal = {
    dataset: {}, classList: makeClassList(), setAttribute() {},
    querySelectorAll: () => [], querySelector: () => null, addEventListener() {}
  };
  const allowAll = {
    checked: true, focus() {},
    addEventListener(name, handler) { allowAllEvents[name] = handler; }
  };
  const detectButton = {
    disabled: false,
    attributes: new Map(),
    setAttribute(name, value) { this.attributes.set(name, value); },
    removeAttribute(name) { this.attributes.delete(name); },
    addEventListener() {}
  };
  const status = { textContent: '', classList: makeClassList() };
  const elements = {
    keyModelScopeModal: modal,
    keyModelScopeList: list,
    keyModelScopeAll: allowAll,
    keyModelScopeSearch: { value: '', addEventListener() {} },
    keyModelScopeModalTitle: { textContent: '' },
    keyModelScopeStatus: status,
    detectKeyModelScopeBtn: detectButton,
    inlineKeyTableBody: { dataset: { delegated: 'true' }, innerHTML: '', appendChild() {} },
    channelModal: { setAttribute() {}, removeAttribute() {} },
    channelProxyURL: { value: ' socks5://127.0.0.1:1080 ' }
  };
  const pending = [];
  const detectedBodies = [];
  const modals = loadChannelsModals();
  const globals = {
    window: { t: key => key, collectCustomRulesForSubmit: () => null },
    document: {
      activeElement: { focus() {} },
      addEventListener() {},
      getElementById: id => elements[id] || null,
      querySelector: () => null,
      querySelectorAll: selector => selector === '#keyModelScopeList input[name="keyAllowedModel"]' ? checkboxes : [],
      createElement: tagName => ({
        tagName,
        children: [],
        dataset: {},
        append(...children) { this.children.push(...children); }
      })
    },
    editingChannelAuthType: 'api_key',
    currentKeyStatusFilter: 'disabled',
    currentChannelKeyCooldowns: [],
    virtualScrollState: {},
    TemplateEngine: { render: () => null },
    inlineKeyTableData: [{ api_key: 'sk-test', note: '', allowed_models: [], detected_models: ['target-a'] }],
    markChannelFormDirty: () => {},
    renderInlineKeyTable: () => {},
    requestAnimationFrame: callback => callback(),
    redirectTableData: [
      { model: 'model-old', redirect_model: '', disabled: false },
      { model: 'model-new', redirect_model: '', disabled: false }
    ],
    getValidInlineURLConfigs: () => [{ url: 'https://upstream.test', exact: false, protocols: [] }],
    editorFinalUpstreamModels: modals.editorFinalUpstreamModels,
    currentEditorUpstreamModelRewrite: modals.currentEditorUpstreamModelRewrite,
    fetchAPIWithAuth: (_url, options) => {
      detectedBodies.push(JSON.parse(options.body));
      return new Promise(resolve => pending.push(resolve));
    }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }

  try {
    initKeyModelScopeModalEvents();
    assert.equal(openKeyModelScopeModal(0), true);
    const staleDetection = detectKeyModelScope();
    assert.equal(detectedBodies[0]?.proxy_url, 'socks5://127.0.0.1:1080');
    assert.equal(detectedBodies[0].custom_request_rules, null);
    closeKeyModelScopeModal(false);
    assert.equal(openKeyModelScopeModal(0), true);
    const customRules = { headers: [{ action: 'override', name: 'User-Agent', value: 'unsaved-client/1.0' }] };
    global.window.collectCustomRulesForSubmit = () => customRules;
    const currentDetection = detectKeyModelScope();
    assert.deepEqual(detectedBodies[1].custom_request_rules, customRules);

    pending[0]({
      success: true,
      data: { key_models: [{ models: [{ model: 'model-old' }] }] }
    });
    await staleDetection;
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [true, true]);
    assert.deepEqual(global.inlineKeyTableData[0].detected_models, ['target-a']);
    assert.equal(detectButton.disabled, true);

    pending[1]({
      success: true,
      data: { key_models: [{ models: [{ model: 'model-new' }] }] }
    });
    await currentDetection;
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [false, true]);
    assert.equal(allowAll.checked, false);
    assert.equal(detectButton.disabled, false);

    closeKeyModelScopeModal(false);
    global.redirectTableData = [
      { model: 'auto', redirect_model: 'target-a', disabled: false },
      { model: 'auto', redirect_model: 'target-b', disabled: false },
      { model: 'other', redirect_model: '', disabled: false }
    ];
    assert.equal(openKeyModelScopeModal(0), true);
    const variantDetection = detectKeyModelScope();
    pending[2]({
      success: true,
      data: { key_models: [{ models: [{ model: 'target-b' }, { model: 'other' }] }] }
    });
    await variantDetection;
    assert.deepEqual(checkboxes.map(checkbox => checkbox.value), ['auto', 'other']);
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [true, true]);
    assert.deepEqual(global.inlineKeyTableData[0].detected_models, ['target-a']);
    assert.equal(confirmKeyModelScope(), true);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, ['auto', 'other']);
    assert.deepEqual(global.inlineKeyTableData[0].detected_models, ['target-b', 'other']);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, true);
    assert.equal(openKeyModelScopeModal(0), true);
    assert.equal(confirmKeyModelScope(), true);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, true, 'confirming unchanged selections preserves automatic scope');
    assert.equal(openKeyModelScopeModal(0), true);
    checkboxes[0].checked = false;
    listEvents.change();
    checkboxes[0].checked = true;
    listEvents.change();
    assert.equal(confirmKeyModelScope(), true);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, false, 'manual selection owns the scope even when restored to the probe values');
    global.inlineKeyTableData[0].model_scope_auto = true;
    assert.equal(openKeyModelScopeModal(0), true);
    allowAll.checked = true;
    allowAllEvents.change();
    assert.equal(confirmKeyModelScope(), true);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, false);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, []);

    global.inlineKeyTableData = [{ api_key: 'sk-test', note: '', allowed_models: [] }];
    global.redirectTableData = [
      { model: 'A', redirect_model: 'B', disabled: false },
      { model: 'B', redirect_model: 'C', disabled: false }
    ];
    assert.equal(openKeyModelScopeModal(0), true);
    const chainedDetection = detectKeyModelScope();
    pending[3]({
      success: true,
      data: { key_models: [{ models: [{ model: 'C' }] }] }
    });
    await chainedDetection;
    assert.deepEqual(checkboxes.map(checkbox => checkbox.value), ['A', 'B']);
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [true, true]);
    assert.equal(confirmKeyModelScope(), true);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, ['A', 'B']);
    assert.deepEqual(global.inlineKeyTableData[0].detected_models, ['C']);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, true);
    assert.equal(openKeyModelScopeModal(0), true);
    setVisibleKeyModelScopeChecked(false);
    setVisibleKeyModelScopeChecked(true);
    assert.equal(confirmKeyModelScope(), true);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, false, 'manual select-all clears the automatic source');

    // 命中只看最终上游目标：上游有逻辑名 gpt-5、没有重定向目标 gpt-5-2026 时判未命中，
    // 与后端 detectedChannelModelScope 同源，避免写出 allowed 含 gpt-5 而 detected 不含其目标的矛盾范围。
    global.inlineKeyTableData = [{ api_key: 'sk-test', note: '', allowed_models: [] }];
    global.redirectTableData = [
      { model: 'gpt-5', redirect_model: 'gpt-5-2026', disabled: false },
      { model: 'hit', redirect_model: '', disabled: false }
    ];
    assert.equal(openKeyModelScopeModal(0), true);
    const redirectMissDetection = detectKeyModelScope();
    pending[4]({
      success: true,
      data: { key_models: [{ models: [{ model: 'gpt-5' }, { model: 'hit' }] }] }
    });
    await redirectMissDetection;
    assert.deepEqual(checkboxes.map(checkbox => checkbox.value), ['gpt-5', 'hit']);
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [false, true]);
    assert.equal(confirmKeyModelScope(), true);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, ['hit']);
    assert.deepEqual(global.inlineKeyTableData[0].detected_models, ['hit']);

    global.inlineKeyTableData = [{ api_key: 'sk-test', note: '', allowed_models: [] }];
    global.redirectTableData = [{ model: '*', redirect_model: '', disabled: false }];
    assert.equal(openKeyModelScopeModal(0), true);
    assert.deepEqual(checkboxes, []);
    const wildcardDetection = detectKeyModelScope();
    pending[5]({
      success: true,
      data: { key_models: [{ models: [{ model: 'gpt-wildcard' }] }] }
    });
    await wildcardDetection;
    assert.deepEqual(checkboxes, []);
    assert.equal(allowAll.checked, true);

    // OpenAI 上游的最终模型被 body.model 规则改写，命中看 forced 而不是重定向目标 base。
    closeKeyModelScopeModal(false);
    global.window.collectCustomRulesForSubmit = () => ({ body: [{ action: 'override', path: 'model', value: 'forced' }] });
    global.getValidInlineURLConfigs = () => [{ url: 'https://upstream.test', exact: false, protocols: ['openai'] }];
    global.inlineKeyTableData = [{ api_key: 'sk-test', note: '', allowed_models: [] }];
    global.redirectTableData = [
      { model: 'logical', redirect_model: 'base', disabled: false },
      { model: 'other', redirect_model: '', disabled: false }
    ];
    assert.equal(openKeyModelScopeModal(0), true);
    const bodyRuleDetection = detectKeyModelScope();
    pending[6]({
      success: true,
      data: { key_models: [{ models: [{ model: 'forced' }] }] }
    });
    await bodyRuleDetection;
    assert.deepEqual(checkboxes.map(checkbox => checkbox.checked), [true, true]);
    assert.equal(confirmKeyModelScope(), true);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, ['logical', 'other']);
    assert.deepEqual(global.inlineKeyTableData[0].detected_models, ['forced']);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, true);

    assert.equal(openKeyModelScopeModal(0), true);
    const editedDetection = detectKeyModelScope();
    pending[7]({ success: true, data: { key_models: [{ models: [{ model: 'forced' }] }] } });
    await editedDetection;
    checkboxes[1].checked = false;
    listEvents.change();
    assert.equal(confirmKeyModelScope(), true);
    assert.deepEqual(global.inlineKeyTableData[0].allowed_models, ['logical']);
    assert.equal(global.inlineKeyTableData[0].model_scope_auto, false, 'editing probe selections before confirming makes the scope manual');
  } finally {
    closeKeyModelScopeModal(false);
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
});

function installBatchProtocolModeGlobals(response) {
  const requests = [];
  const notifications = [];
  let filterSaves = 0;
  let reloads = 0;
  const makeClassList = (initial = []) => {
    const classes = new Set(initial);
    return {
      add: (...names) => names.forEach(name => classes.add(name)),
      remove: (...names) => names.forEach(name => classes.delete(name)),
      contains: name => classes.has(name),
      toggle(name, force) {
        if (force === undefined ? !classes.has(name) : force) classes.add(name);
        else classes.delete(name);
      }
    };
  };
  const appContainer = {
    inert: false,
    setAttribute(name) { if (name === 'inert') this.inert = true; },
    removeAttribute(name) { if (name === 'inert') this.inert = false; }
  };
  const modelImportModeAppend = { value: 'append', checked: true };
  const modelImportModeReplace = { value: 'replace', checked: false };
  const modelImportFormatText = { value: 'text', checked: true };
  const makeNumericInput = value => ({
    value,
    disabled: false,
    attributes: new Map(),
    setAttribute(name, attributeValue) { this.attributes.set(name, attributeValue); },
    focus() {}
  });
  const makeButton = () => ({
    disabled: false,
    attributes: new Map(),
    getAttribute(name) { return this.attributes.get(name) || null; },
    setAttribute(name, value) { this.attributes.set(name, value); },
    removeAttribute(name) { this.attributes.delete(name); }
  });
  const elements = {
    batchProtocolTransformMode: { value: 'local', disabled: false },
    batchApplyProtocolBtn: makeButton(),
    batchPriority: makeNumericInput('9999999'),
    batchApplyPriorityBtn: makeButton(),
    batchPriorityError: { textContent: '', hidden: true },
    batchWeight: makeNumericInput('7'),
    batchApplyWeightBtn: makeButton(),
    batchWeightError: { textContent: '', hidden: true },
    batchCostMultiplier: makeNumericInput('0.5'),
    batchApplyCostMultiplierBtn: makeButton(),
    batchCostMultiplierError: { textContent: '', hidden: true },
    batchRPMLimit: makeNumericInput('120'),
    batchApplyRPMLimitBtn: makeButton(),
    batchRPMLimitError: { textContent: '', hidden: true },
    batchMaxConcurrency: makeNumericInput('8'),
    batchApplyMaxConcurrencyBtn: makeButton(),
    batchMaxConcurrencyError: { textContent: '', hidden: true },
    batchDailyCostLimit: makeNumericInput('25.5'),
    batchApplyDailyCostLimitBtn: makeButton(),
    batchDailyCostLimitError: { textContent: '', hidden: true },
    batchImportModelsBtn: makeButton(),
    batchClearCooldownsBtn: makeButton(),
    batchAdvancedOptions: { open: true },
    batchFloatingMenu: {
      inert: false,
      attributes: new Map(),
      classList: { toggle() {} },
      getAttribute(name) { return this.attributes.get(name) || null; },
      setAttribute(name, value) { this.attributes.set(name, value); },
      removeAttribute(name) { this.attributes.delete(name); }
    },
    selectedChannelsSummary: { textContent: '' },
    selectedChannelsCountBadge: { textContent: '' },
    batchFloatingMenuCloseBtn: { disabled: false },
    modelImportTextarea: {
      value: '',
      disabled: false,
      dataset: {},
      placeholder: '',
      attributes: new Map(),
      setAttribute(name, value) { this.attributes.set(name, value); },
      focus() {}
    },
    modelImportError: { textContent: '', hidden: true },
    modelImportPreviewContent: { classList: makeClassList(['hidden']) },
    modelImportCount: { textContent: '' },
    modelImportModeFieldset: { hidden: true },
    modelImportTitle: { textContent: '', setAttribute() {} },
    modelImportPreviewLabel: { textContent: '', setAttribute() {} },
    modelImportConfirmBtn: { textContent: '', disabled: false, setAttribute() {} },
    modelImportInputLabel: { textContent: '', setAttribute() {} },
    modelImportInputHint: { textContent: '', setAttribute() {} },
    modelImportTextHelp: { hidden: false },
    modelImportJSONHelp: { hidden: true },
    modelImportModal: {
      classList: makeClassList(),
      dataset: {},
      setAttribute() {}
    },
    channelModal: { setAttribute() {}, removeAttribute() {} },
    visibleSelectionCheckbox: { focus() {} }
  };
  const globals = {
    window: {
      t: (key, params) => params ? { key, params } : key,
      showSuccess: message => notifications.push({ type: 'success', message }),
      showError: message => notifications.push({ type: 'error', message }),
      showWarning: message => notifications.push({ type: 'warning', message }),
      showConfirm: async () => true,
      ModelEntryParser,
      localStorage: { getItem: () => null, setItem() {} }
    },
    document: {
      activeElement: elements.batchImportModelsBtn,
      getElementById: id => elements[id] || null,
      querySelector: selector => ({
        '.app-container': appContainer,
        'input[name="modelImportMode"][value="append"]': modelImportModeAppend,
        'input[name="modelImportMode"]:checked': modelImportModeReplace.checked ? modelImportModeReplace : modelImportModeAppend,
        'input[name="modelImportFormat"][value="text"]': modelImportFormatText,
        'input[name="modelImportFormat"]:checked': modelImportFormatText
      })[selector] || null
    },
    selectedChannelIds: new Set(['11', '22']),
    filteredChannels: [],
    channels: [],
    fetchAPIWithAuth: async (url, options) => {
      requests.push({ url, options });
      return response;
    },
    saveChannelsFilters: () => { filterSaves++; },
    reloadChannelsList: async () => { reloads++; },
    setTimeout: callback => { callback(); return 1; },
    console: { ...console, error: () => {} }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    elements,
    notifications,
    requests,
    selectedChannelIds: globals.selectedChannelIds,
    appContainer,
    modelImportModeAppend,
    modelImportModeReplace,
    get filterSaves() { return filterSaves; },
    get reloads() { return reloads; },
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

function installFetchKeyRateGlobals({
  response,
  rows,
  rateConfig = { profile: 'sub2api', base_url: 'https://sub2api.test' }
}) {
  const requests = [];
  const notifications = [];
  const updateCalls = [];
  let dirty = false;
  const makeButton = () => {
    const label = { textContent: '' };
    return {
      disabled: false,
      attributes: new Map(),
      setAttribute(name, value) { this.attributes.set(name, value); },
      removeAttribute(name) { this.attributes.delete(name); },
      querySelector: () => label
    };
  };
  const globals = {
    window: {
      t: (key, params) => params ? { key, params } : key,
      showSuccess: message => notifications.push({ type: 'success', message }),
      showError: message => notifications.push({ type: 'error', message }),
      getManagementAccountRateConfig: () => rateConfig
    },
    document: {
      querySelector: () => null
    },
    getValidInlineURLConfigs: () => [{ url: 'https://sub2api.test/v1', exact: false, protocols: ['openai'] }],
    getInlineKeyValue: i => (rows[i]?.api_key || ''),
    updateInlineKeyCostMultiplier: (index, value) => {
      updateCalls.push({ index, value });
      dirty = true;
    },
    fetchAPIWithAuth: async (url, options) => {
      requests.push({ url, options });
      return response;
    },
    markChannelFormDirty: () => { dirty = true; },
    console: { ...console, error: () => {} }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    notifications,
    requests,
    updateCalls,
    makeButton,
    get dirty() { return dirty; },
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

function installEditChannelGlobals(channel, {
  editorError = null,
  editorVersion = 'channel-edit-initial',
  editorKeys = [],
  codexCredential = null,
  codexCredentialInfo = null
} = {}) {
  const requests = [];
  const errors = [];
  const authEditorCalls = [];
  let loadedKeys = [];
  const elements = new Map();
  const makeElement = () => {
    const classes = new Set();
    return {
      value: '',
      checked: false,
      disabled: false,
      hidden: false,
      style: {},
      dataset: {},
      classList: {
        add: (...names) => names.forEach(name => classes.add(name)),
        remove: (...names) => names.forEach(name => classes.delete(name)),
        toggle: (name, force = !classes.has(name)) => (force ? classes.add(name) : classes.delete(name), force),
        contains: name => classes.has(name)
      },
      setAttribute() {},
      removeAttribute() {},
      addEventListener() {},
      appendChild() {},
      querySelector: () => null,
      querySelectorAll: () => []
    };
  };
  const getElement = id => {
    if (id === 'channelScheduledCheckEnabledWrapper' || id === 'channelScheduledCheckModelWrapper') {
      return null;
    }
    if (!elements.has(id)) elements.set(id, makeElement());
    return elements.get(id);
  };
  const globals = {
    window: {
      renderModelRows(viewport, list, count, createRow) {
        list.rowCount = count;
        list.rowAt = createRow;
      },
      t: key => key,
      showError: message => errors.push(message),
      channelAvatarContentHTML: () => '',
      addEventListener() {}
    },
    document: {
      getElementById: getElement,
      querySelector: selector => [
        '#channelModal .channel-editor-body',
        '#inlineUrlTableBody'
      ].includes(selector) ? null : makeElement()
    },
    normalizeInlineKeyRow,
    channelAuthTypeFilterLabel: value => value,
    channelAvatarType: value => value.auth_type || 'api_key',
    channels: [],
    editingChannelId: null,
    editingChannelAuthType: 'api_key',
    currentChannelKeyCooldowns: [],
    inlineKeyTableData: [{ api_key: '' }],
    inlineKeyVisible: false,
    inlineURLTableData: channel.urls,
    inlineURLProtocolComboboxes: new Map(),
    selectedURLIndices: new Set(),
    redirectTableData: [],
    selectedModelIndices: new Set(),
    currentModelFilter: '',
    fetchDataWithAuth: async url => (await global.fetchAPIWithAuthRaw(url)).payload.data,
    fetchAPIWithAuthRaw: async (url, options) => {
      if (options?.method === 'PUT') {
        const payload = await global.fetchAPIWithAuth(url, options);
        return { res: { status: payload.success ? 200 : 400 }, payload };
      }
      requests.push(url);
      if (url === `/admin/channels/${channel.id}/editor`) {
        if (editorError) throw editorError;
        const data = {
          channel,
          keys: editorKeys,
          oauth_credential: codexCredential,
          oauth_credential_info: codexCredentialInfo,
          model_stats: { available: true, items: [] },
          url_stats: {
            available: true,
            items: [{ url: channel.urls[0].url, latency_ms: 125, requests: 1, failures: 0 }]
          },
          version: editorVersion,
        };
        return { res: {}, payload: { success: true, data } };
      }
      throw new Error(`unexpected fetch: ${url}`);
    },
    createSearchableCombobox: () => ({
      setValue() {},
      refresh() {},
      getInput: () => null,
      getValue: () => 'auto'
    }),
    TemplateEngine: { render: () => null },
    clearChannelDuplicateHint() {},
    setInlineURLTableData() {},
    applyURLStats,
    urlStatsMap: {},
    renderInlineURLTable() {},
    setInlineKeyTableDataFromAPI(keys) { loadedKeys = keys; },
    renderInlineKeyTable() {},
    applyChannelAuthEditorMode(authType, credential, channel, credentialInfo) {
      authEditorCalls.push({ authType, credential, channel, credentialInfo });
    },
    renderRedirectTable() {},
    markChannelFormDirty() { global.channelFormDirty = true; },
    resetChannelFormDirty() {},
    channelFormDirty: false,
    syncChannelEditorTableSizing() {},
    scheduleChannelEditorTableSizingSync() {},
    console: { ...console, error() {} }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    errors,
    requests,
    authEditorCalls,
    get loadedKeys() { return loadedKeys; },
    getElement,
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

function installCommonModelsGlobals(initialRows = []) {
  const rows = initialRows.map(row => ({ ...row }));
  const notifications = [];
  let dirty = false;
  let renders = 0;
  const globals = {
    window: {
      t: (key, params) => ({ key, params }),
      showSuccess: message => notifications.push({ type: 'success', message }),
      showWarning: message => notifications.push({ type: 'warning', message })
    },
    redirectTableData: rows,
    renderRedirectTable: () => { renders++; },
    markChannelFormDirty: () => { dirty = true; }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    rows,
    notifications,
    get dirty() { return dirty; },
    get renders() { return renders; },
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

function installModelRequestTestGlobals({ dirty = false } = {}) {
  const calls = [];
  const notifications = [];
  const button = {
    disabled: false,
    isConnected: true,
    attributes: new Map(),
    setAttribute(name, value) { this.attributes.set(name, value); },
    removeAttribute(name) { this.attributes.delete(name); }
  };
  const globals = {
    window: {
      t: key => key,
      showWarning: message => notifications.push(message)
    },
    redirectTableData: [{ model: 'requested-model', redirect_model: 'upstream-model', disabled: false }],
    editingChannelId: 7,
    editingChannelAuthType: 'api_key',
    getValidInlineURLConfigs: () => [{ url: 'https://upstream.test', exact: false, protocols: ['codex'] }],
    channelFormDirty: dirty,
    document: { getElementById: id => id === 'channelName' ? { value: 'test-channel' } : null },
    channels: [],
    testChannel: async (...args) => {
      calls.push({ type: 'open', args });
      return true;
    },
    runChannelTest: async () => { calls.push({ type: 'run' }); }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    button,
    calls,
    notifications,
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

function installWebsocketProbeGlobals({
  supported,
  initialChecked,
  urls = ['https://upstream.test'],
  urlConfigs = urls.map(url => ({ url, exact: false, protocols: [] })),
  rows = [{ api_key: 'sk-probe' }],
  urlStats = {},
  keyStates = [],
  authType = 'api_key',
  channelID = null
}) {
  const checkbox = { checked: initialChecked };
  const button = { disabled: false, innerHTML: '检测' };
  const proxyInput = { value: 'socks5://proxy.test:1080' };
  const notifications = [];
  const requests = [];
  let dirty = false;
	const globals = {
		window: {
			t: key => key,
      showNotification: (message, type) => notifications.push({ message, type }),
      showError: message => notifications.push({ message, type: 'error' }),
      collectCustomRulesForSubmit: () => ({
        headers: [{ action: 'override', name: 'X-Probe', value: '1' }]
      })
    },
    document: {
      querySelector: () => ({ value: 'codex' }),
      getElementById: id => ({
        channelWebsockets: checkbox,
        channelProxyURL: proxyInput
      })[id] || null
    },
    getValidInlineURLConfigs: () => urlConfigs,
    runtimeInlineURL: entry => entry.exact ? `${entry.url}#` : entry.url,
    getInlineKeyRows: () => rows,
    urlStatsMap: urlStats,
    currentChannelKeyCooldowns: keyStates,
    editingChannelAuthType: authType,
    editingChannelId: channelID,
    fetchDataWithAuth: async (url, options) => {
      requests.push({ url, body: JSON.parse(options.body) });
      return { supported, error: supported ? '' : '426 Upgrade Required' };
    },
    markChannelFormDirty: () => { dirty = true; }
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    button,
    checkbox,
    notifications,
    get request() { return requests.at(-1) || null; },
    requests,
    get dirty() { return dirty; },
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

test('WebSocket probe skips disabled URLs and keys and checks every enabled URL', async () => {
  const fixture = installWebsocketProbeGlobals({
    supported: true,
    initialChecked: false,
    urls: [
      'https://disabled-upstream.test',
      'https://anthropic-only.test',
      'https://enabled-a.test',
      'https://enabled-b.test'
    ],
    urlConfigs: [
      { url: 'https://disabled-upstream.test', exact: false, protocols: ['codex'] },
      { url: 'https://anthropic-only.test', exact: false, protocols: ['anthropic'] },
      { url: 'https://enabled-a.test', exact: false, protocols: ['codex'] },
      { url: 'https://enabled-b.test', exact: false, protocols: [] }
    ],
    rows: [
      { api_key: 'disabled-key' },
      { api_key: 'enabled-key-a' },
      { api_key: 'enabled-key-b' }
    ],
    urlStats: {
      'https://disabled-upstream.test': { disabled: true }
    },
    keyStates: [{ key_index: 0, disabled: true }]
  });

  try {
    const { detectChannelWebsocketSupport } = loadChannelsModals();
    const supported = await detectChannelWebsocketSupport(fixture.button);

    assert.equal(supported, true);
    assert.equal(fixture.checkbox.checked, true);
    assert.deepEqual(
      fixture.requests.map(request => ({
        url: request.body.url,
        api_key: request.body.api_key
      })),
      [
        { url: 'https://enabled-a.test', api_key: 'enabled-key-a' },
        { url: 'https://enabled-b.test', api_key: 'enabled-key-b' }
      ]
    );
  } finally {
    fixture.restore();
  }
});

test('editing a channel loads the complete editor state with one request', async () => {
  const channel = {
    id: 73,
    name: 'single-url',
    urls: [{ url: 'https://single.test', exact: false, protocols: [] }],
    models: [],
    priority: 100,
    enabled: true,
    protocol_transform_mode: 'auto'
  };
  const keys = [{ api_key: 'sk-priority', priority: -7 }, { api_key: 'sk-default', priority: 0 }];
  const fixture = installEditChannelGlobals(channel, { editorKeys: keys });

  try {
    const { editChannel } = loadChannelsModals();
    await editChannel(channel.id);
    assert.deepEqual(fixture.requests, [`/admin/channels/${channel.id}/editor`]);
    assert.equal(fixture.getElement('quickAddChannelBtn').hidden, false);
    assert.deepEqual(fixture.loadedKeys, keys);
  } finally {
    fixture.restore();
  }
});

test('the channel editor shows the scheduled check-in hint for personal CodeBuddy, WorkBuddy and Qoder', async () => {
  const channel = { id: 73, name: 'personal', auth_type: 'codebuddy_oauth', urls: [{ url: 'https://upstream.test' }], models: [] };
  const fixture = installEditChannelGlobals(channel);
  try {
    const { editChannel } = loadChannelsModals();
    const codeBuddyHint = fixture.getElement('channelCodeBuddyScheduledCheckinHint');
    const qoderHint = fixture.getElement('channelQoderScheduledCheckinHint');
    const cases = [
      ['codebuddy_oauth', false, false, false, 'codebuddy'],
      ['codebuddy_oauth', false, true, false, 'codebuddy'],
      ['codebuddy_oauth', true, false, false, null],
      ['qoder_oauth', false, false, false, 'qoder'],
      ['qoder_oauth', false, false, true, null],
      ['api_key', false, false, false, null]
    ];
    for (const [auth, enterprise, international, copy, hint] of cases) {
      Object.assign(channel, { auth_type: auth, codebuddy_enterprise: enterprise, codebuddy_international: international });
      await editChannel(channel.id, { copy });
      assert.equal(codeBuddyHint.hidden, hint !== 'codebuddy');
      assert.equal(qoderHint.hidden, hint !== 'qoder');
    }
    assert.ok(fixture.requests.every(url => url === '/admin/channels/73/editor'));
  } finally {
    fixture.restore();
  }
});

test('editing a Codex channel loads its AT row and full credential into read-only mode', async () => {
  const channel = {
    id: 75,
    name: 'codex-oauth',
    auth_type: 'codex_oauth',
    urls: [{ url: 'https://chatgpt.com/backend-api/codex/responses', exact: true, protocols: ['codex'] }],
    models: [],
    priority: 0,
    enabled: true,
    protocol_transform_mode: 'upstream'
  };
  const credential = { type: 'codex', access_token: 'at-editor', refresh_token: 'rt-editor' };
  const credentialInfo = { chatgpt_account_id: 'account-editor', plan_type: 'plus' };
  const keys = [{ key_index: 0, api_key: 'at-editor', note: 'Codex OAuth AT' }];
  const fixture = installEditChannelGlobals(channel, {
    editorKeys: keys,
    codexCredential: credential,
    codexCredentialInfo: credentialInfo
  });

  try {
    const { editChannel } = loadChannelsModals();
    await editChannel(channel.id);

    assert.deepEqual(fixture.loadedKeys, keys);
    assert.deepEqual(fixture.authEditorCalls.at(-1), {
      authType: 'codex_oauth',
      credential,
      channel,
      credentialInfo
    });
  } finally {
    fixture.restore();
  }
});

test('复制摘要渠道使用编辑快照中的完整模型、重定向和 Key', async () => {
  const channel = {
    id: 93, name: 'router', auth_type: 'api_key', urls: [{ url: 'https://example.com' }],
    models: Array.from({ length: 20 }, (_, i) => ({ model: `m${i}`, redirect_model: `target${i}` }))
  };
  const keys = [{ key_index: 0, api_key: 'test' }];
  const fixture = installEditChannelGlobals(channel, { editorKeys: keys });
  try {
    global.channels = [{ ...channel, models: null, model_preview: ['m0'], model_count: 20 }];
    global.document.createDocumentFragment = () => ({ appendChild() {} });
    await loadChannelsModals().copyChannel(channel.id, channel.name);
    assert.deepEqual(fixture.requests, ['/admin/channels/93/editor']);
    assert.deepEqual(fixture.loadedKeys, keys);
    assert.equal(global.redirectTableData.length, 20);
    assert.equal(global.redirectTableData.at(-1).redirect_model, 'target19');
  } finally {
    fixture.restore();
  }
});

test('Loomy copy saves an independent session channel by source ID and ordinary editing clears the copy draft', async () => {
  const channel = {
    id: 91, name: 'Loomy', auth_type: 'loomy_session', enabled: true,
    urls: [{ url: 'https://api.loomy.com/api/v1/chat/completions', exact: true, protocols: ['openai'] }],
    models: [{ model: 'chat', redirect_model: '' }], protocol_transform_mode: 'local',
    priority: 12, max_concurrency: 3, proxy_url: 'http://127.0.0.1:7890'
  };
  const fixture = installEditChannelGlobals(channel, { codexCredential: { session: 'private-session', user_id: 'verified-user' } });
  const requests = [];
  const previous = new Map();
  const setGlobal = (key, value) => {
    previous.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  try {
    global.channels = [channel];
    setGlobal('getValidInlineURLConfigs', () => channel.urls);
    setGlobal('getValidInlineKeyRows', () => { throw new Error('session channel must not collect API keys'); });
    setGlobal('fetchAPIWithAuth', async (url, options) => {
      requests.push({ url, method: options.method, headers: options.headers, body: JSON.parse(options.body) });
      return { success: false, error: 'captured' };
    });
    const { copyChannel, editChannel, saveChannel } = loadChannelsModals();
    // 复制真实模型配置会走非空表格分支，补齐该分支依赖的 DOM 容器。
    global.document.createDocumentFragment = () => ({ appendChild() {} });
    await copyChannel(channel.id, channel.name);
    assert.equal(global.editingChannelId, null);
    assert.equal(global.editingChannelAuthType, 'loomy_session');
    assert.notEqual(fixture.getElement('channelName').value, channel.name);
    await saveChannel({ preventDefault() {} });
    assert.equal(requests.length, 1);
    assert.equal(requests[0].url, '/admin/channels/91/loomy-copy');
    assert.equal(requests[0].method, 'POST');
    assert.equal(requests[0].headers['If-Match'], undefined);
    assert.equal(requests[0].body.auth_type, 'loomy_session');
    assert.deepEqual(requests[0].body.urls, channel.urls);
    assert.equal(requests[0].body.max_concurrency, 3);
    assert.equal(requests[0].body.proxy_url, channel.proxy_url);
    assert.equal(requests[0].body.api_key, '');
    assert.deepEqual(requests[0].body.api_keys, []);
    for (const key of ['oauth_credential', 'session', 'user_id', 'management_account']) {
      assert.equal(Object.hasOwn(requests[0].body, key), false);
    }
    await editChannel(channel.id);
    await saveChannel({ preventDefault() {} });
    assert.equal(requests[1].url, '/admin/channels/91');
    assert.equal(requests[1].method, 'PUT');
    assert.equal(requests[1].headers['If-Match'], '"channel-edit-initial"');
  } finally {
    for (const [key, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, key, descriptor);
      else delete global[key];
    }
    fixture.restore();
  }
});

test('saving a ZAI account without models still submits its configuration', async () => {
  const channel = {
    id: 92, name: 'zai-pending', auth_type: 'zai_oauth', models: [], enabled: true,
    urls: [{ url: 'https://zcode.z.ai/api/v1/ultra-zai/anthropic', protocols: ['anthropic'] }]
  };
  const fixture = installEditChannelGlobals(channel, { editorKeys: [] });
  const previous = new Map(['getValidInlineURLConfigs', 'fetchAPIWithAuth'].map(key => [key, Object.getOwnPropertyDescriptor(global, key)]));
  let submitted;
  try {
    const { editChannel, saveChannel } = loadChannelsModals();
    await editChannel(channel.id);
    fixture.getElement('channelName').value = 'renamed';
    global.getValidInlineURLConfigs = () => channel.urls;
    global.fetchAPIWithAuth = async (url, options) => {
      submitted = { url, method: options.method, body: JSON.parse(options.body) };
      return { success: false, error: 'captured' };
    };
    await saveChannel({ preventDefault() {} });
    assert.equal(submitted.url, '/admin/channels/92');
    assert.equal(submitted.method, 'PUT');
    assert.equal(submitted.body.name, 'renamed');
    assert.equal(submitted.body.auth_type, 'zai_oauth');
    assert.deepEqual(submitted.body.models, []);
  } finally {
    for (const [key, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, key, descriptor);
      else delete global[key];
    }
    fixture.restore();
  }
});

test('saving an xAI editor preserves xai_oauth and submits no key material', async () => {
  const channel = {
    id: 77,
    name: 'xai-save',
    scheduled_check_enabled: true,
    scheduled_check_interval_minutes: 37,
    scheduled_check_start_time: '08:30',
    auth_type: 'xai_oauth',
    urls: [{ url: 'https://cli-chat-proxy.grok.com/v1', exact: false, protocols: ['codex'] }],
    models: [],
    enabled: true,
    protocol_transform_mode: 'local'
  };
  const fixture = installEditChannelGlobals(channel, { editorKeys: [] });
  const extraGlobals = new Map();
  const setGlobal = (key, value) => {
    extraGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  let submitted;

  try {
    const { editChannel, saveChannel } = loadChannelsModals();
    await editChannel(channel.id);
    global.redirectTableData.push({ model: 'grok-4', redirect_model: '' });
    fixture.getElement('channelName').value = channel.name;
    fixture.getElement('channelApiKey').value = 'must-be-cleared';
    fixture.getElement('protocolTransformModeValue').value = 'local';
    fixture.getElement('channelEnabled').checked = true;
    for (const id of [
      'channelPriority', 'channelRPMLimit', 'channelMaxConcurrency', 'channelDailyCostLimit',
      'channelScheduledCheckModel', 'channelProxyURL'
    ]) fixture.getElement(id).value = '0';
    setGlobal('getValidInlineURLConfigs', () => channel.urls);
    setGlobal('getValidInlineKeyRows', () => [{ api_key: 'must-not-submit', note: 'secret' }]);
    setGlobal('fetchAPIWithAuth', async (_url, options) => {
      submitted = JSON.parse(options.body);
      return { success: false, error: 'captured' };
    });

    await saveChannel({ preventDefault() {} });
    assert.equal(submitted.auth_type, 'xai_oauth');
    assert.equal(fixture.getElement('channelScheduledCheckIntervalMinutes').value, 37);
    assert.equal(fixture.getElement('channelScheduledCheckStartTime').value, '08:30');
    assert.equal(submitted.scheduled_check_enabled, true);
    assert.equal(submitted.scheduled_check_interval_minutes, 37);
    assert.equal(submitted.scheduled_check_start_time, '08:30');
    assert.equal(fixture.getElement('channelReachabilityGroup').hidden, true);
    assert.equal(Object.hasOwn(submitted, 'reachability_enabled'), false);
    assert.equal(Object.hasOwn(submitted, 'reachability_interval_minutes'), false);
    assert.equal(submitted.api_key, '');
    assert.deepEqual(submitted.api_keys, []);
    assert.equal(submitted.key_strategy, undefined);
    assert.equal(submitted.oauth_credential, undefined);
    assert.equal(submitted.credential, undefined);
    assert.equal(submitted.access_token, undefined);
    assert.equal(submitted.refresh_token, undefined);
    assert.equal(submitted.id_token, undefined);
  } finally {
    for (const [key, descriptor] of extraGlobals) {
      if (descriptor === undefined) delete global[key];
      else Object.defineProperty(global, key, descriptor);
    }
    fixture.restore();
  }
});

test('quota output refills and submits booleans without leaking the previous channel choice', async () => {
  const channel = {
    id: 79, name: 'quota-output', auth_type: 'codex_oauth',
    oauth_quota_passthrough: true,
    urls: [{ url: 'https://upstream.test' }],
    models: []
  };
  const fixture = installEditChannelGlobals(channel);
  const previous = new Map();
  const setGlobal = (name, value) => {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  };
  const submitted = [];
  try {
    const { editChannel, saveChannel, showAddModal } = loadChannelsModals();
    setGlobal('getValidInlineURLConfigs', () => channel.urls);
    setGlobal('getValidInlineKeyRows', () => [{ api_key: 'test-key' }]);
    setGlobal('fetchAPIWithAuth', async (_url, options) => {
      submitted.push(JSON.parse(options.body));
      return { success: false, error: 'captured' };
    });
    const checkbox = fixture.getElement('channelOAuthQuotaPassthrough');
    for (const stored of [true, false, undefined]) {
      channel.oauth_quota_passthrough = stored;
      checkbox.checked = true;
      await editChannel(channel.id);
      assert.equal(checkbox.checked, stored === true);
      global.redirectTableData.push({ model: 'gpt-5', redirect_model: '' });
      await saveChannel({ preventDefault() {} });
      assert.equal(submitted.at(-1).oauth_quota_passthrough, stored === true);
    }
    checkbox.checked = true;
    await saveChannel({ preventDefault() {} });
    assert.equal(submitted.at(-1).oauth_quota_passthrough, true);
    checkbox.checked = false;
    await saveChannel({ preventDefault() {} });
    assert.equal(submitted.at(-1).oauth_quota_passthrough, false);

    // applyChannelAuthEditorMode disables the switch for unsupported channels.
    checkbox.checked = true;
    checkbox.disabled = true;
    await saveChannel({ preventDefault() {} });
    assert.equal(submitted.at(-1).oauth_quota_passthrough, false);
    checkbox.disabled = false;

    fixture.getElement('channelForm').reset = () => {};
    setGlobal('emptyInlineURLConfig', () => ({ url: '' }));
    setGlobal('makeInlineKeyRow', () => ({ api_key: '' }));
    checkbox.checked = true;
    await showAddModal();
    assert.equal(checkbox.checked, false);

    setGlobal('getValidInlineKeyRows', () => [{ api_key: 'test-key', priority: 0, weight: 0 }]);
    for (const [entry, authType] of [[undefined, 'api_key'], ['system_one', 'system_one']]) {
      await showAddModal(entry);
      fixture.getElement('channelName').value = 'new-channel';
      global.redirectTableData.push({ model: 'jev-latest', redirect_model: '' });
      await saveChannel({ preventDefault() {} });
      assert.equal(submitted.at(-1).auth_type, authType);
    }
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
    fixture.restore();
  }
});

test('OpenCode chooser resets to Zen, cancels without changes, and creates the selected API Key channel', async () => {
  const fixture = installEditChannelGlobals({ id: 1, urls: [] });
  const previous = new Map();
  const setGlobal = (name, value) => {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  };
  const submitted = [];
  try {
    const dialog = fixture.getElement('openCodeChannelDialog');
    const dialogEvents = {};
    dialog.open = false;
    dialog.showModal = () => { dialog.open = true; };
    dialog.close = () => { dialog.open = false; };
    dialog.addEventListener = (name, handler) => { dialogEvents[name] = handler; };
    const formEvents = {};
    fixture.getElement('openCodeChannelForm').addEventListener = (name, handler) => {
      assert.equal(formEvents[name], undefined, 'reopening must not bind the form twice');
      formEvents[name] = handler;
    };
    const selection = fixture.getElement('openCodeChannelPreset');
    fixture.getElement('channelForm').reset = () => {};
    setGlobal('emptyInlineURLConfig', () => ({ url: '', exact: false, protocols: [] }));
    setGlobal('makeInlineKeyRow', () => normalizeInlineKeyRow({ api_key: '' }));
    setGlobal('getValidInlineURLConfigs', () => normalizeInlineURLConfigs(global.inlineURLTableData));
    setGlobal('getValidInlineKeyRows', () => global.inlineKeyTableData.filter(row => row.api_key).map(normalizeInlineKeyRow));
    setGlobal('getInlineKeyRows', () => global.inlineKeyTableData);
    setGlobal('selectModelFetchKeyEntries', selectModelFetchKeyEntries);
    setGlobal('countConfiguredInlineKeys', countConfiguredInlineKeys);
    setGlobal('isOpenCodeChannel', isOpenCodeChannel);
    setGlobal('channelFormDirty', false);
    let dirtyMarks = 0;
    setGlobal('markChannelFormDirty', () => { dirtyMarks++; });
    const notifications = [];
    global.window.showSuccess = message => notifications.push(message);
    global.window.showWarning = message => notifications.push(message);
    const fetchedModels = [{ model: 'big-pickle', redirect_model: 'big-pickle' }];
    let modelsResponse = async () => ({ success: true, data: { models: fetchedModels, source: 'api' } });
    setGlobal('fetchAPIWithAuth', async (url, options) => {
      if (url === '/admin/channels/check-duplicate') return { success: true, data: { duplicates: [] } };
      submitted.push({ url, method: options.method, body: JSON.parse(options.body) });
      if (url === '/admin/channels/models/fetch') return modelsResponse();
      return { success: false, error: 'captured' };
    });
    const {
      showAddModal, saveChannel, closeModal, openOpenCodeChannelDialog, closeOpenCodeChannelDialog, continueOpenCodeChannel
    } = loadChannelsModals();
    fixture.getElement('channelName').value = 'existing draft';
    global.editingChannelId = 42;
    openOpenCodeChannelDialog();
    assert.equal(dialog.open, true);
    assert.equal(selection.value, 'opencode_zen');
    selection.value = 'opencode_zen_go';
    closeOpenCodeChannelDialog();
    await continueOpenCodeChannel({ preventDefault() {} });
    assert.equal(dialog.open, false);
    assert.equal(fixture.getElement('channelName').value, 'existing draft');
    assert.equal(global.editingChannelId, 42);
    assert.equal(submitted.length, 0);

    openOpenCodeChannelDialog();
    assert.equal(selection.value, 'opencode_zen');
    selection.value = 'opencode_zen_go';
    dialog.close(); // Native Escape dismisses without confirming.
    assert.equal(fixture.getElement('channelName').value, 'existing draft');
    assert.equal(global.editingChannelId, 42);

    openOpenCodeChannelDialog();
    dialogEvents.click({ target: dialog });
    assert.equal(dialog.open, false);
    assert.equal(fixture.getElement('channelName').value, 'existing draft');
    assert.equal(global.editingChannelId, 42);
    assert.equal(submitted.length, 0);

    for (const [preset, name, url] of [
      ['opencode_zen', 'OpenCode-Zen', 'https://opencode.ai/zen'],
      ['opencode_zen_go', 'OpenCode-Zen-Go', 'https://opencode.ai/zen/go']
    ]) {
      openOpenCodeChannelDialog();
      assert.equal(selection.value, 'opencode_zen');
      selection.value = preset;
      let prevented = false;
      await formEvents.submit({ preventDefault() { prevented = true; } });
      assert.equal(prevented, true);
      assert.equal(dialog.open, false);
      assert.equal(global.editingChannelId, null);
      assert.equal(fixture.getElement('channelName').value, name);
      assert.equal(fixture.getElement('protocolTransformModeValue').value, 'auto');
      assert.deepEqual(global.inlineURLTableData, [{ url, exact: false, protocols: [] }]);
      assert.equal(global.inlineKeyTableData[0].api_key, '');

      // The public catalog is fetched on open, before the user enters a key.
      const discovery = submitted.at(-1);
      assert.equal(discovery.url, '/admin/channels/models/fetch');
      assert.deepEqual(discovery.body.urls, [{ url, exact: false, protocols: [] }]);
      assert.deepEqual(discovery.body.api_keys, ['public']);
      assert.equal(discovery.body.auth_type, 'api_key');
      assert.deepEqual(global.redirectTableData.map(row => row.model), ['big-pickle']);
      assert.equal(dirtyMarks, 0, 'preset discovery must not count as an unsaved edit');

      const apiKey = 'user-api-key';
      global.inlineKeyTableData[0].api_key = apiKey;
      fixture.getElement('channelName').value = `${name} custom`;
      await saveChannel({ preventDefault() {} });
      const request = submitted.at(-1);
      assert.equal(request.url, '/admin/channels');
      assert.equal(request.method, 'POST');
      assert.equal(request.body.name, `${name} custom`);
      assert.equal(request.body.auth_type, 'api_key');
      assert.equal(request.body.protocol_transform_mode, 'auto');
      assert.equal(request.body.api_key, apiKey);
      assert.equal(request.body.api_keys[0].api_key, apiKey);
      assert.deepEqual(request.body.urls, [{ url, exact: false, protocols: [] }]);
      assert.deepEqual(request.body.models.map(entry => entry.model), ['big-pickle']);
    }

    // A response that outlives its editor session must not leak into the next one.
    let releaseModels;
    let modelsRequested;
    const requested = new Promise(resolve => { modelsRequested = resolve; });
    modelsResponse = () => {
      modelsRequested();
      return new Promise(resolve => {
        releaseModels = () => resolve({ success: true, data: { models: fetchedModels, source: 'api' } });
      });
    };
    openOpenCodeChannelDialog();
    const pendingPreset = formEvents.submit({ preventDefault() {} });
    await requested;
    closeModal();
    const notificationCount = notifications.length;
    releaseModels();
    await pendingPreset;
    assert.deepEqual(global.redirectTableData, []);
    assert.equal(notifications.length, notificationCount);

    await showAddModal();
    assert.equal(fixture.getElement('channelName').value, '');
    assert.deepEqual(global.inlineURLTableData, [{ url: '', exact: false, protocols: [] }]);
    assert.equal(global.inlineKeyTableData[0].api_key, '');
    assert.deepEqual(global.redirectTableData, []);
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
    fixture.restore();
  }
});

test('decision chooser prefills the system_one editor with URL, key and decision-auto mapping', async () => {
  const fixture = installEditChannelGlobals({ id: 1, urls: [] });
  const previous = new Map();
  const setGlobal = (name, value) => {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  };
  const submitted = [];
  try {
    const dialog = fixture.getElement('decisionChannelDialog');
    dialog.open = false;
    dialog.showModal = () => { dialog.open = true; };
    dialog.close = () => { dialog.open = false; };
    dialog.addEventListener = () => {};
    const formEvents = {};
    fixture.getElement('decisionChannelForm').addEventListener = (name, handler) => { formEvents[name] = handler; };
    const selection = fixture.getElement('decisionChannelPreset');
    const keyInput = fixture.getElement('decisionChannelKey');
    fixture.getElement('channelForm').reset = () => {};
    setGlobal('emptyInlineURLConfig', () => ({ url: '', exact: false, protocols: [] }));
    setGlobal('makeInlineKeyRow', apiKey => normalizeInlineKeyRow({ api_key: apiKey }));
    setGlobal('getValidInlineURLConfigs', () => normalizeInlineURLConfigs(global.inlineURLTableData));
    setGlobal('getValidInlineKeyRows', () => global.inlineKeyTableData.filter(row => row.api_key).map(normalizeInlineKeyRow));
    setGlobal('getInlineKeyRows', () => global.inlineKeyTableData);
    setGlobal('countConfiguredInlineKeys', countConfiguredInlineKeys);
    setGlobal('isOpenCodeChannel', isOpenCodeChannel);
    setGlobal('fetchAPIWithAuth', async (url, options) => {
      if (url === '/admin/channels/check-duplicate') return { success: true, data: { duplicates: [] } };
      submitted.push({ url, body: JSON.parse(options.body) });
      return { success: false, error: 'captured' };
    });
    const { saveChannel, openDecisionChannelDialog, closeDecisionChannelDialog, continueDecisionChannel } = loadChannelsModals();
    // 预设带 decision-auto 行，走非空模型表格分支。
    global.document.createDocumentFragment = () => ({ appendChild() {} });

    fixture.getElement('channelName').value = 'existing draft';
    openDecisionChannelDialog();
    selection.value = 'gemini';
    keyInput.value = 'typed';
    closeDecisionChannelDialog();
    await continueDecisionChannel({ preventDefault() {} });
    assert.equal(fixture.getElement('channelName').value, 'existing draft');

    for (const [preset, name, url, target] of [
      ['typesafe', 'TypeSafe', 'https://api.typesafe.ai', 'jev-1.14.0'],
      ['gemini', 'Gemini-Decision', 'https://generativelanguage.googleapis.com', 'gemini-decision-1'],
      ['openai', 'OpenAI-Decision', 'https://api.openai.com', 'gpt-6-luna'],
      ['aliyun', 'Aliyun-Decision', 'https://dashscope.aliyuncs.com', 'decision-model'],
      ['vllm_sr', 'vllm-sr', 'https://app.vllm-sr.ai', 'vllm-sr/d3-ultra']
    ]) {
      openDecisionChannelDialog();
      assert.equal(selection.value, 'typesafe');
      assert.equal(keyInput.value, '');
      selection.value = preset;
      keyInput.value = ' sk-decision ';
      await formEvents.submit({ preventDefault() {} });
      assert.equal(dialog.open, false);
      await saveChannel({ preventDefault() {} });
      const request = submitted.at(-1);
      assert.equal(request.url, '/admin/channels');
      assert.equal(request.body.name, name);
      assert.equal(request.body.auth_type, 'system_one');
      assert.deepEqual(request.body.urls.map(entry => entry.url), [url]);
      assert.equal(request.body.api_keys[0].api_key, 'sk-decision');
      assert.deepEqual(request.body.models.map(({ model, redirect_model }) => ({ model, redirect_model })),
        [{ model: 'decision-auto', redirect_model: target }]);
    }

    openDecisionChannelDialog();
    selection.value = 'custom';
    keyInput.value = 'sk-custom';
    await formEvents.submit({ preventDefault() {} });
    assert.equal(fixture.getElement('channelName').value, '');
    assert.equal(global.inlineURLTableData[0].url, '');
    assert.equal(global.inlineKeyTableData[0].api_key, 'sk-custom');
    assert.deepEqual(global.redirectTableData, [{ model: 'decision-auto', redirect_model: '' }]);
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
    fixture.restore();
  }
});

test('saving rejects invalid daily schedules and focuses the field with an inline error', async () => {
  const channel = { id: 80, name: 'invalid-schedule', auth_type: 'api_key', urls: [{ url: 'https://example.com' }], models: [] };
  const fixture = installEditChannelGlobals(channel, { editorKeys: [] });
  try {
    const { editChannel, saveChannel } = loadChannelsModals();
    await editChannel(channel.id);
    for (const [id, value] of [
      ['channelScheduledCheckIntervalMinutes', '0'],
      ['channelScheduledCheckIntervalMinutes', '1.5'],
      ['channelScheduledCheckIntervalMinutes', '1441'],
      ['channelScheduledCheckStartTime', '8:30']
    ]) {
      fixture.getElement('channelScheduledCheckIntervalMinutes').value = '30';
      fixture.getElement('channelScheduledCheckStartTime').value = '08:30';
      const input = fixture.getElement(id);
      input.id = id;
      input.value = value;
      let focused = false;
      input.focus = () => { focused = true; };
      await saveChannel({ preventDefault() {} });
      assert.equal(focused, true);
      assert.equal(fixture.getElement(`${id}Error`).hidden, false);
      assert.ok(fixture.getElement(`${id}Error`).textContent);
    }
    assert.deepEqual(fixture.requests, ['/admin/channels/80/editor']);
  } finally {
    fixture.restore();
  }
});

test('API Key 渠道独立保存连通性检测设置，并校验检测间隔', async () => {
  const channel = {
    id: 80, name: 'probe', auth_type: 'api_key', enabled: true,
    urls: [{ url: 'https://example.com' }], models: []
  };
  const fixture = installEditChannelGlobals(channel);
  const previous = new Map(['getValidInlineURLConfigs', 'getValidInlineKeyRows', 'fetchAPIWithAuth'].map(
    name => [name, Object.getOwnPropertyDescriptor(global, name)]
  ));
  const submitted = [];
  try {
    global.getValidInlineURLConfigs = () => channel.urls;
    global.getValidInlineKeyRows = () => [{ api_key: 'sk-example', priority: 0, weight: 0 }];
    global.fetchAPIWithAuth = async (_url, options) => {
      submitted.push(JSON.parse(options.body));
      return { success: false, error: 'captured' };
    };

    const { editChannel, saveChannel } = loadChannelsModals();
    await editChannel(channel.id);
    global.redirectTableData.push({ model: 'gpt-test' });
    const checkbox = fixture.getElement('channelReachabilityEnabled');
    const interval = fixture.getElement('channelReachabilityIntervalMinutes');
    assert.equal(checkbox.checked, false);
    assert.equal(Number(interval.value), 15);
    await saveChannel({ preventDefault() {} });
    assert.equal(submitted[0].reachability_enabled, false);
    assert.equal(submitted[0].reachability_interval_minutes, 15);
    assert.equal(submitted[0].scheduled_check_interval_minutes, 300);

    checkbox.checked = true;
    interval.focus = () => {};
    for (const value of ['', '0', '1.5', '1441']) {
      interval.value = value;
      await saveChannel({ preventDefault() {} });
      assert.equal(fixture.getElement('channelReachabilityIntervalMinutesError').hidden, false);
    }
    assert.equal(submitted.length, 1);
    interval.value = '37';
    await saveChannel({ preventDefault() {} });
    assert.equal(submitted[1].reachability_enabled, true);
    assert.equal(submitted[1].reachability_interval_minutes, 37);
    assert.equal(submitted[1].scheduled_check_enabled, false);

    channel.reachability_enabled = true;
    channel.reachability_interval_minutes = 37;
    await editChannel(channel.id);
    assert.equal(checkbox.checked, true);
    assert.equal(Number(interval.value), 37);
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
    fixture.restore();
  }
});

test('saving names every missing required field and focuses the first one', async () => {
  const channel = { id: 81, name: '', auth_type: 'api_key', urls: [{ url: 'https://example.com' }], models: [] };
  const fixture = installEditChannelGlobals(channel, { editorKeys: [] });
  const previousValidKeyRows = Object.getOwnPropertyDescriptor(global, 'getValidInlineKeyRows');
  const previousValidURLs = Object.getOwnPropertyDescriptor(global, 'getValidInlineURLConfigs');
  try {
    const { editChannel, saveChannel } = loadChannelsModals();
    await editChannel(channel.id);
    global.window.t = (key, params) => {
      if (key === 'channels.channelName') return 'Name *';
      if (key === 'channels.apiKey') return 'API Key *';
      if (key === 'channels.modelConfig') return 'Model Configuration *';
      if (key === 'channels.requiredFieldSeparator') return ', ';
      return params?.fields !== undefined ? `${key}:${params.fields}` : key;
    };
    global.getValidInlineURLConfigs = () => channel.urls;
    global.getValidInlineKeyRows = () => [];
    fixture.getElement('channelScheduledCheckIntervalMinutes').value = '30';
    fixture.getElement('channelScheduledCheckStartTime').value = '08:30';
    const nameInput = fixture.getElement('channelName');
    nameInput.tagName = 'INPUT';
    nameInput.value = '  ';
    let focused = false;
    nameInput.focus = () => { focused = true; };

    await saveChannel({ preventDefault() {} });

    assert.equal(fixture.errors.at(-1), 'channels.fillAllRequired:Name, API Key, Model Configuration');
    assert.equal(nameInput.classList.contains('is-invalid'), true);
    assert.equal(focused, true);
    assert.deepEqual(fixture.requests, ['/admin/channels/81/editor']);
  } finally {
    for (const [key, descriptor] of [['getValidInlineKeyRows', previousValidKeyRows], ['getValidInlineURLConfigs', previousValidURLs]]) {
      if (descriptor) Object.defineProperty(global, key, descriptor);
      else delete global[key];
    }
    fixture.restore();
  }
});

test('saving an OAuth editor submits the multiplier through the synthetic key row', async () => {
  const channel = {
    id: 79,
    name: 'anth-oauth-save',
    auth_type: 'anthropic_oauth',
    urls: [{ url: 'https://api.anthropic.com', exact: false, protocols: ['anthropic'] }],
    models: [],
    enabled: true,
    protocol_transform_mode: 'local'
  };
  const fixture = installEditChannelGlobals(channel, { editorKeys: [] });
  const extraGlobals = new Map();
  const setGlobal = (key, value) => {
    extraGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  let submitted;

  try {
    const { editChannel, saveChannel } = loadChannelsModals();
    await editChannel(channel.id);
    global.inlineKeyTableData = [{ api_key: 'sk-ant-masked-credential', cost_multiplier: 3 }];
    global.redirectTableData.push({ model: 'claude-sonnet-5', redirect_model: '' });
    fixture.getElement('channelName').value = channel.name;
    fixture.getElement('channelApiKey').value = '';
    fixture.getElement('protocolTransformModeValue').value = 'local';
    fixture.getElement('channelEnabled').checked = true;
    setGlobal('getValidInlineURLConfigs', () => channel.urls);
    setGlobal('getValidInlineKeyRows', () => []);
    setGlobal('fetchAPIWithAuth', async (_url, options) => {
      submitted = JSON.parse(options.body);
      return { success: false, error: 'captured' };
    });

    await saveChannel({ preventDefault() {} });
    assert.equal(submitted.auth_type, 'anthropic_oauth');
    assert.deepEqual(submitted.api_keys, [{ api_key: 'sk-ant-masked-credential', cost_multiplier: 3 }]);
    assert.equal(submitted.cost_multiplier, undefined);
    assert.equal(submitted.key_strategy, undefined);
  } finally {
    for (const [key, descriptor] of extraGlobals) {
      if (descriptor === undefined) delete global[key];
      else Object.defineProperty(global, key, descriptor);
    }
    fixture.restore();
  }
});

test('saving an API Key channel submits per-Key model scopes', async () => {
  const channel = {
    id: 78,
    name: 'scoped-key-save',
    auth_type: 'api_key',
    urls: [{ url: 'https://api.example.com', exact: false, protocols: ['openai'] }],
    models: [],
    enabled: true,
    protocol_transform_mode: 'auto'
  };
  const fixture = installEditChannelGlobals(channel, { editorKeys: [] });
  const extraGlobals = new Map();
  const setGlobal = (key, value) => {
    if (!extraGlobals.has(key)) extraGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  let submitted;

  try {
    const { editChannel, saveChannel } = loadChannelsModals();
    await editChannel(channel.id);
    global.redirectTableData.push({ model: 'gpt-5', redirect_model: '' });
    fixture.getElement('channelName').value = channel.name;
    fixture.getElement('channelApiKey').value = 'sk-scoped';
    fixture.getElement('protocolTransformModeValue').value = 'auto';
    fixture.getElement('channelEnabled').checked = true;
    for (const id of [
      'channelPriority', 'channelRPMLimit', 'channelMaxConcurrency', 'channelDailyCostLimit',
      'channelScheduledCheckModel', 'channelProxyURL'
    ]) fixture.getElement(id).value = '0';
    setGlobal('getValidInlineURLConfigs', () => channel.urls);
    setGlobal('getValidInlineKeyRows', () => [
      { api_key: 'sk-scoped', note: 'primary', allowed_models: ['gpt-5'], model_scope_auto: true, priority: -7, weight: 3, cost_multiplier: 2 },
      { api_key: 'sk-emptied', note: '', allowed_models: [], model_scope_empty: true, priority: 0, weight: 0, cost_multiplier: 1 }
    ]);
    setGlobal('fetchAPIWithAuth', async (_url, options) => {
      submitted = JSON.parse(options.body);
      return { success: false, error: 'captured' };
    });

    await saveChannel({ preventDefault() {} });
	assert.deepEqual(submitted.api_keys, [
		{ api_key: 'sk-scoped', note: 'primary', allowed_models: ['gpt-5'], detected_models: [], model_scope_empty: false, model_scope_auto: true, priority: -7, weight: 3, cost_multiplier: 2 },
      { api_key: 'sk-emptied', note: '', allowed_models: [], detected_models: [], model_scope_empty: true, model_scope_auto: false, priority: 0, weight: 0, cost_multiplier: 1 }
    ]);
    assert.equal(submitted.weight, 0, 'empty channel weight submits auto (0)');
    for (const priority of [1.5, -100000, 10000000, NaN]) {
      submitted = undefined;
      setGlobal('getValidInlineKeyRows', () => [{ api_key: 'sk-test', priority, weight: 0 }]);
      await saveChannel({ preventDefault() {} });
      assert.equal(submitted, undefined, `invalid priority ${priority} must not be submitted`);
    }
    for (const weight of [1.5, -1, 10001, NaN]) {
      submitted = undefined;
      setGlobal('getValidInlineKeyRows', () => [{ api_key: 'sk-test', priority: 0, weight }]);
      await saveChannel({ preventDefault() {} });
      assert.equal(submitted, undefined, `invalid key weight ${weight} must not be submitted`);
    }
    setGlobal('getValidInlineKeyRows', () => [{ api_key: 'sk-test', priority: 0, weight: 0 }]);
    for (const weight of ['-1', '10001', '1.5']) {
      submitted = undefined;
      fixture.getElement('channelWeight').value = weight;
      await saveChannel({ preventDefault() {} });
      assert.equal(submitted, undefined, `invalid channel weight ${weight} must not be submitted`);
    }
    fixture.getElement('channelWeight').value = '10000';
    await saveChannel({ preventDefault() {} });
    assert.equal(submitted.weight, 10000);
    assert.equal(submitted.api_keys[0].priority, 0);
    assert.equal(submitted.key_strategy, undefined);

  } finally {
    for (const [key, descriptor] of extraGlobals) {
      if (descriptor === undefined) delete global[key];
      else Object.defineProperty(global, key, descriptor);
    }
    fixture.restore();
  }
});

test('editing a channel does not open a partial editor when bootstrap fails', async () => {
  const channel = {
    id: 74,
    urls: [{ url: 'https://failed-bootstrap.test', exact: false, protocols: [] }]
  };
  const fixture = installEditChannelGlobals(channel, { editorError: new Error('database unavailable') });

  try {
    const { editChannel } = loadChannelsModals();
    await editChannel(channel.id);

    assert.deepEqual(fixture.requests, [`/admin/channels/${channel.id}/editor`]);
    assert.deepEqual(fixture.errors, ['channels.loadChannelsFailed']);
    assert.equal(fixture.getElement('channelModal').classList.contains('show'), false);
  } finally {
    fixture.restore();
  }
});

test('editing requires a version from the same editor response', async () => {
  const channel = {
    id: 78,
    name: 'no-version',
    urls: [{ url: 'https://unversioned.test', protocols: ['openai'] }]
  };
  const fixture = installEditChannelGlobals(channel, { editorVersion: '' });

  try {
    const { editChannel } = loadChannelsModals();
    await editChannel(channel.id);
    assert.deepEqual(fixture.errors, ['channels.loadChannelsFailed']);
    assert.equal(fixture.getElement('channelModal').classList.contains('show'), false);
  } finally {
    fixture.restore();
  }
});

test('a stale editor retains its draft until it is closed and reopened', async () => {
  const channel = {
    id: 79, name: 'initial', auth_type: 'zai_oauth', enabled: true,
    urls: [{ url: 'https://upstream.test/v1/messages', protocols: ['anthropic'] }],
    models: []
  };
  const fixture = installEditChannelGlobals(channel);
  const captured = [];
  const descriptor = Object.getOwnPropertyDescriptor(global, 'getValidInlineURLConfigs');
  let version = 'initial';
  try {
    global.getValidInlineURLConfigs = () => channel.urls;
    global.fetchAPIWithAuthRaw = async (url, options) => {
      if (!options) {
        assert.equal(url, `/admin/channels/${channel.id}/editor`);
        return {
          res: {},
          payload: { success: true, data: { channel, keys: [], version } }
        };
      }
      captured.push({ url, headers: options.headers, body: JSON.parse(options.body) });
      return {
        res: { status: 412 },
        payload: { success: false, error: 'channel edit conflict' }
      };
    };
    global.window.showConfirm = async () => true;
    const { editChannel, saveChannel, closeModal } = loadChannelsModals();
    await editChannel(channel.id);
    fixture.getElement('channelName').value = 'draft';
    await saveChannel({ preventDefault() {} });
    assert.equal(captured.length, 1);
    assert.equal(captured[0].url, `/admin/channels/${channel.id}`);
    assert.equal(captured[0].headers['If-Match'], '"initial"');
    assert.equal(captured[0].body.name, 'draft');
    assert.equal(fixture.getElement('channelName').value, 'draft');
    assert.equal(fixture.getElement('channelModal').classList.contains('show'), true);
    assert.deepEqual(fixture.errors, ['channels.editorSaveConflict']);
    await saveChannel({ preventDefault() {} });
    assert.equal(captured.length, 1, 'conflict must not blindly adopt the current version');

    await closeModal();
    version = 'refreshed';
    channel.name = 'saved by another editor';
    await editChannel(channel.id);
    assert.equal(fixture.getElement('channelName').value, channel.name);
    await saveChannel({ preventDefault() {} });
    assert.equal(captured[1].headers['If-Match'], '"refreshed"');
  } finally {
    if (descriptor) Object.defineProperty(global, 'getValidInlineURLConfigs', descriptor);
    else delete global.getValidInlineURLConfigs;
    fixture.restore();
  }
});

test('WebSocket probe uses saved Codex OAuth identity without reading API keys', async () => {
  const fixture = installWebsocketProbeGlobals({
    supported: true, initialChecked: false, authType: 'codex_oauth', channelID: 73, rows: []
  });
  global.getInlineKeyRows = () => { throw new Error('OAuth must not read API keys'); };
  try {
    const { detectChannelWebsocketSupport } = loadChannelsModals();
    assert.equal(await detectChannelWebsocketSupport(fixture.button), true);
    assert.deepEqual(fixture.request.body, {
      url: 'https://upstream.test', channel_id: 73, proxy_url: 'socks5://proxy.test:1080',
      custom_request_rules: { headers: [{ action: 'override', name: 'X-Probe', value: '1' }] }
    });
  } finally {
    fixture.restore();
  }
});

test('WebSocket probe requires an OAuth channel to be saved first', async () => {
  const fixture = installWebsocketProbeGlobals({
    supported: true, initialChecked: false, authType: 'codex_oauth', rows: []
  });
  try {
    const { detectChannelWebsocketSupport } = loadChannelsModals();
    assert.equal(await detectChannelWebsocketSupport(fixture.button), false);
    assert.equal(fixture.requests.length, 0);
    assert.deepEqual(fixture.notifications, [{ message: 'channels.websocketsProbeSaveOAuthFirst', type: 'error' }]);
    assert.equal(fixture.button.disabled, false);
  } finally {
    fixture.restore();
  }
});

for (const testCase of [
  {
    name: 'WebSocket probe selects the option when upstream supports it',
    supported: true,
    initialChecked: false,
    expectedNotification: 'channels.websocketsProbeSupported',
    expectedType: 'success'
  },
  {
    name: 'WebSocket probe clears the option when upstream rejects it',
    supported: false,
    initialChecked: true,
    expectedNotification: 'channels.websocketsProbeUnsupported',
    expectedType: 'warning'
  }
]) {
  test(testCase.name, async () => {
    const fixture = installWebsocketProbeGlobals(testCase);
    try {
      const { detectChannelWebsocketSupport } = loadChannelsModals();
      const supported = await detectChannelWebsocketSupport(fixture.button);

      assert.equal(supported, testCase.supported);
      assert.equal(fixture.checkbox.checked, testCase.supported);
      assert.equal(fixture.dirty, true);
      assert.equal(fixture.button.disabled, false);
      assert.deepEqual(fixture.notifications, [{
        message: testCase.expectedNotification,
        type: testCase.expectedType
      }]);
      assert.equal(fixture.request.url, '/admin/channels/websocket-probe');
      assert.deepEqual(fixture.request.body, {
        url: 'https://upstream.test',
        api_key: 'sk-probe',
        proxy_url: 'socks5://proxy.test:1080',
        custom_request_rules: {
          headers: [{ action: 'override', name: 'X-Probe', value: '1' }]
        }
      });
    } finally {
      fixture.restore();
    }
  });
}

test('common models add every selected type and ignore existing names case-insensitively', () => {
  const rows = [
    { model: 'GPT-6-LUNA', redirect_model: 'custom-upstream-model' }
  ];

  const restore = installCommonModelsGlobals();
  try {
    const { addCommonModelsToRows } = loadChannelsModals();
    const result = addCommonModelsToRows(rows, ['anthropic', 'codex', 'anthropic']);

    assert.equal(result.hasSupportedTypes, true);
    assert.ok(result.addedCount > 0);
    assert.equal(rows.length, result.addedCount + 1);
    assert.equal(rows.filter(row => row.model.toLowerCase() === 'gpt-6-luna').length, 1);
    assert.deepEqual(rows.find(row => row.model === 'gpt-6.3-astra'), {
      model: 'gpt-6.3-astra', redirect_model: ''
    });
    assert.equal(rows.some(row => row.model.toLowerCase() === 'gpt-5.5'), false);
    assert.ok(rows.some(row => row.model.startsWith('claude-')));
    assert.equal(rows[0].redirect_model, 'custom-upstream-model');
  } finally {
    restore.restore();
  }
});

test('model export uses selected rows and falls back to all rows when nothing is selected', () => {
  const { getModelsForExport } = loadChannelsModals();
  const rows = [
    { model: 'gpt-a', redirect_model: 'upstream-a' },
    { model: 'gpt-b', disabled: true },
    { model: 'claude' }
  ];

  assert.deepEqual(getModelsForExport(rows, new Set([1])), [{
    model: 'gpt-b', redirect_model: '', disabled: true
  }]);
  assert.deepEqual(getModelsForExport(rows, new Set()), [
    { model: 'gpt-a', redirect_model: 'upstream-a', disabled: false },
    { model: 'gpt-b', redirect_model: '', disabled: true },
    { model: 'claude', redirect_model: '', disabled: false }
  ]);
});

test('common models require at least one supported type', () => {
  const fixture = installCommonModelsGlobals();

  try {
    const { addCommonModels } = loadChannelsModals();
    assert.equal(addCommonModels([]), 0);
    assert.equal(fixture.rows.length, 0);
    assert.equal(fixture.dirty, false);
    assert.equal(fixture.renders, 0);
    assert.deepEqual(fixture.notifications, [{
      type: 'warning',
      message: { key: 'channels.selectCommonModelType', params: undefined }
    }]);
  } finally {
    fixture.restore();
  }
});

test('fetched models sort by model name while preserving existing state', () => {
  const { mergeModelRowsWithFetchedModels } = loadChannelsModals();
  const result = mergeModelRowsWithFetchedModels([
    { model: 'z-existing-model', redirect_model: 'upstream-model', disabled: true }
  ], [
    { model: 'z-existing-model', redirect_model: 'ignored-replacement' },
    { model: 'UPSTREAM-MODEL', redirect_model: 'UPSTREAM-MODEL' },
    { model: 'm-new-model', redirect_model: 'new-upstream' },
    { model: 'a-new-model', redirect_model: 'another-upstream' }
  ]);

  assert.deepEqual(result, {
    rows: [
      { model: 'a-new-model', redirect_model: 'another-upstream', disabled: false },
      { model: 'm-new-model', redirect_model: 'new-upstream', disabled: false },
      { model: 'z-existing-model', redirect_model: 'upstream-model', disabled: true }
    ],
    added: 2,
    removed: 0
  });
});

test('model disabled state toggles without changing the model mapping', () => {
  const { toggleModelDisabledState } = loadChannelsModals();
  const rows = [{ model: 'model-a', redirect_model: 'upstream-a', disabled: false }];

  assert.equal(toggleModelDisabledState(rows, 0), true);
  assert.deepEqual(rows, [{ model: 'model-a', redirect_model: 'upstream-a', disabled: true }]);
  assert.equal(toggleModelDisabledState(rows, 0), true);
  assert.deepEqual(rows, [{ model: 'model-a', redirect_model: 'upstream-a', disabled: false }]);
  assert.equal(toggleModelDisabledState(rows, 9), false);
});

test('model row test opens the test dialog for the current model without running it', async () => {
  const fixture = installModelRequestTestGlobals();

  try {
    const { testRedirectModel } = loadChannelsModals();
    assert.equal(await testRedirectModel(0, fixture.button), true);
    assert.deepEqual(fixture.calls, [
      { type: 'open', args: [{
        id: 7,
        name: 'test-channel',
        urls: [{ url: 'https://upstream.test', exact: false, protocols: ['codex'] }],
        models: [{ model: 'requested-model', redirect_model: 'upstream-model', disabled: false }]
      }, 'requested-model', 'upstream-model'] }
    ]);
    assert.equal(fixture.button.disabled, false);
    assert.equal(fixture.button.attributes.has('aria-busy'), false);
  } finally {
    fixture.restore();
  }
});

test('model row test rejects unsaved channel changes', async () => {
  const fixture = installModelRequestTestGlobals({ dirty: true });

  try {
    const { testRedirectModel } = loadChannelsModals();
    assert.equal(await testRedirectModel(0, fixture.button), false);
    assert.deepEqual(fixture.calls, []);
    assert.deepEqual(fixture.notifications, ['channels.saveBeforeModelTest']);
  } finally {
    fixture.restore();
  }
});

test('model row test can probe a saved disabled target without enabling it', async () => {
  const fixture = installModelRequestTestGlobals();
  global.redirectTableData[0].disabled = true;
  try {
    const { testRedirectModel } = loadChannelsModals();
    assert.equal(await testRedirectModel(0, fixture.button), true);
    assert.deepEqual(fixture.calls.map(call => call.type), ['open']);
    assert.equal(global.redirectTableData[0].disabled, true);
    assert.equal(fixture.button.disabled, false);
    assert.deepEqual(fixture.notifications, []);
  } finally {
    fixture.restore();
  }
});

test('model submit payload includes disabled state', () => {
  const { collectModelsForSubmit } = loadChannelsModals();
  assert.deepEqual(collectModelsForSubmit([
    { model: '  model-a  ', redirect_model: ' upstream-a ', disabled: true },
    { model: 'model-b', redirect_model: '', disabled: false },
    { model: '   ', disabled: true }
  ]), [
    { model: 'model-a', redirect_model: 'upstream-a', disabled: true },
    { model: 'model-b', redirect_model: '', disabled: false }
  ]);
});

test('fetch merge keeps both targets in one model group with their state and price', () => {
  const previousWindow = global.window;
  global.window = { ChannelModelPricing: require('./channels-model-pricing.js') };
  try {
    const { areModelRowsEqual, collectModelsForSubmit, mergeModelRowsWithFetchedModels } = loadChannelsModals();
    const current = [
      { model: 'auto', redirect_model: 'target-b', disabled: true, pricing: { input_price: 1, output_price: 2 } },
      { model: 'auto', redirect_model: 'target-a', disabled: false, pricing: { input_price: 3, output_price: 4 } },
      { model: 'priced', redirect_model: '', disabled: false, pricing: { input_price: 5, output_price: 6 } }
    ];
    const merged = mergeModelRowsWithFetchedModels(current, [{ model: 'AUTO' }, { model: 'priced' }, { model: 'fresh' }]);
    assert.equal(merged.added, 1);
    assert.deepEqual(collectModelsForSubmit(merged.rows), [
      current[0],
      current[1],
      { model: 'fresh', redirect_model: 'fresh', disabled: false },
      current[2]
    ]);
    assert.equal(areModelRowsEqual(merged.rows, merged.rows.map(row => ({ ...row, pricing: null }))), false);
  } finally {
    global.window = previousWindow;
  }
});

test('quick add keeps every fetched target for the same normalized model', async () => {
  const { discoverQuickAddChannelSetup } = loadChannelsModals();
  const setup = await discoverQuickAddChannelSetup(
    'URL=https://gateway.example.com\nAPI_KEY=sk-test',
    async () => ({
      success: true,
      data: { protocol: 'openai', models: [
        { model: 'auto', redirect_model: 'vendor-a/auto' },
        { model: 'auto', redirect_model: 'vendor-b/auto' }
      ] }
    }),
    { stripModelSourcePrefix: true }
  );
  assert.deepEqual(setup.models, [
    { model: 'auto', redirect_model: 'vendor-a/auto', disabled: false },
    { model: 'auto', redirect_model: 'vendor-b/auto', disabled: false }
  ]);
});

test('fetchModelsFromAPI sends every available API key', async () => {
  let requestBody;
  const restore = installFetchModelsGlobals({
    rows: [
      { api_key: 'disabled-key' },
      { api_key: 'cooling-key' },
      { api_key: 'enabled-key-1' },
      { api_key: 'enabled-key-2' }
    ],
    states: [
      { key_index: 0, disabled: true },
      { key_index: 1, disabled: false, cooldown_remaining_ms: 60_000 },
      { key_index: 2, disabled: false },
      { key_index: 3, disabled: false }
    ],
    onFetch: async (_url, options) => {
      requestBody = JSON.parse(options.body);
      return { success: false, error: 'stop after request capture' };
    },
    onError: () => {}
  });

  try {
    await loadFetchModelsFromAPI()();
  } finally {
    restore();
  }

  assert.deepEqual(requestBody.api_keys, ['enabled-key-1', 'enabled-key-2']);
  assert.equal(requestBody.api_key, undefined);
  assert.equal(requestBody.per_key, true);
  assert.equal(requestBody.proxy_url, undefined);
  assert.equal(requestBody.custom_request_rules, null);
  assert.deepEqual(requestBody.urls, [{ url: 'https://upstream.test', exact: false, protocols: ['openai'] }]);
});

test('fetchModelsFromAPI submits the current unsaved request rules', async () => {
  let requestBody;
  const customRules = {
    headers: [{ action: 'override', name: 'User-Agent', value: 'unsaved-client/2.0' }],
    body: [{ action: 'override', path: 'model', value: 'forced-model' }]
  };
  const restore = installFetchModelsGlobals({
    rows: [{ api_key: 'enabled-key' }],
    states: [],
    customRules,
    onFetch: async (_url, options) => {
      requestBody = JSON.parse(options.body);
      return { success: false, error: 'stop after request capture' };
    },
    onError: () => {}
  });

  try {
    await loadFetchModelsFromAPI()();
  } finally {
    restore();
  }

  assert.deepEqual(requestBody.custom_request_rules, customRules);
});

test('fetchModelsFromAPI sends the channel proxy', async () => {
  let requestBody;
  const restore = installFetchModelsGlobals({
    rows: [{ api_key: 'enabled-key' }],
    states: [{ key_index: 0, disabled: false }],
    proxyURL: ' http://127.0.0.1:8080 ',
    onFetch: async (_url, options) => {
      requestBody = JSON.parse(options.body);
      return { success: false, error: 'stop after request capture' };
    },
    onError: () => {}
  });

  try {
    await loadFetchModelsFromAPI()();
  } finally {
    restore();
  }

  assert.equal(requestBody.proxy_url, 'http://127.0.0.1:8080');
});

test('fetchModelsFromAPI uses the earliest recovery key when all enabled keys are cooling', async () => {
  let requestBody;
  const restore = installFetchModelsGlobals({
    rows: [
      { api_key: 'disabled-key' },
      { api_key: 'cooling-late' },
      { api_key: 'cooling-soon' },
      { api_key: 'cooling-soon-higher-index' }
    ],
    states: [
      { key_index: 0, disabled: true },
      { key_index: 1, disabled: false, cooldown_remaining_ms: 60_000 },
      { key_index: 2, disabled: false, cooldown_remaining_ms: 10_000 },
      { key_index: 3, disabled: false, cooldown_remaining_ms: 10_000 }
    ],
    onFetch: async (_url, options) => {
      requestBody = JSON.parse(options.body);
      return { success: false, error: 'stop after request capture' };
    },
    onError: () => {}
  });

  try {
    await loadFetchModelsFromAPI()();
  } finally {
    restore();
  }

  assert.deepEqual(requestBody.api_keys, ['cooling-soon']);
  assert.equal(requestBody.per_key, true);
  assert.deepEqual(requestBody.urls, [{ url: 'https://upstream.test', exact: false, protocols: ['openai'] }]);
});

test('per-Key discovery maps out-of-order results from compact request indices to the original Key rows', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const result = proposeFetchedKeyModelScopes([
    { api_key: 'sk-disabled', allowed_models: ['old'] },
    { api_key: 'sk-a', note: '', allowed_models: [] },
    { api_key: 'sk-b', note: '', allowed_models: [] }
  ], [
    { model: 'logical-a', redirect_model: 'upstream-a' },
    { model: 'common', redirect_model: '' },
    { model: 'logical-b', redirect_model: 'upstream-b' }
  ], [
    { key_index: 1, models: [{ model: 'upstream-b' }, { model: 'common' }] },
    { key_index: 0, models: [{ model: 'upstream-a' }, { model: 'common' }] }
  ], [
    { keyIndex: 1, apiKey: 'sk-a' },
    { keyIndex: 2, apiKey: 'sk-b' }
  ]);

  assert.equal(result.changedCount, 2);
  assert.equal(result.matchedCount, 2);
  assert.equal(result.unmatchedCount, 0);
  assert.equal(result.complete, true);
  assert.deepEqual(result.rows[0], { api_key: 'sk-disabled', allowed_models: ['old'] });
  assert.deepEqual(result.rows.slice(1).map(row => row.model_scope_auto), [true, true]);
  assert.deepEqual(result.rows.slice(1).map(row => row.model_scope_empty), [undefined, undefined]);
  assert.deepEqual(result.rows.slice(1).map(row => row.allowed_models), [
    ['logical-a', 'common'],
    ['common', 'logical-b']
  ]);
});

test('per-Key discovery counts an unchanged scope becoming automatic as a change', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const row = { api_key: 'sk', allowed_models: ['logical'], detected_models: ['upstream'], model_scope_auto: false };
  const propose = rows => proposeFetchedKeyModelScopes(
    rows,
    [{ model: 'logical', redirect_model: 'upstream' }],
    [{ key_index: 0, models: [{ model: 'upstream' }] }],
    [{ keyIndex: 0, apiKey: 'sk' }]
  );
  const first = propose([row]);
  assert.equal(first.changedCount, 1);
  assert.equal(first.rows[0].model_scope_auto, true);
  assert.equal(row.model_scope_auto, false, 'a proposal must not change the editor before acceptance');
  assert.equal(propose(first.rows).changedCount, 0);
  const failed = proposeFetchedKeyModelScopes(
    first.rows, [], [{ key_index: 0, error: 'HTTP 429' }], [{ keyIndex: 0, apiKey: 'sk' }]
  );
  assert.deepEqual(failed.rows, first.rows, 'a failed probe preserves the scope source');
});

test('per-Key discovery applies each provider scope independently', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const result = proposeFetchedKeyModelScopes([
    { api_key: 'micu-codex', allowed_models: [] },
    { api_key: 'micu-claude', allowed_models: [] }
  ], [
    { model: 'gpt-5.4' },
    { model: 'gpt-5.4-mini' },
    { model: 'gpt-5.5' },
    { model: 'gpt-5.6-sol' },
    { model: 'gpt-5.6-terra' }
  ], [
    { key_index: 1, models: [
      { model: 'claude-fable-5' },
      { model: 'claude-haiku-4-5-20251001' },
      { model: 'claude-opus-4-6' },
      { model: 'claude-opus-4-8' },
      { model: 'claude-opus-5' },
      { model: 'claude-sonnet-4-6' },
      { model: 'claude-sonnet-5' }
    ] },
    { key_index: 0, models: [
      { model: 'codex-auto-review' },
      { model: 'gpt-5.4' },
      { model: 'gpt-5.4-mini' },
      { model: 'gpt-5.5' },
      { model: 'gpt-5.6-sol' },
      { model: 'gpt-5.6-terra' }
    ] }
  ], [
    { keyIndex: 0, apiKey: 'micu-codex' },
    { keyIndex: 1, apiKey: 'micu-claude' }
  ]);

  assert.equal(result.complete, false);
  assert.equal(result.changedCount, 2);
  assert.equal(result.matchedCount, 1);
  assert.equal(result.unmatchedCount, 1);
  assert.equal(result.failedCount, 0);
  assert.deepEqual(result.rows, [
    {
      api_key: 'micu-codex',
      model_scope_auto: true,
      allowed_models: ['gpt-5.4', 'gpt-5.4-mini', 'gpt-5.5', 'gpt-5.6-sol', 'gpt-5.6-terra'],
      detected_models: ['gpt-5.4', 'gpt-5.4-mini', 'gpt-5.5', 'gpt-5.6-sol', 'gpt-5.6-terra']
    },
    { api_key: 'micu-claude', allowed_models: [], model_scope_empty: true, model_scope_auto: true }
  ]);
});

test('per-Key discovery clears scope-empty marker when a scope is recovered', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const result = proposeFetchedKeyModelScopes([
    { api_key: 'sk-scope-empty', allowed_models: [], model_scope_empty: true }
  ], [
    { model: 'logical-model', redirect_model: '' }
  ], [
    { key_index: 0, models: [{ model: 'logical-model' }] }
  ], [
    { keyIndex: 0, apiKey: 'sk-scope-empty' }
  ]);

  assert.equal(result.complete, true);
  assert.equal(result.changedCount, 1);
  assert.deepEqual(result.rows, [{
    api_key: 'sk-scope-empty',
    allowed_models: ['logical-model'],
    detected_models: ['logical-model'],
    model_scope_auto: true
  }]);
});

test('per-Key discovery retains the capability of a disabled model row', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const result = proposeFetchedKeyModelScopes(
    [{ api_key: 'sk-disabled-model', allowed_models: [], model_scope_empty: true }],
    [{ model: 'logical-model', redirect_model: 'upstream-model', disabled: true }],
    [{ key_index: 0, models: [{ model: 'upstream-model' }] }],
    [{ keyIndex: 0, apiKey: 'sk-disabled-model' }]
  );

  assert.equal(result.complete, true);
  assert.deepEqual(result.rows[0], {
    api_key: 'sk-disabled-model',
    allowed_models: ['logical-model'],
    detected_models: ['upstream-model'],
    model_scope_auto: true
  });
});

test('per-Key discovery keeps failed Keys unchanged while applying successful Keys', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const result = proposeFetchedKeyModelScopes([
    { api_key: 'sk-disabled', note: '', allowed_models: ['keep-disabled'] },
    { api_key: 'sk-a', note: '', allowed_models: ['logical-a'] },
    { api_key: 'sk-cooling', note: '', allowed_models: ['keep-cooling'] },
    { api_key: 'sk-b', note: '', allowed_models: [] }
  ], [
    { model: 'logical-a', redirect_model: 'upstream-a' },
    { model: 'common', redirect_model: '' },
    { model: 'logical-b', redirect_model: 'upstream-b' }
  ], [
    { key_index: 0, error: 'HTTP 429', models: [] },
    { key_index: 1, models: [{ model: 'upstream-b' }, { model: 'common' }] }
  ], [
    { keyIndex: 1, apiKey: 'sk-a' },
    { keyIndex: 3, apiKey: 'sk-b' }
  ]);

  assert.equal(result.changedCount, 1);
  assert.equal(result.matchedCount, 1);
  assert.equal(result.unmatchedCount, 0);
  assert.equal(result.failedCount, 1);
  assert.equal(result.complete, false);
  assert.deepEqual(result.rows, [
    { api_key: 'sk-disabled', note: '', allowed_models: ['keep-disabled'] },
    { api_key: 'sk-a', note: '', allowed_models: ['logical-a'] },
    { api_key: 'sk-cooling', note: '', allowed_models: ['keep-cooling'] },
    { api_key: 'sk-b', note: '', allowed_models: ['common', 'logical-b'], detected_models: ['common', 'upstream-b'], model_scope_auto: true }
  ]);
});

test('per-Key discovery marks a successful Key with no matching model as empty', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const result = proposeFetchedKeyModelScopes(
    [{ api_key: 'sk-a', note: '', allowed_models: ['keep-me'] }],
    [{ model: 'configured-model', redirect_model: '' }],
    [{ key_index: 0, models: [{ model: 'unknown-upstream-model' }] }],
    [{ keyIndex: 0, apiKey: 'sk-a' }]
  );

  assert.equal(result.changedCount, 1);
  assert.equal(result.matchedCount, 0);
  assert.equal(result.unmatchedCount, 1);
  assert.equal(result.complete, false);
  assert.deepEqual(result.rows[0], {
    api_key: 'sk-a', note: '', allowed_models: [], model_scope_empty: true, model_scope_auto: true
  });
});

test('per-Key discovery keeps final targets separate for chained variants', () => {
  const { proposeFetchedKeyModelScopes } = loadChannelsModals();
  const result = proposeFetchedKeyModelScopes([
    { api_key: 'only-c', allowed_models: [] },
    { api_key: 'only-d', allowed_models: [] }
  ], [
    { model: 'a', redirect_model: 'b' },
    { model: 'a', redirect_model: 'd' },
    { model: 'b', redirect_model: 'c' }
  ], [
    { key_index: 0, models: [{ model: 'c' }] },
    { key_index: 1, models: [{ model: 'd' }] }
  ], [
    { keyIndex: 0, apiKey: 'only-c' },
    { keyIndex: 1, apiKey: 'only-d' }
  ]);

  assert.deepEqual(result.rows.map(row => ({
    allowed_models: row.allowed_models,
    detected_models: row.detected_models
  })), [
    { allowed_models: ['a', 'b'], detected_models: ['c'] },
    { allowed_models: ['a'], detected_models: ['d'] }
  ]);
});

test('per-Key discovery matches the final upstream model after body model rules', () => {
  const { proposeFetchedKeyModelScopes, editorUpstreamModelRewrite } = loadChannelsModals();
  const rules = { body: [{ action: 'override', path: 'model', value: 'forced' }] };
  const propose = (protocols, models) => {
    const row = proposeFetchedKeyModelScopes(
      [{ api_key: 'sk', allowed_models: [] }],
      [{ model: 'logical', redirect_model: 'base' }],
      [{ key_index: 0, models: models.map(model => ({ model })) }],
      [{ keyIndex: 0, apiKey: 'sk' }],
      editorUpstreamModelRewrite(rules, [{ url: 'https://upstream.test', protocols }], 'auto', 'api_key')
    ).rows[0];
    return { allowed: row.allowed_models, detected: row.detected_models || [], empty: row.model_scope_empty === true };
  };

  assert.deepEqual(propose(['openai'], ['forced']), { allowed: ['logical'], detected: ['forced'], empty: false });
  // OpenAI 上游实际发送 forced，目录只有重定向目标 base 时不可路由。
  assert.deepEqual(propose(['openai'], ['base']), { allowed: [], detected: [], empty: true });
  // Gemini 模型在 URL 路径里，body 规则不改写。
  assert.deepEqual(propose(['gemini'], ['base']), { allowed: ['logical'], detected: ['base'], empty: false });
  // 自动检测 URL 可能走任一协议，两个最终模型都属于该行。
  assert.deepEqual(propose([], ['base', 'forced']), { allowed: ['logical'], detected: ['forced', 'base'], empty: false });
});

test('fetchModelsFromAPI uses the saved Antigravity channel without submitting its OAuth token', async () => {
  const requests = [];
  const restore = installFetchModelsGlobals({
    rows: [{ api_key: 'oauth-access-token-that-must-not-be-submitted' }],
    states: [{ key_index: 0, disabled: false }],
    channelId: 42,
    authType: 'antigravity_oauth',
    onFetch: async (url, options) => {
      requests.push({ url, options });
      return { success: false, error: 'stop after request capture' };
    },
    onError: () => {}
  });

  try {
    await loadFetchModelsFromAPI()();
  } finally {
    restore();
  }

  assert.deepEqual(requests, [{
    url: '/admin/channels/42/models/fetch',
    options: undefined
  }]);
});

test('fetchModelsFromAPI rejects a channel whose keys are all disabled', async () => {
  let fetchCalled = false;
  let shownError = '';
  const restore = installFetchModelsGlobals({
    rows: [{ api_key: 'disabled-key' }],
    states: [{ key_index: 0, disabled: true }],
    onFetch: async () => {
      fetchCalled = true;
      return {};
    },
    onError: message => { shownError = message; }
  });

  try {
    await loadFetchModelsFromAPI()();
  } finally {
    restore();
  }

  assert.equal(fetchCalled, false);
  assert.equal(shownError, 'channels.addAtLeastOneEnabledKey');
});

test('fetchKeyRate uses the Sub2API management profile and updates the triggering key row', async () => {
  const fixture = installFetchKeyRateGlobals({
    response: { success: true, data: { effective_rate_multiplier: 1.2 } },
    rows: [{ api_key: 'enabled-key' }]
  });

  try {
    const { fetchKeyRate } = loadChannelsModals();
    const actionBtn = fixture.makeButton();
    await fetchKeyRate(0, actionBtn);

    assert.equal(fixture.requests.length, 1);
    assert.equal(fixture.requests[0].url, '/admin/channels/billing/fetch');
    assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
      profile: 'sub2api',
      base_url: 'https://sub2api.test',
      api_key: 'enabled-key'
    });
    assert.deepEqual(fixture.updateCalls, [{ index: 0, value: '1.2' }]);
    assert.equal(actionBtn.disabled, false);
    assert.equal(fixture.dirty, true);
    assert.deepEqual(fixture.notifications, [{
      type: 'success',
      message: { key: 'channels.fetchRateSuccess', params: { rate: '1.2' } }
    }]);
  } finally {
    fixture.restore();
  }
});

test('fetchKeyRate sends New API management credentials for group multiplier lookup', async () => {
  const fixture = installFetchKeyRateGlobals({
    response: { success: true, data: { effective_rate_multiplier: 0.75 } },
    rows: [{ api_key: 'new-api-key' }],
    rateConfig: {
      profile: 'new_api',
      base_url: 'https://new-api.test',
      access_token: 'management-pat',
      user_id: 42
    }
  });

  try {
    const { fetchKeyRate } = loadChannelsModals();
    await fetchKeyRate(0, fixture.makeButton());

    assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
      profile: 'new_api',
      base_url: 'https://new-api.test',
      api_key: 'new-api-key',
      access_token: 'management-pat',
      user_id: 42
    });
    assert.deepEqual(fixture.updateCalls, [{ index: 0, value: '0.75' }]);
  } finally {
    fixture.restore();
  }
});

test('fetchKeyRate maps authentication failures without touching the row', async () => {
  const fixture = installFetchKeyRateGlobals({
    response: { success: false, data: { code: 'authentication_error' } },
    rows: [{ api_key: 'invalid-key' }]
  });

  try {
    const { fetchKeyRate } = loadChannelsModals();
    const actionBtn = fixture.makeButton();
    await fetchKeyRate(0, actionBtn);

    assert.equal(fixture.updateCalls.length, 0);
    assert.equal(fixture.dirty, false);
    assert.deepEqual(fixture.notifications, [{
      type: 'error',
      message: 'channels.fetchRateError.authentication_error'
    }]);
  } finally {
    fixture.restore();
  }
});

test('batch protocol mode submits selected channel IDs and refreshes the list', async () => {
  const fixture = installBatchProtocolModeGlobals({
    success: true,
    data: { updated: 2, unchanged: 0, not_found_count: 0 }
  });

  try {
    const { batchSetSelectedChannelsProtocolMode } = loadChannelsModals();
    await batchSetSelectedChannelsProtocolMode();

    assert.equal(fixture.requests.length, 1);
    assert.equal(fixture.requests[0].url, '/admin/channels/batch-advanced');
    assert.equal(fixture.requests[0].options.method, 'POST');
    assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
      channel_ids: [11, 22],
      protocol_transform_mode: 'local'
    });
    assert.equal(fixture.selectedChannelIds.size, 0);
    assert.equal(fixture.filterSaves, 1);
    assert.equal(fixture.reloads, 1);
    assert.deepEqual(fixture.notifications, [{
      type: 'success',
      message: {
        key: 'channels.batchProtocolModeSummary',
        params: {
          mode: 'channels.batchProtocolModeValue.local',
          updated: 2,
          unchanged: 0,
          notFound: 0
        }
      }
    }]);
  } finally {
    fixture.restore();
  }
});

test('batch clear cooldowns submits selected channel IDs and refreshes the list', async () => {
  const fixture = installBatchProtocolModeGlobals({
    success: true,
    data: { cleared: 2, not_found_count: 0 }
  });

  try {
    const { batchClearSelectedChannelCooldowns } = loadChannelsModals();
    await batchClearSelectedChannelCooldowns();

    assert.equal(fixture.requests.length, 1);
    assert.equal(fixture.requests[0].url, '/admin/channels/batch-clear-cooldowns');
    assert.equal(fixture.requests[0].options.method, 'POST');
    assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
      channel_ids: [11, 22]
    });
    assert.equal(fixture.selectedChannelIds.size, 0);
    assert.equal(fixture.filterSaves, 1);
    assert.equal(fixture.reloads, 1);
    assert.deepEqual(fixture.notifications, [{
      type: 'success',
      message: {
        key: 'channels.batchClearCooldownsSummary',
        params: { cleared: 2, notFound: 0 }
      }
    }]);
    assert.equal(fixture.elements.batchClearCooldownsBtn.getAttribute('aria-busy'), null);
  } finally {
    fixture.restore();
  }
});

test('batch cost multiplier submits a numeric patch and refreshes the list', async () => {
  const fixture = installBatchProtocolModeGlobals({
    success: true,
    data: { updated: 2, unchanged: 0, not_found_count: 0 }
  });

  try {
    const { batchSetSelectedChannelsCostMultiplier } = loadChannelsModals();
    await batchSetSelectedChannelsCostMultiplier();

    assert.equal(fixture.requests.length, 1);
    assert.equal(fixture.requests[0].url, '/admin/channels/batch-advanced');
    assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
      channel_ids: [11, 22],
      cost_multiplier: 0.5
    });
    assert.equal(fixture.selectedChannelIds.size, 0);
    assert.equal(fixture.filterSaves, 1);
    assert.equal(fixture.reloads, 1);
    assert.deepEqual(fixture.notifications, [{
      type: 'success',
      message: {
        key: 'channels.batchCostMultiplierSummary',
        params: {
          multiplier: 0.5,
          updated: 2,
          unchanged: 0,
          notFound: 0
        }
      }
    }]);
  } finally {
    fixture.restore();
  }
});

for (const testCase of [
  {
    name: 'priority',
    exportName: 'batchSetSelectedChannelsPriority',
    field: 'priority',
    value: 9999999,
    summaryKey: 'channels.batchPrioritySummary'
  },
  {
    name: 'weight',
    exportName: 'batchSetSelectedChannelsWeight',
    field: 'weight',
    value: 7,
    summaryKey: 'channels.batchWeightSummary'
  },
  {
    name: 'RPM',
    exportName: 'batchSetSelectedChannelsRPMLimit',
    field: 'rpm_limit',
    value: 120,
    summaryKey: 'channels.batchRPMLimitSummary'
  },
  {
    name: 'max concurrency',
    exportName: 'batchSetSelectedChannelsMaxConcurrency',
    field: 'max_concurrency',
    value: 8,
    summaryKey: 'channels.batchMaxConcurrencySummary'
  },
  {
    name: 'daily cost limit',
    exportName: 'batchSetSelectedChannelsDailyCostLimit',
    field: 'daily_cost_limit',
    value: 25.5,
    summaryKey: 'channels.batchDailyCostLimitSummary'
  }
]) {
  test(`batch ${testCase.name} submits only its selected channel patch`, async () => {
    const fixture = installBatchProtocolModeGlobals({
      success: true,
      data: { updated: 2, unchanged: 0, not_found_count: 0 }
    });

    try {
      const handler = loadChannelsModals()[testCase.exportName];
      await handler();

      assert.equal(fixture.requests.length, 1);
      assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
        channel_ids: [11, 22],
        [testCase.field]: testCase.value
      });
      assert.equal(fixture.selectedChannelIds.size, 0);
      assert.equal(fixture.filterSaves, 1);
      assert.equal(fixture.reloads, 1);
      assert.deepEqual(fixture.notifications, [{
        type: 'success',
        message: {
          key: testCase.summaryKey,
          params: {
            updated: 2,
            unchanged: 0,
            notFound: 0,
            value: testCase.value
          }
        }
      }]);
    } finally {
      fixture.restore();
    }
  });
}

test('batch RPM rejects fractional values without sending a request', async () => {
  const fixture = installBatchProtocolModeGlobals({ success: true, data: {} });
  fixture.elements.batchRPMLimit.value = '1.5';

  try {
    const { batchSetSelectedChannelsRPMLimit } = loadChannelsModals();
    await batchSetSelectedChannelsRPMLimit();

    assert.equal(fixture.requests.length, 0);
    assert.equal(fixture.selectedChannelIds.size, 2);
    assert.equal(fixture.elements.batchRPMLimit.attributes.get('aria-invalid'), 'true');
    assert.equal(fixture.elements.batchRPMLimitError.hidden, false);
  } finally {
    fixture.restore();
  }
});

test('batch model refresh runs channels concurrently with a bounded pool', async () => {
  const fixture = installBatchProtocolModeGlobals({ success: true, data: {} });
  const extraGlobals = new Map();
  const setGlobal = (key, value) => {
    extraGlobals.set(key, Object.getOwnPropertyDescriptor(global, key));
    Object.defineProperty(global, key, { configurable: true, writable: true, value });
  };
  const channelIDs = [1, 2, 3, 4, 5, 6];
  const pending = [];
  const rowStatuses = new Map();
  let inFlight = 0;
  let maxInFlight = 0;
  const fakeElement = () => ({ style: {}, appendChild() {} });
  fixture.selectedChannelIds.clear();
  channelIDs.forEach(id => fixture.selectedChannelIds.add(String(id)));
  global.document.createElement = fakeElement;
  global.window.ensureNotifyHost = fakeElement;
  setGlobal('requestAnimationFrame', callback => callback());
  setGlobal('setBatchRefreshResult', (channelID, result) => rowStatuses.set(channelID, result.status));
  setGlobal('fetchAPIWithAuth', (url, options) => {
    fixture.requests.push({ url, options });
    maxInFlight = Math.max(maxInFlight, ++inFlight);
    return new Promise(resolve => pending.push(() => {
      inFlight--;
      resolve({ success: true, data: { results: [{ status: 'updated', fetched: 1, total: 1 }] } });
    }));
  });

  try {
    const { batchRefreshSelectedChannelsMerge } = loadChannelsModals();
    const operation = batchRefreshSelectedChannelsMerge();
    while (fixture.requests.length < channelIDs.length || pending.length > 0) {
      await new Promise(resolve => setImmediate(resolve));
      pending.splice(0).forEach(finish => finish());
    }
    await operation;

    assert.equal(maxInFlight, 4);
    const requestedIDs = fixture.requests.map(request => {
      assert.equal(request.url, '/admin/channels/models/refresh-batch');
      const body = JSON.parse(request.options.body);
      assert.equal(body.mode, 'merge');
      return body.channel_ids;
    });
    assert.deepEqual(requestedIDs, channelIDs.map(id => [id]));
    assert.deepEqual([...rowStatuses.entries()].sort((a, b) => a[0] - b[0]), channelIDs.map(id => [id, 'updated']));
    assert.equal(fixture.reloads, 1);
  } finally {
    for (const [key, descriptor] of extraGlobals) {
      if (descriptor) Object.defineProperty(global, key, descriptor);
      else delete global[key];
    }
    fixture.restore();
  }
});

test('batch priority rejects values outside the editor range', async () => {
  const fixture = installBatchProtocolModeGlobals({ success: true, data: {} });
  fixture.elements.batchPriority.value = '10000000';

  try {
    const { batchSetSelectedChannelsPriority } = loadChannelsModals();
    await batchSetSelectedChannelsPriority();

    assert.equal(fixture.requests.length, 0);
    assert.equal(fixture.selectedChannelIds.size, 2);
    assert.equal(fixture.elements.batchPriority.attributes.get('aria-invalid'), 'true');
    assert.equal(fixture.elements.batchPriorityError.hidden, false);
  } finally {
    fixture.restore();
  }
});

test('batch numeric setting marks the whole selection menu busy until the request finishes', async () => {
  let resolveResponse;
  const pendingResponse = new Promise(resolve => { resolveResponse = resolve; });
  const fixture = installBatchProtocolModeGlobals(pendingResponse);

  try {
    const { batchSetSelectedChannelsRPMLimit } = loadChannelsModals();
    const operation = batchSetSelectedChannelsRPMLimit();
    await Promise.resolve();

    assert.equal(fixture.elements.batchFloatingMenu.getAttribute('aria-busy'), 'true');
    assert.equal(fixture.elements.batchApplyProtocolBtn.disabled, true);
    assert.equal(fixture.elements.batchApplyMaxConcurrencyBtn.disabled, true);
    assert.equal(fixture.elements.batchMaxConcurrency.disabled, true);

    resolveResponse({ success: true, data: { updated: 2, unchanged: 0, not_found_count: 0 } });
    await operation;

    assert.equal(fixture.elements.batchFloatingMenu.getAttribute('aria-busy'), null);
  } finally {
    fixture.restore();
  }
});

test('batch cost multiplier rejects negative values without sending a request', async () => {
  const fixture = installBatchProtocolModeGlobals({ success: true, data: {} });
  fixture.elements.batchCostMultiplier.value = '-1';

  try {
    const { batchSetSelectedChannelsCostMultiplier } = loadChannelsModals();
    await batchSetSelectedChannelsCostMultiplier();

    assert.equal(fixture.requests.length, 0);
    assert.equal(fixture.selectedChannelIds.size, 2);
    assert.equal(fixture.elements.batchCostMultiplier.attributes.get('aria-invalid'), 'true');
    assert.equal(fixture.elements.batchCostMultiplierError.hidden, false);
    assert.deepEqual(fixture.notifications, []);
  } finally {
    fixture.restore();
  }
});

test('batch cost multiplier rejects an empty value instead of treating it as zero', async () => {
  const fixture = installBatchProtocolModeGlobals({ success: true, data: {} });
  fixture.elements.batchCostMultiplier.value = '';

  try {
    const { batchSetSelectedChannelsCostMultiplier } = loadChannelsModals();
    await batchSetSelectedChannelsCostMultiplier();

    assert.equal(fixture.requests.length, 0);
    assert.equal(fixture.selectedChannelIds.size, 2);
    assert.equal(fixture.elements.batchCostMultiplier.attributes.get('aria-invalid'), 'true');
    assert.equal(fixture.elements.batchCostMultiplierError.hidden, false);
  } finally {
    fixture.restore();
  }
});

test('batch model import parses mappings and submits append mode for selected channels', async () => {
  const fixture = installBatchProtocolModeGlobals({
    success: true,
    data: { updated: 2, unchanged: 0, not_found_count: 0 }
  });

  try {
    const { confirmModelImport, openBatchModelImportModal } = loadChannelsModals();
    openBatchModelImportModal();
    fixture.elements.modelImportTextarea.value = 'request-a|upstream-a\npassthrough';
    await confirmModelImport();

    assert.equal(fixture.requests.length, 1);
    assert.equal(fixture.requests[0].url, '/admin/channels/batch-advanced');
    assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
      channel_ids: [11, 22],
      model_import_mode: 'append',
      models: [
        { model: 'request-a', redirect_model: 'upstream-a' },
        { model: 'passthrough', redirect_model: '' }
      ]
    });
    assert.equal(fixture.selectedChannelIds.size, 0);
    assert.equal(fixture.filterSaves, 1);
    assert.equal(fixture.reloads, 1);
    assert.equal(fixture.appContainer.inert, false);
    assert.equal(fixture.elements.modelImportModal.classList.contains('show'), false);
    assert.deepEqual(fixture.notifications, [{
      type: 'success',
      message: {
        key: 'channels.batchModelImportSummary',
        params: {
          mode: 'channels.batchModelImportModeValue.append',
          updated: 2,
          unchanged: 0,
          notFound: 0
        }
      }
    }]);
  } finally {
    fixture.restore();
  }
});

test('batch model import submits replace mode after confirmation', async () => {
  const fixture = installBatchProtocolModeGlobals({
    success: true,
    data: { updated: 2, unchanged: 0, not_found_count: 0 }
  });

  try {
    const { confirmModelImport, openBatchModelImportModal } = loadChannelsModals();
    openBatchModelImportModal();
    fixture.modelImportModeAppend.checked = false;
    fixture.modelImportModeReplace.checked = true;
    fixture.elements.modelImportTextarea.value = 'replacement|replacement-upstream';
    await confirmModelImport();

    assert.equal(fixture.requests.length, 1);
    assert.deepEqual(JSON.parse(fixture.requests[0].options.body), {
      channel_ids: [11, 22],
      model_import_mode: 'replace',
      models: [{ model: 'replacement', redirect_model: 'replacement-upstream' }]
    });
    assert.equal(fixture.selectedChannelIds.size, 0);
  } finally {
    fixture.restore();
  }
});

test('batch protocol mode keeps the selection when the request fails', async () => {
  const fixture = installBatchProtocolModeGlobals({ success: false, error: 'database unavailable' });

  try {
    const { batchSetSelectedChannelsProtocolMode } = loadChannelsModals();
    await batchSetSelectedChannelsProtocolMode();

    assert.equal(fixture.selectedChannelIds.size, 2);
    assert.equal(fixture.filterSaves, 0);
    assert.equal(fixture.reloads, 0);
    assert.deepEqual(fixture.notifications, [{
      type: 'error',
      message: {
        key: 'channels.batchOperationFailed',
        params: { error: 'database unavailable' }
      }
    }]);
    assert.equal(fixture.elements.batchApplyProtocolBtn.disabled, false);
    assert.equal(fixture.elements.batchProtocolTransformMode.disabled, false);
  } finally {
    fixture.restore();
  }
});

test('model normalization options synchronize across workflows and persist', () => {
  const storageData = new Map();
  const storage = {
    getItem: key => storageData.get(key) ?? null,
    setItem: (key, value) => storageData.set(key, value)
  };
  const createCheckbox = () => {
    const listeners = new Map();
    return {
      checked: false,
      dataset: {},
      addEventListener(type, listener) { listeners.set(type, listener); },
      dispatchChange() { listeners.get('change')?.(); }
    };
  };
  const lowercaseIDs = [
    'batchRefreshLowercaseModels',
    'quickAddLowercaseModels',
    'modelImportLowercaseModels'
  ];
  const stripPrefixIDs = [
    'batchRefreshStripModelSourcePrefix',
    'quickAddStripModelSourcePrefix',
    'modelImportStripModelSourcePrefix'
  ];
  const createInputs = () => Object.fromEntries(
    [...lowercaseIDs, ...stripPrefixIDs].map(id => [id, createCheckbox()])
  );
  let inputs = createInputs();
  const previousDocument = Object.getOwnPropertyDescriptor(global, 'document');
  Object.defineProperty(global, 'document', {
    configurable: true,
    writable: true,
    value: { getElementById: id => inputs[id] || null }
  });

  try {
    const { initModelNormalizationOptions } = loadChannelsModals();
    initModelNormalizationOptions(storage);
    assert.equal(lowercaseIDs.every(id => inputs[id].checked === false), true);
    assert.equal(stripPrefixIDs.every(id => inputs[id].checked === false), true);

    inputs.quickAddLowercaseModels.checked = true;
    inputs.quickAddLowercaseModels.dispatchChange();
    assert.equal(lowercaseIDs.every(id => inputs[id].checked === true), true);

    inputs.modelImportStripModelSourcePrefix.checked = true;
    inputs.modelImportStripModelSourcePrefix.dispatchChange();
    assert.equal(stripPrefixIDs.every(id => inputs[id].checked === true), true);
    assert.deepEqual(JSON.parse(storageData.get('channels.modelNormalizationOptions')), {
      lowercase_models: true,
      strip_model_source_prefix: true
    });

    inputs = createInputs();
    initModelNormalizationOptions(storage);
    assert.equal(lowercaseIDs.every(id => inputs[id].checked === true), true);
    assert.equal(stripPrefixIDs.every(id => inputs[id].checked === true), true);

    storageData.set('channels.modelNormalizationOptions', '{');
    inputs = createInputs();
    initModelNormalizationOptions(storage);
    assert.equal(lowercaseIDs.every(id => inputs[id].checked === false), true);
    assert.equal(stripPrefixIDs.every(id => inputs[id].checked === false), true);
  } finally {
    if (previousDocument) Object.defineProperty(global, 'document', previousDocument);
    else delete global.document;
  }
});

test('quick add parses connection text and only returns setup after model discovery succeeds', async () => {
  const { discoverQuickAddChannelSetup } = loadChannelsModals();
  let request;

  const setup = await discoverQuickAddChannelSetup(`
    export OPENAI_BASE_URL="https://gateway.example.com/api/"
    export OPENAI_API_KEY="sk-test-secret"
  `, async (url, options) => {
    request = { url, body: JSON.parse(options.body) };
    return {
      success: true,
      data: {
        protocol: 'openai',
        models: [
          { model: 'z-model', redirect_model: 'z-upstream' },
          { model: 'a-model', redirect_model: 'a-upstream' }
        ]
      }
    };
  }, {
    lowercaseModels: true,
    stripModelSourcePrefix: true
  });

  assert.deepEqual(request, {
    url: '/admin/channels/models/fetch',
    body: {
      urls: [{ url: 'https://gateway.example.com/api', exact: false, protocols: [] }],
      protocol: 'openai',
      api_keys: ['sk-test-secret'],
      lowercase_models: true,
      strip_model_source_prefix: true
    }
  });
  assert.deepEqual(setup, {
    url: { url: 'https://gateway.example.com/api', exact: false, protocols: [] },
    key: { api_key: 'sk-test-secret', note: '' },
    models: [
      { model: 'a-model', redirect_model: 'a-upstream', disabled: false },
      { model: 'z-model', redirect_model: 'z-upstream', disabled: false }
    ]
  });
});

test('quick add falls back from OpenAI to Anthropic model discovery', async () => {
  const { discoverQuickAddChannelSetup } = loadChannelsModals();
  const attemptedProtocols = [];

  const setup = await discoverQuickAddChannelSetup(
    'URL=https://gateway.example.com\nAPI_KEY=sk-fallback',
    async (_url, options) => {
      const body = JSON.parse(options.body);
      attemptedProtocols.push(body.protocol);
      if (body.protocol === 'openai') {
        return { success: false, error: 'OpenAI models endpoint is unsupported' };
      }
      return {
        success: true,
        data: {
          protocol: 'anthropic',
          models: [{ model: 'claude-test', redirect_model: 'claude-test' }]
        }
      };
    }
  );

  assert.deepEqual(attemptedProtocols, ['openai', 'anthropic']);
  assert.deepEqual(setup.models, [
    { model: 'claude-test', redirect_model: 'claude-test', disabled: false }
  ]);
});

test('quick add model discovery omits request rules from the existing channel editor', async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(global, 'window');
  global.window = {
    collectCustomRulesForSubmit: () => ({
      headers: [{ action: 'override', name: 'User-Agent', value: 'stale-client/1.0' }]
    })
  };
  let requestBody;
  try {
    const { discoverQuickAddChannelSetup } = loadChannelsModals();
    await discoverQuickAddChannelSetup('URL=https://gateway.example.com\nAPI_KEY=sk-new', async (_url, options) => {
      requestBody = JSON.parse(options.body);
      return { success: true, data: { models: [{ model: 'new-model' }] } };
    });
  } finally {
    if (previousWindow) Object.defineProperty(global, 'window', previousWindow);
    else delete global.window;
  }
  assert.equal(Object.hasOwn(requestBody, 'custom_request_rules'), false);
});

test('quick add rejects invalid discovery without producing partial setup', async () => {
  const { discoverQuickAddChannelSetup } = loadChannelsModals();

  await assert.rejects(
    discoverQuickAddChannelSetup(
      '{"base_url":"https://gateway.example.com","api_key":"sk-invalid"}',
      async () => ({ success: false, error: 'unauthorized' })
    ),
    /unauthorized/
  );
});

test('quick add parses URL and key labels on one line', () => {
  const { parseQuickAddChannelInfo } = loadChannelsModals();
  assert.deepEqual(
    parseQuickAddChannelInfo('URL: https://gateway.example.com/api  API Key: sk-one-line'),
    { url: 'https://gateway.example.com/api', apiKey: 'sk-one-line' }
  );
});

test('quick add normalizes a versioned API endpoint to the channel base URL', () => {
  const { parseQuickAddChannelInfo } = loadChannelsModals();
  assert.deepEqual(
    parseQuickAddChannelInfo('OPENAI_BASE_URL=https://gateway.example.com/openai/v1\nOPENAI_API_KEY=sk-versioned'),
    { url: 'https://gateway.example.com/openai', apiKey: 'sk-versioned' }
  );
});

test('quick add derives an empty channel name and applies the setup atomically', () => {
  const previous = new Map();
  const redirectBody = {
    dataset: {},
    innerHTML: '',
    addEventListener() {},
    appendChild() {}
  };
  const redirectCount = { textContent: '' };
  const channelNameInput = { value: '   ' };
  const globals = {
    window: { t: key => key, renderModelRows() {} },
    document: {
      getElementById: id => ({
        redirectTableBody: redirectBody,
        redirectCount,
        channelName: channelNameInput
      })[id] || null,
      createDocumentFragment: () => ({ appendChild() {} })
    },
    TemplateEngine: { render: () => ({ querySelector: () => null }) },
    inlineURLTableData: [{ url: '', exact: false, protocols: [] }],
    inlineKeyTableData: [{ api_key: '', note: '' }],
    redirectTableData: [{ model: 'stale-model', redirect_model: '', disabled: false }],
    currentModelFilter: '',
    currentChannelKeyCooldowns: [{ key_index: 0, disabled: true }],
    selectedKeyIndices: new Set([0]),
    selectedModelIndices: new Set([0]),
    selectedURLIndices: new Set([0]),
    setInlineURLTableData: urls => { global.inlineURLTableData = urls; },
    setInlineKeyTableDataFromAPI: keys => { global.inlineKeyTableData = keys; },
    renderInlineKeyTable() {},
    syncChannelEditorTableSizing() {},
    scheduleChannelEditorTableSizingSync() {},
    markChannelFormDirty: () => { global.quickAddFormDirty = true; },
    quickAddFormDirty: false
  };
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }

  try {
    const { applyQuickAddChannelSetup } = loadChannelsModals();
    const setup = {
      url: { url: 'https://gateway.example.com', exact: false, protocols: [] },
      key: { api_key: 'sk-valid', note: '' },
      models: [{ model: 'gpt-test', redirect_model: 'gpt-test', disabled: false }]
    };
    applyQuickAddChannelSetup(setup);

    assert.deepEqual(global.inlineURLTableData, [
      { url: 'https://gateway.example.com', exact: false, protocols: [] }
    ]);
    assert.deepEqual(global.inlineKeyTableData, [{ api_key: 'sk-valid', note: '' }]);
    assert.deepEqual(global.redirectTableData, [
      { model: 'gpt-test', redirect_model: 'gpt-test', disabled: false }
    ]);
    assert.equal(channelNameInput.value, 'gateway.example.com');
    assert.deepEqual(global.currentChannelKeyCooldowns, []);
    assert.equal(global.selectedModelIndices.size, 0);
    assert.equal(global.quickAddFormDirty, true);

    channelNameInput.value = '保留现有名称';
    applyQuickAddChannelSetup({
      ...setup,
      url: { url: 'https://other.example.com', exact: false, protocols: [] }
    });
    assert.equal(channelNameInput.value, '保留现有名称');
  } finally {
    for (const [name, descriptor] of previous) {
      if (descriptor) Object.defineProperty(global, name, descriptor);
      else delete global[name];
    }
  }
});


test('渠道保存载荷仅在 API Key 渠道携带 management_account，且绝不携带 oauth_credential', () => {
  const previousWindow = Object.getOwnPropertyDescriptor(global, 'window');
  let collected = null;
  Object.defineProperty(global, 'window', {
    configurable: true,
    writable: true,
    value: { collectManagementAccountForSubmit: () => collected }
  });
  try {
    const { applyChannelManagementPayload } = loadChannelsModals();

    const oauthPayload = applyChannelManagementPayload({ name: 'oauth', auth_type: 'codex_oauth' });
    assert.equal('management_account' in oauthPayload, false, 'OAuth 渠道必须完全省略该键');

    collected = { profile: '' };
    const clearedPayload = applyChannelManagementPayload({ name: 'cleared', auth_type: 'api_key' });
    assert.deepEqual(clearedPayload.management_account, { profile: '' });

    collected = {
      profile: 'new_api',
      base_url: 'https://panel.example.com',
      access_token: 'pat',
      user_id: 42,
      daily_checkin_enabled: true,
      daily_checkin_time: '09:30'
    };
    const payload = applyChannelManagementPayload({ name: 'managed', auth_type: 'api_key' });
    assert.deepEqual(payload.management_account, collected);
    for (const forbidden of ['oauth_credential', 'credential', 'access_token']) {
      assert.equal(forbidden in payload, false, `${forbidden} 不能出现在渠道保存载荷`);
    }
  } finally {
    if (previousWindow) Object.defineProperty(global, 'window', previousWindow);
    else delete global.window;
  }
});

test('multi Key model scope detection asks for confirmation with the changed count', async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(global, 'window');
  const prompts = [];
  Object.defineProperty(global, 'window', {
    configurable: true,
    value: {
      t: (key, params) => `${key}:${params?.count ?? ''}`,
      showConfirm: async message => { prompts.push(message); return true; }
    }
  });
  try {
    const { fetchedKeyModelApplyAccepted } = loadChannelsModals();
    assert.equal(await fetchedKeyModelApplyAccepted(2), true);
    assert.deepEqual(prompts, ['channels.applyFetchedKeyModelsConfirm:2']);
  } finally {
    if (previousWindow) Object.defineProperty(global, 'window', previousWindow);
    else delete global.window;
  }
});

test('multi Key model scope detection respects a declined confirm prompt', async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(global, 'window');
  Object.defineProperty(global, 'window', {
    configurable: true,
    value: {
      t: key => key,
      showConfirm: async () => false
    }
  });
  try {
    const { fetchedKeyModelApplyAccepted } = loadChannelsModals();
    assert.equal(await fetchedKeyModelApplyAccepted(2), false);
  } finally {
    if (previousWindow) Object.defineProperty(global, 'window', previousWindow);
    else delete global.window;
  }
});

test('single-Key channel never applies fetched Key model scopes', async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(global, 'window');
  let confirmCalls = 0;
  Object.defineProperty(global, 'window', {
    configurable: true,
    value: {
      t: key => key,
      showConfirm: async () => { confirmCalls++; return true; }
    }
  });
  try {
    const { fetchedKeyModelApplyAccepted } = loadChannelsModals();
    // 单 Key 渠道没有分流需求,不应把模型范围写进唯一 Key,也不弹确认框
    assert.equal(await fetchedKeyModelApplyAccepted(1, true), false);
    assert.equal(await fetchedKeyModelApplyAccepted(2, true), false);
    assert.equal(confirmCalls, 0);
  } finally {
    if (previousWindow) Object.defineProperty(global, 'window', previousWindow);
    else delete global.window;
  }
});


test('Key sorting confirms priorities without rebuilding keys, cancels drafts, and rejects OAuth edits', () => {
  const vm = require('node:vm');
  const fs = require('node:fs');
  const handlers = {};
  const list = {
    children: [],
    addEventListener(name, handler) { handlers[name] = handler; },
    replaceChildren() { this.children = []; },
    appendChild(item) { this.children.push(item); },
    querySelector(selector) {
      return this.children.find(item => selector === `[data-index="${item.dataset.index}"]`);
    }
  };
  const dialogEvents = {};
  const dialog = {
    dataset: {}, open: false,
    addEventListener(name, handler) { dialogEvents[name] = handler; },
    showModal() { this.open = true; },
    close() { this.open = false; dialogEvents.close(); }
  };
  const rows = [
    { api_key: 'sk-duplicate', note: 'first', allowed_models: ['gpt-5'], priority: -4, weight: 5, cost_multiplier: 2 },
    { api_key: '', note: '', allowed_models: [], priority: 0, weight: 0, cost_multiplier: 1 },
    { api_key: 'sk-duplicate', note: 'second', allowed_models: [], model_scope_empty: true, priority: 20, weight: 0, cost_multiplier: 0 }
  ].map(row => ({ ...row, model_scope_auto: false }));
  const states = [{ key_index: 0, disabled: true }, { key_index: 2, cooldown_remaining_ms: 30000 }];
  const context = vm.createContext({
    isCredentialChannelAuthType: global.isCredentialChannelAuthType,
    inlineKeyTableData: structuredClone(rows), currentChannelKeyCooldowns: structuredClone(states),
    editingChannelAuthType: 'api_key', currentKeyStatusFilter: 'all',
    document: { getElementById: id => id === 'keySortModal' ? dialog : list },
    window: { t: key => key },
    TemplateEngine: {
      render(_template, data) {
        const item = { dataset: { index: String(data.index) } };
        const buttons = [-1, 1].map(direction => ({
          dataset: { keySortMove: String(direction) }, disabled: false,
          closest: () => item, focus() {}
        }));
        item.querySelector = selector => selector === 'button:not(:disabled)'
          ? buttons.find(button => !button.disabled)
          : buttons.find(button => selector === `[data-key-sort-move="${button.dataset.keySortMove}"]`);
        return item;
      }
    }
  });
  vm.runInContext(fs.readFileSync(require.resolve('./channels-keys.js'), 'utf8'), context);
  let dirty = false;
  context.renderInlineKeyTable = () => {};
  context.markChannelFormDirty = () => { dirty = true; };
  const readRows = () => JSON.parse(JSON.stringify(context.getInlineKeyRows()));
  const move = (index, direction) => {
    const button = list.querySelector(`[data-index="${index}"]`).querySelector(`[data-key-sort-move="${direction}"]`);
    handlers.click({ target: { closest: () => button } });
  };

  context.openKeySortModal();
  assert.equal(dialog.open, true);
  assert.deepEqual(list.children.map(item => item.dataset.index), ['2', '0']);
  move(0, -1);
  assert.deepEqual(readRows(), rows, 'moving changes only the dialog draft');
  context.closeKeySortModal();
  assert.equal(dirty, false);
  assert.deepEqual(readRows(), rows);

  context.openKeySortModal();
  assert.deepEqual(list.children.map(item => item.dataset.index), ['2', '0']);
  move(0, -1);
  context.confirmKeySort();
  const expected = rows.map((row, index) => ({ ...row, priority: index === 0 ? 20 : index === 2 ? 10 : 0 }));
  assert.deepEqual(readRows(), expected, 'duplicate keys retain separate identity and metadata');
  assert.deepEqual(JSON.parse(JSON.stringify(context.currentChannelKeyCooldowns)), states);
  assert.equal(dirty, true);
  assert.equal(dialog.open, false);

  context.openKeySortModal();
  assert.deepEqual(list.children.map(item => item.dataset.index), ['0', '2']);
  move(0, 1);
  dialog.close(); // Native Escape closes without committing.
  context.confirmKeySort();
  assert.deepEqual(readRows(), expected);
  context.editingChannelAuthType = 'codex_oauth';
  context.openKeySortModal();
  assert.equal(dialog.open, false);
  assert.deepEqual(readRows(), expected);
});

test('444 渠道的 2400 行按完整配置匹配冷却，搜索重定向后保留原索引', async () => {
  const models = Array.from({ length: 2400 }, (_, i) => ({ model: `model-${i}`, redirect_model: `target-${i}` }));
  models[0].model = 'upstream(high)';
  models[1].model = 'upstream';
  models[1].disabled = true;
  models[2].model = 'upstream';
  models[2399].redirect_model = 'upstream';
  const fixture = installEditChannelGlobals({
    id: 444, name: '444', urls: [{ url: 'https://example.com' }], models,
    model_cooldowns: [{ model: 'target-2', cooldown_remaining_ms: 30000 }]
  });
  try {
    const { editChannel, filterModelsByKeyword } = loadChannelsModals();
    global.TemplateEngine.render = (id, data) => id === 'tpl-redirect-row' ? { ...data, querySelector: () => null } : null;
    await editChannel(444);
    const body = fixture.getElement('redirectTableBody');
    assert.equal(body.rowCount, 2400);
    assert.equal(global.redirectTableData[2399].cooldown_remaining_ms, 30000);
    filterModelsByKeyword('TARGET-2398');
    assert.equal(body.rowCount, 1);
    assert.equal(body.rowAt(0).index, 2398);
    filterModelsByKeyword('');
    assert.equal(body.rowCount, 2400);
  } finally {
    fixture.restore();
  }
});
