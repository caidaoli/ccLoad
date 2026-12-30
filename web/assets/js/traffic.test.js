const assert = require('node:assert/strict');
const test = require('node:test');

const { resolveTrafficAccess, buildTrafficParams } = require('./traffic.js');
const { startTrafficPolling } = require('./traffic-common.js');

const savedFilters = {
  channelId: '3',
  modelView: 'forward',
  model: 'gpt-up',
  authToken: '5',
  protocol: 'openai',
  source: 'proxy'
};

test('admins send every traffic filter and can group by every dimension', () => {
  const access = resolveTrafficAccess({ apiToken: false, hideChannels: false });
  assert.deepEqual(access.groups, ['channel', 'request_model', 'forward_model', 'token', 'protocol']);
  assert.deepEqual(Object.fromEntries(buildTrafficParams(savedFilters, access)), {
    channel_id: '3',
    model_view: 'forward',
    model: 'gpt-up',
    auth_token_id: '5',
    protocol: 'openai',
    source: 'proxy'
  });
});

test('token users never send token filters, and hidden channels also drop channel and forward model', () => {
  const shown = resolveTrafficAccess({ apiToken: true, hideChannels: false });
  assert.deepEqual(shown.groups, ['channel', 'request_model', 'forward_model', 'protocol']);
  assert.equal(buildTrafficParams(savedFilters, shown).has('auth_token_id'), false);
  assert.equal(buildTrafficParams(savedFilters, shown).get('channel_id'), '3');

  const hidden = resolveTrafficAccess({ apiToken: true, hideChannels: true });
  assert.deepEqual(hidden.groups, ['request_model', 'protocol']);
  // 保存的转发模型名不能降级成请求模型筛选
  assert.deepEqual(Object.fromEntries(buildTrafficParams(savedFilters, hidden)), {
    protocol: 'openai',
    source: 'proxy'
  });
});

test('realtime polling runs every 3 seconds, pauses while the page is hidden and never overlaps', async (t) => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  const listeners = [];
  const doc = { hidden: false, addEventListener: (type, fn) => listeners.push(fn) };
  const setHidden = (hidden) => {
    doc.hidden = hidden;
    listeners.forEach((fn) => fn());
  };
  const settle = () => new Promise((resolve) => setImmediate(resolve));

  let calls = 0;
  let pending = null;
  startTrafficPolling(() => {
    calls++;
    return pending;
  }, doc);
  assert.equal(calls, 1);
  await settle();

  t.mock.timers.tick(2999);
  assert.equal(calls, 1);
  t.mock.timers.tick(1);
  assert.equal(calls, 2);
  await settle();

  setHidden(true);
  t.mock.timers.tick(9000);
  assert.equal(calls, 2);

  let finish;
  pending = new Promise((resolve) => { finish = resolve; });
  setHidden(false);
  assert.equal(calls, 3);
  t.mock.timers.tick(6000);
  assert.equal(calls, 3);
  finish();
  await settle();
  t.mock.timers.tick(3000);
  assert.equal(calls, 4);
});
