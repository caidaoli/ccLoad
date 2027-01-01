const test = require('node:test');
const assert = require('node:assert/strict');

function loadRenderer() {
  function classListFor(owner) {
    const values = new Set();
    return {
      add: (...items) => items.forEach(item => values.add(item)),
      remove: (...items) => items.forEach(item => values.delete(item)),
      contains: (item) => values.has(item),
      toString: () => Array.from(values).join(' '),
      [Symbol.iterator]: () => values[Symbol.iterator](),
      _set(value) {
        values.clear();
        String(value || '').split(/\s+/).filter(Boolean).forEach(item => values.add(item));
        owner._className = Array.from(values).join(' ');
      }
    };
  }

  const matchesSelector = (node, selector) => {
    if (!node) return false;
    if (selector.startsWith('.')) return node.classList?.contains(selector.slice(1));
    if (selector === 'pre code') return node.tagName === 'CODE' && node.parentNode?.tagName === 'PRE';
    if (selector === 'pre > code') return node.tagName === 'CODE' && node.parentNode?.tagName === 'PRE';
    if (selector === 'span') return node.tagName === 'SPAN';
    return node.tagName === selector.toUpperCase();
  };

  const decodeHTML = (value) => String(value || '')
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&amp;/g, '&');

  const stripTags = (value) => String(value || '').replace(/<[^>]+>/g, '');

  const element = (tag = 'div') => {
    const events = new EventTarget();
    const el = {
      addEventListener: events.addEventListener.bind(events),
      dispatchEvent: events.dispatchEvent.bind(events),
      tagName: tag.toUpperCase(),
      children: [],
      parentNode: null,
      parentElement: null,
      attributes: {},
      _html: '',
      _text: '',
      _className: '',
      set className(value) {
        this.classList._set(value);
      },
      get className() {
        return this.classList.toString();
      },
      set innerHTML(value) {
        this._html = String(value || '');
        this.children = [];
        this._text = decodeHTML(stripTags(this._html));
      },
      get innerHTML() { return this._html; },
      set textContent(value) {
        this.children.forEach(child => {
          child.parentNode = null;
          child.parentElement = null;
        });
        this.children = [];
        this._text = String(value || '');
      },
      get textContent() {
        if (this.children.length > 0) return this.children.map(child => child.textContent || '').join('');
        return this._text;
      },
      setAttribute(name, value) {
        this.attributes[name] = String(value);
        if (name === 'class') this.className = value;
      },
      getAttribute(name) {
        return this.attributes[name] || '';
      },
      removeAttribute(name) {
        delete this.attributes[name];
      },
      append(...children) {
        children.forEach(child => this.appendChild(child));
      },
      appendChild(child) {
        child.parentNode = this;
        child.parentElement = this;
        this.children.push(child);
        return child;
      },
      insertBefore(child, ref) {
        child.parentNode = this;
        child.parentElement = this;
        const index = this.children.indexOf(ref);
        if (index === -1) this.children.push(child);
        else this.children.splice(index, 0, child);
        return child;
      },
      replaceChildren(...children) {
        this.children.forEach(child => {
          child.parentNode = null;
          child.parentElement = null;
        });
        this.children = [];
        children.forEach(child => this.appendChild(child));
      },
      querySelector(selector) {
        return this.querySelectorAll(selector)[0] || null;
      },
      querySelectorAll(selector) {
        const found = [];
        const visit = (node) => {
          (node.children || []).forEach(child => {
            if (matchesSelector(child, selector)) found.push(child);
            visit(child);
          });
        };
        visit(this);
        return found;
      },
      closest(selector) {
        let node = this;
        while (node) {
          if (matchesSelector(node, selector)) return node;
          node = node.parentNode;
        }
        return null;
      }
    };
    el.classList = classListFor(el);
    return el;
  };

  const templateElement = () => ({
    _html: '',
    set innerHTML(value) { this._html = String(value || ''); },
    get innerHTML() { return this._html; },
    content: { querySelectorAll: () => [] }
  });

  global.window = {
    location: { origin: 'http://localhost' },
    marked: require('./marked.min.js'),
    DOMPurify: { sanitize: (html) => html },
    hljs: { highlightElement: () => {}, getLanguage: () => false }
  };
  global.document = {
    createElement: (tag) => tag === 'template' ? templateElement() : element(tag),
    createTextNode: text => ({ textContent: text }),
    addEventListener: () => {}
  };
  global.navigator = {};

  delete require.cache[require.resolve('./markdown-renderer.js')];
  require('./markdown-renderer.js');
  return { renderer: global.window.MarkdownRenderer, element };
}

/**
 * @brief 使用日志页的合并视图入口及实际高亮库。
 * @return 空的日志显示容器
 */
function loadDebugView() {
  const { element } = loadRenderer();
  window.hljs = require('./highlight.min.js');
  delete require.cache[require.resolve('./merged-request-view.js')];
  require('./merged-request-view.js');
  return element();
}

test('Debug 合并请求折叠客户端提示和 IRC，保留用户正文、发送方与复制原文', () => {
  const target = loadDebugView();
  const input = [
    '开始', '<system-reminder>提醒</system-reminder>',
    '<system-injection>\n恢复编辑\n第二行\n</system-injection>',
    '<irc from="parent" agent="review">\n检查 <script>\n</irc>', '继续',
    '<irc>未闭合'
  ].join('\n');
  window.MergedRequestView.render(target, JSON.stringify({ input }));
  const notes = target.querySelectorAll('details');
  assert.deepEqual(notes.map(row => row.querySelector('summary').textContent),
    ['system-reminder提醒', 'system-injection恢复编辑', 'irc from="parent" agent="review"检查 <script>']);
  assert.deepEqual(notes.map(row => row.querySelector('pre').textContent), ['提醒', '恢复编辑\n第二行', '检查 <script>']);
  assert.deepEqual(target.querySelectorAll('.chat-message-content').map(node => node.textContent), ['开始', '继续\n<irc>未闭合']);
  assert.equal(target._rawText, '[user]\n' + input);
});

test('Debug 工具展开后还原多行脚本，保留额外参数、跨文件检索结果和复制文本', () => {
  const target = loadDebugView();
  const code = 'const html = "<script>";\nconsole.log(html);';
  const output = '# src/\n## main.go#76E2\n*12:func run() {}\n[web/app.js#31CF]\n2|const x = "<img>";';
  const input = [
    { type: 'function_call', name: 'eval', arguments: JSON.stringify({ language: 'js', code, timeout: 30 }), call_id: '1' },
    { type: 'function_call_output', call_id: '2', output }
  ];
  window.MergedRequestView.render(target, JSON.stringify({ input }));
  const copy = target._rawText;
  for (const row of target.querySelectorAll('details')) row.dispatchEvent(new Event('toggle'));
  const [script, options, result] = target.querySelectorAll('pre');
  assert.equal(script.textContent, code);
  assert.deepEqual(JSON.parse(options.textContent), { language: 'js', timeout: 30 });
  assert.equal(result.textContent, output);
  assert.equal(target._rawText, copy);
  assert.ok(copy.endsWith(output));
});

test('Debug 合并响应保留 condensed_payload 的头文件、转义符和复制原文', () => {
  const target = loadDebugView();
  const payload = { stdout: 'a.cpp\n#include <chrono> <fstream> <thread> <folly/ScopeGuard.h> "a.h"', stderr: '' };
  const content = `<condensed_payload>${JSON.stringify(payload)}</condensed_payload>`;
  window.MergedRequestView.renderResponse(target, { content });
  const visible = target.querySelector('.chat-message-content').textContent.trim();
  assert.equal(visible, `<condensed_payload>\n${JSON.stringify(payload, null, 2)}\n</condensed_payload>`);
  assert.equal(target._rawText, content);

  const mixed = '**before**\n\n---\n\n<condensed_payload>{"id":9007199254740993,"text":"<chrono>"}</condensed_payload>\n\n---\n\n**after**';
  window.MergedRequestView.renderResponse(target, { content: mixed });
  const messages = target.querySelector('.chat-message-content').textContent.trim();
  assert.match(messages, /^before\s+<condensed_payload>/);
  assert.match(messages, /9007199254740993[\s\S]*<chrono>/);
  assert.match(messages, /<\/condensed_payload>\s+after$/);
  assert.equal(target._rawText, mixed);
});

test('MarkdownRenderer renders reasoning separately from merged response content', () => {
  const { renderer, element } = loadRenderer();
  const target = element();
  target.className = 'upstream-merged-markdown';
  const bubble = element();
  bubble.className = 'chat-message chat-message--assistant';
  const content = element();
  content.className = 'chat-message-content';
  bubble.appendChild(content);
  target.appendChild(bubble);

  renderer.renderResponse(target, {
    reasoning: '检查上游返回',
    content: '**最终回答**'
  });

  const thinking = bubble.querySelector('.chat-thinking');
  assert.ok(thinking);
  assert.equal(thinking.querySelector('.chat-thinking-content').textContent, '检查上游返回');
  assert.equal(target._rawText, '检查上游返回\n\n**最终回答**');
});

test('MarkdownRenderer separates tool diagnostics from response content and preserves copied text', () => {
  const { renderer, element } = loadRenderer();
  const target = element();
  target.className = 'upstream-merged-markdown';
  const bubble = element();
  bubble.className = 'chat-message chat-message--assistant';
  const content = element();
  content.className = 'chat-message-content';
  bubble.appendChild(content);
  target.appendChild(bubble);

  renderer.renderResponse(target, {
    content: '**最终回答**',
    tools: '### exec_command\n\n```bash\necho hidden\n```'
  });

  const toolCalls = bubble.querySelector('.chat-tool-calls');
  assert.ok(toolCalls);
  assert.doesNotMatch(content.innerHTML, /echo hidden/);

  const toolContent = toolCalls.querySelector('.chat-tool-calls-content');
  assert.equal(toolContent._rawText, '### exec_command\n\n```bash\necho hidden\n```');
  assert.match(toolContent.innerHTML, /echo hidden/);
  assert.equal(target._rawText, '**最终回答**\n\n### exec_command\n\n```bash\necho hidden\n```');
});
