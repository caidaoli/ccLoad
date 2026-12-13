import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { build, loadMessages, renderPage, translate, PAGES, LOCALES, SITE_URL, INDEXNOW_KEY } from './build.mjs';

const outDir = build({ outDir: fs.mkdtempSync(path.join(os.tmpdir(), 'ccload-www-')) });
test.after(() => fs.rmSync(outDir, { recursive: true, force: true }));

const pages = PAGES.flatMap(page => LOCALES.map(locale => {
  const rel = `${locale.dir}${page}.html`;
  return { page, locale, rel, html: fs.readFileSync(path.join(outDir, rel), 'utf8') };
}));

function canonicalOf(html) {
  return html.match(/<link rel="canonical" href="([^"]+)">/)?.[1];
}

test('每个页面按语言预渲染，不残留运行时 i18n', () => {
  for (const { rel, locale, html } of pages) {
    assert.match(html, new RegExp(`<html lang="${locale.code}">`), rel);
    assert.doesNotMatch(html, /data-i18n/, rel);
    assert.doesNotMatch(html, /assets\/locales\/|i18n\.js/, rel);
  }
});

test('站内引用的本地资源、页面和锚点都存在', () => {
  const anchors = new Map(pages.map(({ rel, html }) => [
    path.join(outDir, rel), new Set([...html.matchAll(/\sid="([^"]+)"/g)].map(m => m[1]))
  ]));
  for (const { rel, html } of pages) {
    const base = path.dirname(path.join(outDir, rel));
    const urls = [...html.matchAll(/\s(src|href|poster|srcset)="([^"]+)"/g)]
      .flatMap(([, attr, value]) => attr === 'srcset' ? value.split(',').map(c => c.trim().split(/\s+/)[0]) : [value]);
    for (const url of urls) {
      if (/^[a-z]+:/i.test(url)) continue;
      // 介绍视频不入库（CI 中不存在），由 make www-release 发布前单独校验
      if (url.includes('assets/video/') && url.includes('.mp4')) continue;
      const file = url.split(/[?#]/)[0];
      let target = file ? path.resolve(base, file) : path.join(outDir, rel);
      if (file.endsWith('/') || fs.statSync(target, { throwIfNoEntry: false })?.isDirectory()) {
        target = path.join(target, 'index.html');
      }
      assert.ok(fs.existsSync(target), `${rel} -> ${url}`);
      const fragment = url.split('#')[1];
      if (fragment && target.endsWith('.html')) assert.ok(anchors.get(target).has(fragment), `${rel} -> ${url}`);
      // 静态资源带构建期内容版本号，内容变化即换 URL，长缓存不会拿到旧文件
      if (!target.endsWith('.html')) assert.match(url, /\?v=[0-9a-f]{10}(?:#|$)/, `${rel} -> ${url}`);
    }
  }
});

test('canonical、hreflang 与 sitemap 一致且互相指向', () => {
  const canonicals = new Set(pages.map(({ html }) => canonicalOf(html)));
  assert.equal(canonicals.size, pages.length);
  for (const { rel, html } of pages) {
    const alternates = Object.fromEntries([...html.matchAll(/<link rel="alternate" hreflang="([^"]+)" href="([^"]+)">/g)].map(m => [m[1], m[2]]));
    for (const locale of LOCALES) assert.ok(canonicals.has(alternates[locale.code]), `${rel} hreflang ${locale.code}`);
    assert.equal(alternates['x-default'], alternates.en, rel);
    assert.ok(canonicalOf(html).startsWith(`${SITE_URL}/`), rel);
  }

  const sitemap = fs.readFileSync(path.join(outDir, 'sitemap.xml'), 'utf8');
  const locs = new Set([...sitemap.matchAll(/<loc>([^<]+)<\/loc>/g)].map(m => m[1]));
  assert.deepEqual([...locs].sort(), [...canonicals].sort());
  assert.match(fs.readFileSync(path.join(outDir, 'robots.txt'), 'utf8'), new RegExp(`Sitemap: ${SITE_URL}/sitemap.xml`));
  assert.equal(fs.readFileSync(path.join(outDir, `${INDEXNOW_KEY}.txt`), 'utf8'), INDEXNOW_KEY);
});

test('首页 JSON-LD 可解析，FAQ 与页面问答一一对应', () => {
  for (const { page, rel, html } of pages.filter(p => p.page === 'index')) {
    const data = JSON.parse(html.match(/<script type="application\/ld\+json">([\s\S]*?)<\/script>/)[1]);
    const types = data['@graph'].map(node => node['@type']);
    assert.deepEqual(types, ['WebSite', 'SoftwareApplication', 'FAQPage'], `${page} ${rel}`);
    const faq = data['@graph'][2].mainEntity;
    assert.equal(faq.length, (html.match(/<details class="www-faq-item"/g) || []).length, rel);
    for (const item of faq) {
      assert.ok(item.name && item.acceptedAnswer.text && !/[<>]/.test(item.acceptedAnswer.text), rel);
    }
  }
});

test('文档目录按钮与导航同语种，链接覆盖本页章节', () => {
  for (const { page, locale, rel, html } of pages) {
    const button = html.match(/<button\b([^>]*)>\s*<span>(On this page|本页导航)<\/span>/);
    if (page === 'index' || page === 'feedback') {
      assert.ok(!button, rel);
      continue;
    }

    assert.ok(button, rel);
    const [, attrs, buttonLabel] = button;
    const label = locale.code === 'en' ? 'On this page' : '本页导航';
    assert.equal(buttonLabel, label, rel);
    assert.match(attrs, /\saria-expanded="false"/, rel);
    const panelId = attrs.match(/\saria-controls="([^"]+)"/)?.[1];
    assert.ok(panelId, rel);
    const panel = new RegExp(`<div\\b[^>]*id="${panelId}"[^>]*>([\\s\\S]*?)<\\/div>`).exec(html)?.[1];
    const nav = panel?.match(new RegExp(`<nav\\b[^>]*aria-label="${label}"[^>]*>([\\s\\S]*?)<\\/nav>`))?.[1];
    assert.ok(nav, rel);
    const links = [...nav.matchAll(/href="#([^"]+)"/g)].map(match => match[1]);
    const sections = [...html.matchAll(/<section\b[^>]*\sid="([^"]+)"/g)].map(match => match[1]);
    assert.deepEqual(links, sections, rel);
  }
});

test('配置与用法的每行数据单元格都带有对应语言的表头标签', () => {
  for (const { page, rel, html } of pages.filter(p => p.page === 'config' || p.page === 'usage')) {
    const tables = [...html.matchAll(/<table class="www-data-table">([\s\S]*?)<\/table>/g)];
    assert.ok(tables.length, rel);
    for (const [, table] of tables) {
      const titles = [...table.matchAll(/<th>([^<]+)<\/th>/g)].map(match => match[1]);
      assert.ok(titles.length, rel);
      const body = table.match(/<tbody>([\s\S]*?)<\/tbody>/)[1];
      for (const [, row] of body.matchAll(/<tr>([\s\S]*?)<\/tr>/g)) {
        const labels = [...row.matchAll(/<td\b([^>]*)>/g)].map(([, attrs]) => attrs.match(/\sdata-label="([^"]*)"/)?.[1]);
        assert.deepEqual(labels, titles, rel);
      }
    }
  }
});

test('表头内的行内 HTML 转为安全的纯文本单元格标签', () => {
  const source = fs.readFileSync(new URL('./config.html', import.meta.url), 'utf8')
    .replace('>Default</th>', '><code>A &amp; B</code> &quot;recommended&quot;</th>');
  const html = renderPage(source, 'config', LOCALES[0], loadMessages());
  assert.match(html, /<td data-label="A &amp; B &quot;recommended&quot;"><code>8080<\/code><\/td>/);
});

test('translate 处理同名嵌套、转义纯文本，并在缺译文时失败', () => {
  const dict = { a: '<b>粗体</b>', t: 'A & B', alt: '图 "1"' };
  const html = '<p data-i18n-html="a"><span><span>x</span></span></p><span data-i18n="t">x</span><img data-i18n-alt="alt" alt="x">';
  assert.equal(
    translate(html, key => dict[key], { strict: true }),
    '<p><b>粗体</b></p><span>A &amp; B</span><img alt="图 &quot;1&quot;">'
  );
  assert.equal(translate('<div data-i18n="nope">Source</div>', () => undefined, { strict: false }), '<div>Source</div>');
  assert.throws(() => translate('<div data-i18n="nope">x</div>', () => undefined, { strict: true }), /missing translations: nope/);
});
