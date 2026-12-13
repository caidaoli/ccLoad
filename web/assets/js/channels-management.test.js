const test = require('node:test');
const assert = require('node:assert/strict');
const { isOpenCodeChannel } = require('./channels-render.js');

const MANAGEMENT_ELEMENT_IDS = [
  'channelManagementGroup',
  'channelManagementNavItem',
  'channelManagementProfile',
  'channelManagementNotice',
  'channelManagementBaseURLField',
  'channelManagementBaseURL',
  'channelManagementBaseURLError',
  'channelManagementTokenField',
  'channelManagementUserIDHint',
  'channelManagementToken',
  'channelManagementTokenHelp',
  'channelManagementTokenHint',
  'channelManagementTokenError',
  'channelManagementLoginField',
  'channelManagementRefreshTokenField',
  'channelManagementRefreshToken',
  'channelManagementRefreshTokenError',
  'channelManagementEmail',
  'channelManagementEmailError',
  'channelManagementPassword',
  'channelManagementPasswordError',
  'channelManagementTOTP',
  'channelManagementTOTPError',
  'channelManagementLoginBtn',
  'channelManagementBalancePreviewField',
  'channelManagementBalancePreviewBtn',
  'channelManagementBalancePreviewResult',
  'channelProxyURL',
  'channelManagementUserIDField',
  'channelManagementUserID',
  'channelManagementUserIDError',
  'channelManagementCheckinField',
  'channelManagementDailyCheckinEnabled',
  'channelManagementDailyCheckinTime',
  'channelManagementDailyCheckinTimeError'
];

function createStubElement(id) {
  const attributes = new Map();
  const classes = new Set();
  return {
    id,
    value: '',
    checked: false,
    hidden: false,
    disabled: false,
    textContent: '',
    dataset: {},
    focusCount: 0,
    listeners: new Map(),
    classList: {
      add: (...names) => names.forEach(name => classes.add(name)),
      remove: (...names) => names.forEach(name => classes.delete(name)),
      contains: name => classes.has(name),
      toggle: (name, force) => {
        const next = force === undefined ? !classes.has(name) : Boolean(force);
        if (next) classes.add(name); else classes.delete(name);
        return next;
      }
    },
    setAttribute(name, value) { attributes.set(name, String(value)); },
    getAttribute(name) { return attributes.has(name) ? attributes.get(name) : null; },
    removeAttribute(name) { attributes.delete(name); },
    hasAttribute(name) { return attributes.has(name); },
    addEventListener(type, handler) { this.listeners.set(type, handler); },
    focus() { this.focusCount += 1; }
  };
}

function installManagementDOM() {
  const elements = new Map(MANAGEMENT_ELEMENT_IDS.map(id => [id, createStubElement(id)]));
  const previous = new Map();
  const dirtyCalls = { count: 0 };
  const channelURLs = [];
  const globals = {
    isOpenCodeChannel,
    getValidInlineURLConfigs: () => channelURLs,
    document: {
      readyState: 'complete',
      getElementById: id => elements.get(id) || null
    },
    window: {
      t: (key, values) => (values
        ? Object.entries(values).reduce((text, [name, value]) => text.replace(`{${name}}`, String(value)), key)
        : key),
      markChannelFormDirty: () => { dirtyCalls.count += 1; }
    }
  };
  for (const [name, value] of Object.entries(globals)) {
    previous.set(name, Object.getOwnPropertyDescriptor(global, name));
    Object.defineProperty(global, name, { configurable: true, writable: true, value });
  }
  return {
    elements,
    dirtyCalls,
    channelURLs,
    el: id => elements.get(id),
    restore() {
      for (const [name, descriptor] of previous) {
        if (descriptor) Object.defineProperty(global, name, descriptor);
        else delete global[name];
      }
    }
  };
}

function loadManagementModule() {
  const modulePath = require.resolve('./channels-management.js');
  delete require.cache[modulePath];
  return require(modulePath);
}

function selectProfile(dom, mod, profile) {
  const select = dom.el('channelManagementProfile');
  select.value = profile;
  const changeHandler = select.listeners.get('change');
  if (changeHandler) changeHandler();
  else mod.renderManagementAccountFields(mod.readManagementAccountForm());
}

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

test('管理账户表单按 profile 显示字段矩阵并标注平台限制', () => {
    const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();

    mod.resetManagementAccountDraft(null, [], 'codex_oauth');
    assert.equal(dom.el('channelManagementGroup').hidden, true, 'OAuth 渠道不显示管理账户组');

    mod.resetManagementAccountDraft(null, ['https://panel.example.com'], 'api_key');
    assert.equal(dom.el('channelManagementGroup').hidden, false);
    assert.equal(dom.el('channelManagementProfile').value, '');
    assert.equal(dom.el('channelManagementBaseURLField').hidden, true);
    assert.equal(dom.el('channelManagementTokenField').hidden, true);
    assert.equal(dom.el('channelManagementLoginField').hidden, true);
    assert.equal(dom.el('channelManagementRefreshTokenField').hidden, true);
    assert.equal(dom.el('channelManagementUserIDField').hidden, true);
    assert.equal(dom.el('channelManagementCheckinField').hidden, true);
    assert.equal(dom.el('channelManagementNotice').hidden, true);

    selectProfile(dom, mod, 'new_api');
    assert.equal(dom.el('channelManagementBaseURLField').hidden, false);
    assert.equal(dom.el('channelManagementTokenField').hidden, false);
    assert.equal(dom.el('channelManagementLoginField').hidden, true);
    assert.equal(dom.el('channelManagementRefreshTokenField').hidden, true);
    assert.equal(dom.el('channelManagementUserIDField').hidden, false);
    assert.equal(dom.el('channelManagementCheckinField').hidden, false);
    assert.equal(dom.el('channelManagementNotice').hidden, true);

    selectProfile(dom, mod, 'sub2api');
    assert.equal(dom.el('channelManagementTokenField').hidden, true, 'Sub2API 不再接收手工 JWT');
    assert.equal(dom.el('channelManagementLoginField').hidden, false, 'Sub2API 使用专用登录');
    assert.equal(dom.el('channelManagementRefreshTokenField').hidden, false, 'Sub2API 显示 refresh token');
    assert.equal(dom.el('channelManagementUserIDField').hidden, true, '标准 Sub2API 不接受 user_id');
    assert.equal(dom.el('channelManagementCheckinField').hidden, true, '标准 Sub2API 不显示签到配置');
    assert.equal(dom.el('channelManagementNotice').hidden, false);

    selectProfile(dom, mod, 'sub2api_pro');
    assert.equal(dom.el('channelManagementLoginField').hidden, false);
    assert.equal(dom.el('channelManagementUserIDField').hidden, true);
    assert.equal(dom.el('channelManagementCheckinField').hidden, false);
  } finally {
    dom.restore();
  }
});

test('OpenCode 官方渠道隐藏管理账户并保留已有账户，普通 API Key 渠道仍可管理', () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    const { applyChannelManagementPayload } = require('./channels-modals.js');
    const saved = {
      profile: 'new_api', base_url: 'https://panel.example.com', access_token: 'saved-token',
      user_id: 41, credential_configured: true, user_id_configured: true
    };
    for (const urls of [
      ['https://opencode.ai/zen'],
      [{ url: 'https://opencode.ai/zen/go' }],
      [{ url: 'https://opencode.ai/zen/v1/chat/completions', exact: true }]
    ]) {
      for (const account of [null, saved]) {
        mod.resetManagementAccountDraft(account, urls, 'api_key');
        mod.beginManagementAccountDraft();
        assert.equal(dom.el('channelManagementGroup').hidden, true);
        assert.equal(dom.el('channelManagementNavItem').hidden, true);
        assert.equal(mod.validateManagementAccountDraft(), true);
        assert.equal(mod.commitManagementAccountDraft(), true);
        assert.equal(mod.collectManagementAccountForSubmit(), null);
        const payload = applyChannelManagementPayload({ name: 'arbitrary name', auth_type: 'api_key' });
        assert.equal(Object.hasOwn(payload, 'management_account'), false, '省略管理账户，不能提交清除配置');

        mod.syncManagementAccountURLs([{ url: 'https://ordinary.example.com' }]);
        mod.beginManagementAccountDraft();
        assert.equal(dom.el('channelManagementGroup').hidden, false);
        assert.equal(dom.el('channelManagementNavItem').hidden, false);
        assert.deepEqual(mod.collectManagementAccountForSubmit(), account ? {
          profile: 'new_api', base_url: 'https://panel.example.com', access_token: 'saved-token',
          user_id: 41, daily_checkin_enabled: false
        } : null, '切回普通渠道后，原账户草稿仍然完整；未加载账户时不提交清除');
      }
    }
    for (const url of ['https://example.com/zen', 'https://opencode.ai.example/zen', 'https://opencode.ai/zenith']) {
      mod.resetManagementAccountDraft(null, [{ url }], 'api_key');
      assert.equal(dom.el('channelManagementGroup').hidden, false);
    }
  } finally {
    dom.restore();
  }
});

test('首个渠道 URL 只作为初始默认，显式面板地址不被多 URL 覆盖', () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();

    mod.resetManagementAccountDraft(null, [
      { url: 'https://first.example.com/v1/messages', exact: true },
      { url: 'https://second.example.com' }
    ], 'api_key');
    assert.equal(dom.el('channelManagementBaseURL').value, 'https://first.example.com');

    mod.resetManagementAccountDraft({
      profile: 'new_api',
      base_url: 'https://panel.example.com',
      credential_configured: true
    }, [
      { url: 'https://first.example.com/v1/messages' },
      { url: 'https://second.example.com' }
    ], 'api_key');
    assert.equal(dom.el('channelManagementBaseURL').value, 'https://panel.example.com');
  } finally {
    dom.restore();
  }
});

test('新建渠道填写 URL 后启用管理账户，补填根地址且保留手填地址', () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    mod.resetManagementAccountDraft(null, [], 'api_key');
    dom.channelURLs.push({ url: 'https://upstream.example.com/v1/messages', exact: true });

    mod.beginManagementAccountDraft();
    selectProfile(dom, mod, 'new_api');
    assert.equal(dom.el('channelManagementBaseURL').value, 'https://upstream.example.com');

    dom.el('channelManagementBaseURL').value = 'https://panel.example.com';
    dom.el('channelManagementToken').value = 'test-token';
    mod.commitManagementAccountDraft();
    dom.channelURLs[0].url = 'https://changed.example.com/v1';
    mod.beginManagementAccountDraft();
    assert.equal(dom.el('channelManagementBaseURL').value, 'https://panel.example.com');
  } finally {
    dom.restore();
  }
});

test('管理凭据和用户 ID 会回填，关闭 profile 表示清除', () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();

    dom.el('channelManagementUserIDHint').hidden = true;
    mod.resetManagementAccountDraft({
      profile: 'new_api',
      base_url: 'https://panel.example.com',
      access_token: 'saved-token',
      user_id: 41,
      user_id_configured: true,
      daily_checkin_enabled: true,
      daily_checkin_time: '09:30',
      credential_configured: true,
      last_checkin_status: 'success'
    }, ['https://upstream.example.com'], 'api_key');

    assert.equal(dom.el('channelManagementToken').value, 'saved-token', '已保存 token 应回填输入框');
    assert.equal(dom.el('channelManagementUserID').value, '41', '已保存 user_id 应回填输入框');
    assert.equal(dom.el('channelManagementTokenHint').hidden, false);
    assert.equal(dom.el('channelManagementDailyCheckinEnabled').checked, true);
    assert.equal(dom.el('channelManagementDailyCheckinTime').value, '09:30');
    assert.equal(
      dom.el('channelManagementUserIDHint').hidden,
      false,
      'DTO 标记已配置 user_id 时应显示提示'
    );

    assert.equal(mod.commitManagementAccountDraft(), true);
    assert.equal(dom.dirtyCalls.count, 1, '提交管理草稿后必须标记渠道编辑器为未保存');
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'new_api',
      base_url: 'https://panel.example.com',
      access_token: 'saved-token',
      user_id: 41,
      daily_checkin_enabled: true,
      daily_checkin_time: '09:30'
    });
    assert.deepEqual(mod.getManagementAccountRateConfig(), {
      profile: 'new_api',
      base_url: 'https://panel.example.com',
      access_token: 'saved-token',
      user_id: 41
    });

    dom.el('channelManagementToken').value = ' fresh-pat ';
    dom.el('channelManagementUserID').value = '42';
    assert.equal(mod.commitManagementAccountDraft(), true);
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'new_api',
      base_url: 'https://panel.example.com',
      access_token: 'fresh-pat',
      user_id: 42,
      daily_checkin_enabled: true,
      daily_checkin_time: '09:30'
    });

    selectProfile(dom, mod, 'sub2api');
    assert.equal(mod.commitManagementAccountDraft(), false, '未登录不得确认 Sub2API 管理账户');
    assert.equal(
      dom.el('channelManagementRefreshTokenError').textContent,
      'channels.management.errSessionRequired'
    );
    dom.el('channelManagementEmail').value = ' user@example.com ';
    dom.el('channelManagementPassword').value = ' login-password ';
    dom.el('channelManagementTOTP').value = '123456';
    assert.equal(mod.commitManagementAccountDraft(), false, '只填邮箱密码仍须先点登录');

    // 编辑已保存会话时回填 refresh token、邮箱和密码。
    mod.resetManagementAccountDraft({
      profile: 'sub2api',
      base_url: 'https://panel.example.com',
      refresh_token: 'saved-refresh-token',
      access_token: 'internal-access-token',
      email: 'saved@example.com',
      password: 'saved-password',
      credential_configured: true
    }, [], 'api_key');
    assert.equal(dom.el('channelManagementRefreshToken').value, 'saved-refresh-token');
    assert.equal(dom.el('channelManagementEmail').value, 'saved@example.com');
    assert.equal(dom.el('channelManagementPassword').value, 'saved-password');
    assert.equal(mod.commitManagementAccountDraft(), true);
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'sub2api',
      base_url: 'https://panel.example.com',
      email: 'saved@example.com',
      password: 'saved-password'
    }, '已保存 Sub2API 会话不得提交内部 access_token');

    selectProfile(dom, mod, '');
    assert.equal(mod.commitManagementAccountDraft(), true);
    assert.deepEqual(mod.collectManagementAccountForSubmit(), { profile: '' }, '关闭表示清除');
    assert.equal(mod.getManagementAccountRateConfig(), null, '未定义管理类型不能查询倍率');

    mod.resetManagementAccountDraft(null, [], 'codex_oauth');
    assert.equal(mod.collectManagementAccountForSubmit(), null, 'OAuth 渠道不提交 management_account');
    assert.equal(mod.getManagementAccountRateConfig(), null, 'OAuth 渠道不能查询倍率');
  } finally {
    dom.restore();
  }
});

test('草稿校验为缺失与非法输入设置 aria-invalid 并展示关联错误', () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    mod.resetManagementAccountDraft(null, [], 'api_key');
    selectProfile(dom, mod, 'new_api');

    assert.equal(mod.validateManagementAccountDraft(), false);
    assert.equal(dom.el('channelManagementBaseURL').getAttribute('aria-invalid'), 'true');
    assert.equal(dom.el('channelManagementBaseURLError').hidden, false);
    assert.equal(dom.el('channelManagementBaseURLError').textContent, 'channels.management.errBaseURLRequired');
    assert.equal(dom.el('channelManagementBaseURL').focusCount, 1, '焦点移到首个非法控件');
    assert.equal(dom.el('channelManagementToken').getAttribute('aria-invalid'), 'true');
    assert.equal(dom.el('channelManagementTokenError').textContent, 'channels.management.errTokenRequired');
    assert.equal(mod.commitManagementAccountDraft(), false);

    dom.el('channelManagementBaseURL').value = 'https://panel.example.com/api/v1';
    dom.el('channelManagementToken').value = 'pat';
    assert.equal(mod.validateManagementAccountDraft(), false);
    assert.equal(dom.el('channelManagementBaseURLError').textContent, 'channels.management.errBaseURLInvalid');
    assert.equal(dom.el('channelManagementToken').getAttribute('aria-invalid'), null);
    assert.equal(dom.el('channelManagementTokenError').hidden, true);

    dom.el('channelManagementBaseURL').value = 'https://panel.example.com';
    dom.el('channelManagementUserID').value = '0';
    assert.equal(mod.validateManagementAccountDraft(), false);
    assert.equal(dom.el('channelManagementUserID').getAttribute('aria-invalid'), 'true');
    assert.equal(dom.el('channelManagementUserIDError').textContent, 'channels.management.errUserID');

    dom.el('channelManagementUserID').value = '7';
    dom.el('channelManagementDailyCheckinEnabled').checked = true;
    dom.el('channelManagementDailyCheckinTime').value = '';
    assert.equal(mod.validateManagementAccountDraft(), false);
    assert.equal(dom.el('channelManagementDailyCheckinTime').getAttribute('aria-invalid'), 'true');
    assert.equal(dom.el('channelManagementDailyCheckinTimeError').textContent, 'channels.management.errCheckinTime');

    dom.el('channelManagementDailyCheckinTime').value = '7:5';
    assert.equal(mod.validateManagementAccountDraft(), false);

    dom.el('channelManagementDailyCheckinTime').value = '07:05';
    assert.equal(mod.validateManagementAccountDraft(), true);
    assert.equal(dom.el('channelManagementBaseURL').getAttribute('aria-invalid'), null);
    assert.equal(dom.el('channelManagementDailyCheckinTimeError').hidden, true);

    selectProfile(dom, mod, 'sub2api');
    assert.equal(mod.validateManagementAccountDraft(), false);
    assert.equal(dom.el('channelManagementRefreshTokenError').textContent, 'channels.management.errSessionRequired');
    assert.equal(dom.el('channelManagementEmailError').textContent, '');
    assert.equal(dom.el('channelManagementPasswordError').textContent, '');
    dom.el('channelManagementEmail').value = 'user@example.com';
    dom.el('channelManagementPassword').value = 'password';
    dom.el('channelManagementTOTP').value = '12ab56';
    assert.equal(mod.validateManagementAccountDraft(), false);
    assert.equal(dom.el('channelManagementRefreshTokenError').textContent, 'channels.management.errSessionRequired');
    assert.equal(dom.el('channelManagementTOTPError').textContent, 'channels.management.errTOTP');
    dom.el('channelManagementTOTP').value = '654321';
    assert.equal(mod.validateManagementAccountDraft(), false, 'TOTP 合法仍须先登录');
  } finally {
    dom.restore();
  }
});

test('切换到未保存的 profile 后必须重新输入凭据', () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    mod.resetManagementAccountDraft({
      profile: 'new_api',
      base_url: 'https://panel.example.com',
      access_token: 'saved-token',
      credential_configured: true
    }, [], 'api_key');

    selectProfile(dom, mod, 'sub2api_pro');
    assert.equal(dom.el('channelManagementToken').value, '', '切换 profile 后不得沿用原凭据');
    assert.equal(mod.validateManagementAccountDraft(), false);
    assert.equal(
      dom.el('channelManagementRefreshTokenError').textContent,
      'channels.management.errSessionRequired'
    );
    assert.equal(dom.el('channelManagementTokenHint').hidden, true, '换 profile 后不再提示保留旧凭据');
  } finally {
    dom.restore();
  }
});

test('新渠道管理账户从当前草稿查询余额并留在编辑器', async () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    mod.resetManagementAccountDraft(null, ['https://panel.example.com'], 'api_key');
    assert.equal(dom.el('channelManagementBalancePreviewField').hidden, true);
    selectProfile(dom, mod, 'new_api');
    assert.equal(dom.el('channelManagementBalancePreviewField').hidden, false);
    dom.el('channelManagementToken').value = 'draft-management-token';
    dom.el('channelManagementUserID').value = '42';
    dom.el('channelManagementDailyCheckinEnabled').checked = true;
    dom.el('channelProxyURL').value = ' http://proxy.example.com:8080 ';
    window.t = (key, values) => `${key} ${values?.amount || ''}`.trim();
    const pending = deferred();
    const preview = mod.previewManagementBalance((url, options) => {
      assert.equal(url, '/admin/channel-management/balance-preview');
      assert.equal(options.method, 'POST');
      assert.deepEqual(JSON.parse(options.body), {
        profile: 'new_api', base_url: 'https://panel.example.com', access_token: 'draft-management-token',
        user_id: 42, proxy_url: 'http://proxy.example.com:8080'
      });
      return pending.promise;
    });
    assert.equal(dom.el('channelManagementBalancePreviewBtn').disabled, true);
    assert.equal(dom.el('channelManagementBalancePreviewBtn').getAttribute('aria-busy'), 'true');
    pending.resolve({ balance: { remaining: 3, unit: 'USD' } });
    assert.equal(await preview, true);
    assert.equal(dom.el('channelManagementBalancePreviewBtn').disabled, false);
    assert.match(dom.el('channelManagementBalancePreviewResult').textContent, /3[.,]00/);
    assert.equal(dom.el('channelManagementBalancePreviewResult').hidden, false);
    assert.equal(mod.collectManagementAccountForSubmit(), null);
  } finally {
    dom.restore();
  }
});

test('编辑管理凭据后旧预览无法覆盖新结果，查询错误不回显凭据', async () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    mod.resetManagementAccountDraft(null, ['https://panel.example.com'], 'api_key');
    selectProfile(dom, mod, 'new_api');
    const token = dom.el('channelManagementToken');
    const result = dom.el('channelManagementBalancePreviewResult');
    token.value = 'old-secret';
    const pending = deferred();
    let signal;
    const preview = mod.previewManagementBalance((_url, options) => {
      signal = options.signal;
      return pending.promise;
    });
    token.value = 'new-secret';
    token.listeners.get('input')();
    assert.equal(signal.aborted, true);
    assert.equal(result.hidden, true);
    const next = await mod.previewManagementBalance(async () => {
      throw new Error('upstream error: new-secret');
    });
    assert.equal(next, false);
    assert.equal(result.textContent, 'channels.management.previewBalanceFailed');
    pending.resolve({ balance: { remaining: 10, unit: 'USD' } });
    assert.equal(await preview, false);
    assert.equal(result.textContent, 'channels.management.previewBalanceFailed');
  } finally {
    dom.restore();
  }
});

test('Sub2API 预览和保存都使用当前邮箱对应的会话', async () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    mod.resetManagementAccountDraft({
      profile: 'sub2api', base_url: 'https://panel.example.com',
      refresh_token: 'saved-refresh', credential_configured: true
    }, [], 'api_key');
    const email = dom.el('channelManagementEmail');
    email.value = 'before@example.test';
    dom.el('channelManagementPassword').value = 'login-password';
    assert.equal(await mod.loginManagementAccount(async () => ({
      access_token: 'pending-access', refresh_token: 'pending-refresh',
      expires_at: new Date(Date.now() + 3600000).toISOString(), account_id: 42
    })), true);
    const bodies = [];
    const fetcher = async (_url, options) => {
      bodies.push(JSON.parse(options.body));
      return { balance: { remaining: 10, unit: 'USD' } };
    };
    assert.equal(await mod.previewManagementBalance(fetcher), true);
    assert.equal(bodies[0].access_token, 'pending-access');
    assert.equal(bodies[0].password, undefined);
    email.value = 'after@example.test';
    email.listeners.get('input')();
    assert.equal(await mod.previewManagementBalance(fetcher), true);
    assert.equal(bodies[1].access_token, undefined);
    assert.equal(bodies[1].email, 'after@example.test');
    assert.equal(bodies[1].password, 'login-password');
    assert.equal(mod.commitManagementAccountDraft(), false);
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'sub2api', base_url: 'https://panel.example.com'
    });

    const expiresAt = new Date(Date.now() + 3600000).toISOString();
    assert.equal(await mod.loginManagementAccount(async (_url, options) => {
      assert.equal(JSON.parse(options.body).email, 'after@example.test');
      return { access_token: 'current-access', refresh_token: 'current-refresh', expires_at: expiresAt, account_id: 84 };
    }), true);
    assert.equal(mod.commitManagementAccountDraft(), true);
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'sub2api', base_url: 'https://panel.example.com', email: 'after@example.test',
      password: 'login-password', access_token: 'current-access', refresh_token: 'current-refresh',
      expires_at: expiresAt, account_id: 84
    });
  } finally {
    dom.restore();
  }
});

test('Sub2API 登录只换 refresh token，确认后才把会话写入提交载荷', async () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    mod.resetManagementAccountDraft({
      profile: 'sub2api',
      base_url: 'https://panel.example.com',
      refresh_token: 'old-refresh',
      credential_configured: true
    }, [], 'api_key');
    dom.el('channelManagementEmail').value = 'user@example.com';
    dom.el('channelManagementPassword').value = 'password';

    const calls = [];
    const signedIn = await mod.loginManagementAccount(async (url, options) => {
      calls.push({ url, options });
      return {
        refresh_token: 'preview-refresh',
        access_token: 'preview-access',
        expires_at: '2026-08-25T10:30:00Z',
        account_id: 42
      };
    });
    assert.equal(signedIn, true);
    assert.equal(calls[0].url, '/admin/channel-management/sub2api-login');
    const body = JSON.parse(calls[0].options.body);
    assert.equal(body.email, 'user@example.com');
    assert.equal(body.password, 'password');
    assert.equal(dom.el('channelManagementRefreshToken').value, 'preview-refresh');
    assert.equal(dom.el('channelManagementPassword').value, 'password');
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'sub2api',
      base_url: 'https://panel.example.com'
    }, '未点确定前不得把预览会话写进渠道保存载荷');

    assert.equal(mod.commitManagementAccountDraft(), true);
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'sub2api',
      base_url: 'https://panel.example.com',
      email: 'user@example.com',
      password: 'password',
      access_token: 'preview-access',
      refresh_token: 'preview-refresh',
      expires_at: '2026-08-25T10:30:00Z',
      account_id: 42
    });

    mod.completeManagementAccountSave();
    assert.deepEqual(mod.collectManagementAccountForSubmit(), {
      profile: 'sub2api',
      base_url: 'https://panel.example.com',
      email: 'user@example.com',
      password: 'password'
    }, '渠道保存成功后后续提交只保留已保存会话与登录凭据');
    assert.equal(dom.el('channelManagementRefreshToken').value, 'preview-refresh');
    assert.equal(dom.el('channelManagementEmail').value, 'user@example.com');
    assert.equal(dom.el('channelManagementPassword').value, 'password');
  } finally {
    dom.restore();
  }
});

test('额度刷新与签到使用独立 operation 序列，陈旧响应不覆盖新响应', async () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    const first = deferred();
    const second = deferred();
    const calls = [];
    const balanceFetcher = url => {
      calls.push(url);
      return calls.length === 1 ? first.promise : second.promise;
    };

    const firstCall = mod.refreshManagementBalance(7, balanceFetcher, { reload: false });
    assert.equal(mod.getManagementBalanceState(7).status, 'loading');
    assert.equal(mod.getManagementCheckinState(7), null, '余额 loading 不影响签到状态');

    const secondCall = mod.refreshManagementBalance(7, balanceFetcher, { reload: false });
    second.resolve({ profile: 'new_api', balance: { remaining: 12.5, unit: 'USD', sampled_at: '2026-08-25T10:00:00Z' } });
    await secondCall;
    assert.equal(mod.getManagementBalanceState(7).data.balance.remaining, 12.5);

    first.resolve({ profile: 'new_api', balance: { remaining: 999, unit: 'USD', sampled_at: '2026-08-25T09:00:00Z' } });
    await firstCall;
    assert.equal(mod.getManagementBalanceState(7).data.balance.remaining, 12.5, '陈旧响应不能覆盖新响应');
    assert.deepEqual(calls, [
      '/admin/channels/7/management-account/balance',
      '/admin/channels/7/management-account/balance'
    ]);

    const checkinDeferred = deferred();
    const checkinCall = mod.runManagementCheckin(7, url => {
      calls.push(url);
      return checkinDeferred.promise;
    }, { reload: false });
    assert.equal(mod.getManagementCheckinState(7).status, 'loading');
    assert.equal(mod.getManagementBalanceState(7).status, 'ready', '签到 loading 不重置余额状态');
    checkinDeferred.resolve({
      status: 'already_checked',
      status_code: 200,
      balance: { remaining: 20, unit: 'USD', sampled_at: '2026-08-25T11:00:00Z' }
    });
    await checkinCall;
    assert.equal(mod.getManagementCheckinState(7).data.status, 'already_checked');
    assert.equal(mod.getManagementBalanceState(7).data.balance.remaining, 20, '签到返回的余额刷新展示');
    assert.equal(calls[2], '/admin/channels/7/management-account/checkin');
  } finally {
    dom.restore();
  }
});

test('额度失败与签到失败各自独立记录错误，不互相清空', async () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();

    await assert.rejects(
      () => mod.refreshManagementBalance(9, async () => { throw new Error('upstream 502'); }, { reload: false }),
      /upstream 502/
    );
    assert.deepEqual(mod.getManagementBalanceState(9), { status: 'error', error: 'upstream 502' });
    assert.equal(mod.getManagementCheckinState(9), null);

    await assert.rejects(
      () => mod.runManagementCheckin(9, async () => ({ status_code: 200 }), { reload: false }),
      /channels.management.checkinInvalid/
    );
    assert.equal(mod.getManagementCheckinState(9).status, 'error');
    assert.equal(mod.getManagementBalanceState(9).error, 'upstream 502', '签到失败不清空余额错误');

    await assert.rejects(
      () => mod.refreshManagementBalance(9, async () => ({ profile: 'new_api' }), { reload: false }),
      /channels.management.balanceInvalid/
    );
    assert.equal(mod.getManagementBalanceState(9).error, 'channels.management.balanceInvalid');
  } finally {
    dom.restore();
  }
});

test('列表自动额度结果更新 API 渠道，但不覆盖更新的手动刷新', async () => {
  const dom = installManagementDOM();
  try {
    const mod = loadManagementModule();
    assert.equal(mod.applyManagementBalanceBatchResult(11, {
      status: 'succeeded',
      management: { balance: { remaining: 8.5, unit: 'USD', sampled_at: '2026-08-29T05:00:00Z' } }
    }), true);
    assert.equal(mod.getManagementBalanceState(11).data.balance.remaining, 8.5);

    const manual = deferred();
    const manualCall = mod.refreshManagementBalance(11, () => manual.promise, { reload: false });
    assert.equal(mod.applyManagementBalanceBatchResult(11, {
      status: 'succeeded',
      management: { balance: { remaining: 999, unit: 'USD' } }
    }), false);
    manual.resolve({ balance: { remaining: 9.5, unit: 'USD', sampled_at: '2026-08-29T05:01:00Z' } });
    await manualCall;
    assert.equal(mod.getManagementBalanceState(11).data.balance.remaining, 9.5);

    const operationFloor = mod.getManagementBalanceOperationSequence();
    await mod.refreshManagementBalance(11, async () => ({
      balance: { remaining: 10.5, unit: 'USD', sampled_at: '2026-08-29T05:02:00Z' }
    }), { reload: false });
    assert.equal(mod.applyManagementBalanceBatchResult(11, {
      status: 'succeeded',
      management: { balance: { remaining: 1, unit: 'USD' } }
    }, operationFloor), false);
    assert.equal(mod.getManagementBalanceState(11).data.balance.remaining, 10.5);
  } finally {
    dom.restore();
  }
});
