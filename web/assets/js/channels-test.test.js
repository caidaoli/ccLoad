const test = require('node:test');
const assert = require('node:assert/strict');

function createClassList() {
  const values = new Set();
  return {
    add: (...names) => names.forEach(name => values.add(name)),
    remove: (...names) => names.forEach(name => values.delete(name)),
    contains: name => values.has(name),
    toggle(name, force) {
      const enabled = force === undefined ? !values.has(name) : force;
      if (enabled) values.add(name);
      else values.delete(name);
    }
  };
}

function installTestChannelGlobals(defaultContent = 'hello', apiKeys = []) {
  const requests = [];
  const updates = [];
  const elements = new Map();
  const makeElement = () => ({
    value: '',
    textContent: '',
    innerHTML: '',
    checked: false,
    disabled: false,
    options: [],
    style: {},
    classList: createClassList(),
    appendChild(child) {
      this.options.push(child);
      if (!this.value && !child.disabled) this.value = String(child.value);
    }
  });
  const getElement = id => {
    if (id === 'testUpstreamDetailBtn') return null;
    if (!elements.has(id)) elements.set(id, makeElement());
    return elements.get(id);
  };
  const globals = {
    window: {
      t: key => key,
      ProtocolManager: { renderProtocolSelect: async (id, value) => { getElement(id).value = value; } }
    },
    document: {
      getElementById: getElement,
      createElement: () => makeElement()
    },
    channels: [],
    testingChannelId: null,
    testingClientProtocol: 'anthropic',
    defaultTestContent: 'hello',
    fetchDataWithAuth: async (url, options) => {
      if (url === '/admin/settings/channel_test_content') return { value: defaultContent };
      if (!options) return apiKeys;
      requests.push({ url, body: JSON.parse(options.body) });
      return { success: true, status_code: 200, duration_ms: 1 };
    },
    TemplateEngine: { render: () => null },
    handleChannelUpdateSuccess: async update => updates.push(update),
    escapeHtml: value => String(value),
    maskKey: value => value
  };
  const previous = new Map();
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    elements,
    requests,
    updates,
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

test('渠道测试无需渠道列表即可预选模型、提交请求并刷新当前页面', async () => {
  const fixture = installTestChannelGlobals('hello', [{ key_index: 3, api_key: 'sk-enabled', note: '', disabled: false }]);
  const modulePath = require.resolve('./channels-test.js');
  delete require.cache[modulePath];

  try {
    const { testChannel, runChannelTest } = require(modulePath);
    const opened = await testChannel({
      id: 7,
      name: 'test-channel',
      models: [{ model: 'first-model' }, { model: 'requested-model' }]
    }, 'requested-model');

    assert.equal(opened, true);
    assert.equal(fixture.elements.get('channelTestModelSelect').value, 'requested-model');
    assert.equal(fixture.elements.get('testModal').classList.contains('show'), true);
    await runChannelTest();
    assert.deepEqual(fixture.requests, [{
      url: '/admin/channels/7/test',
      body: { model: 'requested-model', content: 'hello', stream: false, client_protocol: 'openai' }
    }]);
    assert.deepEqual(fixture.updates, [{ savedChannelId: 7 }]);
  } finally {
    delete require.cache[modulePath];
    fixture.restore();
  }
});

test('渠道单测和批测提交真实 Key 索引，含禁用 Key', async () => {
  const fixture = installTestChannelGlobals('hello', [
    { key_index: 0, api_key: 'sk-first', note: '', disabled: false },
    { key_index: 7, api_key: 'sk-disabled', note: '', disabled: true },
    { key_index: 11, api_key: 'sk-last', note: '', disabled: false }
  ]);
  const modulePath = require.resolve('./channels-test.js');

  try {
    const { testChannel, runChannelTest, runBatchTest } = require(modulePath);
    await testChannel({ id: 9, name: 'multiple-keys', models: ['test-model'] });
    const keySelect = fixture.elements.get('testKeySelect');
    const selectableKeys = keySelect.options.filter(option => !option.disabled);
    keySelect.value = String(selectableKeys[1].value);
    await runChannelTest();
    await runBatchTest();

    assert.deepEqual(fixture.requests.map(({ body }) => body.key_index), [7, 0, 7, 11]);
  } finally {
    delete require.cache[modulePath];
    fixture.restore();
  }
});

test('唯一的 Key 已禁用时仍提交其真实索引', async () => {
  const fixture = installTestChannelGlobals('hello', [{ key_index: 3, api_key: 'sk-disabled', note: '', disabled: true }]);
  const modulePath = require.resolve('./channels-test.js');

  try {
    const { testChannel, runChannelTest } = require(modulePath);
    await testChannel({ id: 9, name: 'only-disabled-key', models: ['test-model'] });
    await runChannelTest();

    assert.equal(fixture.requests[0].body.key_index, 3);
  } finally {
    delete require.cache[modulePath];
    fixture.restore();
  }
});

test('渠道测试配置含多个内容时使用第一个内容作为默认请求体', async () => {
  const fixture = installTestChannelGlobals(' first prompt | second prompt ');
  const modulePath = require.resolve('./channels-test.js');
  delete require.cache[modulePath];

  try {
    const { loadDefaultTestContent, testChannel, runChannelTest } = require(modulePath);
    await loadDefaultTestContent();
    await testChannel({ id: 8, name: 'test-channel', models: ['test-model'] });
    await runChannelTest();

    assert.equal(fixture.requests[0].body.content, 'first prompt');
  } finally {
    delete require.cache[modulePath];
    fixture.restore();
  }
});

test('逐行测试固定目标，重新打开普通测试恢复组轮转', async () => {
  const fixture = installTestChannelGlobals();
  const modulePath = require.resolve('./channels-test.js');
  delete require.cache[modulePath];
  try {
    const { testChannel, runChannelTest } = require(modulePath);
    const channel = { id: 9, name: 'variants', models: [
      { model: 'auto', redirect_model: 'target-a' },
      { model: 'auto', redirect_model: 'target-b' }
    ] };
    await testChannel(channel, 'auto', 'target-b');
    await runChannelTest();
    assert.equal(fixture.requests[0].body.redirect_model, 'target-b');
    await testChannel(channel, 'auto');
    await runChannelTest();
    assert.equal(fixture.requests[1].body.redirect_model, undefined);
  } finally {
    delete require.cache[modulePath];
    fixture.restore();
  }
});

test('System One channel test sends a native non-streaming decision request', async () => {
  const fixture = installTestChannelGlobals();
  const modulePath = require.resolve('./channels-test.js');
  delete require.cache[modulePath];
  try {
    const { testChannel, runChannelTest } = require(modulePath);
    await testChannel({ id: 3, name: 'decision', auth_type: 'system_one', urls: [{url: 'https://api.typesafe.ai'}], models: ['jev-latest'] });
    fixture.elements.get('testStreamEnabled').checked = true;
    await runChannelTest();
    assert.equal(Object.hasOwn(fixture.requests[0].body, 'client_protocol'), false);
    assert.equal(fixture.requests[0].body.stream, false);
    await testChannel({ id: 4, name: 'chat', models: ['chat-model'] });
    assert.equal(fixture.elements.get('testStreamEnabled').disabled, false);
  } finally { delete require.cache[modulePath]; fixture.restore(); }
});

test('渠道测试按渠道声明协议或模型名预选请求协议，切换模型时随之切换', async () => {
  const fixture = installTestChannelGlobals();
  const modulePath = require.resolve('./channels-test.js');
  delete require.cache[modulePath];
  try {
    const { testChannel, runChannelTest } = require(modulePath);
    const cases = [
      [[{ url: 'u', protocols: ['codex'] }], 'gpt-5.6-luna', 'codex'],
      [[{ url: 'u', protocols: ['gemini'] }], 'claude-sonnet-5', 'gemini'],
      [[{ url: 'a', protocols: ['anthropic'] }, { url: 'b', protocols: ['codex'] }], 'gpt-5', 'codex'],
      [[{ url: 'a', protocols: ['anthropic'] }, { url: 'b', protocols: ['codex'] }], 'glm-5', 'anthropic'],
      [[{ url: 'u', protocols: ['openai'] }], 'claude-opus-5', 'anthropic'],
      [[{ url: 'u' }], 'gemini-3-pro', 'gemini'],
      [[{ url: 'u' }], 'o4-mini', 'codex'],
      [[{ url: 'u' }], 'deepseek-v4', 'openai']
    ];
    for (const [urls, model, expected] of cases) {
      await testChannel({ id: 1, name: 'c', urls, models: [model] }, model);
      await runChannelTest();
      assert.equal(fixture.requests.at(-1).body.client_protocol, expected, model);
    }

    await testChannel({ id: 2, name: 'mixed', urls: [{ url: 'u' }], models: ['claude-opus-5', 'qwen-4'] }, 'claude-opus-5');
    const modelSelect = fixture.elements.get('channelTestModelSelect');
    modelSelect.value = 'qwen-4';
    modelSelect.onchange();
    await runChannelTest();
    assert.equal(fixture.requests.at(-1).body.client_protocol, 'openai');
  } finally {
    delete require.cache[modulePath];
    fixture.restore();
  }
});
