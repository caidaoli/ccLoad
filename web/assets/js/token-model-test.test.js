const test = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { runInNewContext } = require('node:vm');

const TokenModelTest = require('./token-model-test.js');

test('token model test maps protocols to dashboard proxy paths', () => {
  assert.equal(TokenModelTest.endpointFor('openai', 'gpt-5.6', false), '/dashboard/v1/chat/completions');
  assert.equal(TokenModelTest.endpointFor('anthropic', 'claude-sonnet-4-6', true), '/dashboard/v1/messages');
  assert.equal(TokenModelTest.endpointFor('codex', 'gpt-5.6-codex', true), '/dashboard/v1/responses');
  assert.equal(
    TokenModelTest.endpointFor('gemini', 'gemini-2.5-pro', true),
    '/dashboard/v1beta/models/gemini-2.5-pro:streamGenerateContent'
  );
});

test('token model test builds native protocol payloads without channel fields', () => {
  const anthropic = TokenModelTest.buildPayload('anthropic', 'claude-sonnet-4-6', 'hello', true);
  assert.deepEqual(anthropic, {
    model: 'claude-sonnet-4-6',
    max_tokens: 1024,
    messages: [{ role: 'user', content: 'hello' }],
    stream: true
  });
  assert.equal('channel_id' in anthropic, false);

  assert.deepEqual(TokenModelTest.buildPayload('codex', 'gpt-5.6-codex', 'hello', false), {
    model: 'gpt-5.6-codex',
    input: 'hello',
    stream: false
  });
});

test('token model test enforces an explicit allowed-model list', () => {
  assert.equal(TokenModelTest.isModelAllowed('gpt-5.6', ['gpt-5.6']), true);
  assert.equal(TokenModelTest.isModelAllowed('foreign-model', ['gpt-5.6']), false);
  assert.equal(TokenModelTest.isModelAllowed('any-model', []), true);
});

test('token model test excludes blocked models from suggestions and rejects typed blocked models', async () => {
  const elements = new Map();
  const getElementById = (id) => {
    if (!elements.has(id)) {
      elements.set(id, {
        value: '', options: [],
        appendChild(option) { this.options.push(option.value); },
        addEventListener(type, listener) { this[type] = listener; }
      });
    }
    return elements.get(id);
  };
  const requests = [];
  const errors = [];
  const window = {
    async fetchDataWithAuth(url) {
      assert.equal(url, '/dashboard/session');
      return { allowed_models: ['blocked-model'], model_restriction_mode: 'deny' };
    },
    async fetchWithAuth(url, options) {
      if (url === '/dashboard/v1/models') {
        return { ok: true, json: async () => ({ object: 'list', data: [{ id: 'available-model' }] }) };
      }
      requests.push({ url, body: JSON.parse(options.body) });
      return { ok: true, text: async () => '{}' };
    },
    t: key => key,
    showError: message => errors.push(message)
  };
  runInNewContext(readFileSync(require.resolve('./token-model-test.js'), 'utf8'), {
    window, document: { getElementById, createElement: () => ({}) }
  });
  await window.TokenModelTest.init();

  const model = getElementById('tokenModelTestModel');
  const run = getElementById('tokenModelTestRun').click;
  assert.deepEqual(getElementById('tokenModelTestModels').options, ['available-model']);
  assert.equal(model.value, 'available-model');

  getElementById('tokenModelTestContent').value = 'hello';
  await run();
  assert.deepEqual(requests.map(request => request.body.model), ['available-model']);

  model.value = 'Blocked-Model';
  await run();
  assert.deepEqual(errors, ['modelTest.modelNotAllowed']);
  assert.equal(requests.length, 1);
});
