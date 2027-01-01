const test = require('node:test');
const assert = require('node:assert/strict');
const { parseRequestConversation, requestTranscript } = require('./merged-request-view.js');

const summarize = conversation => conversation.messages.map(message => ({
  role: message.role,
  parts: message.parts.map(part => [part.kind, part.name, part.text, part.result?.text].filter(v => v !== undefined))
}));

test('Claude Messages：system、思考按角色还原，工具结果挂到对应调用', () => {
  const conversation = parseRequestConversation(JSON.stringify({
    model: 'claude-x',
    stream: true,
    max_tokens: 1024,
    thinking: { type: 'enabled', budget_tokens: 2048 },
    system: [{ type: 'text', text: '<env>sys</env>' }],
    tools: [{ name: 'Read', input_schema: {} }],
    metadata: { user_id: 'u' },
    messages: [
      { role: 'user', content: 'hi' },
      { role: 'assistant', content: [
        { type: 'thinking', thinking: 'plan', signature: 'sig' },
        { type: 'tool_use', id: 't1', name: 'Read', input: { path: 'a' } }
      ] },
      { role: 'user', content: [{ type: 'tool_result', tool_use_id: 't1', content: [{ type: 'text', text: 'data' }], is_error: true }] }
    ]
  }));

  assert.deepEqual(conversation.meta, [
    { key: 'model', value: 'claude-x' },
    { key: 'stream', value: 'true' },
    { key: 'reasoning', value: '2048' },
    { key: 'max_tokens', value: '1024' }
  ]);
  assert.deepEqual(conversation.tools, ['Read']);
  assert.deepEqual(summarize(conversation), [
    { role: 'system', parts: [['text', '<env>sys</env>']] },
    { role: 'user', parts: [['text', 'hi']] },
    { role: 'assistant', parts: [['thinking', 'plan'], ['tool_call', 'Read', '{\n  "path": "a"\n}', 'data']] }
  ]);
  assert.equal(conversation.messages[2].parts[1].result.error, true);
});

test('OpenAI Chat：developer 消息、tool_calls 参数展开并配对 tool 角色结果', () => {
  const conversation = parseRequestConversation(JSON.stringify({
    model: 'gpt-x',
    reasoning_effort: 'high',
    tools: [{ type: 'function', function: { name: 'shell' } }],
    messages: [
      { role: 'developer', content: 'rules' },
      { role: 'user', content: [{ type: 'text', text: 'run' }, { type: 'image_url', image_url: { url: 'https://example.com/a.png' } }] },
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', function: { name: 'shell', arguments: '{"cmd":"ls"}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: 'ok' }
    ]
  }));

  assert.deepEqual(conversation.tools, ['shell']);
  assert.deepEqual(summarize(conversation), [
    { role: 'developer', parts: [['text', 'rules']] },
    { role: 'user', parts: [['text', 'run'], ['media', '[image: https://example.com/a.png]']] },
    { role: 'assistant', parts: [['tool_call', 'shell', '{\n  "cmd": "ls"\n}', 'ok']] }
  ]);
});

test('OpenAI Responses（含 WS response.create）：相邻助手条目合并为一轮，省略无摘要的加密推理，未配对结果保留', () => {
  const conversation = parseRequestConversation(JSON.stringify({
    type: 'response.create',
    model: 'gpt-x',
    instructions: 'be brief',
    reasoning: { effort: 'xhigh' },
    previous_response_id: 'resp_1',
    client_metadata: { 'x-codex-turn-metadata': '{}' },
    tools: [{ type: 'function', name: 'exec' }, { type: 'web_search' }],
    input: [
      { role: 'user', content: [{ type: 'input_text', text: 'q' }] },
      { type: 'reasoning', summary: [], encrypted_content: 'gAAA' },
      { type: 'message', role: 'assistant', content: [{ type: 'output_text', text: 'a' }] },
      { type: 'function_call', name: 'exec', arguments: '{"x":1}', call_id: 'call_1' },
      { type: 'function_call_output', call_id: 'call_1', output: 'done' },
      { type: 'custom_tool_call_output', call_id: 'call_0', output: 'orphan' }
    ]
  }));

  assert.deepEqual(conversation.meta, [
    { key: 'model', value: 'gpt-x' },
    { key: 'reasoning', value: 'xhigh' },
    { key: 'previous_response_id', value: 'resp_1' }
  ]);
  assert.deepEqual(conversation.tools, ['exec', 'web_search']);
  assert.deepEqual(summarize(conversation), [
    { role: 'system', parts: [['text', 'be brief']] },
    { role: 'user', parts: [['text', 'q']] },
    { role: 'assistant', parts: [['text', 'a'], ['tool_call', 'exec', '{\n  "x": 1\n}', 'done']] },
    { role: 'tool', parts: [['tool_result', 'orphan']] }
  ]);
});

test('Gemini：解包 Antigravity request 包装，model 角色映射为 assistant', () => {
  const conversation = parseRequestConversation(JSON.stringify({
    model: 'gemini-x',
    request: {
      systemInstruction: { parts: [{ text: 'sys' }] },
      generationConfig: { maxOutputTokens: 512, thinkingConfig: { thinkingLevel: 'high' } },
      tools: [{ functionDeclarations: [{ name: 'f' }] }, { googleSearch: {} }],
      contents: [
        { role: 'user', parts: [{ text: 'q' }, { inlineData: { mimeType: 'image/png', data: 'AAA' } }] },
        { role: 'model', parts: [{ text: 'think', thought: true }, { functionCall: { name: 'f', args: { a: 1 } } }] },
        { role: 'user', parts: [{ functionResponse: { name: 'f', response: { r: 2 } } }] }
      ]
    }
  }));

  assert.deepEqual(conversation.meta, [
    { key: 'model', value: 'gemini-x' },
    { key: 'reasoning', value: 'high' },
    { key: 'max_tokens', value: '512' }
  ]);
  assert.deepEqual(conversation.tools, ['f', 'googleSearch']);
  assert.deepEqual(summarize(conversation), [
    { role: 'system', parts: [['text', 'sys']] },
    { role: 'user', parts: [['text', 'q'], ['image', '[image: image/png 2 B]']] },
    { role: 'assistant', parts: [['thinking', 'think'], ['tool_call', 'f', '{\n  "a": 1\n}', '{\n  "r": 2\n}']] }
  ]);
});

test('图片：仅位图 base64 data URL 转为可渲染图片并折叠 Codex 图片包装，远程链接与 SVG 只保留文字；用户消息各自成泡', () => {
  const png = `data:image/png;base64,${'A'.repeat(4096)}`;
  const conversation = parseRequestConversation(JSON.stringify({
    model: 'm',
    input: [
      { role: 'user', content: [
        { type: 'input_text', text: 'see' },
        { type: 'input_text', text: '<image name=[Image #1] path="/tmp/a.png">' },
        { type: 'input_image', image_url: png },
        { type: 'input_text', text: '</image>' }
      ] },
      { role: 'user', content: [
        { type: 'input_image', image_url: 'https://example.com/x.png' },
        { type: 'input_image', image_url: 'data:image/svg+xml;base64,PHN2Zz4=' }
      ] }
    ]
  }));

  assert.deepEqual(summarize(conversation), [
    { role: 'user', parts: [['text', 'see'], ['image', '[Image #1]', '[Image #1] [image: image/png 3 KB]']] },
    { role: 'user', parts: [['media', '[image: https://example.com/x.png]'], ['media', '[image: data:image/svg+xml;base64]']] }
  ]);
  const image = conversation.messages[0].parts[1];
  assert.equal(image.src, png);
  assert.equal(image.path, '/tmp/a.png');
  assert.equal(image.format, 'PNG');
  assert.ok(!requestTranscript(conversation).includes('AAAA'));

  const claude = parseRequestConversation(JSON.stringify({
    messages: [{ role: 'user', content: [{ type: 'image', source: { type: 'base64', media_type: 'image/jpeg', data: 'AAAA' } }] }]
  }));
  assert.equal(claude.messages[0].parts[0].src, 'data:image/jpeg;base64,AAAA');
});

test('OMP 图片标记随相邻图片展示，复制只保留图片摘要和正文', () => {
  const png = 'data:image/png;base64,AAAA';
  const conversation = parseRequestConversation(JSON.stringify({
    messages: [{ role: 'user', content: [
      { type: 'text', text: '<IMG id="1" size="1568x793" path="/tmp/foo.png"/> 正文' },
      { type: 'image_url', image_url: { url: png } }
    ] }]
  }));

  assert.deepEqual(summarize(conversation), [
    { role: 'user', parts: [['image', '[Image #1]', '[Image #1] [image: image/png 3 B]'], ['text', '正文']] }
  ]);
  const image = conversation.messages[0].parts[0];
  assert.equal(image.src, png);
  assert.equal(image.dimensions, '1568x793');
  assert.equal(requestTranscript(conversation), '[user]\n[Image #1] [image: image/png 3 B]\n正文');
});

test('OMP 图片标记缺少相邻位图时保留原文', () => {
  const text = '<IMG id="1" size="1568x793" path="/tmp/foo.png"/> 正文';
  const conversation = parseRequestConversation(JSON.stringify({
    messages: [{ role: 'user', content: [
      { type: 'text', text },
      { type: 'image_url', image_url: { url: 'https://example.com/a.png' } }
    ] }]
  }));

  assert.deepEqual(summarize(conversation), [
    { role: 'user', parts: [['text', text], ['media', '[image: https://example.com/a.png]']] }
  ]);
});

test('Codex additional_tools 条目并入工具定义，namespace 工具展开为 namespace.name', () => {
  const conversation = parseRequestConversation(JSON.stringify({
    tools: [{ type: 'function', name: 'exec' }],
    input: [
      { type: 'additional_tools', role: 'developer', tools: [{ type: 'namespace', name: 'clock', tools: [{ name: 'sleep' }] }] },
      { role: 'user', content: 'hi' }
    ]
  }));
  assert.deepEqual(conversation.tools, ['exec', 'clock.sleep']);
  assert.deepEqual(summarize(conversation), [{ role: 'user', parts: [['text', 'hi']] }]);
});

test('System One：保留决策题目与标准，解开 state 或 input 内的完整对话', () => {
  const transcript = 'original task: 修复问题\n\ndeveloper: 保留 "原文"\n\nassistant: 检查\n'.repeat(20);
  const depth = { type: 'choice', instructions: '深度？', criteria: { high: '已知方法', max: '开放问题' } };
  const effort = { type: 'score', instructions: '难度？', criteria: ['简单', '复杂'] };
  const state = JSON.stringify({ conversation: transcript });
  const questions = { depth, effort };
  const score = { type: 'score', instructions: '难度？', levels: [{ label: 'low' }, { label: 'high' }] };
  for (const body of [
    { state, questions },
    { input: state, questions },
    { input: state, questions: [{ name: 'effort', ...score }] }
  ]) {
    const conversation = parseRequestConversation(JSON.stringify({ model: 'judge', ...body }));
    assert.ok(conversation);
    assert.deepEqual(summarize(conversation), [{ role: 'user', parts: [['text', transcript]] }]);
    const expected = Array.isArray(body.questions) ? { effort: score } : questions;
    assert.deepEqual(conversation.questions.map(q => [q.name, JSON.parse(q.text)]), Object.entries(expected));
    const copy = requestTranscript(conversation);
    for (const question of conversation.questions) assert.ok(copy.includes(`[question ${question.name}]\n${question.text}`));
    assert.ok(copy.endsWith(`[user]\n${transcript}`));
  }
});

test('System One：外部请求保留纯文本和结构化 state，普通 Responses 输入不解包', () => {
  const questions = { route: { type: 'predicate', instructions: '需要转接？' } };
  for (const state of ['I was charged twice.', 'null', '{incomplete', { conversation: 'hi', order: 1 }, ['a', 'b']]) {
    const conversation = parseRequestConversation(JSON.stringify({ questions, state }));
    const text = conversation.messages[0].parts[0].text;
    assert.deepEqual(typeof state === 'string' ? text : JSON.parse(text), state);
  }
  const input = '{"conversation":"hello"}';
  assert.equal(parseRequestConversation(JSON.stringify({ state: input })), null);
  assert.deepEqual(summarize(parseRequestConversation(JSON.stringify({ input }))),
    [{ role: 'user', parts: [['text', input]] }]);
});

test('被截断的请求体恢复对话数组中完整的前若干条并标记截断', () => {
  const full = JSON.stringify({
    model: 'm',
    input: [
      { role: 'user', content: [{ type: 'input_text', text: 'a "quoted" \\ ] } text' }] },
      'plain',
      { role: 'user', content: [{ type: 'input_image', image_url: `data:image/png;base64,${'A'.repeat(100)}` }] }
    ]
  });
  const conversation = parseRequestConversation(full.slice(0, full.length - 60));
  assert.equal(conversation.truncatedItems, 2);
  assert.deepEqual(conversation.meta, [{ key: 'model', value: 'm' }]);
  assert.deepEqual(summarize(conversation), [
    { role: 'user', parts: [['text', 'a "quoted" \\ ] } text']] },
    { role: 'user', parts: [['text', 'plain']] }
  ]);
  assert.match(requestTranscript(conversation), /^truncated: first 2 items/);

  const gemini = JSON.stringify({ request: { contents: [{ role: 'user', parts: [{ text: 'q' }] }, { role: 'model', parts: [{ text: 'x'.repeat(50) }] }] } });
  assert.equal(parseRequestConversation(gemini.slice(0, -30)).truncatedItems, 1);
  assert.equal(parseRequestConversation('{"model":"m","input":[{"role":"us').truncatedItems, 0);
});

test('非 JSON 或缺少对话字段的请求体返回 null', () => {
  assert.equal(parseRequestConversation('not json'), null);
  assert.equal(parseRequestConversation('[1,2]'), null);
  assert.equal(parseRequestConversation('{"prompt":"x"}'), null);
});

test('复制文本按角色分段并保留工具片段名称', () => {
  const conversation = parseRequestConversation(JSON.stringify({
    model: 'm',
    input: [
      { type: 'function_call', name: 'exec', arguments: '{}', call_id: 'c' },
      { type: 'function_call_output', call_id: 'c', output: 'ok' }
    ]
  }));
  assert.equal(requestTranscript(conversation), 'model: m\n\n[assistant]\n<tool_call exec>\n{}\n<tool_result>\nok');
});
