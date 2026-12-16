import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const INDEX_HTML = fs.readFileSync(path.join(__dirname, 'index.html'), 'utf8');
const APP_JS = fs.readFileSync(path.join(__dirname, 'app.js'), 'utf8');

class ClassList {
  constructor(el) {
    this.el = el;
    this.set = new Set();
  }
  _sync() {
    this.el._className = Array.from(this.set).join(' ');
  }
  _parse(v) {
    this.set = new Set(String(v || '').split(/\s+/).filter(Boolean));
  }
  add(...c) {
    c.forEach((x) => x && this.set.add(x));
    this._sync();
  }
  remove(...c) {
    c.forEach((x) => this.set.delete(x));
    this._sync();
  }
  toggle(c, force) {
    const has = force !== undefined ? Boolean(force) : !this.set.has(c);
    if (has) this.set.add(c);
    else this.set.delete(c);
    this._sync();
    return has;
  }
  contains(c) {
    return this.set.has(c);
  }
}

function matchSimpleToken(el, tok) {
  if (!el || !el.tagName || el.tagName === '#TEXT') return false;
  if (tok.startsWith('#')) return el.id === tok.slice(1);
  if (tok.startsWith('.')) {
    const m = /^\.([A-Za-z0-9_-]+)(?:\[data-([a-z-]+)="([^"]*)"\])?$/.exec(tok);
    if (m) {
      const okClass = el.classList.contains(m[1]);
      if (!m[2]) return okClass;
      const dk = m[2].replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      return okClass && String(el.dataset[dk] || '') === m[3];
    }
    return tok
      .slice(1)
      .split('.')
      .every((c) => el.classList.contains(c));
  }
  const tagClassM = /^([a-z0-9_-]+)((?:\.[A-Za-z0-9_-]+)+)$/i.exec(tok);
  if (tagClassM) {
    if (el.tagName !== tagClassM[1].toUpperCase()) return false;
    return tagClassM[2]
      .slice(1)
      .split('.')
      .every((c) => el.classList.contains(c));
  }
  const attrM = /^([a-z0-9_-]*)\[data-([a-z-]+)(?:="([^"]*)")?\]$/i.exec(tok);
  if (attrM) {
    if (attrM[1] && el.tagName !== attrM[1].toUpperCase()) return false;
    const dk = attrM[2].replace(/-([a-z])/g, (_, c) => c.toUpperCase());
    if (attrM[3] !== undefined) return String(el.dataset[dk] ?? '') === attrM[3];
    return el.dataset[dk] !== undefined;
  }
  return el.tagName === tok.toUpperCase();
}

function matchesChain(el, chain) {
  const parts = chain.trim().split(/\s+/);
  if (!matchSimpleToken(el, parts[parts.length - 1])) return false;
  let cur = el.parentNode;
  for (let i = parts.length - 2; i >= 0; i--) {
    while (cur && !matchSimpleToken(cur, parts[i])) cur = cur.parentNode;
    if (!cur) return false;
    cur = cur.parentNode;
  }
  return true;
}

function matchesSel(el, sel) {
  return sel.split(',').some((s) => matchesChain(el, s));
}

function bootHarness(customFetch, opts = {}) {
  const byId = new Map();
  class NodeEl {
    constructor(tag) {
      this.tagName = String(tag || 'DIV').toUpperCase();
      this.children = [];
      this.parentNode = null;
      this.attributes = new Map();
      this.dataset = {};
      this.style = {
        setProperty(k, v) {
          this[k] = v;
        },
      };
      this.listeners = {};
      this.hidden = false;
      this.disabled = false;
      this.value = '';
      this.scrollTop = 0;
      this.clientHeight = 600;
      this.offsetWidth = 44;
      this._className = '';
      this.classList = new ClassList(this);
    }
    get firstChild() {
      return this.children[0] || null;
    }
    get childNodes() {
      return this.children;
    }
    get lastChild() {
      return this.children[this.children.length - 1] || null;
    }
    get id() {
      return this.attributes.get('id') || '';
    }
    set id(v) {
      if (v) {
        this.attributes.set('id', String(v));
        byId.set(String(v), this);
      }
    }
    get className() {
      return this._className;
    }
    set className(v) {
      this._className = String(v || '');
      this.classList._parse(this._className);
    }
    get textContent() {
      if (this.tagName === '#TEXT') return this._text || '';
      return this.children.map((c) => c.textContent).join('');
    }
    set textContent(v) {
      this.children = [];
      if (v !== '' && v !== null && v !== undefined) {
        const t = new NodeEl('#text');
        t._text = String(v);
        t.parentNode = this;
        this.children.push(t);
      }
    }
    replaceChildren(...kids) {
      this.children = [];
      kids.forEach((k) => this.appendChild(k));
    }
    cloneNode() {
      return new NodeEl(this.tagName);
    }
    setAttribute(k, v) {
      this.attributes.set(k, String(v));
      if (k === 'id') byId.set(String(v), this);
      if (k === 'class') this.className = String(v);
      if (k.startsWith('data-')) {
        const dk = k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
        this.dataset[dk] = String(v);
      }
    }
    getAttribute(k) {
      return this.attributes.has(k) ? this.attributes.get(k) : null;
    }
    removeAttribute(k) {
      this.attributes.delete(k);
    }
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.tagName === '#FRAG') {
        ch.children.slice().forEach((x) => this.appendChild(x));
        ch.children = [];
        return ch;
      }
      ch.parentNode = this;
      this.children.push(ch);
      return ch;
    }
    insertBefore(ch, ref) {
      ch.parentNode = this;
      const idx = this.children.indexOf(ref);
      if (idx === -1) this.children.push(ch);
      else this.children.splice(idx, 0, ch);
      return ch;
    }
    removeChild(ch) {
      const idx = this.children.indexOf(ch);
      if (idx !== -1) {
        this.children.splice(idx, 1);
        ch.parentNode = null;
      }
      return ch;
    }
    addEventListener(type, fn) {
      (this.listeners[type] ||= []).push(fn);
    }
    dispatchEvent(ev) {
      ev.target ||= this;
      ev.currentTarget = this;
      ev.preventDefault ||= () => {
        ev.defaultPrevented = true;
      };
      ev.stopPropagation ||= () => {};
      (this.listeners[ev.type] || []).forEach((fn) => fn(ev));
    }
    click(extra = {}) {
      this.dispatchEvent({ type: 'click', button: 0, ...extra });
    }
    focus() {
      doc.activeElement = this;
    }
    blur() {
      if (doc.activeElement === this) doc.activeElement = doc.body;
    }
    select() {}
    getBoundingClientRect() {
      return { top: 40, bottom: 80, left: 0, right: 400, width: 400, height: 40 };
    }
    closest(sel) {
      let cur = this;
      while (cur && cur.tagName && cur.tagName !== '#FRAG') {
        if (matchesSel(cur, sel)) return cur;
        cur = cur.parentNode;
      }
      return null;
    }
    querySelectorAll(sel) {
      const out = [];
      const walk = (n) => {
        for (const ch of n.children || []) {
          if (ch.tagName !== '#TEXT' && matchesSel(ch, sel)) out.push(ch);
          walk(ch);
        }
      };
      walk(this);
      return out;
    }
    querySelector(sel) {
      return this.querySelectorAll(sel)[0] || null;
    }
  }
  NodeEl.prototype.content = new NodeEl('#frag');

  const doc = new NodeEl('document');
  doc.documentElement = new NodeEl('html');
  doc.body = new NodeEl('body');
  doc.documentElement.appendChild(doc.body);
  doc.activeElement = doc.body;
  doc.createElement = (t) => new NodeEl(t);
  doc.createElementNS = (_ns, t) => new NodeEl(t);
  doc.createTextNode = (v) => {
    const n = new NodeEl('#text');
    n._text = String(v);
    return n;
  };
  doc.createDocumentFragment = () => new NodeEl('#frag');
  doc.getElementById = (id) => byId.get(id) || null;
  doc.querySelectorAll = (s) => doc.body.querySelectorAll(s);
  doc.querySelector = (s) => doc.body.querySelector(s);
  doc.execCommand = opts.execCommand || (() => false);

  const tagRe = /<([a-z0-9]+)\b([\s\S]*?)>/gi;
  let m;
  while ((m = tagRe.exec(INDEX_HTML)) !== null) {
    const tag = m[1];
    const attrs = m[2];
    const idM = /\bid="([^"]+)"/.exec(attrs);
    const clsM = /\bclass="([^"]+)"/.exec(attrs);
    const dlM = /\bdata-lens="([^"]+)"/.exec(attrs);
    const dvM = /\bdata-view="([^"]+)"/.exec(attrs);
    const dzM = /\bdata-graph-zoom="([^"]+)"/.exec(attrs);
    if (idM || dlM || dvM || dzM) {
      const n = new NodeEl(tag);
      if (idM) n.setAttribute('id', idM[1]);
      if (clsM) n.className = clsM[1];
      if (dlM) n.dataset.lens = dlM[1];
      if (dvM) n.dataset.view = dvM[1];
      if (dzM) n.dataset.graphZoom = dzM[1];
      if (/\bhidden\b/.test(attrs)) n.hidden = true;
      const parent = dlM ? byId.get('reader-lens-bar') || doc.body : doc.body;
      parent.appendChild(n);
    }
  }

  const clipboardWrites = [];
  const histStack = [{ state: null, url: opts.initialURL || '/' }];
  let backCalls = 0;

  const setLocFromUrl = (url) => {
    const qIdx = url.indexOf('?');
    win.location.pathname = qIdx === -1 ? url : url.slice(0, qIdx);
    win.location.search = qIdx === -1 ? '' : url.slice(qIdx);
  };

  const winListeners = {};
  const win = {
    location: { pathname: '/', search: '', hash: '', origin: 'http://127.0.0.1:8071' },
    isSecureContext: opts.isSecureContext !== undefined ? opts.isSecureContext : true,
    innerWidth: 1280,
    innerHeight: 900,
    scrollY: 0,
    scrollTo: ({ top }) => {
      if (typeof top === 'number') win.scrollY = top;
    },
    getSelection: () => ({ isCollapsed: true, toString: () => '' }),
    addEventListener: (t, fn) => {
      (winListeners[t] ||= []).push(fn);
    },
    dispatchPopState: (st) => {
      (winListeners.popstate || []).forEach((fn) => fn({ state: st }));
    },
    requestAnimationFrame: (fn) => fn(),
    history: {
      state: null,
      pushState(st, _t, url) {
        this.state = st;
        histStack.push({ state: st, url });
        setLocFromUrl(url);
      },
      replaceState(st, _t, url) {
        this.state = st;
        histStack[histStack.length - 1] = { state: st, url };
        setLocFromUrl(url);
      },
      back() {
        backCalls++;
        if (histStack.length > 1) histStack.pop();
        const top = histStack[histStack.length - 1];
        this.state = top.state;
        setLocFromUrl(top.url);
        win.dispatchPopState(top.state);
      },
    },
  };
  setLocFromUrl(opts.initialURL || '/');

  class MockBlob {
    constructor(parts) {
      this.textVal = parts.join('');
    }
  }
  class MockClipboardItem {
    constructor(obj) {
      this.obj = obj;
    }
  }

  const nav =
    opts.navigatorClipboard === null
      ? {}
      : {
          clipboard: {
            writeText: async (s) => {
              clipboardWrites.push({ method: 'writeText', text: s });
            },
            write: async (items) => {
              const b = await items[0].obj['text/plain'];
              clipboardWrites.push({ method: 'write', text: b.textVal });
            },
          },
        };

  const ctx = vm.createContext({
    window: win,
    document: doc,
    navigator: nav,
    Node: NodeEl,
    Element: NodeEl,
    Blob: opts.navigatorClipboard === null ? undefined : MockBlob,
    ClipboardItem: opts.navigatorClipboard === null ? undefined : MockClipboardItem,
    AbortController,
    URL,
    URLSearchParams,
    fetch: customFetch,
    setTimeout: (fn, ms) => {
      const id = setTimeout(fn, Math.min(ms || 0, 20));
      id.unref();
      return id;
    },
    clearTimeout: (id) => clearTimeout(id),
    requestAnimationFrame: (fn) => fn(),
    Math,
    Number,
    String,
    Boolean,
    Array,
    Object,
    Set,
    Map,
    WeakMap,
    RegExp,
    Promise,
    Error,
    JSON,
    console,
  });

  vm.runInContext(APP_JS, ctx);
  const flush = async (ticks = 8) => {
    for (let i = 0; i < ticks; i++) await new Promise((r) => setImmediate(r));
  };

  return { doc, byId, win, clipboardWrites, histStack, getBackCalls: () => backCalls, flush };
}

test('C1 & M1: +file:/-file: active filter count deduplicates with server activeFacets and ep-title-link suppresses nested buttons', async () => {
  const h = bootHarness(async (url) => {
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 1,
          terms: [],
          active_facets: [{ namespace: 'file', value: 'app.js', negated: false }],
          facets: {},
          episodes: [
            {
              id: 'ep1',
              short_id: 'ep1',
              harness: 'antigravity',
              title: 'Fix bug cited in deja:abcd1234 and `deja:ef567890`',
              has_source_file: true,
              open_kind: 'terminal',
              total_turns: 3,
              turn_hits: [],
            },
          ],
        }),
      };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  }, { initialURL: '/?q=%2Bfile%3Aapp.js+%2Bfile%3Aopen.go' });

  await h.flush();
  // Collapse facets so toggle-facets button prints Facets (N): app.js (deduped) + open.go = 2
  h.byId.get('toggle-facets').click();
  assert.equal(h.byId.get('toggle-facets').textContent, 'Facets (2)');

  // M1: ep-title-link must NOT contain nested <button class="recall-id-link">
  const titleLink = h.doc.querySelector('.ep-title-link');
  assert.ok(titleLink);
  assert.equal(titleLink.querySelectorAll('button').length, 0);
});

test('C2: collapsed Carve [Thinking] and Sources: folds retain search hits and auto-open on n stepping', async () => {
  const carveBody = '[Thinking]\nCheck needle alpha in thoughts\n\nClean prose answer also has needle.\n\nSources:\n- [Needle doc](https://example.com/doc)';
  const h1 = carveBody.indexOf('needle');
  const h2 = carveBody.indexOf('needle', h1 + 1);
  const h3 = carveBody.toLowerCase().indexOf('needle', h2 + 1);

  const h = bootHarness(async (url) => {
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 1,
          terms: ['needle'],
          active_facets: [],
          facets: {},
          episodes: [{ id: 'c1', short_id: 'c1', harness: 'ai-mode', title: 'Carve', has_source_file: true, total_turns: 1, turn_hits: [{ turn_index: 0, total_turns: 1, is_dialogue: true }] }],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id: 'c1',
          short_id: 'c1',
          harness: 'ai-mode',
          title: 'Carve',
          matched_turns: [0],
          dialogue_matched_turns: [0],
          messages: [
            {
              turn_index: 0,
              role: 'assistant',
              text: carveBody,
              is_work: false,
              is_match: true,
              highlights: [
                [h1, h1 + 6],
                [h2, h2 + 6],
                [h3, h3 + 6],
              ],
            },
          ],
        }),
      };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  });

  await h.flush();
  assert.equal(h.byId.get('status-pill').textContent, '', 'pill error: ' + h.byId.get('status-pill').textContent);
  h.byId.get('episodes-stream').children[0].click();
  await h.flush();

  // All 3 hits (1 prose + 1 collapsed Thinking + 1 collapsed Sources) must be in hitList!
  assert.equal(h.byId.get('reader-match-pos').textContent, '1 / 3');
  const folds = h.doc.querySelectorAll('.turn-inline-fold');
  assert.equal(folds.length, 2);
  assert.equal(folds[0].classList.contains('is-open'), false);

  // Step to next match (Thinking fold) -> auto-opens and renders <mark>!
  h.byId.get('reader-next-match').click();
  assert.equal(h.byId.get('reader-match-pos').textContent, '2 / 3');
  assert.equal(folds[0].classList.contains('is-open'), true);
  assert.ok(folds[0].querySelector('mark.is-current-mark'));

  // Step to 3rd match (Sources fold) -> auto-opens Sources and highlights its <mark>!
  assert.equal(folds[1].classList.contains('is-open'), false);
  h.byId.get('reader-next-match').click();
  assert.equal(h.byId.get('reader-match-pos').textContent, '3 / 3');
  assert.equal(folds[1].classList.contains('is-open'), true);
  assert.ok(folds[1].querySelector('mark.is-current-mark'));
});

test('C3: applying filter while reader is open clears readerPushedHistory so Esc closes reader without reverting filter', async () => {
  const h = bootHarness(async (url) => {
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 1,
          terms: [],
          active_facets: [],
          facets: {},
          episodes: [{ id: 'ep1', short_id: 'ep1', harness: 'antigravity', title: 'S1', has_source_file: true, total_turns: 1, turn_hits: [] }],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id: 'ep1',
          short_id: 'ep1',
          harness: 'antigravity',
          title: 'S1',
          touched_files: ['internal/serve/ui/app.js'],
          messages: [{ turn_index: 0, role: 'user', text: 'hi', is_work: false, is_match: false, highlights: [] }],
        }),
      };
    }
    return { ok: false, status: 404, json: async () => ({}) };
  });

  await h.flush();
  // Open reader -> pushes ?s=antigravity:ep1
  h.byId.get('episodes-stream').children[0].click();
  await h.flush();
  assert.equal(h.byId.get('turn-reader').hidden, false);

  // Switch to Effects lens and click +file:app.js -> pushes new query while reader stays open
  h.doc.querySelectorAll('.lens-tab').find((b) => b.dataset.lens === 'effects').click();
  await h.flush();
  h.doc.querySelector('.lens-file-btn').click();
  await h.flush();
  assert.ok(h.win.location.search.includes('file%3Aapp.js'));

  // Now close reader -> must NOT call history.back() (which would revert +file:app.js and reopen reader)!
  const backsBefore = h.getBackCalls();
  h.byId.get('reader-close').click();
  await h.flush();
  assert.equal(h.getBackCalls(), backsBefore);
  assert.equal(h.byId.get('turn-reader').hidden, true);
  assert.ok(h.win.location.search.includes('file%3Aapp.js'));
  assert.ok(!h.win.location.search.includes('s='));
});

test('H1 & M4: clipboard_copied=true skips browser clipboard clobber; LAN 2nd-click fallback keeps button and slot synced', async () => {
  let serverCopied = true;
  const h = bootHarness(async (url, init) => {
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 1,
          terms: [],
          active_facets: [],
          facets: {},
          episodes: [{ id: 'ep1', short_id: 'ep1', harness: 'ai-mode', title: 'S1', has_source_file: true, source_kind: 'crv', total_turns: 1, turn_hits: [] }],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id: 'ep1',
          short_id: 'ep1',
          harness: 'ai-mode',
          title: 'S1',
          has_source_file: true,
          messages: [{ turn_index: 0, role: 'user', text: 'hi', is_work: false, is_match: false, highlights: [] }],
        }),
      };
    }
    if (url.startsWith('/api/open')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          ok: true,
          action: 'bucketed',
          path: '/tmp/gorge_test/ep1.crv',
          clipboard_copied: serverCopied,
        }),
      };
    }
    return { ok: false, status: 404, json: async () => ({}) };
  });

  await h.flush();
  assert.equal(h.byId.get('status-pill').textContent, '', 'pill error: ' + h.byId.get('status-pill').textContent);
  h.byId.get('episodes-stream').children[0].click();
  await h.flush();

  // H1: serverCopied === true -> 0 browser clipboard writes!
  h.byId.get('reader-point-btn').click();
  await h.flush();
  assert.equal(h.clipboardWrites.length, 0);
  assert.equal(h.byId.get('reader-point-btn').dataset.state, 'copied');

  // M4: LAN HTTP (!isSecureContext, no navigator.clipboard) -> arms both button & slot; clicking slot resets button!
  let allowExecCopy = false;
  const lan = bootHarness(
    async (url) => {
      if (url.startsWith('/api/search')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            total: 1,
            terms: [],
            active_facets: [],
            facets: {},
            episodes: [{ id: 'ep1', short_id: 'ep1', harness: 'ai-mode', title: 'S1', has_source_file: true, total_turns: 1, turn_hits: [] }],
          }),
        };
      }
      if (url.startsWith('/api/session')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            id: 'ep1',
            short_id: 'ep1',
            harness: 'ai-mode',
            title: 'S1',
            has_source_file: true,
            messages: [{ turn_index: 0, role: 'user', text: 'hi', is_work: false, is_match: false, highlights: [] }],
          }),
        };
      }
      if (url.startsWith('/api/open')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({ ok: true, action: 'bucketed', path: '/tmp/gorge_lan/ep1.crv', clipboard_copied: false }),
        };
      }
      return { ok: false, status: 404, json: async () => ({}) };
    },
    { isSecureContext: false, navigatorClipboard: null, execCommand: () => allowExecCopy }
  );

  await lan.flush();
  lan.byId.get('episodes-stream').children[0].click();
  await lan.flush();

  const pointBtn = lan.byId.get('reader-point-btn');
  const slot = lan.byId.get('reader-open-status');
  pointBtn.click();
  await lan.flush();
  assert.equal(pointBtn.dataset.state, 'armed');
  assert.equal(slot.dataset.armed, '1');

  allowExecCopy = true;
  slot.click();
  await lan.flush();
  assert.equal(slot.dataset.armed, undefined);
  assert.equal(pointBtn.dataset.pendingCopy, undefined);
  assert.equal(pointBtn.dataset.state, 'copied');
});

test('H2, H3, M2, M3 & M4: o/c/x reader precedence, stale lens cleanup + error visibility, short-ID canonicalization, inspect retry, and stage badges', async () => {
  const openBodies = [];
  let inspectFail = true;
  let failEp2 = true;

  const h = bootHarness(async (url, init) => {
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 2,
          terms: [],
          active_facets: [],
          facets: {},
          episodes: [
            { id: 'row-ep-1', short_id: 'row-ep-1', harness: 'antigravity', title: 'Row 1', has_source_file: true, open_kind: 'terminal', resume_cmd: 'deja show row-ep-1', total_turns: 1, turn_hits: [] },
            { id: 'row-ep-2', short_id: 'row-ep-2', harness: 'antigravity', title: 'Row 2', has_source_file: true, open_kind: 'terminal', total_turns: 1, turn_hits: [] },
          ],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      if (url.includes('id=row-ep-2') && failEp2) {
        return { ok: false, status: 500, json: async () => ({}) };
      }
      if (url.includes('id=child99')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            id: 'child99-full-uuid',
            short_id: 'child99',
            harness: 'claude',
            title: 'Child Session',
            has_source_file: true,
            open_kind: 'terminal',
            resume_cmd: 'deja show child99-full-uuid',
            messages: [{ turn_index: 0, role: 'command', text: '$ make test', is_work: true, is_match: false, highlights: [] }],
          }),
        };
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id: 'row-ep-1',
          short_id: 'row-ep-1',
          harness: 'antigravity',
          title: 'Row 1',
          has_source_file: true,
          open_kind: 'terminal',
          children: [{ id: 'child99', short_id: 'child99', harness: '', title: 'Child' }],
          messages: [{ turn_index: 0, role: 'user', text: 'Cite deja:child99', is_work: false, is_match: false, highlights: [] }],
        }),
      };
    }
    if (url.startsWith('/api/inspect')) {
      if (inspectFail) {
        return { ok: false, status: 503, json: async () => ({}) };
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({
          view: 'effects',
          effects: {
            items: [{ tool: 'command', stage: 'exit:1', seq: 0, details: '$ make test' }],
          },
        }),
      };
    }
    if (url.startsWith('/api/open')) {
      openBodies.push(JSON.parse(init.body));
      return { ok: true, status: 200, json: async () => ({ ok: true, action: 'opened', label: 'opened in st' }) };
    }
    return { ok: false, status: 404, json: async () => ({}) };
  });

  await h.flush();
  const rows = h.byId.get('episodes-stream').children;
  rows[0].click();
  await h.flush();

  // Open cited short-ID child99 while row 0 (row-ep-1) stays selected in the episode list
  h.byId.get('reader-turn-0').querySelector('.recall-id-link').click();
  await h.flush();

  // H2 + M2: pressing 'o', 'c', and 'x' must target canonical reader session (claude:child99-full-uuid), NOT row-ep-1!
  h.doc.dispatchEvent({ type: 'keydown', key: 'o', code: 'KeyO' });
  await h.flush();
  assert.equal(openBodies[openBodies.length - 1].id, 'child99-full-uuid');
  assert.equal(openBodies[openBodies.length - 1].harness, 'claude');

  h.doc.dispatchEvent({ type: 'keydown', key: 'c', code: 'KeyC' });
  await h.flush();
  assert.equal(h.clipboardWrites[h.clipboardWrites.length - 1].text, 'deja show child99-full-uuid');

  h.doc.dispatchEvent({ type: 'keydown', key: 'x', code: 'KeyX' });
  assert.ok(h.byId.get('basket-summary').textContent.includes('child99'));

  // M3 & M4: first Effects switch hits transient 503 (must NOT permanently cache null); second switch hydrates exit:1 badge!
  const effectsTab = h.doc.querySelectorAll('.lens-tab').find((b) => b.dataset.lens === 'effects');
  const spineTab = h.doc.querySelectorAll('.lens-tab').find((b) => b.dataset.lens === 'spine');
  effectsTab.click();
  await h.flush();

  inspectFail = false;
  spineTab.click();
  effectsTab.click();
  await h.flush();
  const stageBadge = h.byId.get('reader-lens-panel').querySelector('.lens-stage-badge');
  assert.ok(stageBadge);
  assert.equal(stageBadge.textContent, 'exit:1');
  assert.equal(stageBadge.dataset.tone, 'error');

  // H3: failing load while on non-Turns lens clears stale lens panel and makes #reader-turns error visible!
  rows[1].click();
  await h.flush();
  assert.equal(h.byId.get('reader-turns').hidden, false);
  assert.equal(h.byId.get('reader-lens-panel').hidden, true);
  assert.ok(h.byId.get('reader-turns').textContent.includes('could not load session'));
});

test('T23: 3-Level Semantic Zoom (L0->L1->L2), glue toggle, scoped Ctrl+wheel, turn-level agy @T<k>, and Shift+Click multi-session Synthesize', async () => {
  const graphRequests = [];
  const openBodies = [];

  const h = bootHarness(async (url, init) => {
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 2,
          terms: [],
          active_facets: [],
          facets: {},
          episodes: [
            { id: 'trunkA', short_id: 'trunkA', harness: 'claude', title: 'Trunk A', has_source_file: true, can_transmute: true, total_turns: 2, turn_hits: [] },
            { id: 'forkB', short_id: 'forkB', harness: 'claude', title: 'Fork B', has_source_file: true, can_transmute: true, total_turns: 1, turn_hits: [] },
          ],
        }),
      };
    }
    if (url.startsWith('/api/graph')) {
      graphRequests.push(url);
      const u = new URL('http://127.0.0.1:8071' + url);
      const zoom = u.searchParams.get('zoom') || 'l1';
      const focusLane = u.searchParams.get('focus_lane') || '';
      const focusId = u.searchParams.get('focus_id') || '';

      if (zoom === 'l0') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            zoom: 'l0',
            breadcrumbs: [{ zoom: 'l0', label: 'Domains' }],
            date_start: '2026-11-10',
            date_end: '2026-12-09',
            lanes: [
              { id: 'domain:#deja', label: '#deja', count: 5, board: '#deja', fork_count: 2, merge_count: 1, bins: new Array(24).fill(1) },
              { id: 'domain:infra', label: 'infra', count: 3, domain: 'infra', bins: new Array(24).fill(1) },
            ],
            nodes: [
              { id: 'cluster:repo:deja-vu', short_id: 'repo:deja-vu', harness: 'claude', lane: 'domain:#deja', title: 'deja-vu · 5 sessions', updated: '2026-12-09T10:00:00Z', weight: 60, child_count: 5, has_edits: true },
              { id: 'cluster:repo:apinet', short_id: 'repo:apinet', harness: 'claude', lane: 'domain:infra', title: 'apinet · 3 sessions', updated: '2026-12-08T10:00:00Z', weight: 40, child_count: 3, has_edits: true },
            ],
            edges: [{ from_id: 'cluster:repo:apinet', to_id: 'cluster:repo:deja-vu', kind: 'merge', causal: true, weight: 2 }],
          }),
        };
      }

      if (zoom === 'l2') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            zoom: 'l2',
            focus_lane: focusLane || 'repo:deja-vu',
            focus_harness: 'claude',
            focus_id: focusId || 'trunkA',
            focus_short_id: 'trunkA',
            focus_title: 'Trunk A',
            can_transmute: true,
            total_turns: 2,
            compaction_count: 1,
            breadcrumbs: [
              { zoom: 'l0', label: 'Domains' },
              { zoom: 'l1', label: 'deja-vu', focus_lane: 'repo:deja-vu' },
              { zoom: 'l2', label: 'trunkA', focus_lane: 'repo:deja-vu', focus_harness: 'claude', focus_id: 'trunkA' },
            ],
            lanes: [{ id: 'repo:deja-vu', label: 'Trunk A', count: 2, bins: new Array(24).fill(0) }],
            nodes: [],
            edges: [],
            turns: [
              { turn: 1, node_id: 't:1', kind: 'turn', time: '2026-12-09T09:00:00Z', user_text: 'Design L0 L1 L2', assist_text: 'Plan ready', tool_calls: 1, has_edits: false },
              { turn: 0, node_id: 'c:1', kind: 'compaction', time: '2026-12-09T09:15:00Z', summary: 'Compacted phase 1 architecture' },
              {
                turn: 2,
                node_id: 't:2',
                kind: 'turn',
                time: '2026-12-09T09:30:00Z',
                user_text: 'Implement subtracks',
                assist_text: 'Subtracks shipped',
                tool_calls: 3,
                has_edits: true,
                had_error: true,
                edited_files: ['internal/serve/graph.go'],
                forks: [{ id: 'forkB', short_id: 'forkB', harness: 'claude', title: 'Fork B', kind: 'transmute' }],
              },
            ],
          }),
        };
      }

      return {
        ok: true,
        status: 200,
        json: async () => ({
          zoom: 'l1',
          focus_lane: focusLane,
          breadcrumbs: [
            { zoom: 'l0', label: 'Domains' },
            { zoom: 'l1', label: focusLane ? 'deja-vu' : 'Episodes', focus_lane: focusLane },
          ],
          date_start: '2026-12-08',
          date_end: '2026-12-09',
          lanes: [{ id: 'repo:deja-vu', label: 'repo:deja-vu', count: 3, fork_count: 1, merge_count: 1, bins: new Array(24).fill(1) }],
          nodes: [
            { id: 'trunkA', short_id: 'trunkA', harness: 'claude', lane: 'repo:deja-vu', title: 'Trunk A', updated: '2026-12-09T08:00:00Z', weight: 50, has_edits: true, rev_count: 2, can_transmute: true, subtrack: 0 },
            { id: 'forkB', short_id: 'forkB', harness: 'claude', lane: 'repo:deja-vu', title: 'Fork B', updated: '2026-12-09T09:00:00Z', weight: 35, has_edits: false, transmute_op: 'fork', parent_count: 1, can_transmute: true, subtrack: 1 },
            { id: 'mergeC', short_id: 'mergeC', harness: 'antigravity', lane: 'repo:deja-vu', title: 'Merge C', updated: '2026-12-09T10:00:00Z', weight: 65, has_edits: true, transmute_op: 'merge', parent_count: 2, can_transmute: true, subtrack: 0 },
          ],
          edges: [
            { from_id: 'trunkA', to_id: 'forkB', kind: 'foster', from_turn: 2, causal: true, op: 'fork' },
            { from_id: 'trunkA', to_id: 'mergeC', kind: 'merge', from_turn: 2, causal: true, op: 'merge' },
            { from_id: 'forkB', to_id: 'mergeC', kind: 'merge', from_turn: 1, causal: true, op: 'merge' },
            { from_id: 'trunkA', to_id: 'forkB', kind: 'glue', causal: false },
          ],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id: 'trunkA',
          short_id: 'trunkA',
          harness: 'claude',
          title: 'Trunk A',
          can_transmute: true,
          messages: [
            { turn_index: 0, role: 'user', text: 'Design L0 L1 L2', is_work: false, is_match: false, highlights: [] },
            { turn_index: 1, role: 'assistant', text: 'Plan ready', is_work: false, is_match: false, highlights: [] },
            { turn_index: 2, role: 'command', text: '$ go test ./...', is_work: true, is_match: false, highlights: [] },
            { turn_index: 3, role: 'user', text: 'Implement subtracks', is_work: false, is_match: false, highlights: [] },
            { turn_index: 4, role: 'assistant', text: 'Subtracks shipped', is_work: false, is_match: false, highlights: [] },
          ],
        }),
      };
    }
    if (url.startsWith('/api/open')) {
      openBodies.push(JSON.parse(init.body));
      return { ok: true, status: 200, json: async () => ({ ok: true, action: 'transmuted', label: 'forked in agy' }) };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  }, { initialURL: '/?view=graph' });

  await h.flush();

  const svg = h.byId.get('swimlane-svg');
  assert.ok(svg);

  // 1. At L1: causal foster + merge edges AND soft glue edge render; pressing 'g' hides soft glue arcs while keeping causal edges!
  assert.equal(svg.querySelectorAll('.svg-edge-foster').length, 1);
  assert.equal(svg.querySelectorAll('.svg-edge-merge').length, 2);
  assert.equal(svg.querySelectorAll('.svg-edge-glue').length, 1);

  h.doc.dispatchEvent({ type: 'keydown', key: 'g', code: 'KeyG' });
  await h.flush();
  assert.equal(svg.querySelectorAll('.svg-edge-glue').length, 0);
  assert.equal(svg.querySelectorAll('.svg-edge-foster').length, 1);
  assert.equal(svg.querySelectorAll('.svg-edge-merge').length, 2);

  // 2. Shift+Click multi-select on trunkA and forkB -> Synthesize -> agy posts multi-item transmute payload!
  const l1Nodes = svg.querySelectorAll('.svg-node-group');
  assert.equal(l1Nodes.length, 3);
  l1Nodes[0].click({ shiftKey: true });
  l1Nodes[1].click({ shiftKey: true });
  await h.flush();

  const synthBtn = h.byId.get('graph-synth-btn');
  assert.ok(synthBtn);
  assert.equal(h.byId.get('graph-synth-bar').hidden, false);
  synthBtn.click();
  await h.flush();
  assert.equal(openBodies.length, 1);
  assert.equal(openBodies[0].target, 'transmute');
  assert.equal(openBodies[0].items.length, 2);
  assert.equal(openBodies[0].items[0].id, 'trunkA');
  assert.equal(openBodies[0].items[1].id, 'forkB');

  // 3. Global '1' key preserves view-switching monotony (switches to Sessions); '3' returns to Timeline; '[' zooms out to L0!
  h.doc.dispatchEvent({ type: 'keydown', key: '1', code: 'Digit1' });
  await h.flush();
  assert.equal(h.byId.get('view-graph').hidden, true);
  h.doc.dispatchEvent({ type: 'keydown', key: '3', code: 'Digit3' });
  await h.flush();
  assert.equal(h.byId.get('view-graph').hidden, false);

  h.doc.dispatchEvent({ type: 'keydown', key: '[', code: 'BracketLeft' });
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l0'));
  const l0Cluster = svg.querySelector('.svg-cluster-group');
  assert.ok(l0Cluster);
  l0Cluster.click();
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l1'));
  assert.ok(graphRequests[graphRequests.length - 1].includes('focus_lane=repo%3Adeja-vu'));

  // 4. Non-ctrl wheel on #swimlane-svg must NOT hijack native scrolling; Ctrl+wheel steps zoom!
  const plainWheel = { type: 'wheel', deltaY: 120, ctrlKey: false };
  svg.dispatchEvent(plainWheel);
  assert.notEqual(plainWheel.defaultPrevented, true);

  // Double-click trunkA at L1 -> drills into L2 Turn & Compaction DAG!
  const trunkNodeEl = svg.querySelectorAll('.svg-node-group')[0];
  trunkNodeEl.dispatchEvent({ type: 'dblclick' });
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l2'));
  assert.ok(graphRequests[graphRequests.length - 1].includes('focus_id=trunkA'));

  // 5. L2 renders T1, Compaction c:1, T2 + right-branching fork pill + 1-click agy @T2 ↗!
  const turnCapsules = svg.querySelectorAll('.svg-turn-capsule');
  assert.equal(turnCapsules.length, 3);
  const forkPills = svg.querySelectorAll('.svg-turn-fork-child');
  assert.equal(forkPills.length, 1);

  // Clicking T2 syncs right-hand Reader to Turn 2 (raw turn_index 3), and Reader turn header also exposes agy @T2 ↗!
  turnCapsules[2].click();
  await h.flush();
  assert.equal(h.byId.get('turn-reader').hidden, false);
  const readerTurn3 = h.byId.get('reader-turn-3');
  assert.ok(readerTurn3);
  const readerForkBtn = readerTurn3.querySelector('.turn-fork-btn');
  assert.ok(readerForkBtn);
  assert.ok(readerForkBtn.textContent.includes('@T2'));

  // Trigger agy @T2 ↗ directly from L2 turn capsule!
  const svgTurnForkBtns = svg.querySelectorAll('.svg-turn-fork-btn');
  assert.ok(svgTurnForkBtns.length >= 2);
  svgTurnForkBtns[svgTurnForkBtns.length - 1].click();
  await h.flush();
  const lastOpen = openBodies[openBodies.length - 1];
  assert.equal(lastOpen.target, 'transmute');
  assert.equal(lastOpen.id, 'trunkA');
  assert.equal(lastOpen.at_turn, 2);

  // Trigger agy @T2 ↗ from Reader turn header too, and Shift+Click L2 turn T2 into synthesis tray!
  readerForkBtn.click();
  await h.flush();
  assert.equal(openBodies[openBodies.length - 1].at_turn, 2);

  h.byId.get('graph-synth-clear').click();
  await h.flush();
  assert.equal(h.byId.get('graph-synth-bar').hidden, true);
  turnCapsules[0].click({ shiftKey: true });
  turnCapsules[2].click({ shiftKey: true });
  await h.flush();
  h.byId.get('graph-synth-btn').click();
  await h.flush();
  const turnSynthBody = openBodies[openBodies.length - 1];
  assert.equal(turnSynthBody.target, 'transmute');
  assert.deepEqual(turnSynthBody.items, [
    { harness: 'claude', id: 'trunkA', at_turn: 1 },
    { harness: 'claude', id: 'trunkA', at_turn: 2 },
  ]);

  // 6. Close reader with Esc, then Ctrl+wheel out L2 -> L1, then breadcrumb Domains -> L0, then history.back() -> L1!
  h.doc.dispatchEvent({ type: 'keydown', key: 'Escape', code: 'Escape' });
  await h.flush();
  assert.equal(h.byId.get('turn-reader').hidden, true);

  const ctrlOutWheel = { type: 'wheel', deltaY: 120, ctrlKey: true };
  svg.dispatchEvent(ctrlOutWheel);
  assert.equal(ctrlOutWheel.defaultPrevented, true);
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l1'));

  const crumbs = h.byId.get('graph-breadcrumbs').querySelectorAll('.graph-crumb-btn');
  assert.ok(crumbs.length >= 2);
  crumbs[0].click();
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l0'));

  h.win.history.back();
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l1'));

  // 7. From Sessions tab Reader, clicking "Turns ↘" (#reader-zoom-l2-btn) switches to Timeline L2!
  h.byId.get('tab-btn-episodes').click();
  await h.flush();
  h.win.scrollY = 480;
  h.byId.get('episodes-stream').children[0].click();
  await h.flush();
  h.byId.get('reader-zoom-l2-btn').click();
  await h.flush();
  assert.equal(h.byId.get('view-graph').hidden, false);
  assert.equal(h.win.scrollY, 0);
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l2'));
});

test('T23 Fix Round 1: omitempty can_transmute, popstate safety, focus reset, agy @T<k>, L2 x-pin, single-item fresh fork, and help keys', async () => {
  assert.ok(!INDEX_HTML.includes('—'), 'index.html must contain zero em-dashes');
  assert.ok(INDEX_HTML.includes('<kbd>[</kbd>') && INDEX_HTML.includes('<kbd>]</kbd>'), 'help dialog must document [ and ] zoom keys');

  const graphRequests = [];
  const openBodies = [];

  const h = bootHarness(async (url, init) => {
    if (url.startsWith('/api/meta')) {
      return { ok: true, status: 200, json: async () => ({ total_episodes: 3, harnesses: 2, has_source_file_field: true }) };
    }
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total_episodes: 3,
          terms: [],
          facets: {},
          episodes: [
            { id: 'trunkA', short_id: 'trunkA', harness: 'claude', title: 'Trunk A', turn_count: 2, can_transmute: true, has_source_file: true },
            { id: 'agyLocal', short_id: 'agyLocal', harness: 'antigravity', title: 'Local AGY', turn_count: 2, can_transmute: false, has_source_file: true },
            { id: 'impDeny', short_id: 'impDeny', harness: 'claude', title: 'Imported Session', turn_count: 2, shared_from: 'peer', has_source_file: false },
          ],
        }),
      };
    }
    if (url.startsWith('/api/graph')) {
      graphRequests.push(url);
      const u = new URL('http://127.0.0.1:8071' + url);
      const zoom = u.searchParams.get('zoom') || 'l1';
      const focusId = u.searchParams.get('focus_id') || 'trunkA';

      if (zoom === 'l2') {
        if (focusId === 'impDeny') {
          // Simulates Go omitempty when CanTransmute == false (field omitted -> undefined in JS)!
          return {
            ok: true,
            status: 200,
            json: async () => ({
              zoom: 'l2',
              focus_lane: 'repo:deja-vu',
              focus_harness: 'claude',
              focus_id: 'impDeny',
              focus_short_id: 'impDeny',
              focus_title: 'Imported Session',
              total_turns: 1,
              breadcrumbs: [{ zoom: 'l0', label: 'Domains' }, { zoom: 'l1', label: 'deja-vu' }, { zoom: 'l2', label: 'impDeny' }],
              lanes: [{ id: 'repo:deja-vu', label: 'Imported Session', count: 1, bins: new Array(24).fill(0) }],
              turns: [{ turn: 1, node_id: 't:1', kind: 'turn', user_text: 'Imported prompt', assist_text: 'Imported reply' }],
            }),
          };
        }
        return {
          ok: true,
          status: 200,
          json: async () => ({
            zoom: 'l2',
            focus_lane: 'repo:deja-vu',
            focus_harness: focusId === 'agyLocal' ? 'antigravity' : 'claude',
            focus_id: focusId,
            focus_short_id: focusId,
            focus_title: focusId,
            can_transmute: true,
            total_turns: 2,
            breadcrumbs: [{ zoom: 'l0', label: 'Domains' }, { zoom: 'l1', label: 'deja-vu' }, { zoom: 'l2', label: focusId }],
            lanes: [{ id: 'repo:deja-vu', label: focusId, count: 2, bins: new Array(24).fill(0) }],
            turns: [
              { turn: 1, node_id: 't:1', kind: 'turn', user_text: 'First prompt', assist_text: 'First answer' },
              { turn: 2, node_id: 't:2', kind: 'turn', user_text: 'Second prompt', assist_text: 'Second answer' },
            ],
          }),
        };
      }

      return {
        ok: true,
        status: 200,
        json: async () => ({
          zoom: 'l1',
          date_start: '2026-12-08',
          date_end: '2026-12-09',
          lanes: [{ id: 'repo:deja-vu', label: 'repo:deja-vu', count: 3, bins: new Array(24).fill(1) }],
          nodes: [
            { id: 'trunkA', short_id: 'trunkA', harness: 'claude', lane: 'repo:deja-vu', title: 'Trunk A', updated: '2026-12-09T08:00:00Z', weight: 50, can_transmute: true },
            { id: 'agyLocal', short_id: 'agyLocal', harness: 'antigravity', lane: 'repo:deja-vu', title: 'Local AGY', updated: '2026-12-09T09:00:00Z', weight: 50, can_transmute: true },
            // can_transmute omitted (omitempty false) on imported/note node:
            { id: 'impDeny', short_id: 'impDeny', harness: 'claude', lane: 'repo:deja-vu', title: 'Imported Session', updated: '2026-12-09T10:00:00Z', weight: 30 },
          ],
          edges: [],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      const u = new URL('http://127.0.0.1:8071' + url);
      const id = u.searchParams.get('id') || 'trunkA';
      if (id === 'agyLocal') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            id: 'agyLocal',
            short_id: 'agyLocal',
            harness: 'antigravity',
            project: '/home/dev/Projects/deja-vu',
            title: 'Local AGY',
            can_transmute: false,
            is_note: false,
            messages: [
              { turn_index: 0, role: 'user', text: 'Local agy turn 1', is_work: false, is_match: false, highlights: [] },
              { turn_index: 1, role: 'assistant', text: 'Reply 1', is_work: false, is_match: false, highlights: [] },
            ],
          }),
        };
      }
      if (id === 'impDeny') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            id: 'impDeny',
            short_id: 'impDeny',
            harness: 'antigravity',
            project: 'imported:peer/repo',
            shared_from: 'peer',
            title: 'Imported AGY',
            can_transmute: false,
            is_note: false,
            messages: [
              { turn_index: 0, role: 'user', text: 'Imported turn 1', is_work: false, is_match: false, highlights: [] },
            ],
          }),
        };
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id: 'trunkA',
          short_id: 'trunkA',
          harness: 'claude',
          title: 'Trunk A',
          can_transmute: true,
          messages: [
            { turn_index: 0, role: 'user', text: 'Turn 1', is_work: false, is_match: false, highlights: [] },
            { turn_index: 1, role: 'assistant', text: 'Ans 1', is_work: false, is_match: false, highlights: [] },
          ],
        }),
      };
    }
    if (url.startsWith('/api/open')) {
      openBodies.push(JSON.parse(init.body));
      return { ok: true, status: 200, json: async () => ({ ok: true, action: 'transmuted', label: 'forked in agy' }) };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  }, { initialURL: '/?view=graph' });

  await h.flush();
  const svg = h.byId.get('swimlane-svg');

  // Finding #4 (L1 & L2): node with omitted can_transmute (undefined) rejects Shift+Click & x pinning, and L2 renders 0 fork buttons!
  const l1Nodes = svg.querySelectorAll('.svg-node-group');
  assert.equal(l1Nodes.length, 3);
  const impNode = l1Nodes[2];
  impNode.click({ shiftKey: true });
  impNode.dispatchEvent({ type: 'mouseenter', clientX: 50, clientY: 50 });
  h.doc.dispatchEvent({ type: 'keydown', key: 'x', code: 'KeyX' });
  await h.flush();
  assert.equal(h.byId.get('graph-synth-bar').hidden, true);

  impNode.dispatchEvent({ type: 'dblclick' });
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('focus_id=impDeny'));
  assert.equal(svg.querySelectorAll('.svg-turn-fork-btn').length, 0);
  const impCapsules = svg.querySelectorAll('.svg-turn-capsule');
  assert.equal(impCapsules.length, 1);
  impCapsules[0].click({ shiftKey: true });
  impCapsules[0].focus();
  h.doc.dispatchEvent({ type: 'keydown', key: 'x', code: 'KeyX' });
  await h.flush();
  assert.equal(h.byId.get('graph-synth-bar').hidden, true);

  // Finding #8b: Imported antigravity session in Reader renders 0 .turn-fork-btn, whereas local antigravity session renders .turn-fork-btn!
  impCapsules[0].click();
  await h.flush();
  assert.equal(h.byId.get('reader-turns').querySelectorAll('.turn-fork-btn').length, 0);

  // Finding #8a: Zoom out L2 -> L1 via '[' clears stale graphFocusId; clicking local antigravity session at L1 opens Reader, and ']' drills into agyLocal (NOT impDeny)!
  h.byId.get('reader-close').click();
  await h.flush();
  h.doc.dispatchEvent({ type: 'keydown', key: '[', code: 'BracketLeft' });
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l1'));

  const refreshedL1Nodes = svg.querySelectorAll('.svg-node-group');
  refreshedL1Nodes[1].click(); // open agyLocal in Reader at L1
  await h.flush();
  assert.equal(h.byId.get('reader-transmute-btn').hidden, true); // whole-session agy->agy hidden
  assert.equal(h.byId.get('reader-turns').querySelectorAll('.turn-fork-btn').length, 1); // @T1 fork button shown!

  // Pressing ']' at L1 drills into agyLocal (the active Reader session), NOT stale impDeny!
  h.doc.dispatchEvent({ type: 'keydown', key: ']', code: 'BracketRight' });
  await h.flush();
  assert.ok(graphRequests[graphRequests.length - 1].includes('zoom=l2'));
  assert.ok(graphRequests[graphRequests.length - 1].includes('focus_id=agyLocal'));

  // Finding #8c: With Reader open on agyLocal AND view === 'graph' at L2, focusing/hovering Turn 2 capsule and pressing 'x' pins agyLocal@T2 (at_turn: 2), NOT whole reader session!
  const agyCapsules = svg.querySelectorAll('.svg-turn-capsule');
  assert.equal(agyCapsules.length, 2);
  agyCapsules[1].focus();
  agyCapsules[1].dispatchEvent({ type: 'mouseenter' });
  h.doc.dispatchEvent({ type: 'keydown', key: 'x', code: 'KeyX' });
  await h.flush();
  assert.equal(h.byId.get('graph-synth-bar').hidden, false);
  assert.ok(h.byId.get('graph-synth-summary').textContent.includes('@T2'));

  // Finding #8d: 1-item whole-session Fork -> agy ↗ passes fresh: true so 1-item antigravity fork succeeds without HTTP 422!
  h.byId.get('graph-synth-clear').click();
  h.byId.get('reader-close').click();
  h.doc.dispatchEvent({ type: 'keydown', key: '[', code: 'BracketLeft' });
  await h.flush();
  const l1Again = svg.querySelectorAll('.svg-node-group');
  l1Again[1].click({ shiftKey: true }); // pin 1 whole-session agyLocal (no at_turn)
  await h.flush();
  h.byId.get('graph-synth-btn').click();
  await h.flush();
  assert.equal(openBodies.length, 1);
  assert.equal(openBodies[0].fresh, true);
  assert.deepEqual(openBodies[0].items, [{ harness: 'antigravity', id: 'agyLocal' }]);

  // Finding #5: popstate when state.view === 'graph' and search query changed must NOT throw TypeError on ev.key!
  h.win.location.search = '?view=graph&q=subtracks';
  h.win.dispatchPopState(null);
  await h.flush();
  await h.flush();
});

test('Post-Review Fixes: capped SpineTurn @T305, duplicate prompt alias, L2 UserSeq ?focus=, authoritative can_fork, and L1 .svg-lane-label click vs Alt+Click', async () => {
  const sessionRequests = [];
  const graphRequests = [];
  const searchRequests = [];
  const openBodies = [];

  const h = bootHarness(async (url, init) => {
    if (url.startsWith('/api/meta')) {
      return { ok: true, status: 200, json: async () => ({ total_episodes: 3, harnesses: 2, has_source_file_field: true }) };
    }
    if (url.startsWith('/api/search')) {
      searchRequests.push(url);
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total_episodes: 3,
          terms: [],
          facets: {},
          episodes: [
            { id: 'mara305', short_id: 'mara305', harness: 'claude', title: 'Marathon 305', can_transmute: true, can_fork: true, has_source_file: true },
            { id: 'dupAlias', short_id: 'dupAlias', harness: 'claude', title: 'Dup Prompt', can_transmute: true, can_fork: true, has_source_file: true },
            { id: 'srvNoFork', short_id: 'srvNoFork', harness: 'claude', title: 'Server Denied Fork', can_transmute: false, can_fork: false, has_source_file: false },
          ],
        }),
      };
    }
    if (url.startsWith('/api/graph')) {
      graphRequests.push(url);
      const u = new URL('http://127.0.0.1:8071' + url);
      const zoom = u.searchParams.get('zoom') || 'l1';
      const focusLane = u.searchParams.get('focus_lane') || '';
      if (zoom === 'l2') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            zoom: 'l2',
            focus_lane: 'repo:deja-vu',
            focus_harness: 'claude',
            focus_id: 'mara305',
            focus_short_id: 'mara305',
            focus_title: 'Marathon 305',
            can_transmute: true,
            total_turns: 305,
            breadcrumbs: [{ zoom: 'l0', label: 'Domains' }, { zoom: 'l1', label: 'deja-vu' }, { zoom: 'l2', label: 'mara305' }],
            lanes: [{ id: 'repo:deja-vu', label: 'Marathon 305', count: 305, bins: new Array(24).fill(1) }],
            turns: [
              { turn: 1, node_id: 't:1', kind: 'turn', user_text: 'Opening turn', assist_text: 'Opening reply' },
              { turn: 150, user_seq: 298, node_id: 't:150', kind: 'turn', user_text: 'Middle turn 150', assist_text: 'Middle reply 150' },
              { turn: 305, user_seq: 608, node_id: 't:305', kind: 'turn', user_text: 'Final turn 305', assist_text: 'Final reply 305' },
            ],
          }),
        };
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({
          zoom: 'l1',
          focus_lane: focusLane,
          date_start: '2026-12-08',
          date_end: '2026-12-09',
          lanes: [{ id: 'repo:deja-vu', label: 'repo:deja-vu', count: 3, bins: new Array(24).fill(1) }],
          nodes: [
            { id: 'mara305', short_id: 'mara305', harness: 'claude', lane: 'repo:deja-vu', title: 'Marathon 305', updated: '2026-12-09T09:00:00Z', weight: 80, can_transmute: true },
          ],
          edges: [],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      sessionRequests.push(url);
      const u = new URL('http://127.0.0.1:8071' + url);
      const id = u.searchParams.get('id') || 'mara305';
      const focus = u.searchParams.get('focus');
      if (id === 'dupAlias') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            id: 'dupAlias',
            short_id: 'dupAlias',
            harness: 'claude',
            title: 'Dup Prompt',
            can_transmute: true,
            can_fork: true,
            messages: [
              { turn_index: 0, spine_turn: 1, role: 'user', text: 'Retry identical prompt', is_work: false, is_match: false, highlights: [] },
              { turn_index: 1, spine_turn: 2, role: 'user', text: 'Retry identical prompt', is_work: false, is_match: false, highlights: [] },
              { turn_index: 2, role: 'assistant', text: 'Answered on turn 2', is_work: false, is_match: false, highlights: [] },
            ],
          }),
        };
      }
      if (id === 'srvNoFork') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            id: 'srvNoFork',
            short_id: 'srvNoFork',
            harness: 'claude',
            project: '/home/dev/Projects/deja-vu',
            title: 'Server Denied Fork',
            can_transmute: false,
            can_fork: false,
            messages: [
              { turn_index: 0, spine_turn: 1, role: 'user', text: 'No fork allowed', is_work: false, is_match: false, highlights: [] },
            ],
          }),
        };
      }
      const msgs = [
        { turn_index: 0, spine_turn: 1, role: 'user', text: 'Opening turn', is_work: false, is_match: false, highlights: [] },
        { turn_index: 1, role: 'assistant', text: 'Opening reply', is_work: false, is_match: false, highlights: [] },
      ];
      if (focus === '298') {
        msgs.push(
          { turn_index: 298, spine_turn: 150, role: 'user', text: 'Middle turn 150', is_work: false, is_match: false, highlights: [] },
          { turn_index: 299, role: 'assistant', text: 'Middle reply 150', is_work: false, is_match: false, highlights: [] }
        );
      }
      msgs.push(
        { turn_index: 608, spine_turn: 305, role: 'user', text: 'Final turn 305', is_work: false, is_match: false, highlights: [] },
        { turn_index: 609, role: 'assistant', text: 'Final reply 305', is_work: false, is_match: false, highlights: [] }
      );
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id: 'mara305',
          short_id: 'mara305',
          harness: 'claude',
          title: 'Marathon 305',
          can_transmute: true,
          can_fork: true,
          messages_total: 610,
          messages_capped: true,
          messages: msgs,
        }),
      };
    }
    if (url.startsWith('/api/open')) {
      openBodies.push(JSON.parse(init.body));
      return { ok: true, status: 200, json: async () => ({ ok: true, action: 'transmuted', label: 'forked in agy' }) };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  }, { initialURL: '/?view=graph' });

  await h.flush();
  const svg = h.byId.get('swimlane-svg');

  // 1. L1 .svg-lane-label Alt+Click toggles focus_lane inside L1, whereas plain click switches to Sessions with +repo:deja-vu!
  const laneLbl = svg.querySelector('.svg-lane-label');
  assert.ok(laneLbl);
  laneLbl.click({ altKey: true });
  await h.flush();
  assert.equal(h.byId.get('view-graph').hidden, false);
  assert.ok(graphRequests[graphRequests.length - 1].includes('focus_lane=repo%3Adeja-vu'));

  const laneLblFocused = svg.querySelector('.svg-lane-label');
  laneLblFocused.click();
  await h.flush();
  assert.equal(h.byId.get('view-graph').hidden, true);
  assert.ok(searchRequests[searchRequests.length - 1].includes('%2Brepo%3Adeja-vu') || searchRequests[searchRequests.length - 1].includes('repo%3Adeja-vu'));

  // 2. Open capped marathon mara305 in Reader -> omitted middle turns must NOT shift Turn 305 label down to @T2!
  const cards = h.byId.get('episodes-stream').children;
  cards[0].click();
  await h.flush();
  const turn608 = h.byId.get('reader-turn-608');
  assert.ok(turn608);
  const fork305Btn = turn608.querySelector('.turn-fork-btn');
  assert.ok(fork305Btn);
  assert.ok(fork305Btn.textContent.includes('@T305'), `expected @T305, got ${fork305Btn.textContent}`);
  fork305Btn.click();
  await h.flush();
  assert.equal(openBodies[openBodies.length - 1].at_turn, 305);

  // 3. Duplicate consecutive user prompts aliased by prepareReaderMessages must bind to final turn @T2 (not @T1)!
  cards[1].click();
  await h.flush();
  const dupTurn0 = h.byId.get('reader-turn-0');
  assert.ok(dupTurn0);
  const dupForkBtn = dupTurn0.querySelector('.turn-fork-btn');
  assert.ok(dupForkBtn);
  assert.ok(dupForkBtn.textContent.includes('@T2'), `expected aliased turn to bind @T2, got ${dupForkBtn.textContent}`);

  // 4. Server-authoritative can_fork: false suppresses .turn-fork-btn even on local project path!
  cards[2].click();
  await h.flush();
  assert.equal(h.byId.get('reader-turns').querySelectorAll('.turn-fork-btn').length, 0);

  // 5. L2 capsule click passes ?focus=298 (tn.user_seq) so omitted middle turn 150 loads and renders @T150!
  cards[0].click();
  await h.flush();
  h.byId.get('reader-zoom-l2-btn').click();
  await h.flush();
  const capsules = svg.querySelectorAll('.svg-turn-capsule');
  assert.equal(capsules.length, 3);
  capsules[1].click();
  await h.flush();
  assert.ok(sessionRequests[sessionRequests.length - 1].includes('focus=298'), `expected focus=298 in ${sessionRequests[sessionRequests.length - 1]}`);
  const turn298 = h.byId.get('reader-turn-298');
  assert.ok(turn298);
  assert.ok(turn298.querySelector('.turn-fork-btn').textContent.includes('@T150'));
});

test('Drive in T3: /api/t3/projects hydration, .crv umbrella default, reader project override, turn fork, and basket synthesize', async () => {
  const openBodies = [];
  const h = bootHarness(async (url, init) => {
    if (url.startsWith('/api/meta')) {
      return { ok: true, status: 200, json: async () => ({ harness_colors: {}, topics_available: [] }) };
    }
    if (url.startsWith('/api/t3/projects')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          available: true,
          environment_id: 'env-t3-1',
          default_project_id: 'proj-huuh',
          projects: [
            { id: 'proj-huuh', title: 'huuh', workspace_root: '/home/dev', is_umbrella: true },
            { id: 'proj-deja', title: 'deja-vu', workspace_root: '/home/dev/Projects/deja-vu' },
            { id: 'proj-scratch', title: 'No project', workspace_root: '/home/dev/.t3/scratch', is_scratch: true },
          ],
        }),
      };
    }
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 2,
          facets: {},
          episodes: [
            {
              id: 'crv01',
              short_id: 'crv01',
              harness: 'ai-mode',
              project: '',
              title: 'Void Linux musl research',
              can_transmute: true,
              can_fork: true,
              source_kind: 'crv',
              snippets: [],
            },
            {
              id: 'code01',
              short_id: 'code01',
              harness: 'claude',
              project: '/home/dev/Projects/deja-vu',
              title: 'Fix transmute T3 launcher',
              can_transmute: true,
              can_fork: true,
              snippets: [],
            },
          ],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      const id = new URL('http://localhost' + url).searchParams.get('id');
      const isCrv = id === 'crv01';
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id,
          short_id: id,
          harness: isCrv ? 'ai-mode' : 'claude',
          project: isCrv ? '' : '/home/dev/Projects/deja-vu',
          title: isCrv ? 'Void Linux musl research' : 'Fix transmute T3 launcher',
          can_transmute: true,
          can_fork: true,
          messages: [
            { turn_index: 0, spine_turn: 1, role: 'user', text: 'First turn prompt', is_work: false, is_match: false, highlights: [] },
            { turn_index: 1, role: 'assistant', text: 'First turn reply', is_work: false, is_match: false, highlights: [] },
          ],
        }),
      };
    }
    if (url.startsWith('/api/open')) {
      openBodies.push(JSON.parse(init.body));
      return {
        ok: true,
        status: 200,
        json: async () => ({
          ok: true,
          action: 'transmuted',
          target: 't3',
          label: 'started in T3 (huuh)',
          thread_id: 'thr-123',
          t3_link: 't3-thread://v2/env-t3-1/thr-123',
        }),
      };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  });

  await h.flush();
  const cards = h.byId.get('episodes-stream').children;
  assert.equal(cards.length, 2);

  // 1. Episode card has T3 ↗ button and auto-selects huuh umbrella for .crv ai-mode.
  const crvT3Btn = cards[0].querySelector('.row-act-t3');
  assert.ok(crvT3Btn, 'expected .row-act-t3 on .crv episode card');
  crvT3Btn.click();
  await h.flush();
  assert.equal(openBodies.length, 1);
  assert.equal(openBodies[0].launcher, 't3');
  assert.equal(openBodies[0].t3_project, 'proj-huuh');

  // 2. Opening coding session in Reader pre-selects deja-vu project and enables T3 @T1 fork.
  cards[1].click();
  await h.flush();
  const projSel = h.byId.get('reader-t3-project');
  const readerT3Btn = h.byId.get('reader-t3-btn');
  assert.equal(projSel.hidden, false);
  assert.equal(readerT3Btn.hidden, false);
  assert.equal(projSel.value, 'proj-deja');

  // Override project to scratch and click T3 ↗ in Reader.
  projSel.value = 'proj-scratch';
  readerT3Btn.click();
  await h.flush();
  assert.equal(openBodies[1].launcher, 't3');
  assert.equal(openBodies[1].t3_project, 'proj-scratch');

  // 3. Per-turn T3 @T1 ↗ button sends at_turn: 1 + launcher: 't3'.
  const turn0 = h.byId.get('reader-turn-0');
  const t3ForkBtn = turn0.querySelector('.turn-fork-t3-btn');
  assert.ok(t3ForkBtn, 'expected .turn-fork-t3-btn on turn 0');
  t3ForkBtn.click();
  await h.flush();
  assert.equal(openBodies[2].launcher, 't3');
  assert.equal(openBodies[2].at_turn, 1);
  assert.equal(openBodies[2].t3_project, 'proj-scratch');
});

test('Phase-Boundary Split UI: Split -> Fresh T3 gated on turns >= 12, preview dialog fetches /api/transmute/preview and launches mode=split', async () => {
  const previewURLs = [];
  const openBodies = [];
  const h = bootHarness(async (url, init) => {
    if (url.startsWith('/api/meta')) {
      return { ok: true, status: 200, json: async () => ({ harness_colors: {}, topics_available: [] }) };
    }
    if (url.startsWith('/api/t3/projects')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          available: true,
          environment_id: 'env-t3-1',
          default_project_id: 'proj-huuh',
          projects: [
            { id: 'proj-huuh', title: 'huuh', is_umbrella: true },
            { id: 'proj-deja', title: 'deja-vu' },
          ],
        }),
      };
    }
    if (url.startsWith('/api/search')) {
      return {
        ok: true,
        status: 200,
        json: async () => ({
          total: 2,
          facets: {},
          episodes: [
            {
              id: 'short05',
              short_id: 'short05',
              harness: 'claude',
              project: 'deja-vu',
              title: 'Short 5-turn chat',
              total_turns: 5,
              can_transmute: true,
              snippets: [],
            },
            {
              id: 'long30',
              short_id: 'long30',
              harness: 'claude',
              project: 'deja-vu',
              title: 'Long 30-turn multi-phase session',
              total_turns: 30,
              can_transmute: true,
              snippets: [],
            },
          ],
        }),
      };
    }
    if (url.startsWith('/api/session')) {
      const id = new URL('http://localhost' + url).searchParams.get('id');
      const isLong = id === 'long30';
      return {
        ok: true,
        status: 200,
        json: async () => ({
          id,
          short_id: id,
          harness: 'claude',
          project: 'deja-vu',
          title: isLong ? 'Long 30-turn multi-phase session' : 'Short 5-turn chat',
          total_turns: isLong ? 30 : 5,
          can_transmute: true,
          messages: [
            { turn_index: 0, spine_turn: isLong ? 30 : 5, role: 'user', text: 'Latest turn', is_work: false, is_match: false, highlights: [] },
          ],
        }),
      };
    }
    if (url.startsWith('/api/transmute/preview')) {
      previewURLs.push(url);
      return {
        ok: true,
        status: 200,
        json: async () => ({
          ok: true,
          harness: 'claude',
          id: 'long30',
          short_id: 'long30',
          mode: 'split',
          to: 't3',
          total_turns: 30,
          bytes: 512,
          default_project_id: 'proj-deja',
          seed: '## Verified Invariants & Landed Commits\n- commit 906b16e6\n\n## User Anti-Criteria & Taste\n- [T1] Keep it simple\n\n## Current Phase Goal\n- Ship split\n\n## Open Loops\n- Verify live',
        }),
      };
    }
    if (url.startsWith('/api/open')) {
      openBodies.push(JSON.parse(init.body));
      return {
        ok: true,
        status: 200,
        json: async () => ({
          ok: true,
          action: 'transmuted',
          target: 't3',
          label: 'started in T3 (deja-vu)',
          thread_id: 'thr-split-99',
          t3_link: 't3-thread://v2/env-t3-1/thr-split-99',
        }),
      };
    }
    return { ok: true, status: 200, json: async () => ({}) };
  });

  await h.flush();
  const cards = h.byId.get('episodes-stream').children;
  assert.equal(cards.length, 2);

  // Short session (< 12 turns) has NO Split button; long session (>= 12 turns) HAS Split ↗ button.
  assert.equal(cards[0].querySelector('.row-act-split'), null);
  const longSplitBtn = cards[1].querySelector('.row-act-split');
  assert.ok(longSplitBtn, 'expected .row-act-split on 30-turn card');

  // Card Ref button copies clean [Deja: "<title>"; id=<harness>:<id>] tag with 0 /api/open calls.
  const cardRefBtn = cards[1].querySelector('.row-act-ref');
  assert.ok(cardRefBtn, 'expected .row-act-ref on card');
  cardRefBtn.click();
  await h.flush();
  assert.equal(openBodies.length, 0);
  assert.equal(h.clipboardWrites[h.clipboardWrites.length - 1].text, '[Deja: "Long 30-turn multi-phase session"; id=claude:long30]');

  // Open long session in Reader -> #reader-split-t3-btn and #reader-ref-btn work cleanly.
  cards[1].click();
  await h.flush();
  assert.equal(h.byId.get('reader-split-t3-btn').hidden, false);
  h.byId.get('reader-ref-btn').click();
  await h.flush();
  assert.equal(h.clipboardWrites[h.clipboardWrites.length - 1].text, '[Deja: "Long 30-turn multi-phase session"; id=claude:long30]');

  // Click #reader-split-t3-btn -> opens preview dialog and fetches /api/transmute/preview?mode=split&to=t3.
  h.byId.get('reader-split-t3-btn').click();
  await h.flush();
  assert.equal(previewURLs.length, 1);
  assert.ok(previewURLs[0].includes('mode=split') && previewURLs[0].includes('to=t3'));
  assert.ok(h.byId.get('split-seed-preview').textContent.includes('## User Anti-Criteria & Taste'));
  assert.equal(h.byId.get('split-preview-dialog').open, true);

  // Escape closes ONLY #split-preview-dialog without closing the underlying Reader.
  let escPrevented = false;
  h.doc.dispatchEvent({ type: 'keydown', key: 'Escape', code: 'Escape', target: h.byId.get('split-seed-preview'), preventDefault: () => { escPrevented = true; } });
  await h.flush();
  assert.equal(escPrevented, true);
  assert.equal(h.byId.get('split-preview-dialog').open, false);
  assert.equal(h.byId.get('turn-reader').hidden, false);

  // Reopen, set optional goal override, and click Launch Fresh T3 ↗.
  h.byId.get('reader-split-t3-btn').click();
  await h.flush();
  h.byId.get('split-goal-input').value = 'Focus on phase 2';
  h.byId.get('split-launch-t3-btn').click();
  await h.flush();
  assert.equal(openBodies.length, 1);
  assert.equal(openBodies[0].target, 'transmute');
  assert.equal(openBodies[0].launcher, 't3');
  assert.equal(openBodies[0].mode, 'split');
  assert.equal(openBodies[0].t3_project, 'proj-deja');
  assert.equal(openBodies[0].goal, 'Focus on phase 2');
  assert.equal(h.byId.get('split-preview-dialog').open, false);
});
