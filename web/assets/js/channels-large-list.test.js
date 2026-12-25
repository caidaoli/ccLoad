const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const { buildChannelModelListHtml, mountChannelModelPopover } = require('./channels-render.js');

/**
 * @brief 在独立页面上下文运行真实 combobox 和筛选绑定，记录实际挂载的候选行。
 * @param longName 可选的超长模型名。
 * @return 两个输入框和下拉面板的 DOM 桩。
 */
function channelFilters(longName) {
  const element = (id = '') => ({
    id, style: {}, dataset: {}, children: [], events: {}, value: '', scrollTop: 0,
    classList: { add() {}, toggle() {}, contains: () => false },
    addEventListener(type, handler) { this.events[type] = handler; },
    setAttribute(key, value) { this[key] = value; },
    removeAttribute(key) { delete this[key]; },
    set innerHTML(value) { this.children = []; },
    append(...nodes) {
      for (const node of nodes) node.parentElement = this;
      this.children.push(...nodes);
    },
    appendChild(node) {
      node.parentElement = this;
      node.offsetTop = Number(node.dataset.index || 0) * 40;
      node.offsetHeight = 40;
      this.children.push(node);
    },
    remove() { this.parentElement.children = this.parentElement.children.filter(node => node !== this); },
    offsetWidth: 160, clientWidth: 158,
    closest(selector) { return selector === '.filter-dropdown-item' ? this.parentElement : null; },
    querySelector: () => null,
    querySelectorAll(selector) {
      if (selector === '.filter-dropdown-item__label') return this.children.map(row => row.children[0]);
      return [];
    },
    getBoundingClientRect() {
      const width = this.style.cssText ? Math.max(...this.textContent.split('\n').map(line => line.length * 8)) : 160;
      return { width, left: 0, bottom: 40 };
    }
  });
  const ids = ['modelFilter', 'modelFilterDropdown', 'searchInput', 'searchInputDropdown', 'statusFilter'];
  const nodes = Object.fromEntries(ids.map(id => [id, element(id)]));
  const context = vm.createContext({
    ResizeObserver: class { observe() {} disconnect() {} },
    CustomEvent: class {}, window: { dispatchEvent() {}, location: { pathname: '/' }, innerWidth: 1024, addEventListener() {}, removeEventListener() {},
      matchMedia: () => ({ matches: false, addEventListener() {} }), t: key => key },
    document: { createRange: () => ({
      selectNodeContents(label) { this.label = label; },
      getBoundingClientRect() { return { width: this.label.textContent.length * 8 }; }
    }), body: element(), documentElement: element(), getElementById: id => nodes[id], createElement: element,
      addEventListener() {}, removeEventListener() {}, querySelectorAll: () => [], querySelector: () => null },
    localStorage: { getItem: () => null }, filters: { model: 'all', search: '' }, loadChannels() {},
    allAvailableModels: Array.from({ length: 5000 }, (_, i) => `model-${i}`),
    allAvailableChannelNames: Array.from({ length: 500 }, (_, i) => `channel-${i}`)
  });
  if (longName) context.allAvailableModels.push(longName);
  vm.runInContext(fs.readFileSync(require.resolve('./ui.js'), 'utf8'), context);
  context.createSearchableCombobox = context.window.createSearchableCombobox;
  vm.runInContext(fs.readFileSync(require.resolve('./channels-filters.js'), 'utf8'), context);
  context.setupFilterListeners();
  return { nodes, filters: context.filters, renderModelRows: context.window.renderModelRows, virtualRowAnchor: context.window.virtualRowAnchor };
}

test('大渠道筛选只挂载窗口内的行，滚动、输入与键盘仍可选到末项', () => {
  const { nodes, filters } = channelFilters();
  for (const [id, tail, key] of [['modelFilter', 'model-4999', 'model'], ['searchInput', 'channel-499', 'search']]) {
    const input = nodes[id];
    const menu = nodes[id + 'Dropdown'];
    input.events.mousedown();
    assert.equal(menu.children.length, 40);
    menu.scrollTop = (Number(menu.children[0]['aria-setsize']) - 10) * 40;
    menu.events.scroll();
    assert.equal(menu.children.at(-1).dataset.value, tail);
    input.value = tail.slice(0, 3);
    input.events.input();
    assert.equal(menu.scrollTop, 0);
    assert.equal(menu.children.length, 40);
    input.events.keydown({ key: 'ArrowUp', preventDefault() {} });
    assert.equal(input['aria-activedescendant'], menu.children.at(-1).id);
    input.events.keydown({ key: 'Enter', preventDefault() {} });
    assert.equal(filters[key], tail);
    input.events.mousedown();
    input.value = tail;
    input.events.input();
    assert.equal(menu.children.length, 1);
    assert.equal(menu.children[0].dataset.value, tail);
    input.events.keydown({ key: 'Escape', preventDefault() {} });
  }
});

test('打开时按屏外最长标题量宽和定位，滚动不移动菜单，筛选重新量宽', () => {
  const name = 'provider/' + 'long-'.repeat(50) + 'unique-suffix';
  const { nodes, filters } = channelFilters(name);
  const input = nodes.modelFilter;
  const menu = nodes.modelFilterDropdown;
  let reads = 0;
  input.getBoundingClientRect = () => {
    reads++;
    return { width: 160, left: 800, bottom: 40 };
  };
  input.events.mousedown();
  assert.equal(menu.style.width, '1012px');
  assert.equal(menu.style.left, '6px');
  menu.scrollTop = 4990 * 40;
  menu.events.scroll();
  assert.equal(menu.children.at(-1).dataset.value, name);
  assert.equal(reads, 1);
  assert.equal(menu.style.width, '1012px');
  assert.equal(menu.style.left, '6px');
  input.value = 'UNIQUE-SUFFIX';
  input.events.input();
  assert.equal(reads, 2);
  assert.equal(menu.style.width, '1012px');
  assert.equal(menu.style.left, '6px');
  assert.equal(menu.children.length, 1);
  assert.equal(menu.children[0].children[0].title, name);
  menu.children[0].events.click({ preventDefault() {}, stopPropagation() {} });
  assert.equal(filters.model, name);
  assert.equal(filters.modelExact, true);
});

test('折行时按实际行顶定位，跨过窗口后才按单行留白计算', () => {
  const { virtualRowAnchor } = channelFilters();
  const rows = [400, 440, 600].map((offsetTop, i) => ({ offsetTop, offsetHeight: i === 1 ? 160 : 40 }));
  for (const [top, first, inset] of [[85, 2, 5], [585, 11, 145], [601, 12, 1], [725, 15, 5]]) {
    assert.deepEqual({ ...virtualRowAnchor(rows, 10, top, 40) }, { first, inset });
  }
});

test('短列表弹层直接展示行内放不下的标签，保留原始顺序', t => {
  const saved = global.window;
  t.after(() => { global.window = saved; });
  global.window = { innerWidth: 1024 };
  const popover = { style: {}, getBoundingClientRect: () => ({ right: 800 }) };
  const names = Array.from({ length: 15 }, (_, i) => `model-${i}`);
  mountChannelModelPopover(popover, names, new Set([names[0], names[2]]));
  assert.doesNotMatch(popover.innerHTML, /<input|role="status"|ch-model-window/);
  assert.deepEqual(Array.from(popover.innerHTML.matchAll(/data-model="([^"]+)"/g), m => m[1]), [names[1], ...names.slice(3)]);
});

test('摘要只挂载预览；弹层虚拟滚动覆盖全部未展示模型', t => {
  const names = Array.from({ length: 5000 }, (_, i) => `model-${i}`);
  const row = buildChannelModelListHtml(1, names.slice(0, 12), names.length);
  assert.match(row, /data-model-count="5000"/);
  assert.equal(row.match(/class="ch-model-chip"/g).length, 12);
  const saved = global.window;
  t.after(() => { global.window = saved; });
  global.window = { virtualRowAnchor: channelFilters().virtualRowAnchor, innerWidth: 1024 };
  const list = {
    style: { setProperty(key, value) { this[key] = value; } },
    get children() {
      return Array.from({ length: 40 }, (_, i) => ({ offsetTop: parseFloat(this.style.paddingTop) + i * 32, offsetHeight: 28 }));
    }
  };
  const popover = {
    firstElementChild: list, style: {}, getBoundingClientRect: () => ({ right: 1100 }),
    addEventListener(type, handler) { this[type] = handler; }
  };
  const hidden = names.slice(3);
  mountChannelModelPopover(popover, names, new Set(names.slice(0, 3)));
  assert.doesNotMatch(popover.innerHTML, /<input|role="status"/);
  assert.equal(popover.style.left, '-100px');
  const height = parseFloat(list.style['--model-row-height']);
  const chips = () => Array.from(list.innerHTML.matchAll(/data-model="([^"]+)"/g), m => m[1]);
  const seen = new Set();
  for (let i = 0; i < hidden.length; i += 7) {
    popover.scrollTop = i * height;
    popover.scroll();
    const visible = chips();
    assert.ok(visible.length <= 40);
    assert.equal(visible[i - parseFloat(list.style.paddingTop) / height], hidden[i]);
    assert.equal(parseFloat(list.style.paddingTop) + visible.length * height + parseFloat(list.style.paddingBottom), hidden.length * height);
    visible.forEach(name => seen.add(name));
  }
  assert.deepEqual([...seen], hidden);
});

test('完整请求名按列表快照复用，加载失败可重试', async () => {
  const { loadChannelModelNames } = require('./channels-data.js');
  const row = { id: 7 };
  let requests = 0;
  global.fetchDataWithAuth = async url => {
    assert.equal(url, '/admin/channels/7?models=names');
    if (++requests === 1) throw new Error('offline');
    return ['a', 'b'];
  };
  try {
    await assert.rejects(loadChannelModelNames(row), /offline/);
    const first = loadChannelModelNames(row);
    assert.equal(first, loadChannelModelNames(row));
    assert.deepEqual(await first, ['a', 'b']);
    await loadChannelModelNames(row);
    await loadChannelModelNames({ ...row });
    assert.equal(requests, 3);
  } finally {
    delete global.fetchDataWithAuth;
  }
});

test('模型配置和令牌候选复用窗口内的行，跳到尾部后仍按完整结果编号', () => {
  const { renderModelRows } = channelFilters();
  for (const count of [2400, 27624]) {
    const children = [];
    const list = {
      tagName: count === 2400 ? 'TBODY' : 'DIV',
      replaceChildren(...nodes) { children.splice(0, children.length, ...nodes); },
      insertBefore(node, next) { children.splice(children.indexOf(next), 0, node); },
      getBoundingClientRect() { return { top: 300 - viewport.scrollTop }; }
    };
    const viewport = Object.assign(list.tagName === 'TBODY' ? {} : list, {
      scrollTop: 0, clientHeight: 360,
      getBoundingClientRect: () => ({ top: 0 }),
      addEventListener(type, listener) { this[type] = listener; },
      removeEventListener(type) { delete this[type]; }
    });
    const dispose = renderModelRows(viewport, list, count, index => ({
      index, contains: () => false,
      remove() { children.splice(children.indexOf(this), 1); }
    }));
    assert.equal(children.length, 42);
    const retained = children[31];
    viewport.scrollTop = 36 * 30;
    viewport.scroll();
    assert.ok(children.includes(retained));
    viewport.scrollTop = count * 36 - 360;
    viewport.scroll();
    assert.deepEqual(children.slice(1, -1).map(row => row.index), Array.from({ length: 40 }, (_, i) => count - 40 + i));
    viewport.scrollTop = 0;
    viewport.scroll();
    assert.equal(children[1].index, 0);
    dispose();
    assert.equal(viewport.scroll, undefined);
  }
});
