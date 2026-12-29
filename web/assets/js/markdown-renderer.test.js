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
    const el = {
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
    addEventListener: () => {}
  };
  global.navigator = {};

  delete require.cache[require.resolve('./markdown-renderer.js')];
  require('./markdown-renderer.js');
  return { renderer: global.window.MarkdownRenderer, element };
}

test('Debug 合并响应保留 condensed_payload 的头文件、转义符和复制原文', () => {
  const { element } = loadRenderer();
  delete require.cache[require.resolve('./merged-request-view.js')];
  require('./merged-request-view.js');
  const target = element();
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
