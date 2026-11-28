(function () {
  'use strict';

  const SVG_NS = 'http://www.w3.org/2000/svg';
  const SPARKLINE_BINS = 44;
  const SEARCH_DEBOUNCE_MS = 30;
  const PAGE_LIMIT = 30;
  const FACET_ORDER = ['repo', 'host', 'harness', 'lang', 'kind'];
  const FACET_TOP_DEFAULT = 7;
  const TOOL_CLIP_LINES = 12;

  const MONTHS_SHORT = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

  const FALLBACK_HARNESS_COLORS = {
    claude: '#ff8700',
    codex: '#5fd75f',
    cursor: '#5fd7d7',
    opencode: '#5fafff',
    gemini: '#d75fd7',
    'gemini-web': '#d75fd7',
    'ai-mode': '#5fafff',
    carve: '#afafff',
    aider: '#d7af00',
    antigravity: '#87afff',
    copilot: '#afafff',
    deepseek: '#5fd7d7',
    pi: '#afd75f',
  };

  const NOISE_CMD_VERBS = new Set([
    'cd', 'ls', 'll', 'la', 'pwd', 'echo', 'printf', 'cat', 'head', 'tail',
    'wc', 'true', 'false', 'clear', 'which', 'type', 'stat', 'file',
    'basename', 'dirname', 'realpath', 'env', 'export', 'set', 'sleep',
    'mkdir', 'rm', 'cp', 'mv', 'test', '[',
  ]);

  const state = {
    q: '',
    sort: 'relevance',
    includeSpawned: false,
    view: 'episodes',
    graphDays: 90,
    noteState: 'all',
    topicKind: 'all',
    topicSort: 'activity',
    facetsCollapsed: false,
    facetsOverlay: false,
    facetExpanded: {},
    offset: 0,
    total: 0,
    totalUncollapsed: 0,
    elapsedMs: 0,
    terms: [],
    activeFacets: [],
    since: '',
    facets: {},
    topic: null,
    topicModeBySlug: {},
    episodes: [],
    selectedIndex: -1,
    meta: {
      harness_colors: {},
      topics_available: [],
      topics_rail: [],
    },
    topicsData: null,
    topicsCacheKey: '',
    selectedTopicIndex: -1,
    graphData: null,
    notesData: null,
    reader: {
      open: false,
      harness: '',
      id: '',
      session: null,
      allMatchedTurns: [],
      dialogueMatchedTurns: [],
      matchedTurns: [],
      matchCursor: -1,
      foldWork: true,
      expandedWorkGroups: new Set(),
      lineageExpanded: false,
    },
  };

  const sparkMetaBySvg = new WeakMap();
  const workGroupControllers = new Map();
  const inFlightOpenKeys = new Set();

  let searchTimer = null;
  let searchAbort = null;
  let readerAbort = null;
  let topicsAbort = null;
  let graphAbort = null;
  let notesAbort = null;
  let toastTimer = null;
  let readerOpenStatusTimer = null;
  let searchSeq = 0;
  let readerSeq = 0;
  let topicsSeq = 0;
  let activeScrubLine = null;
  let kbLockOriginX = null;
  let kbLockOriginY = null;

  /* ── Safe DOM & Validation Primitives (Zero HTML Sinks) ── */

  function clear(node) {
    if (!node) return;
    node.replaceChildren();
  }

  function safeHexColor(raw) {
    if (typeof raw !== 'string') return '';
    const trimmed = raw.trim();
    return /^#[0-9a-fA-F]{3,8}$/.test(trimmed) ? trimmed : '';
  }

  function harnessColor(harness, explicitColor) {
    const direct = safeHexColor(explicitColor);
    if (direct) return direct;
    const key = String(harness || '').toLowerCase();
    const fromMeta = safeHexColor(state.meta && state.meta.harness_colors && state.meta.harness_colors[key]);
    if (fromMeta) return fromMeta;
    return FALLBACK_HARNESS_COLORS[key] || '#8787af';
  }

  function safeExternalURL(raw) {
    if (typeof raw !== 'string' || !raw.trim()) return '';
    try {
      const parsed = new URL(raw.trim());
      if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
        return parsed.href;
      }
    } catch (_err) {
      return '';
    }
    return '';
  }

  const SAFE_RESUME_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

  function safeResumeCommand(item) {
    if (!item) return '';
    const explicit = String(item.resume_cmd || '').trim();
    if (explicit) return explicit;
    const candidate = String(item.short_id || item.id || '').trim();
    if (candidate && SAFE_RESUME_ID_RE.test(candidate)) {
      return `deja show ${candidate}`;
    }
    return '';
  }

  function el(tag, props, ...children) {
    const node = document.createElement(tag);
    if (props) {
      for (const [k, v] of Object.entries(props)) {
        if (v === undefined || v === null || v === false) continue;
        if (k === 'className') {
          node.className = String(v);
        } else if (k === 'hidden') {
          node.hidden = Boolean(v);
        } else if (k === 'disabled') {
          node.disabled = Boolean(v);
        } else if (k === 'dataset' && typeof v === 'object') {
          for (const [dk, dv] of Object.entries(v)) {
            if (dv !== undefined && dv !== null) {
              node.dataset[dk] = String(dv);
            }
          }
        } else if (k === 'hc') {
          const safe = safeHexColor(v);
          if (safe) node.style.setProperty('--hc', safe);
        } else if (k.startsWith('on') && typeof v === 'function') {
          node.addEventListener(k.slice(2).toLowerCase(), v);
        } else if (k === 'href') {
          const safeHref = typeof v === 'string' && v.startsWith('/') && !v.startsWith('//')
            ? v
            : safeExternalURL(String(v));
          if (safeHref) node.setAttribute('href', safeHref);
        } else {
          node.setAttribute(k, v === true ? '' : String(v));
        }
      }
    }
    appendChildren(node, children);
    return node;
  }

  function svgEl(tag, attrs, ...children) {
    const node = document.createElementNS(SVG_NS, tag);
    if (attrs) {
      for (const [k, v] of Object.entries(attrs)) {
        if (v === undefined || v === null || v === false) continue;
        if (k === 'hc') {
          const safe = safeHexColor(v);
          if (safe) node.style.setProperty('--hc', safe);
        } else if (k.startsWith('on') && typeof v === 'function') {
          node.addEventListener(k.slice(2).toLowerCase(), v);
        } else {
          node.setAttribute(k, String(v));
        }
      }
    }
    appendChildren(node, children);
    return node;
  }

  function appendChildren(parent, children) {
    for (const child of children) {
      if (child === undefined || child === null || child === false) continue;
      if (Array.isArray(child)) {
        appendChildren(parent, child);
      } else if (child instanceof Node) {
        parent.appendChild(child);
      } else {
        parent.appendChild(document.createTextNode(String(child)));
      }
    }
  }

  function fmtNum(n) {
    return Number(n || 0).toLocaleString('en-US');
  }

  function fmtTime(raw) {
    const s = String(raw || '').trim();
    if (!s) return '';
    const m = /^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2})/.exec(s);
    if (m) return `${m[1]} ${m[2]}`;
    return s;
  }

  function fmtCompactDateMs(ms, includeYear) {
    const d = new Date(ms);
    if (Number.isNaN(d.getTime())) return '';
    const mon = MONTHS_SHORT[d.getUTCMonth()] || '';
    const day = String(d.getUTCDate()).padStart(2, '0');
    if (includeYear) {
      return `${mon} ${day} '${String(d.getUTCFullYear()).slice(-2)}`;
    }
    return `${mon} ${day}`;
  }

  function basename(p) {
    const s = String(p || '');
    const parts = s.split(/[\\/]/).filter(Boolean);
    if (parts.length <= 2) return s;
    return parts.slice(-2).join('/');
  }

  function leafName(p) {
    const s = String(p || '').trim();
    const parts = s.split(/[\\/]/).filter(Boolean);
    return parts.length ? parts[parts.length - 1] : s;
  }

  function shortProject(proj, repoFacet) {
    const raw = String(proj || '').trim();
    if (raw) {
      const parts = raw.split(/[\\/]/).filter(Boolean);
      if (parts.length <= 2) return parts.join('/');
      return parts.slice(-2).join('/');
    }
    if (repoFacet && repoFacet.startsWith('repo:')) {
      return repoFacet.slice(5);
    }
    return '';
  }

  function roleLabel(role, harness) {
    const r = String(role || '').toLowerCase();
    switch (r) {
      case 'user':
        return 'you';
      case 'assistant':
      case 'model':
        return harness || 'agent';
      case 'thoughts':
      case 'thinking':
        return 'thinking';
      case 'sources':
        return 'sources';
      case 'command':
        return 'ran';
      case 'tool-output':
      case 'tool':
        return 'output';
      case 'edit':
        return 'edited';
      case 'files':
        return 'files';
      case 'summary':
        return 'summary';
      default:
        return r || 'turn';
    }
  }

  function isDialogueRole(role) {
    const r = String(role || '').toLowerCase();
    return r === 'user' || r === 'assistant' || r === 'model';
  }

  function isFoldableTurnMsg(msg) {
    if (!msg) return false;
    if (msg.is_work) return true;
    const r = String(msg.role || '').toLowerCase();
    return r === 'thoughts' || r === 'thinking' || r === 'sources';
  }

  function cleanAgentLabel(ch) {
    const raw = String((ch && (ch.agent || ch.kind)) || 'subagent').trim();
    const m = /^swarm\s+worker\s*\((.+)\)$/i.exec(raw);
    if (m) return m[1].trim();
    return raw;
  }

  function cleanCommandDisplay(rawCmd) {
    let cmd = String(rawCmd || '').trim();
    if (!cmd) return '';
    const cdPrefix = /^cd\s+(?:"[^"]+"|'[^']+'|\S+)\s*&&\s*(.+)$/.exec(cmd);
    if (cdPrefix) {
      cmd = cdPrefix[1].trim();
    }
    const firstTok = cmd.split(/\s+/)[0] || '';
    const verb = leafName(firstTok).toLowerCase();
    if (!verb || NOISE_CMD_VERBS.has(verb)) return '';
    return cmd.length > 44 ? `${cmd.slice(0, 43).trimEnd()}…` : cmd;
  }

  function normCompareLine(s) {
    return String(s || '')
      .toLowerCase()
      .replace(/ё/g, 'е')
      .replace(/[`*_~[\]()>#-]/g, ' ')
      .replace(/\s+/g, ' ')
      .trim();
  }

  function isDuplicateOfHeadline(candidate, headline) {
    const a = normCompareLine(candidate);
    const b = normCompareLine(headline);
    if (!a || !b) return false;
    if (a === b) return true;
    const prefixLen = Math.min(44, a.length, b.length);
    if (prefixLen >= 18 && a.slice(0, prefixLen) === b.slice(0, prefixLen)) {
      return true;
    }
    return false;
  }

  function isPlainLeftClick(ev) {
    return !ev.metaKey && !ev.ctrlKey && !ev.shiftKey && !ev.altKey && (ev.button === undefined || ev.button === 0);
  }

  /* ── Keyboard-Mouse Harmony (data-kb-nav Lock) ── */

  function engageKeyboardNav() {
    document.documentElement.setAttribute('data-kb-nav', '1');
    kbLockOriginX = null;
    kbLockOriginY = null;
  }

  function handlePointerMoveUnlock(ev) {
    if (document.documentElement.getAttribute('data-kb-nav') !== '1') return;
    const x = Number(ev.clientX);
    const y = Number(ev.clientY);
    if (!Number.isFinite(x) || !Number.isFinite(y)) return;
    if (kbLockOriginX === null || kbLockOriginY === null) {
      kbLockOriginX = x;
      kbLockOriginY = y;
      return;
    }
    if (Math.hypot(x - kbLockOriginX, y - kbLockOriginY) >= 4) {
      document.documentElement.removeAttribute('data-kb-nav');
      kbLockOriginX = null;
      kbLockOriginY = null;
    }
  }

  /* ── UTF-16 Highlighting & Safe Inline Markdown (Zero HTML Sinks) ── */

  function foldSearchJS(s) {
    return String(s || '').toLowerCase().replace(/ё/g, 'е');
  }

  function normalizeSpans(len, rawSpans, fallbackTerms, text) {
    const valid = [];
    if (Array.isArray(rawSpans) && rawSpans.length > 0) {
      for (const pair of rawSpans) {
        if (!Array.isArray(pair) || pair.length < 2) continue;
        const s = Math.max(0, Math.min(len, Number(pair[0]) | 0));
        const e = Math.max(0, Math.min(len, Number(pair[1]) | 0));
        if (e > s) valid.push([s, e]);
      }
    } else if (Array.isArray(fallbackTerms) && fallbackTerms.length > 0 && text) {
      const foldedHay = foldSearchJS(text);
      if (foldedHay.length === text.length) {
        for (const rawTerm of fallbackTerms) {
          const term = foldSearchJS(String(rawTerm || '').trim());
          if (!term) continue;
          let idx = 0;
          let guard = 0;
          while (idx < foldedHay.length && guard < 48) {
            const found = foldedHay.indexOf(term, idx);
            if (found === -1) break;
            valid.push([found, found + term.length]);
            idx = found + Math.max(1, term.length);
            guard++;
          }
        }
      }
    }
    if (!valid.length) return [];
    valid.sort((a, b) => (a[0] !== b[0] ? a[0] - b[0] : b[1] - a[1]));
    const merged = [valid[0].slice()];
    for (let i = 1; i < valid.length; i++) {
      const prev = merged[merged.length - 1];
      const cur = valid[i];
      if (cur[0] <= prev[1]) {
        if (cur[1] > prev[1]) prev[1] = cur[1];
      } else {
        merged.push(cur.slice());
      }
    }
    return merged;
  }

  function hasSpanOverlap(spans, start, end) {
    for (let i = 0; i < spans.length; i++) {
      if (spans[i][1] <= start) continue;
      if (spans[i][0] >= end) break;
      return true;
    }
    return false;
  }

  function appendHighlightedRange(parent, text, start, end, spans) {
    if (end <= start) return;
    if (!spans.length) {
      parent.appendChild(document.createTextNode(text.slice(start, end)));
      return;
    }
    let cursor = start;
    for (let i = 0; i < spans.length; i++) {
      const s = spans[i][0];
      const e = spans[i][1];
      if (e <= cursor) continue;
      if (s >= end) break;
      const hs = Math.max(cursor, s);
      const he = Math.min(end, e);
      if (hs > cursor) {
        parent.appendChild(document.createTextNode(text.slice(cursor, hs)));
      }
      if (he > hs) {
        const mark = document.createElement('mark');
        mark.textContent = text.slice(hs, he);
        parent.appendChild(mark);
      }
      cursor = he;
    }
    if (cursor < end) {
      parent.appendChild(document.createTextNode(text.slice(cursor, end)));
    }
  }

  const INLINE_TOKEN_OUTER_RE = /`([^`\n]+)`|\*\*([^*\n]+)\*\*|\[([^\]\n]+)\]\(([^)\s]+)\)/g;
  const INLINE_TOKEN_INNER_RE = /`([^`\n]+)`|\[([^\]\n]+)\]\(([^)\s]+)\)/g;

  function appendInlineFormattedRange(parent, text, rangeStart, rangeEnd, spans, allowBold) {
    if (rangeEnd <= rangeStart) return;
    const sub = text.slice(rangeStart, rangeEnd);
    const re = new RegExp(allowBold ? INLINE_TOKEN_OUTER_RE.source : INLINE_TOKEN_INNER_RE.source, 'g');

    let cursor = rangeStart;
    let match;
    while ((match = re.exec(sub)) !== null) {
      const mStart = rangeStart + match.index;
      const mEnd = mStart + match[0].length;
      if (mStart > cursor) {
        appendHighlightedRange(parent, text, cursor, mStart, spans);
      }

      const codeBody = match[1];
      const boldBody = allowBold ? match[2] : undefined;
      const linkLabel = allowBold ? match[3] : match[2];
      const linkUrl = allowBold ? match[4] : match[3];

      if (codeBody !== undefined) {
        const codeNode = el('code', { className: 'md-code' });
        appendHighlightedRange(codeNode, text, mStart + 1, mEnd - 1, spans);
        parent.appendChild(codeNode);
      } else if (boldBody !== undefined) {
        const strongNode = el('strong', { className: 'md-strong' });
        appendInlineFormattedRange(strongNode, text, mStart + 2, mEnd - 2, spans, false);
        parent.appendChild(strongNode);
      } else if (linkLabel !== undefined && linkUrl !== undefined) {
        const labelStart = mStart + 1;
        const labelEnd = labelStart + linkLabel.length;
        const urlStart = labelEnd + 2;
        const urlEnd = mEnd - 1;
        const safeHttp = safeExternalURL(linkUrl);

        let wrapper;
        if (safeHttp) {
          wrapper = el('a', {
            className: 'md-link',
            href: safeHttp,
            target: '_blank',
            rel: 'noopener noreferrer',
            onClick: (ev) => ev.stopPropagation(),
          });
        } else if (linkUrl.startsWith('file://') || linkUrl.startsWith('/')) {
          wrapper = el('code', {
            className: 'md-code',
            title: linkUrl.replace(/^file:\/\//, ''),
          });
        } else {
          wrapper = document.createElement('span');
        }
        appendHighlightedRange(wrapper, text, labelStart, labelEnd, spans);
        parent.appendChild(wrapper);

        if (!hasSpanOverlap(spans, labelStart, labelEnd) && hasSpanOverlap(spans, urlStart, urlEnd)) {
          parent.appendChild(document.createTextNode(' ('));
          appendHighlightedRange(parent, text, urlStart, urlEnd, spans);
          parent.appendChild(document.createTextNode(')'));
        }
      }
      cursor = mEnd;
    }

    if (cursor < rangeEnd) {
      appendHighlightedRange(parent, text, cursor, rangeEnd, spans);
    }
  }

  // Offset-preserving inline formatter: renders paired `code`, **bold** (including nested `code`/links),
  // and [label](url) into safe DOM nodes while keeping exact UTF-16 <mark> highlight coordinates.
  function renderFormattedHighlighted(container, rawText, highlights, fallbackTerms) {
    const text = String(rawText ?? '');
    clear(container);
    if (!text) return;

    const spans = normalizeSpans(text.length, highlights, fallbackTerms, text);
    const frag = document.createDocumentFragment();
    appendInlineFormattedRange(frag, text, 0, text.length, spans, true);
    container.appendChild(frag);
  }

  function appendRichInlineNodes(parent, rawText) {
    const text = String(rawText ?? '');
    if (!text) return;
    const tokenRe = /`([^`\n]+)`|\*\*([^*\n]+)\*\*|\[([^\]\n]+)\]\(([^)\s]+)\)/g;
    let cursor = 0;
    let match;
    while ((match = tokenRe.exec(text)) !== null) {
      if (match.index > cursor) {
        parent.appendChild(document.createTextNode(text.slice(cursor, match.index)));
      }
      if (match[1] !== undefined) {
        parent.appendChild(el('code', { className: 'md-code' }, match[1]));
      } else if (match[2] !== undefined) {
        const strongNode = el('strong', { className: 'md-strong' });
        appendRichInlineNodes(strongNode, match[2]);
        parent.appendChild(strongNode);
      } else if (match[3] !== undefined && match[4] !== undefined) {
        const label = match[3];
        const rawUrl = match[4];
        const safeHttp = safeExternalURL(rawUrl);
        if (safeHttp) {
          parent.appendChild(
            el(
              'a',
              {
                className: 'md-link',
                href: safeHttp,
                target: '_blank',
                rel: 'noopener noreferrer',
                onClick: (ev) => ev.stopPropagation(),
              },
              label
            )
          );
        } else if (rawUrl.startsWith('file://') || rawUrl.startsWith('/')) {
          parent.appendChild(
            el('code', { className: 'md-code', title: rawUrl.replace(/^file:\/\//, '') }, leafName(label) || label)
          );
        } else {
          parent.appendChild(document.createTextNode(label));
        }
      }
      cursor = match.index + match[0].length;
    }
    if (cursor < text.length) {
      parent.appendChild(document.createTextNode(text.slice(cursor)));
    }
  }

  function renderRichInline(container, rawText) {
    clear(container);
    const frag = document.createDocumentFragment();
    appendRichInlineNodes(frag, rawText);
    container.appendChild(frag);
  }

  /* ── Booru Query Tokenizer & Facet Toggler ── */

  function tokenizeQuery(q) {
    const tokens = [];
    const re = /([+-]?[a-zA-Z]+:"[^"]*"|[+-]?[a-zA-Z]+:\S+|"[^"]*"|\S+)/g;
    let m;
    while ((m = re.exec(String(q || ''))) !== null) {
      const raw = m[1];
      const fm = /^([+-]?)([a-zA-Z]+):(.*)$/.exec(raw);
      if (fm) {
        const sign = fm[1];
        const ns = fm[2].toLowerCase();
        let val = fm[3];
        if (val.startsWith('"') && val.endsWith('"') && val.length >= 2) {
          val = val.slice(1, -1);
        }
        tokens.push({ raw, isFacet: true, neg: sign === '-', ns, val });
      } else {
        tokens.push({ raw, isFacet: false });
      }
    }
    return tokens;
  }

  function formatFacetToken(ns, val, neg) {
    const safeVal = /\s/.test(val) ? `"${val.replace(/"/g, '')}"` : val;
    return `${neg ? '-' : '+'}${ns}:${safeVal}`;
  }

  function toggleFacetToken(currentQ, ns, val, negate) {
    const targetNs = String(ns || '').toLowerCase();
    const targetVal = String(val || '');
    const tokens = tokenizeQuery(currentQ);
    let hadSamePolarity = false;
    const kept = [];

    for (const t of tokens) {
      if (t.isFacet && t.ns === targetNs && t.val.toLowerCase() === targetVal.toLowerCase()) {
        if (Boolean(t.neg) === Boolean(negate)) {
          hadSamePolarity = true;
        }
        continue;
      }
      kept.push(t.raw);
    }

    if (!hadSamePolarity) {
      kept.push(formatFacetToken(targetNs, targetVal, negate));
    }
    return kept.join(' ').trim();
  }

  function toggleSinceToken(currentQ, sinceVal) {
    const tokens = tokenizeQuery(currentQ);
    let hadSame = false;
    const kept = [];
    for (const t of tokens) {
      if (t.isFacet && t.ns === 'since') {
        if (t.val.toLowerCase() === String(sinceVal).toLowerCase()) {
          hadSame = true;
        }
        continue;
      }
      kept.push(t.raw);
    }
    if (!hadSame && sinceVal) {
      kept.push(`since:${sinceVal}`);
    }
    return kept.join(' ').trim();
  }

  function removeSpecificFacet(currentQ, ns, val) {
    const targetNs = String(ns || '').toLowerCase();
    const targetVal = String(val || '').toLowerCase();
    return tokenizeQuery(currentQ)
      .filter((t) => !(t.isFacet && t.ns === targetNs && t.val.toLowerCase() === targetVal))
      .map((t) => t.raw)
      .join(' ')
      .trim();
  }

  function clearAllFacets(currentQ) {
    return tokenizeQuery(currentQ)
      .filter((t) => !t.isFacet)
      .map((t) => t.raw)
      .join(' ')
      .trim();
  }

  function countActiveFilters() {
    const facetCount = Array.isArray(state.activeFacets) ? state.activeFacets.length : 0;
    return facetCount + (state.since ? 1 : 0);
  }

  /* ── Clipboard & Non-Layout-Shifting Status Pill ── */

  function showStatus(msg, tone) {
    const pill = document.getElementById('status-pill');
    if (!pill) return;
    pill.textContent = msg;
    if (tone) {
      pill.dataset.tone = tone;
    } else {
      delete pill.dataset.tone;
    }
    pill.hidden = false;
    if (toastTimer) clearTimeout(toastTimer);
    toastTimer = setTimeout(() => {
      pill.hidden = true;
    }, 2200);
  }

  async function copyText(value, btn, statusMsg) {
    const str = String(value || '').trim();
    if (!str) return;
    let ok = false;
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(str);
        ok = true;
      }
    } catch (_err) {
      ok = false;
    }
    if (!ok) {
      const ta = document.createElement('textarea');
      ta.value = str;
      ta.setAttribute('readonly', '');
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      try {
        ok = document.execCommand('copy');
      } catch (_err) {
        ok = false;
      }
      document.body.removeChild(ta);
    }

    if (btn) {
      const prevLabel = btn.dataset.origLabel || btn.textContent;
      btn.dataset.origLabel = prevLabel;
      btn.dataset.state = ok ? 'copied' : 'error';
      btn.textContent = ok ? '✓ copied' : 'failed';
      setTimeout(() => {
        delete btn.dataset.state;
        btn.textContent = prevLabel;
      }, 1600);
    }
    if (statusMsg || !btn) {
      showStatus(ok ? `${statusMsg || 'Copied'}: ${str}` : 'Clipboard write blocked', ok ? '' : 'error');
    }
  }

  /* ── DSH-Style 1-Click Native Open (POST /api/open + X-Deja-Action) ── */

  function isOpenable(item) {
    if (!item || !item.id) return false;
    return item.open_kind === 'terminal' || item.open_kind === 'browser';
  }

  function openTooltip(item, target) {
    if (target === 'agy-web') {
      return 'Open in agy-web (Firefox)';
    }
    if (item && item.open_label) {
      return `Open (${item.open_label}) · key: o`;
    }
    if (item && item.open_kind === 'browser') {
      return 'Open in Firefox · key: o';
    }
    if (item && item.open_kind === 'terminal') {
      return 'Open in st · key: o';
    }
    return 'Open session · key: o';
  }

  function showReaderOpenStatus(msg, tone) {
    const slot = document.getElementById('reader-open-status');
    if (!slot) return;
    slot.textContent = msg || '';
    if (tone) {
      slot.dataset.tone = tone;
    } else {
      delete slot.dataset.tone;
    }
    if (readerOpenStatusTimer) clearTimeout(readerOpenStatusTimer);
    if (msg) {
      readerOpenStatusTimer = setTimeout(() => {
        slot.textContent = '';
        delete slot.dataset.tone;
      }, 2800);
    }
  }

  async function triggerOpenSession(item, target, btn) {
    if (!item || !item.id) return;
    const resolvedTarget = target || 'auto';
    const harness = String(item.harness || '');
    const id = String(item.id || '');
    const lockKey = `${harness}:${id}:${resolvedTarget}`;
    if (inFlightOpenKeys.has(lockKey)) return;
    inFlightOpenKeys.add(lockKey);

    const safeWeb = safeExternalURL(item.web_url);
    if (btn) {
      btn.disabled = true;
      btn.setAttribute('aria-busy', 'true');
      btn.dataset.state = 'busy';
    }

    try {
      const res = await fetch('/api/open', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          Accept: 'application/json',
          'X-Deja-Action': 'open',
        },
        body: JSON.stringify({ harness, id, target: resolvedTarget }),
      });

      let payload = null;
      try {
        payload = await res.json();
      } catch (_parseErr) {
        payload = null;
      }

      if (!res.ok) {
        if (resolvedTarget === 'agy-web' && safeWeb) {
          window.open(safeWeb, '_blank', 'noopener,noreferrer');
          showStatus('opened agy-web', 'ok');
          if (state.reader.open && state.reader.id === id) {
            showReaderOpenStatus('opened agy-web', 'ok');
          }
          return;
        }
        const errMsg = (payload && payload.error) || `HTTP ${res.status}`;
        if (btn) {
          btn.dataset.state = 'error';
          setTimeout(() => {
            if (btn.dataset.state === 'error') delete btn.dataset.state;
          }, 2000);
        }
        showStatus(`Open failed: ${errMsg}`, 'error');
        if (state.reader.open && state.reader.id === id) {
          showReaderOpenStatus(errMsg, 'error');
        }
        return;
      }

      const label =
        (payload && payload.label) ||
        (resolvedTarget === 'agy-web' || item.open_kind === 'browser' ? 'opened in Firefox' : 'opened in st');
      if (btn) {
        btn.dataset.state = 'opened';
        setTimeout(() => {
          if (btn.dataset.state === 'opened') delete btn.dataset.state;
        }, 1800);
      }
      showStatus(label, 'ok');
      if (state.reader.open && state.reader.id === id) {
        showReaderOpenStatus(label, 'ok');
      }
    } catch (err) {
      if (resolvedTarget === 'agy-web' && safeWeb) {
        window.open(safeWeb, '_blank', 'noopener,noreferrer');
        showStatus('opened agy-web', 'ok');
        if (state.reader.open && state.reader.id === id) {
          showReaderOpenStatus('opened agy-web', 'ok');
        }
        return;
      }
      const errMsg = (err && err.message) || 'network error';
      if (btn) {
        btn.dataset.state = 'error';
        setTimeout(() => {
          if (btn.dataset.state === 'error') delete btn.dataset.state;
        }, 2000);
      }
      showStatus(`Open failed: ${errMsg}`, 'error');
      if (state.reader.open && state.reader.id === id) {
        showReaderOpenStatus(errMsg, 'error');
      }
    } finally {
      inFlightOpenKeys.delete(lockKey);
      if (btn) {
        btn.disabled = false;
        btn.removeAttribute('aria-busy');
        if (btn.dataset.state === 'busy') delete btn.dataset.state;
      }
    }
  }

  /* ── URL State Sync (pushState on Discrete Commits, replaceState on Typing, 0ms popstate) ── */

  function parseSessionParam(raw) {
    const trimmed = String(raw || '').trim();
    if (!trimmed) return null;
    const colon = trimmed.indexOf(':');
    if (colon > 0) {
      return { harness: trimmed.slice(0, colon), id: trimmed.slice(colon + 1) };
    }
    return { harness: '', id: trimmed };
  }

  function currentSessionParam() {
    if (!state.reader.open || !state.reader.id) return '';
    return state.reader.harness ? `${state.reader.harness}:${state.reader.id}` : state.reader.id;
  }

  function buildAppURL(overrides) {
    const ov = overrides || {};
    const q = ov.q !== undefined ? ov.q : state.q;
    const sort = ov.sort !== undefined ? ov.sort : state.sort;
    const spawned = ov.includeSpawned !== undefined ? ov.includeSpawned : state.includeSpawned;
    const view = ov.view !== undefined ? ov.view : state.view;
    const s = ov.s !== undefined ? ov.s : currentSessionParam();

    const params = new URLSearchParams();
    if (q) params.set('q', q);
    if (sort && sort !== 'relevance') params.set('sort', sort);
    if (spawned) params.set('spawned', '1');
    if (view && view !== 'episodes') params.set('view', view);
    if (s) params.set('s', s);

    const pathname = window.location.pathname || '/';
    const safePath = pathname.startsWith('/') && !pathname.startsWith('//') ? pathname : '/';
    const qs = params.toString();
    return qs ? `${safePath}?${qs}` : safePath;
  }

  function buildEpisodeHref(ep) {
    const sVal = ep.harness ? `${ep.harness}:${ep.id}` : String(ep.id || '');
    return buildAppURL({ view: 'episodes', s: sVal });
  }

  function buildTopicHref(topic) {
    const query = (topic && topic.query) || (topic && topic.slug ? `+topic:${topic.slug}` : '');
    return buildAppURL({ view: 'episodes', q: query, s: '' });
  }

  function parseURLState() {
    const params = new URLSearchParams(window.location.search);
    const q = params.get('q') || '';
    const sort = params.get('sort') === 'date' ? 'date' : 'relevance';
    const includeSpawned = params.get('spawned') === '1';
    const rawView = params.get('view') || window.location.hash.replace(/^#/, '');
    const view =
      rawView === 'topics' || rawView === 'graph' || rawView === 'notes' || rawView === 'episodes'
        ? rawView
        : 'episodes';
    const sParam = params.get('s') || '';
    return { q, sort, includeSpawned, view, sParam };
  }

  function hydrateFromURL() {
    const parsed = parseURLState();
    state.q = parsed.q;
    state.sort = parsed.sort;
    state.includeSpawned = parsed.includeSpawned;
    state.view = parsed.view;

    const input = document.getElementById('search-input');
    if (input) input.value = state.q;
    updateControlStates();
    return parsed;
  }

  function syncURL(push) {
    const next = buildAppURL();
    const current = `${window.location.pathname || '/'}${window.location.search || ''}`;
    if (next === current) return;
    if (push) {
      window.history.pushState(null, '', next);
    } else {
      window.history.replaceState(null, '', next);
    }
  }

  function syncShellLayout() {
    const shell = document.getElementById('shell');
    const toggleFacetsBtn = document.getElementById('toggle-facets');
    if (shell) {
      shell.classList.toggle('reader-open', state.reader.open);
      shell.classList.toggle('has-reader', state.reader.open);
      if (state.reader.open) {
        shell.classList.remove('facets-collapsed');
        shell.classList.toggle('facets-overlay', state.facetsOverlay);
      } else {
        shell.classList.remove('facets-overlay');
        shell.classList.toggle('facets-collapsed', state.facetsCollapsed);
      }
    }

    if (toggleFacetsBtn) {
      const facetsVisible = state.reader.open ? state.facetsOverlay : !state.facetsCollapsed;
      const activeCount = countActiveFilters();
      toggleFacetsBtn.classList.toggle('is-active', facetsVisible);
      toggleFacetsBtn.setAttribute('aria-pressed', facetsVisible ? 'true' : 'false');
      toggleFacetsBtn.textContent = !facetsVisible && activeCount > 0 ? `Facets (${activeCount})` : 'Facets';
    }
  }

  function toggleFacetRail() {
    if (state.view !== 'episodes') {
      setActiveView('episodes', true);
      state.facetsCollapsed = false;
      if (state.reader.open) state.facetsOverlay = true;
      syncShellLayout();
      return;
    }
    if (state.reader.open) {
      state.facetsOverlay = !state.facetsOverlay;
    } else {
      state.facetsCollapsed = !state.facetsCollapsed;
    }
    syncShellLayout();
  }

  function updateControlStates() {
    const clearBtn = document.getElementById('search-clear');
    const kbdCap = document.getElementById('search-kbd');
    if (clearBtn) clearBtn.hidden = !state.q;
    if (kbdCap) kbdCap.hidden = Boolean(state.q);

    document.querySelectorAll('[data-sort]').forEach((btn) => {
      btn.classList.toggle('is-active', btn.dataset.sort === state.sort);
    });

    const spawnedBtn = document.getElementById('toggle-spawned');
    if (spawnedBtn) {
      spawnedBtn.classList.toggle('is-active', state.includeSpawned);
      spawnedBtn.setAttribute('aria-pressed', state.includeSpawned ? 'true' : 'false');
    }

    document.querySelectorAll('.view-tab').forEach((tab) => {
      const active = tab.dataset.view === state.view;
      tab.classList.toggle('is-active', active);
      tab.setAttribute('aria-selected', active ? 'true' : 'false');
    });

    const viewEpisodes = document.getElementById('view-episodes');
    const viewTopics = document.getElementById('view-topics');
    const viewGraph = document.getElementById('view-graph');
    const viewNotes = document.getElementById('view-notes');
    if (viewEpisodes) viewEpisodes.hidden = state.view !== 'episodes';
    if (viewTopics) viewTopics.hidden = state.view !== 'topics';
    if (viewGraph) viewGraph.hidden = state.view !== 'graph';
    if (viewNotes) viewNotes.hidden = state.view !== 'notes';

    syncShellLayout();
  }

  /* ── API Fetch Helpers & Meta ── */

  async function fetchJSON(url, signal) {
    const res = await fetch(url, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      signal,
    });
    if (!res.ok) {
      throw new Error(`HTTP ${res.status}`);
    }
    return res.json();
  }

  async function loadMeta() {
    try {
      const data = await fetchJSON('/api/meta');
      state.meta = data || { harness_colors: {}, topics_available: [] };
      renderMetaSummary();
      renderColophon();
      renderFacets();
    } catch (_err) {
      // Non-fatal: search response still drives episodes & facets.
    }
  }

  function renderMetaSummary() {
    const box = document.getElementById('meta-summary');
    if (!box) return;
    const m = state.meta || {};
    const bits = [];
    if (m.visible_episodes !== undefined || m.total_sessions !== undefined) {
      bits.push(`${fmtNum(m.visible_episodes ?? m.total_sessions)} sessions`);
    }
    if (m.collapsed_spawned > 0) {
      bits.push(`${fmtNum(m.collapsed_spawned)} subagents`);
    }
    if (m.read_only) {
      bits.push('read-only');
    }
    if (m.policy_withheld > 0) {
      bits.push(`${fmtNum(m.policy_withheld)} withheld`);
    }
    box.textContent = bits.join(' · ');
  }

  function renderColophon() {
    const node = document.getElementById('colophon-status');
    if (!node) return;
    const m = state.meta || {};
    const parts = ['deja serve'];
    if (m.total_sessions !== undefined) {
      parts.push(`${fmtNum(m.total_sessions)} sessions`);
    }
    if (m.date_start && m.date_end) {
      parts.push(`${m.date_start} → ${m.date_end}`);
    }
    if (m.policy_rule) {
      parts.push(m.policy_rule);
    }
    parts.push('local, nothing leaves this machine');
    node.textContent = parts.join(' · ');
  }

  /* ── Instant Search Execution ── */

  function scheduleSearch(immediate, pushHistory) {
    if (searchTimer) clearTimeout(searchTimer);
    syncURL(Boolean(pushHistory));
    updateControlStates();

    if (state.view === 'notes' && state.notesData) {
      renderNotesAndRecalls();
    }

    const fire = () => {
      runSearch(true);
      if (state.view === 'topics') {
        loadTopics();
      } else if (state.view === 'graph') {
        loadGraph();
      }
    };

    if (immediate) {
      fire();
    } else {
      searchTimer = setTimeout(fire, SEARCH_DEBOUNCE_MS);
    }
  }

  async function runSearch(resetOffset) {
    if (resetOffset) {
      state.offset = 0;
      state.selectedIndex = -1;
    }
    if (searchAbort) searchAbort.abort();
    searchAbort = new AbortController();
    const mySeq = ++searchSeq;

    const searchBox = document.getElementById('search-form');
    if (searchBox) searchBox.dataset.state = 'loading';

    const params = new URLSearchParams({
      q: state.q,
      sort: state.sort,
      limit: String(PAGE_LIMIT),
      offset: String(state.offset),
      include_spawned: state.includeSpawned ? '1' : '0',
    });

    try {
      const resp = await fetchJSON(`/api/search?${params.toString()}`, searchAbort.signal);
      if (mySeq !== searchSeq) return;
      if (searchBox) delete searchBox.dataset.state;

      state.total = resp.total || 0;
      state.totalUncollapsed = resp.total_uncollapsed || state.total;
      state.elapsedMs = resp.elapsed_ms || 0;
      state.terms = Array.isArray(resp.terms) ? resp.terms : [];
      state.activeFacets = Array.isArray(resp.active_facets) ? resp.active_facets : [];
      state.since = resp.since || '';
      state.facets = resp.facets || {};
      state.topic = resp.topic || null;

      const incoming = Array.isArray(resp.episodes) ? resp.episodes : [];
      if (resetOffset) {
        state.episodes = incoming;
      } else {
        state.episodes = state.episodes.concat(incoming);
      }

      syncShellLayout();
      renderSearchStats(resp);
      renderFacets();
      renderActiveFilterBar();
      renderTopicBanner();
      renderEpisodes();
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      if (searchBox) searchBox.dataset.state = 'error';
      showStatus(`Search failed: ${err.message || 'network error'}`, 'error');
    }
  }

  function renderSearchStats(resp) {
    const slotStats = document.getElementById('search-stats');
    const ms = typeof state.elapsedMs === 'number' ? state.elapsedMs.toFixed(1) : '0.0';
    if (slotStats) {
      slotStats.textContent = `${fmtNum(state.total)} · ${ms} ms`;
    }

    // Legacy duplicate counter suppressed; policy notice only shown when sessions are withheld.
    const legacyMeta = document.getElementById('result-meta-bar');
    if (legacyMeta) {
      clear(legacyMeta);
      legacyMeta.hidden = true;
    }

    const policyEl = document.getElementById('policy-notice');
    if (policyEl) {
      if (resp && resp.policy_withheld > 0) {
        policyEl.textContent = `${fmtNum(resp.policy_withheld)} held back by trust policy (${resp.policy_rule || 'search'})`;
        policyEl.hidden = false;
      } else {
        policyEl.textContent = '';
        policyEl.hidden = true;
      }
    }
  }

  /* ── Quiet Unprefixed Facet Rail (Top-7 + Pinned Active + "+N more") ── */

  function applyQueryChange(nextQ, pushHistory) {
    state.q = nextQ;
    const input = document.getElementById('search-input');
    if (input) input.value = nextQ;
    if (state.facetsOverlay) {
      state.facetsOverlay = false;
    }
    window.scrollTo({ top: 0, behavior: 'instant' });
    scheduleSearch(true, pushHistory !== false);
  }

  function selectVisibleFacetItems(items, ns, activeMap) {
    const expanded = Boolean(state.facetExpanded[ns]);
    if (expanded || items.length <= FACET_TOP_DEFAULT) {
      return { shown: items.slice(0, 16), hiddenCount: 0, canCollapse: items.length > FACET_TOP_DEFAULT };
    }
    const shown = items.slice(0, FACET_TOP_DEFAULT);
    const seen = new Set(shown.map((it) => String(it.value || '').toLowerCase()));
    for (let i = FACET_TOP_DEFAULT; i < items.length; i++) {
      const it = items[i];
      const val = String(it.value || '');
      const key = `${ns}:${val.toLowerCase()}`;
      if (it.active || it.negated || activeMap.has(key)) {
        if (!seen.has(val.toLowerCase())) {
          shown.push(it);
          seen.add(val.toLowerCase());
        }
      }
    }
    const hiddenCount = Math.max(0, items.length - shown.length);
    return { shown, hiddenCount, canCollapse: false };
  }

  function renderFacets() {
    const container = document.getElementById('facet-container');
    if (!container) return;
    clear(container);

    const parsedTokens = tokenizeQuery(state.q);
    const activeMap = new Map();
    let activeSince = state.since || '';
    for (const t of parsedTokens) {
      if (t.isFacet) {
        if (t.ns === 'since') {
          activeSince = t.val;
        } else {
          activeMap.set(`${t.ns}:${t.val.toLowerCase()}`, t.neg ? 'neg' : 'pos');
        }
      }
    }

    const nsHeading = {
      repo: 'Repo',
      host: 'Host',
      harness: 'Agent',
      lang: 'Lang',
      kind: 'Kind',
    };

    for (const ns of FACET_ORDER) {
      const items = Array.isArray(state.facets && state.facets[ns]) ? state.facets[ns] : [];
      if (!items.length) continue;

      const group = el(
        'div',
        { className: 'facet-group', dataset: { ns } },
        el('div', { className: 'facet-group-title' }, nsHeading[ns] || ns)
      );

      const { shown, hiddenCount, canCollapse } = selectVisibleFacetItems(items, ns, activeMap);

      for (const item of shown) {
        const val = String(item.value || '');
        if (!val) continue;
        const key = `${ns}:${val.toLowerCase()}`;
        const localPolarity = activeMap.get(key);
        const isNeg = Boolean(item.negated) || localPolarity === 'neg';
        const isPos = !isNeg && (Boolean(item.active) || localPolarity === 'pos');

        const rowClass = ['facet-row', isPos ? 'is-active' : '', isNeg ? 'is-negated' : '']
          .filter(Boolean)
          .join(' ');

        const hcProp = ns === 'harness' ? harnessColor(val, item.color) : '';

        const negBtn = el(
          'button',
          {
            type: 'button',
            className: 'facet-neg-btn',
            title: `Exclude -${ns}:${val} (Alt+Click)`,
            'aria-label': `Exclude ${ns}:${val}`,
            onClick: (ev) => {
              ev.stopPropagation();
              applyQueryChange(toggleFacetToken(state.q, ns, val, true), true);
            },
          },
          '−'
        );

        const displayName = `${isPos ? '+' : isNeg ? '−' : ''}${val}`;

        const mainBtn = el(
          'button',
          {
            type: 'button',
            className: 'facet-main-btn',
            hc: hcProp,
            title: `Click +${ns}:${val} · Alt+Click -${ns}:${val}`,
            onClick: (ev) => {
              applyQueryChange(toggleFacetToken(state.q, ns, val, ev.altKey), true);
            },
          },
          el('span', { className: 'facet-dot', hc: hcProp, 'aria-hidden': 'true' }),
          el('span', { className: 'facet-name' }, displayName),
          el('span', { className: 'facet-count' }, fmtNum(item.count))
        );

        group.appendChild(el('div', { className: rowClass }, negBtn, mainBtn));
      }

      if (hiddenCount > 0 || canCollapse) {
        group.appendChild(
          el(
            'button',
            {
              type: 'button',
              className: 'facet-more-btn',
              onClick: () => {
                state.facetExpanded[ns] = !state.facetExpanded[ns];
                renderFacets();
              },
            },
            hiddenCount > 0 ? `+${fmtNum(hiddenCount)} more` : 'Show fewer'
          )
        );
      }

      container.appendChild(group);
    }

    // Recency quick-filters (unprefixed 7d / 30d / 90d under When)
    const sinceGroup = el(
      'div',
      { className: 'facet-group', dataset: { ns: 'since' } },
      el('div', { className: 'facet-group-title' }, 'When')
    );
    for (const preset of ['7d', '30d', '90d']) {
      const isAct = activeSince.toLowerCase() === preset;
      sinceGroup.appendChild(
        el(
          'div',
          { className: isAct ? 'facet-row is-active' : 'facet-row' },
          el(
            'button',
            {
              type: 'button',
              className: 'facet-main-btn',
              title: `Filter since:${preset}`,
              onClick: () => applyQueryChange(toggleSinceToken(state.q, preset), true),
            },
            el('span', { className: 'facet-dot', 'aria-hidden': 'true' }),
            el('span', { className: 'facet-name' }, isAct ? `+${preset}` : preset),
            el('span', { className: 'facet-count' }, isAct ? 'on' : '')
          )
        )
      );
    }
    container.appendChild(sinceGroup);

    // Self-organizing + Curated 5C Topics in Facet Rail
    const rawRail = Array.isArray(state.meta && state.meta.topics_rail) ? state.meta.topics_rail : [];
    const fallbackTopics = Array.isArray(state.meta && state.meta.topics_available) ? state.meta.topics_available : [];
    const railTopics = rawRail.length > 0
      ? rawRail
      : fallbackTopics.map((slug) => ({ slug, kind: 'curated', count: 0, drift_count: 0, burst_level: 0 }));

    if (railTopics.length > 0) {
      const topicGroup = el(
        'div',
        { className: 'facet-group', dataset: { ns: 'topic' } },
        el(
          'div',
          { className: 'facet-group-head' },
          el('div', { className: 'facet-group-title' }, 'Topics'),
          el(
            'button',
            {
              type: 'button',
              className: 'facet-group-link',
              title: 'Open Topics directory (2)',
              onClick: () => setActiveView('topics', true),
            },
            'All →'
          )
        )
      );

      const normalizedTopicItems = railTopics.map((it) => ({
        value: String(it.slug || ''),
        slug: String(it.slug || ''),
        kind: String(it.kind || 'curated'),
        count: Number(it.count || 0),
        drift_count: Number(it.drift_count || 0),
        burst_level: Number(it.burst_level || 0),
        active: activeMap.get(`topic:${String(it.slug || '').toLowerCase()}`) === 'pos',
        negated: activeMap.get(`topic:${String(it.slug || '').toLowerCase()}`) === 'neg',
      })).filter((it) => it.slug);

      const { shown: visibleTopics, hiddenCount: hiddenTopics, canCollapse: canCollapseTopics } =
        selectVisibleFacetItems(normalizedTopicItems, 'topic', activeMap);

      for (const tItem of visibleTopics) {
        const slug = tItem.slug;
        const localPolarity = activeMap.get(`topic:${slug.toLowerCase()}`);
        const isNeg = localPolarity === 'neg';
        const isPos = !isNeg && (localPolarity === 'pos' || Boolean(state.topic && state.topic.slug === slug));

        const rowClass = ['facet-row', isPos ? 'is-active' : '', isNeg ? 'is-negated' : '']
          .filter(Boolean)
          .join(' ');

        const negBtn = el(
          'button',
          {
            type: 'button',
            className: 'facet-neg-btn',
            title: `Exclude -topic:${slug} (Alt+Click)`,
            'aria-label': `Exclude topic:${slug}`,
            onClick: (ev) => {
              ev.stopPropagation();
              applyQueryChange(toggleFacetToken(state.q, 'topic', slug, true), true);
            },
          },
          '−'
        );

        const displayName = `${isPos ? '+' : isNeg ? '−' : ''}#${slug}`;
        const badgeNode = tItem.drift_count > 0
          ? el('span', { className: 'facet-badge-drift', title: `${fmtNum(tItem.drift_count)} newer unmerged sessions` }, '▲')
          : tItem.kind === 'emergent'
          ? el('span', { className: 'facet-badge-auto', title: 'Emergent auto-discovered topic' }, 'auto')
          : null;

        const mainBtn = el(
          'button',
          {
            type: 'button',
            className: 'facet-main-btn',
            title: `Click +topic:${slug} · Alt+Click -topic:${slug}${tItem.kind === 'emergent' ? ' (auto)' : ' (5C)'}`,
            onClick: (ev) => {
              applyQueryChange(toggleFacetToken(state.q, 'topic', slug, ev.altKey), true);
            },
          },
          el('span', { className: 'facet-dot', 'aria-hidden': 'true' }),
          el('span', { className: 'facet-name' }, displayName),
          badgeNode,
          el('span', { className: 'facet-count' }, tItem.count > 0 ? fmtNum(tItem.count) : '')
        );

        topicGroup.appendChild(el('div', { className: rowClass }, negBtn, mainBtn));
      }

      if (hiddenTopics > 0 || canCollapseTopics) {
        topicGroup.appendChild(
          el(
            'button',
            {
              type: 'button',
              className: 'facet-more-btn',
              onClick: () => {
                state.facetExpanded.topic = !state.facetExpanded.topic;
                renderFacets();
              },
            },
            hiddenTopics > 0 ? `+${fmtNum(hiddenTopics)} more` : 'Show fewer'
          )
        );
      }
      container.appendChild(topicGroup);
    }
  }

  function renderActiveFilterBar() {
    const bar = document.getElementById('filter-bar');
    if (!bar) return;
    clear(bar);

    const chips = [];
    for (const af of state.activeFacets) {
      const ns = String(af.namespace || '').toLowerCase();
      const val = String(af.value || '');
      const neg = Boolean(af.negated);
      const label = `${neg ? '−' : '+'}${ns}:${val}`;
      chips.push(
        el(
          'button',
          {
            type: 'button',
            className: neg ? 'filter-chip is-negated' : 'filter-chip',
            dataset: { ns },
            title: `Remove ${label}`,
            onClick: () => applyQueryChange(removeSpecificFacet(state.q, ns, val), true),
          },
          label,
          el('span', { 'aria-hidden': 'true' }, '×')
        )
      );
    }

    if (state.since) {
      chips.push(
        el(
          'button',
          {
            type: 'button',
            className: 'filter-chip',
            dataset: { ns: 'since' },
            title: `Remove since:${state.since}`,
            onClick: () => applyQueryChange(toggleSinceToken(state.q, state.since), true),
          },
          `since:${state.since}`,
          el('span', { 'aria-hidden': 'true' }, '×')
        )
      );
    }

    if (!chips.length) {
      bar.hidden = true;
      return;
    }

    bar.hidden = false;
    chips.forEach((c) => bar.appendChild(c));
    if (chips.length > 1) {
      bar.appendChild(
        el(
          'button',
          {
            type: 'button',
            className: 'filter-clear-btn',
            onClick: () => applyQueryChange(clearAllFacets(state.q), true),
          },
          'Clear all'
        )
      );
    }
  }

  /* ── Flush 5C Topic Strip (<= 124px Compact, Safe Rich Inline Markdown) ── */

  function effectiveTopicMode(slug) {
    const explicit = state.topicModeBySlug[slug];
    if (explicit === 'hidden' || explicit === 'collapsed' || explicit === 'expanded' || explicit === 'compact') {
      if (state.reader.open && explicit === 'compact') return 'collapsed';
      return explicit;
    }
    return state.reader.open ? 'collapsed' : 'compact';
  }

  function renderTopicBanner() {
    const section = document.getElementById('topic-banner');
    if (!section) return;
    clear(section);

    const t = state.topic;
    if (!t || !t.slug) {
      section.hidden = true;
      return;
    }

    const mode = effectiveTopicMode(t.slug);
    if (mode === 'hidden') {
      section.hidden = true;
      return;
    }

    section.hidden = false;
    const isCollapsed = mode === 'collapsed';
    const isCompact = mode === 'compact';
    const isExpanded = mode === 'expanded';
    const driftCount = Number(t.drift_count || 0);

    section.classList.toggle('has-drift', driftCount > 0);
    section.classList.toggle('is-compact', isCompact);
    section.classList.toggle('is-collapsed', isCollapsed);
    section.classList.toggle('is-expanded', isExpanded);

    const isEmergent = t.kind === 'emergent';
    const driftEps = Array.isArray(t.drift_episodes) ? t.drift_episodes : [];
    const driftInline = driftCount > 0
      ? el(
          'span',
          { className: 'topic-drift-inline has-drift' },
          `▲ ${fmtNum(driftCount)} newer session${driftCount === 1 ? '' : 's'}${driftEps.length ? ':' : ''}`,
          driftEps.slice(0, 3).map((dep) =>
            el(
              'button',
              {
                type: 'button',
                className: 'drift-link',
                title: `[${dep.harness || '?'}] ${dep.title || dep.id} (${dep.updated || ''})`,
                onClick: () => openSessionReader(dep.harness, dep.id, undefined, { pushHistory: true }),
              },
              dep.short_id || String(dep.id || '').slice(0, 8)
            )
          )
        )
      : isEmergent
      ? el('span', { className: 'topic-sync-ok' }, t.episode_count ? `${fmtNum(t.episode_count)} sessions` : 'auto')
      : el('span', { className: 'topic-sync-ok' }, 'in sync');

    const invariants = Array.isArray(t.c3_invariants) ? t.c3_invariants : [];
    const pointers = Array.isArray(t.c4_pointers) ? t.c4_pointers : [];
    const hasDetails = invariants.length > 0 || pointers.length > 0;

    const cycleBtn = hasDetails || isCollapsed
      ? el(
          'button',
          {
            type: 'button',
            className: 'topic-toggle-btn',
            'aria-expanded': isExpanded ? 'true' : 'false',
            onClick: () => {
              if (isCollapsed) {
                state.topicModeBySlug[t.slug] = state.reader.open ? 'expanded' : 'compact';
              } else if (isCompact) {
                state.topicModeBySlug[t.slug] = 'expanded';
              } else {
                state.topicModeBySlug[t.slug] = state.reader.open ? 'collapsed' : 'compact';
              }
              renderTopicBanner();
            },
          },
          isCollapsed ? 'Expand ▾' : isExpanded ? 'Compact ▴' : isEmergent ? 'Details ▾' : 'Full 5C ▾'
        )
      : null;

    const closeBtn = el(
      'button',
      {
        type: 'button',
        className: 'topic-close-btn',
        title: isCollapsed ? 'Hide topic strip' : 'Collapse topic strip',
        'aria-label': 'Collapse topic strip',
        onClick: () => {
          state.topicModeBySlug[t.slug] = isCollapsed ? 'hidden' : 'collapsed';
          renderTopicBanner();
        },
      },
      '×'
    );

    const head = el(
      'div',
      { className: 'topic-head' },
      el(
        'div',
        { className: 'topic-title-wrap' },
        el('span', { className: 'topic-slug' }, `#${t.slug}`),
        el('span', { className: 'topic-kind-tag', dataset: { kind: isEmergent ? 'emergent' : 'curated' } }, isEmergent ? 'auto' : '5C'),
        t.domain ? el('span', { className: 'topic-domain' }, t.domain) : null,
        t.updated ? el('span', { className: 'topic-updated' }, fmtTime(t.updated)) : null
      ),
      el('div', { className: 'topic-title-wrap' }, driftInline, cycleBtn, closeBtn)
    );
    section.appendChild(head);

    if (isCollapsed) return;

    const body = el('div', { className: 'topic-body' });
    if (t.c1_summary) {
      const c1 = el('p', { className: 'topic-c1' });
      renderRichInline(c1, t.c1_summary);
      body.appendChild(c1);
    }

    const subsumedTags = Array.isArray(t.subsumed_tags) ? t.subsumed_tags : [];
    if (!hasDetails && subsumedTags.length > 0) {
      body.appendChild(el('div', { className: 'topic-row-meta' }, subsumedTags.slice(0, 6).join(' · ')));
    }

    const shownInvariants = isCompact ? invariants.slice(0, 2) : invariants;
    const shownPointers = isCompact ? pointers.slice(0, 2) : pointers;

    if (shownInvariants.length || shownPointers.length) {
      const cols = el('div', { className: 'topic-columns' });
      if (shownInvariants.length) {
        cols.appendChild(
          el(
            'div',
            null,
            el('h3', { className: 'topic-sec-title' }, `Invariants (${invariants.length})`),
            el(
              'ul',
              { className: 'topic-list' },
              shownInvariants.map((item) => {
                const li = el('li', { title: isCompact ? item : '' });
                renderRichInline(li, item);
                return li;
              })
            )
          )
        );
      }
      if (shownPointers.length) {
        cols.appendChild(
          el(
            'div',
            null,
            el('h3', { className: 'topic-sec-title' }, `Pointers (${pointers.length})`),
            el(
              'ul',
              { className: 'topic-list' },
              shownPointers.map((item) => {
                const li = el('li', { title: isCompact ? item : '' });
                renderRichInline(li, item);
                return li;
              })
            )
          )
        );
      }
      body.appendChild(cols);
    }

    section.appendChild(body);
  }

  /* ── Word-Sized Tufte Sparkline (88x12px SVG, 44 Bins, Delegated Scrub) ── */

  function isDialogueHitObj(h) {
    if (typeof h.is_dialogue === 'boolean') return h.is_dialogue;
    return isDialogueRole(h.role);
  }

  function hottestTurnForEpisode(ep) {
    const snippets = Array.isArray(ep.snippets) ? ep.snippets : [];
    const hits = Array.isArray(ep.turn_hits) ? ep.turn_hits : [];

    // Prefer top dialogue snippet turn so clicking the row lands on the quoted excerpt.
    for (const sn of snippets) {
      if (isDialogueRole(sn.role) && sn.turn_index !== undefined) {
        return sn.turn_index;
      }
    }

    let bestDialogue = null;
    let bestAny = null;
    for (const h of hits) {
      if (!bestAny || (h.score || 0) > (bestAny.score || 0)) {
        bestAny = h;
      }
      if (isDialogueHitObj(h)) {
        if (!bestDialogue || (h.score || 0) > (bestDialogue.score || 0)) {
          bestDialogue = h;
        }
      }
    }
    if (bestDialogue) return bestDialogue.turn_index;
    if (snippets.length && snippets[0].turn_index !== undefined) return snippets[0].turn_index;
    return bestAny ? bestAny.turn_index : undefined;
  }

  function buildSparklineSVG(ep) {
    const hits = Array.isArray(ep.turn_hits) ? ep.turn_hits : [];
    if (!hits.length) return null;

    let totalTurns = Number(ep.total_turns || 0);
    for (const h of hits) {
      if ((h.total_turns || 0) > totalTurns) totalTurns = h.total_turns;
      if ((h.turn_index || 0) + 1 > totalTurns) totalTurns = h.turn_index + 1;
    }
    if (totalTurns <= 0) totalTurns = 1;

    const bins = Array.from({ length: SPARKLINE_BINS }, () => ({
      hasHit: false,
      tier: 0, // 0=empty, 1=work, 2=assistant dialogue, 3=hot/user dialogue
      bestScore: -1,
      turnIndex: 0,
      role: '',
      isDialogue: false,
      count: 0,
    }));

    for (const h of hits) {
      const tIdx = Math.max(0, Number(h.turn_index) | 0);
      const bIdx = Math.min(SPARKLINE_BINS - 1, Math.floor((tIdx * SPARKLINE_BINS) / Math.max(1, totalTurns)));
      const bin = bins[bIdx];
      const role = String(h.role || '').toLowerCase();
      const score = Number(h.score || 0);
      const isDiag = isDialogueHitObj(h);
      const tier = isDiag ? (role === 'user' || score >= 2.0 ? 3 : 2) : 1;

      bin.hasHit = true;
      bin.count++;
      if (tier > bin.tier || (tier === bin.tier && score > bin.bestScore)) {
        bin.tier = tier;
        bin.bestScore = score;
        bin.turnIndex = tIdx;
        bin.role = role;
        bin.isDialogue = isDiag;
      }
    }

    const svg = svgEl(
      'svg',
      {
        class: 'spark-svg',
        width: '88',
        height: '12',
        viewBox: '0 0 88 12',
        'shape-rendering': 'crispEdges',
        role: 'img',
        'aria-label': `${hits.length} matching turns across ${totalTurns} turns`,
      },
      svgEl('line', { x1: '0', y1: '10.5', x2: '88', y2: '10.5', class: 'spark-baseline' })
    );

    for (let b = 0; b < SPARKLINE_BINS; b++) {
      const bin = bins[b];
      if (!bin.hasHit) continue;
      let y = 6;
      let h = 4;
      let cls = 'spark-tick-tool';
      if (bin.tier === 3) {
        y = 1;
        h = 9;
        cls = 'spark-tick-hot';
      } else if (bin.tier === 2) {
        y = 3;
        h = 7;
        cls = 'spark-tick-asst';
      }
      svg.appendChild(svgEl('rect', { x: String(b * 2), y: String(y), width: '1', height: String(h), class: cls }));
    }

    const scrubLine = svgEl('line', {
      x1: '0.5',
      y1: '0',
      x2: '0.5',
      y2: '11',
      class: 'spark-scrub',
      visibility: 'hidden',
    });
    svg.appendChild(scrubLine);

    sparkMetaBySvg.set(svg, { ep, totalTurns, bins, scrubLine });
    return svg;
  }

  function ensureSparkTooltip() {
    let tip = document.getElementById('spark-tooltip');
    if (!tip) {
      tip = el('div', { id: 'spark-tooltip', className: 'spark-tooltip', role: 'tooltip', hidden: true });
      document.body.appendChild(tip);
    }
    return tip;
  }

  function hideSparkScrub() {
    if (activeScrubLine) {
      activeScrubLine.setAttribute('visibility', 'hidden');
      activeScrubLine = null;
    }
    const tip = document.getElementById('spark-tooltip');
    if (tip) tip.hidden = true;
  }

  function resolveSparkBin(meta, clientX, svgRect) {
    const relX = Math.max(0, Math.min(87.99, ((clientX - svgRect.left) / Math.max(1, svgRect.width)) * 88));
    const rawBin = Math.max(0, Math.min(SPARKLINE_BINS - 1, Math.floor(relX / 2)));

    // ±2 bin magnetic snap preferring dialogue hits over work hits.
    let bestBinIdx = rawBin;
    let bestRank = meta.bins[rawBin].hasHit ? (meta.bins[rawBin].isDialogue ? 4 : 2) : 0;
    if (bestRank < 4) {
      for (let dist = 1; dist <= 2; dist++) {
        for (const cand of [rawBin - dist, rawBin + dist]) {
          if (cand < 0 || cand >= SPARKLINE_BINS) continue;
          const b = meta.bins[cand];
          if (!b.hasHit) continue;
          const rank = (b.isDialogue ? 4 : 2) - dist * 0.25;
          if (rank > bestRank) {
            bestRank = rank;
            bestBinIdx = cand;
          }
        }
      }
    }

    const bin = meta.bins[bestBinIdx];
    const fallbackTurn = Math.min(meta.totalTurns - 1, Math.floor((bestBinIdx * meta.totalTurns) / SPARKLINE_BINS));
    return {
      binIdx: bestBinIdx,
      bin,
      targetTurn: bin.hasHit ? bin.turnIndex : fallbackTurn,
    };
  }

  function bindDelegatedSparklineEvents(stream) {
    if (!stream) return;

    stream.addEventListener('pointermove', (ev) => {
      const svg = ev.target instanceof Element ? ev.target.closest('.spark-svg') : null;
      if (!svg) {
        if (activeScrubLine) hideSparkScrub();
        return;
      }
      const meta = sparkMetaBySvg.get(svg);
      if (!meta) return;

      const rect = svg.getBoundingClientRect();
      const { binIdx, bin, targetTurn } = resolveSparkBin(meta, ev.clientX, rect);

      if (activeScrubLine && activeScrubLine !== meta.scrubLine) {
        activeScrubLine.setAttribute('visibility', 'hidden');
      }
      const xStr = String(binIdx * 2 + 0.5);
      meta.scrubLine.setAttribute('x1', xStr);
      meta.scrubLine.setAttribute('x2', xStr);
      meta.scrubLine.setAttribute('visibility', 'visible');
      activeScrubLine = meta.scrubLine;

      const tip = ensureSparkTooltip();
      tip.textContent = bin.hasHit
        ? `#${bin.turnIndex} ${roleLabel(bin.role, meta.ep.harness)} · ${bin.count} hit${bin.count === 1 ? '' : 's'}`
        : `~#${targetTurn} / ${fmtNum(meta.totalTurns)}t`;
      tip.hidden = false;

      const left = Math.min(window.innerWidth - 180, Math.max(8, Math.round(rect.left + (binIdx / SPARKLINE_BINS) * rect.width - 44)));
      const top = Math.max(8, Math.round(rect.top - 26));
      tip.style.left = `${left}px`;
      tip.style.top = `${top}px`;
    });

    stream.addEventListener('pointerleave', hideSparkScrub);

    stream.addEventListener('click', (ev) => {
      const svg = ev.target instanceof Element ? ev.target.closest('.spark-svg') : null;
      if (!svg) return;
      const meta = sparkMetaBySvg.get(svg);
      if (!meta) return;
      ev.preventDefault();
      ev.stopPropagation();

      const row = svg.closest('.ep-row');
      if (row && row.dataset.index !== undefined) {
        selectEpisode(Number(row.dataset.index), false);
      }

      const rect = svg.getBoundingClientRect();
      const { bin, targetTurn } = resolveSparkBin(meta, ev.clientX, rect);
      const forceExpand = !bin.hasHit || !bin.isDialogue;
      openSessionReader(meta.ep.harness, meta.ep.id, targetTurn, {
        pushHistory: true,
        forceExpandTurn: forceExpand ? targetTurn : null,
      });
    });
  }

  /* ── Flush Hairline Episode Rows (vshulcz 3-Line Density) ── */

  function createEpisodeRow(ep, index) {
    const hc = harnessColor(ep.harness, ep.harness_color);
    const isSelected = index === state.selectedIndex;
    const epFacets = Array.isArray(ep.facets) ? ep.facets : [];
    const repoFacet = epFacets.find((f) => typeof f === 'string' && f.startsWith('repo:'));
    const hostFacets = epFacets.filter((f) => typeof f === 'string' && f.startsWith('host:'));

    const headlineText = ep.title || ep.short_id || ep.id;
    const titleLink = el('a', {
      className: 'ep-title-link',
      href: buildEpisodeHref(ep),
      onClick: (ev) => {
        if (!isPlainLeftClick(ev)) {
          ev.stopPropagation();
          return;
        }
        ev.preventDefault();
        ev.stopPropagation();
        selectEpisode(index, false);
        openSessionReader(ep.harness, ep.id, hottestTurnForEpisode(ep), { pushHistory: true });
      },
    });
    renderFormattedHighlighted(titleLink, headlineText, ep.title_highlights, state.terms);

    const sparkSvg = buildSparklineSVG(ep);
    const quietTurns = !sparkSvg && ep.total_turns > 0
      ? el('span', { className: 'ep-turns-quiet' }, `${fmtNum(ep.total_turns)}t`)
      : null;

    const projLabel = shortProject(ep.project, repoFacet);
    const repoSlug = repoFacet
      ? repoFacet.slice(5)
      : (leafName(ep.project) || ep.project || '').toLowerCase();

    const headRight = el('div', { className: 'ep-head-right' });
    if (sparkSvg) headRight.appendChild(sparkSvg);
    else if (quietTurns) headRight.appendChild(quietTurns);

    if (projLabel && repoSlug) {
      headRight.appendChild(
        el(
          'button',
          {
            type: 'button',
            className: 'ep-project-btn',
            title: `Filter +repo:${repoSlug} · Alt+Click -repo:${repoSlug}`,
            onClick: (ev) => {
              ev.stopPropagation();
              applyQueryChange(toggleFacetToken(state.q, 'repo', repoSlug, ev.altKey), true);
            },
          },
          projLabel
        )
      );
      headRight.appendChild(el('span', { className: 'ep-sep', 'aria-hidden': 'true' }, '·'));
    }

    headRight.appendChild(
      el(
        'time',
        { className: 'ep-time', datetime: ep.updated || '', title: fmtTime(ep.updated) },
        ep.relative_time || fmtTime(ep.updated) || ''
      )
    );

    const headRow = el(
      'div',
      { className: 'ep-head' },
      el(
        'div',
        { className: 'ep-head-left' },
        el('span', { className: 'harness-tag', hc }, `[${ep.harness || 'agent'}]`),
        titleLink
      ),
      headRight
    );

    // Line 2: Non-repeating KWIC Snippets (max 2) OR Conclusion
    const rawSnippets = Array.isArray(ep.snippets) ? ep.snippets : [];
    const distinctSnippets = rawSnippets.filter(
      (sn, idx) =>
        !isDuplicateOfHeadline(sn.text, headlineText) ||
        (rawSnippets.length === 1 && !ep.conclusion && idx === 0 && String(sn.text || '').startsWith('…'))
    );

    let bodyRow = null;
    if (distinctSnippets.length > 0) {
      bodyRow = el('div', { className: 'ep-body' });
      for (const snip of distinctSnippets.slice(0, 2)) {
        const role = String(snip.role || 'turn').toLowerCase();
        const isUser = role === 'user';
        const snipText = el('span', { className: 'ep-snip-text' });
        renderFormattedHighlighted(snipText, snip.text || '', snip.highlights, state.terms);

        bodyRow.appendChild(
          el(
            'div',
            {
              className: 'ep-snip',
              title: `Open turn #${snip.turn_index ?? 0}`,
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                openSessionReader(ep.harness, ep.id, snip.turn_index, { pushHistory: true });
              },
            },
            el('span', { className: isUser ? 'ep-snip-role is-user' : 'ep-snip-role' }, `${roleLabel(role, ep.harness)}:`),
            snipText
          )
        );
      }
    } else if (ep.conclusion && !isDuplicateOfHeadline(ep.conclusion, headlineText)) {
      const concNode = el('div', { className: 'ep-conclusion' });
      renderFormattedHighlighted(concNode, ep.conclusion, null, state.terms);
      bodyRow = el('div', { className: 'ep-body' }, concNode);
    }

    // Line 3: Quiet ·-separated inline metadata + progressive hover/selected row actions
    const metaInline = el('div', { className: 'ep-meta-inline' });
    const pushMeta = (node) => {
      if (!node) return;
      if (metaInline.childNodes.length > 0) {
        metaInline.appendChild(el('span', { className: 'ep-sep', 'aria-hidden': 'true' }, '·'));
      }
      metaInline.appendChild(node);
    };

    const touched = Array.isArray(ep.touched_files) ? ep.touched_files : [];
    if (touched.length > 0) {
      const shownFiles = touched.slice(0, 2).map(leafName);
      const extraFiles = Math.max(0, touched.length - shownFiles.length) + Number(ep.touched_more || 0);
      const fileLabel = extraFiles > 0 ? `${shownFiles.join(', ')} +${fmtNum(extraFiles)}` : shownFiles.join(', ');
      pushMeta(el('span', { className: 'ep-meta-item', title: touched.join(', ') }, fileLabel));
    }

    if (hostFacets.length > 0) {
      for (const hf of hostFacets.slice(0, 2)) {
        const hostVal = hf.slice(5);
        pushMeta(
          el(
            'button',
            {
              type: 'button',
              className: 'ep-meta-link',
              title: `Filter +host:${hostVal} · Alt+Click -host:${hostVal}`,
              onClick: (ev) => {
                ev.stopPropagation();
                applyQueryChange(toggleFacetToken(state.q, 'host', hostVal, ev.altKey), true);
              },
            },
            `ssh ${hostVal}`
          )
        );
      }
    } else if (Array.isArray(ep.commands) && ep.commands.length > 0) {
      const cleanCmds = ep.commands.map(cleanCommandDisplay).filter(Boolean);
      if (cleanCmds.length > 0) {
        pushMeta(el('span', { className: 'ep-meta-item', title: ep.commands[0] }, cleanCmds[0]));
      }
    }

    let childrenDrawer = null;
    if (ep.child_count > 0) {
      const children = Array.isArray(ep.children) ? ep.children : [];
      childrenDrawer = el('div', { className: 'ep-subagents-drawer', hidden: true });
      for (const ch of children.slice(0, 24)) {
        childrenDrawer.appendChild(
          el(
            'button',
            {
              type: 'button',
              className: 'subagent-row',
              onClick: (ev) => {
                ev.stopPropagation();
                openSessionReader(ch.harness || ep.harness, ch.id, undefined, { pushHistory: true });
              },
            },
            el('span', { className: 'harness-tag', hc: harnessColor(ch.harness || ep.harness) }, `[${cleanAgentLabel(ch)}]`),
            el('span', { className: 'subagent-title' }, ch.title || ch.short_id || ch.id),
            el('span', { className: 'facet-count' }, ch.short_id || '')
          )
        );
      }

      pushMeta(
        el(
          'button',
          {
            type: 'button',
            className: 'ep-meta-link',
            'aria-expanded': 'false',
            onClick: (ev) => {
              ev.stopPropagation();
              if (!children.length) {
                openSessionReader(ep.harness, ep.id, undefined, { pushHistory: true });
                return;
              }
              const nextOpen = childrenDrawer.hidden;
              childrenDrawer.hidden = !nextOpen;
              ev.currentTarget.setAttribute('aria-expanded', nextOpen ? 'true' : 'false');
              ev.currentTarget.textContent = `${nextOpen ? '▾' : '▸'} ${fmtNum(ep.child_count)} subagent${ep.child_count === 1 ? '' : 's'}`;
            },
          },
          `▸ ${fmtNum(ep.child_count)} subagent${ep.child_count === 1 ? '' : 's'}`
        )
      );
    }

    const hitsCount = Array.isArray(ep.turn_hits) ? ep.turn_hits.length : 0;
    if (hitsCount > 0) {
      pushMeta(el('span', { className: 'ep-meta-item' }, `${fmtNum(hitsCount)} hits / ${fmtNum(ep.total_turns || 0)}t`));
    } else if (ep.words > 0) {
      pushMeta(el('span', { className: 'ep-meta-item' }, `${fmtNum(ep.words)} words`));
    }

    if (ep.is_preserved) {
      pushMeta(el('span', { className: 'ep-deleted', title: 'Deleted by agent, kept by deja' }, 'deleted'));
    }
    if (ep.lifecycle) {
      pushMeta(el('span', { className: 'ep-lifecycle', dataset: { state: ep.lifecycle } }, ep.lifecycle));
    }

    const safeWebURL = safeExternalURL(ep.web_url);
    const resumeCmd = safeResumeCommand(ep);
    const canOpen = isOpenable(ep);
    const showAgyWeb = ep.harness === 'antigravity' && Boolean(safeWebURL);
    const showFallbackWeb = !canOpen && !showAgyWeb && Boolean(safeWebURL);

    const rowActions = el(
      'div',
      { className: 'ep-row-actions' },
      canOpen
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act row-act-primary row-act-open',
              title: openTooltip(ep, 'auto'),
              'aria-label': openTooltip(ep, 'auto'),
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                triggerOpenSession(ep, 'auto', ev.currentTarget);
              },
            },
            'Open ↗'
          )
        : null,
      showAgyWeb
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act',
              title: openTooltip(ep, 'agy-web'),
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                triggerOpenSession(ep, 'agy-web', ev.currentTarget);
              },
            },
            'agy-web ↗'
          )
        : null,
      showFallbackWeb
        ? el(
            'a',
            {
              className: 'row-act',
              href: safeWebURL,
              target: '_blank',
              rel: 'noopener noreferrer',
              onClick: (ev) => ev.stopPropagation(),
            },
            'web ↗'
          )
        : null,
      el(
        'button',
        {
          type: 'button',
          className: canOpen ? 'row-act' : 'row-act row-act-primary',
          onClick: (ev) => {
            ev.stopPropagation();
            selectEpisode(index, false);
            openSessionReader(ep.harness, ep.id, hottestTurnForEpisode(ep), { pushHistory: true });
          },
        },
        'Read'
      ),
      resumeCmd
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act',
              title: resumeCmd,
              onClick: (ev) => {
                ev.stopPropagation();
                copyText(resumeCmd, ev.currentTarget, 'Copied resume');
              },
            },
            'Copy'
          )
        : null,
      el(
        'button',
        {
          type: 'button',
          className: 'row-act',
          title: ep.id,
          onClick: (ev) => {
            ev.stopPropagation();
            copyText(ep.id, ev.currentTarget, 'Copied ID');
          },
        },
        'ID'
      )
    );

    const footRow = el('div', { className: 'ep-foot' }, metaInline, rowActions);

    return el(
      'article',
      {
        className: isSelected ? 'ep-row is-selected' : 'ep-row',
        hc,
        role: 'listitem',
        tabindex: '0',
        dataset: { index },
        onClick: () => {
          selectEpisode(index, false);
          openSessionReader(ep.harness, ep.id, hottestTurnForEpisode(ep), { pushHistory: true });
        },
        onKeydown: (ev) => {
          if (ev.key === 'Enter') {
            if (ev.target instanceof Element && ev.target.closest('button, a')) return;
            ev.preventDefault();
            ev.stopPropagation();
            selectEpisode(index, false);
            openSessionReader(ep.harness, ep.id, hottestTurnForEpisode(ep), { pushHistory: true });
          }
        },
      },
      headRow,
      bodyRow,
      footRow,
      childrenDrawer
    );
  }

  function cloneMoodCat(templateId) {
    const tpl = document.getElementById(templateId);
    if (!tpl || !tpl.content) return null;
    return tpl.content.cloneNode(true);
  }

  function renderEpisodes() {
    const stream = document.getElementById('episodes-stream');
    const moreWrap = document.getElementById('load-more-wrap');
    const moreBtn = document.getElementById('load-more-btn');
    if (!stream) return;
    hideSparkScrub();
    clear(stream);

    if (!state.episodes.length) {
      if (moreWrap) moreWrap.hidden = true;
      const isEmptyIndex = !state.q && state.meta.total_sessions === 0;
      stream.appendChild(
        el(
          'div',
          { className: 'empty-state' },
          cloneMoodCat(isEmptyIndex ? 'tpl-mark-asleep' : 'tpl-mark-nothing'),
          el('p', { className: 'empty-title' }, isEmptyIndex ? 'no sessions indexed yet' : 'nothing matches'),
          el(
            'p',
            { className: 'empty-sub' },
            isEmptyIndex
              ? 'deja sources shows where deja looked'
              : 'try clearing a filter or including subagents'
          ),
          state.q
            ? el(
                'button',
                {
                  type: 'button',
                  className: 'ctrl-btn',
                  onClick: () => applyQueryChange('', true),
                },
                'Reset query'
              )
            : null
        )
      );
      return;
    }

    const frag = document.createDocumentFragment();
    state.episodes.forEach((ep, idx) => {
      frag.appendChild(createEpisodeRow(ep, idx));
    });
    stream.appendChild(frag);

    if (moreWrap && moreBtn) {
      const hasMore = state.episodes.length < state.total;
      moreWrap.hidden = !hasMore;
      if (hasMore) {
        moreBtn.textContent = `Load more (${fmtNum(state.episodes.length)} of ${fmtNum(state.total)})`;
      }
    }
  }

  function selectEpisode(nextIdx, scrollRow) {
    if (!state.episodes.length) {
      state.selectedIndex = -1;
      return;
    }
    const clamped = Math.max(0, Math.min(state.episodes.length - 1, nextIdx));
    state.selectedIndex = clamped;
    const rows = document.querySelectorAll('.ep-row');
    rows.forEach((r, idx) => {
      const active = idx === clamped;
      r.classList.toggle('is-selected', active);
      if (active && scrollRow) {
        r.scrollIntoView({ block: 'nearest', behavior: 'instant' });
      }
    });
  }

  /* ── Dialogue-First Split-Pane Turn Reader (/api/session) ── */

  function computeActiveReaderMatches() {
    const diag = state.reader.dialogueMatchedTurns;
    const all = state.reader.allMatchedTurns;
    if (state.reader.foldWork && diag.length > 0) {
      return diag;
    }
    return all;
  }

  function syncReaderFoldControls() {
    const foldBtn = document.getElementById('reader-fold-work');
    const matchNav = document.getElementById('reader-match-nav');
    const matchPos = document.getElementById('reader-match-pos');

    const allCount = state.reader.allMatchedTurns.length;
    const diagCount = state.reader.dialogueMatchedTurns.length;
    const toolHitCount = Math.max(0, allCount - diagCount);

    if (foldBtn) {
      foldBtn.classList.toggle('is-active', state.reader.foldWork);
      foldBtn.setAttribute('aria-pressed', state.reader.foldWork ? 'true' : 'false');
      if (state.reader.foldWork) {
        foldBtn.textContent = toolHitCount > 0 ? `Show tools (+${fmtNum(toolHitCount)})` : 'Show tools';
      } else {
        foldBtn.textContent = 'Fold tools';
      }
    }

    const matched = state.reader.matchedTurns;
    if (matchNav && matchPos) {
      if (matched.length > 0) {
        matchNav.hidden = false;
        const idx = Math.max(0, state.reader.matchCursor);
        matchPos.textContent = `Hit ${idx + 1} / ${fmtNum(matched.length)}`;
      } else {
        matchNav.hidden = true;
      }
    }
  }

  async function openSessionReader(harness, id, targetTurnIndex, opts) {
    if (!id) return;
    const options = opts || {};
    if (readerAbort) readerAbort.abort();
    readerAbort = new AbortController();
    const mySeq = ++readerSeq;

    const wasOpen = state.reader.open;
    state.reader.open = true;
    state.reader.harness = harness || '';
    state.reader.id = id;
    state.facetsOverlay = false;

    syncShellLayout();
    if (!wasOpen) {
      renderTopicBanner();
    }
    if (options.pushHistory) {
      syncURL(true);
    }

    const aside = document.getElementById('turn-reader');
    const turnsBox = document.getElementById('reader-turns');
    if (aside) aside.hidden = false;
    if (turnsBox) {
      clear(turnsBox);
      turnsBox.appendChild(el('div', { className: 'empty-state' }, 'Reading session…'));
    }

    if (state.view === 'graph' && state.graphData) {
      updateSelectedGraphNode();
    }

    const params = new URLSearchParams({
      harness: harness || '',
      id,
      q: state.q || '',
    });

    try {
      const sess = await fetchJSON(`/api/session?${params.toString()}`, readerAbort.signal);
      if (mySeq !== readerSeq) return;
      state.reader.session = sess;
      state.reader.expandedWorkGroups = new Set();
      state.reader.lineageExpanded = false;

      const messages = Array.isArray(sess.messages) ? sess.messages : [];
      const allMatched = Array.isArray(sess.matched_turns) && sess.matched_turns.length
        ? sess.matched_turns.slice()
        : messages.filter((m) => m.is_match).map((m) => m.turn_index);

      const dialogueMatched = Array.isArray(sess.dialogue_matched_turns)
        ? sess.dialogue_matched_turns.slice()
        : messages
            .filter((m) => m.is_match && !isFoldableTurnMsg(m) && isDialogueRole(m.role))
            .map((m) => m.turn_index);

      state.reader.allMatchedTurns = allMatched;
      state.reader.dialogueMatchedTurns = dialogueMatched;
      state.reader.matchedTurns = computeActiveReaderMatches();

      let jumpTurn = targetTurnIndex;
      if (jumpTurn === undefined || jumpTurn === null) {
        jumpTurn = dialogueMatched.length
          ? dialogueMatched[0]
          : allMatched.length
          ? allMatched[0]
          : null;
      } else if (messages.length > 0 && !messages.some((m) => m.turn_index === jumpTurn)) {
        // On capped marathon sessions (messages_capped=true), snap to nearest retained turn.
        let nearest = messages[0].turn_index;
        let bestDist = Math.abs(nearest - jumpTurn);
        for (const m of messages) {
          const dist = Math.abs(m.turn_index - jumpTurn);
          if (dist < bestDist) {
            bestDist = dist;
            nearest = m.turn_index;
          }
        }
        jumpTurn = nearest;
      }

      if (options.forceExpandTurn !== null && options.forceExpandTurn !== undefined) {
        markWorkGroupExpandedForTurn(messages, options.forceExpandTurn);
      }
      if (jumpTurn !== null && jumpTurn !== undefined) {
        const targetMsg = messages.find((m) => m.turn_index === jumpTurn);
        if (targetMsg && isFoldableTurnMsg(targetMsg)) {
          markWorkGroupExpandedForTurn(messages, jumpTurn);
        }
      }

      const activeMatches = state.reader.matchedTurns;
      state.reader.matchCursor = activeMatches.indexOf(jumpTurn);
      if (state.reader.matchCursor === -1 && activeMatches.length > 0) {
        state.reader.matchCursor = 0;
      }

      renderSessionReader(jumpTurn);
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      if (turnsBox) {
        clear(turnsBox);
        turnsBox.appendChild(
          el(
            'div',
            { className: 'empty-state' },
            el('p', { className: 'empty-title' }, 'could not load session'),
            el('p', { className: 'empty-sub' }, err.message || 'session unavailable')
          )
        );
      }
    }
  }

  function markWorkGroupExpandedForTurn(messages, targetTurn) {
    let i = 0;
    while (i < messages.length) {
      if (!isFoldableTurnMsg(messages[i])) {
        i++;
        continue;
      }
      const startTurn = messages[i].turn_index;
      let contains = false;
      while (i < messages.length && isFoldableTurnMsg(messages[i])) {
        if (messages[i].turn_index === targetTurn) contains = true;
        i++;
      }
      if (contains) {
        state.reader.expandedWorkGroups.add(startTurn);
        return;
      }
    }
  }

  function closeSessionReader(opts) {
    const options = opts || {};
    if (readerAbort) readerAbort.abort();
    const wasOpen = state.reader.open;
    state.reader.open = false;
    state.reader.harness = '';
    state.reader.id = '';
    state.reader.session = null;
    state.facetsOverlay = false;
    workGroupControllers.clear();

    const aside = document.getElementById('turn-reader');
    if (aside) aside.hidden = true;

    syncShellLayout();
    if (wasOpen) {
      renderTopicBanner();
    }
    if (options.pushHistory !== false) {
      syncURL(true);
    }
    if (state.view === 'graph' && state.graphData) {
      updateSelectedGraphNode();
    }
  }

  function sliceSpans(spans, sliceStart, sliceEnd) {
    if (!spans || !spans.length || sliceEnd <= sliceStart) return [];
    const len = sliceEnd - sliceStart;
    const out = [];
    for (let i = 0; i < spans.length; i++) {
      const s = spans[i][0];
      const e = spans[i][1];
      if (e <= sliceStart) continue;
      if (s >= sliceEnd) break;
      const rs = Math.max(0, s - sliceStart);
      const re = Math.min(len, e - sliceStart);
      if (re > rs) out.push([rs, re]);
    }
    return out;
  }

  function extractSourceDomains(sourcesText, maxDomains) {
    const domains = [];
    const seen = new Set();
    const pushHost = (rawHost) => {
      const clean = String(rawHost || '')
        .trim()
        .toLowerCase()
        .replace(/^www\./, '')
        .replace(/[.,;:)\]]+$/, '');
      if (!clean || !clean.includes('.') || seen.has(clean)) return;
      seen.add(clean);
      domains.push(clean);
    };

    const tickRe = /`\(([^`\s()]+)\)`/g;
    let m;
    while ((m = tickRe.exec(sourcesText)) !== null && domains.length < maxDomains) {
      pushHost(m[1]);
    }
    if (domains.length < maxDomains) {
      const urlRe = /https?:\/\/([^\s/)\]`]+)/gi;
      while ((m = urlRe.exec(sourcesText)) !== null && domains.length < maxDomains) {
        pushHost(m[1]);
      }
    }
    return domains;
  }

  function summarizeSourcesFold(sourcesText) {
    const lines = String(sourcesText || '')
      .split('\n')
      .map((l) => l.trim())
      .filter(Boolean);
    let itemCount = 0;
    for (const line of lines) {
      if (/^(?:[-*+]|\d+\.)\s+/.test(line)) itemCount++;
    }
    if (itemCount === 0) itemCount = lines.length;
    const domains = extractSourceDomains(sourcesText, 3);
    const base = itemCount > 0 ? `${fmtNum(itemCount)} source${itemCount === 1 ? '' : 's'}` : 'Sources';
    return domains.length ? `${base} · ${domains.join(', ')}` : base;
  }

  function summarizeThoughtsFold(thoughtsText) {
    const lines = String(thoughtsText || '')
      .split('\n')
      .map((l) => l.trim())
      .filter(Boolean);
    if (!lines.length) return 'Thinking';
    const first = lines[0]
      .replace(/^\*\*|\*\*$/g, '')
      .replace(/^#+\s*/, '')
      .trim();
    if (!first) return 'Thinking';
    const clipped = first.length > 48 ? `${first.slice(0, 47).trimEnd()}…` : first;
    return `Thinking · ${clipped}`;
  }

  function findDoubleNewline(str, fromIdx, endIdx) {
    const idx = str.indexOf('\n\n', fromIdx);
    return idx !== -1 && idx < endIdx ? idx : -1;
  }

  function skipNewlines(str, fromIdx, endIdx) {
    let idx = fromIdx;
    while (idx < endIdx && (str[idx] === '\n' || str[idx] === '\r')) {
      idx++;
    }
    return idx;
  }

  function trimSliceRange(str, startIdx, endIdx) {
    let s = startIdx;
    let e = endIdx;
    while (s < e && (str[s] === '\n' || str[s] === '\r')) s++;
    while (e > s && (str[e - 1] === '\n' || str[e - 1] === '\r' || str[e - 1] === ' ' || str[e - 1] === '\t')) e--;
    if (e <= s) return null;
    return { start: s, end: e, text: str.slice(s, e) };
  }

  // Splits Carve (.crv) inline [Thinking]\n... and \n\nSources:\n... sections inside
  // assistant/model messages while preserving exact UTF-16 code-unit offsets for <mark>.
  function splitCarveAssistantSections(rawBody, harness) {
    const len = rawBody.length;
    if (!len) return null;

    const h = String(harness || '').toLowerCase();
    const isCarveHarness = h === 'gemini-web' || h === 'ai-mode' || h === 'carve';

    let bodyBeforeSourcesEnd = len;
    let sourcesRange = null;

    if (rawBody.startsWith('Sources:\n')) {
      const srcStart = 'Sources:\n'.length;
      const tailTrim = rawBody.slice(srcStart).trimStart();
      if (tailTrim && (isCarveHarness || /^(?:[-*+]|\d+\.|\[|https?:\/\/)/.test(tailTrim))) {
        bodyBeforeSourcesEnd = 0;
        sourcesRange = trimSliceRange(rawBody, srcStart, len);
      }
    } else {
      const srcMarker = '\n\nSources:\n';
      const srcIdx = rawBody.lastIndexOf(srcMarker);
      if (srcIdx !== -1) {
        const srcStart = srcIdx + srcMarker.length;
        const tailTrim = rawBody.slice(srcStart).trimStart();
        if (tailTrim && (isCarveHarness || /^(?:[-*+]|\d+\.|\[|https?:\/\/)/.test(tailTrim))) {
          bodyBeforeSourcesEnd = srcIdx;
          sourcesRange = trimSliceRange(rawBody, srcStart, len);
        }
      }
    }

    let proseStart = 0;
    let thoughtsRange = null;
    const thinkPrefix = '[Thinking]\n';

    if (bodyBeforeSourcesEnd > thinkPrefix.length && rawBody.startsWith(thinkPrefix)) {
      const contentStart = thinkPrefix.length;
      const firstSep = findDoubleNewline(rawBody, contentStart, bodyBeforeSourcesEnd);
      if (firstSep === -1) {
        thoughtsRange = trimSliceRange(rawBody, contentStart, bodyBeforeSourcesEnd);
        proseStart = bodyBeforeSourcesEnd;
      } else {
        let thoughtsEnd = firstSep;
        const firstHeading = rawBody.slice(contentStart, firstSep).trim();
        if (/^\*\*[^*\n]{2,100}\*\*$/.test(firstHeading)) {
          let cursor = contentStart;
          while (cursor < bodyBeforeSourcesEnd) {
            const hEnd = findDoubleNewline(rawBody, cursor, bodyBeforeSourcesEnd);
            if (hEnd === -1) break;
            const hLine = rawBody.slice(cursor, hEnd).trim();
            if (!/^\*\*[^*\n]{2,100}\*\*$/.test(hLine)) break;
            const pStart = skipNewlines(rawBody, hEnd, bodyBeforeSourcesEnd);
            if (pStart >= bodyBeforeSourcesEnd) {
              thoughtsEnd = bodyBeforeSourcesEnd;
              break;
            }
            const pEnd = findDoubleNewline(rawBody, pStart, bodyBeforeSourcesEnd);
            const paraEnd = pEnd === -1 ? bodyBeforeSourcesEnd : pEnd;
            const para = rawBody.slice(pStart, paraEnd).trim();
            if (!para || /^(?:[-*+]\s|\d+\.\s|#|```|~~~|\||:::)/.test(para)) {
              break;
            }
            if (
              cursor > contentStart &&
              !/^(?:I(?:'m|'ve|'ll|'d|\s+am|\s+have|\s+will|\s+need|\s+should|\s+can|\s+want|\s+see)\b|My\b|Now\b|Let(?:'s|\s+me)\b|The\s+user\b|This\b|First\b|Next\b|Finally\b|Looking\b|Focusing\b|Considering\b|Shifting\b|Building\b|Checking\b|Evaluating\b|Exploring\b|Crafting\b|Refining\b|Translating\b|Aiming\b|We\b)/.test(para)
            ) {
              break;
            }
            thoughtsEnd = paraEnd;
            if (pEnd === -1) break;
            cursor = skipNewlines(rawBody, paraEnd, bodyBeforeSourcesEnd);
          }
        }
        thoughtsRange = trimSliceRange(rawBody, contentStart, thoughtsEnd);
        proseStart = skipNewlines(rawBody, thoughtsEnd, bodyBeforeSourcesEnd);
      }
    }

    if (!thoughtsRange && !sourcesRange) return null;
    const proseRange = trimSliceRange(rawBody, proseStart, bodyBeforeSourcesEnd);
    return {
      thoughts: thoughtsRange,
      prose: proseRange,
      sources: sourcesRange,
    };
  }

  function buildInlineFoldNode(kind, labelBase, sliceText, subSpans, initialOpen) {
    let isOpen = Boolean(initialOpen);
    let rendered = false;
    const matchCount = Array.isArray(subSpans) ? subSpans.length : 0;

    const bodyWrap = el('div', { className: 'work-group-body', hidden: !isOpen });
    const summarySpan = el(
      'span',
      { className: 'work-group-summary' },
      `${isOpen ? '▾' : '▸'} ${labelBase}`
    );
    const hitsSpan = matchCount > 0
      ? el('span', { className: 'work-group-hits' }, `· ${fmtNum(matchCount)} match${matchCount === 1 ? '' : 'es'}`)
      : null;

    const populate = () => {
      if (rendered) return;
      rendered = true;
      renderFormattedHighlighted(bodyWrap, sliceText, subSpans, []);
    };

    let wrapDiv = null;
    const toggleBtn = el(
      'button',
      {
        type: 'button',
        className: 'work-group-toggle',
        'aria-expanded': isOpen ? 'true' : 'false',
        onClick: () => {
          isOpen = !isOpen;
          if (isOpen) populate();
          bodyWrap.hidden = !isOpen;
          if (wrapDiv) wrapDiv.classList.toggle('is-open', isOpen);
          toggleBtn.setAttribute('aria-expanded', isOpen ? 'true' : 'false');
          summarySpan.textContent = `${isOpen ? '▾' : '▸'} ${labelBase}`;
        },
      },
      summarySpan,
      hitsSpan
    );

    if (isOpen) populate();
    wrapDiv = el(
      'div',
      {
        className: isOpen ? 'turn-inline-fold is-open' : 'turn-inline-fold',
        dataset: { foldKind: kind },
      },
      toggleBtn,
      bodyWrap
    );

    const ensureOpen = () => {
      if (!isOpen) {
        isOpen = true;
        populate();
        bodyWrap.hidden = false;
        wrapDiv.classList.add('is-open');
        toggleBtn.setAttribute('aria-expanded', 'true');
        summarySpan.textContent = `▾ ${labelBase}`;
      }
    };

    return { node: wrapDiv, ensureOpen };
  }

  function summarizeWorkRun(run) {
    const scent = [];
    const seen = new Set();
    let matchCount = 0;
    let thoughtsOnly = run.length > 0;
    let sourcesOnly = run.length > 0;
    let carveAuxOnly = run.length > 0;

    for (const m of run) {
      if (m.is_match) matchCount++;
      const role = String(m.role || '').toLowerCase();
      if (role !== 'thoughts' && role !== 'thinking') thoughtsOnly = false;
      if (role !== 'sources') sourcesOnly = false;
      if (role !== 'thoughts' && role !== 'thinking' && role !== 'sources') carveAuxOnly = false;

      if (scent.length >= 3) continue;
      const rawText = String(m.text || '');
      const firstLine = rawText.split('\n')[0].trim();
      if (!firstLine) continue;

      if (role === 'files' || role === 'edit') {
        const token = firstLine.split(/\s+/)[0] || '';
        const leaf = leafName(token);
        if (leaf && !seen.has(leaf)) {
          seen.add(leaf);
          scent.push(leaf);
        }
      } else if (role === 'command') {
        const clean = cleanCommandDisplay(firstLine);
        if (clean) {
          const shortCmd = clean.split(/\s+/).slice(0, 2).join(' ');
          if (shortCmd && !seen.has(shortCmd)) {
            seen.add(shortCmd);
            scent.push(shortCmd);
          }
        }
      } else if (role === 'sources') {
        for (const dom of extractSourceDomains(rawText, 3 - scent.length)) {
          if (!seen.has(dom)) {
            seen.add(dom);
            scent.push(dom);
          }
        }
      } else if (role === 'thoughts' || role === 'thinking') {
        const head = firstLine.replace(/^\*\*|\*\*$/g, '').replace(/^#+\s*/, '').trim();
        if (head) {
          const clipped = head.length > 36 ? `${head.slice(0, 35).trimEnd()}…` : head;
          if (!seen.has(clipped)) {
            seen.add(clipped);
            scent.push(clipped);
          }
        }
      }
    }

    let label = `${fmtNum(run.length)} tool step${run.length === 1 ? '' : 's'}`;
    if (thoughtsOnly) {
      label = run.length === 1 ? 'Thinking' : `${fmtNum(run.length)} thinking blocks`;
    } else if (sourcesOnly) {
      if (run.length === 1) {
        return { label: summarizeSourcesFold(String(run[0].text || '')), scent: [], matchCount };
      }
      label = `${fmtNum(run.length)} source blocks`;
    } else if (carveAuxOnly) {
      label = `${fmtNum(run.length)} reference blocks`;
    }

    return { label, scent, matchCount };
  }

  function buildTurnItemNode(msg, sess, jumpTurnIndex) {
    const tIdx = Number(msg.turn_index ?? 0);
    const role = String(msg.role || 'assistant').toLowerCase();
    const isUser = role === 'user';
    const isAsst = role === 'assistant' || role === 'model';
    const isWork = isFoldableTurnMsg(msg);
    const isMatch = Boolean(msg.is_match);

    const rawBody = String(msg.text || '');
    const contentChildren = [];

    const carveParts = !isWork && isAsst ? splitCarveAssistantSections(rawBody, sess && sess.harness) : null;
    if (carveParts) {
      const fullSpans = normalizeSpans(rawBody.length, msg.highlights, isMatch ? state.terms : [], rawBody);
      const proseSpans = carveParts.prose ? sliceSpans(fullSpans, carveParts.prose.start, carveParts.prose.end) : [];
      const proseHasHit = proseSpans.length > 0;
      const autoOpenCallbacks = [];

      if (carveParts.thoughts) {
        const thSpans = sliceSpans(fullSpans, carveParts.thoughts.start, carveParts.thoughts.end);
        const openByDefault = !state.reader.foldWork || (isMatch && tIdx === jumpTurnIndex && !proseHasHit && thSpans.length > 0);
        const thFold = buildInlineFoldNode(
          'thoughts',
          summarizeThoughtsFold(carveParts.thoughts.text),
          carveParts.thoughts.text,
          thSpans,
          openByDefault
        );
        contentChildren.push(thFold.node);
        if (!proseHasHit && thSpans.length > 0) {
          autoOpenCallbacks.push(thFold.ensureOpen);
        }
      }

      if (carveParts.prose) {
        const bodyDiv = el('div', { className: 'turn-body' });
        renderFormattedHighlighted(bodyDiv, carveParts.prose.text, proseSpans, []);
        contentChildren.push(bodyDiv);
      }

      if (carveParts.sources) {
        const srcSpans = sliceSpans(fullSpans, carveParts.sources.start, carveParts.sources.end);
        const openByDefault = !state.reader.foldWork || (isMatch && tIdx === jumpTurnIndex && !proseHasHit && srcSpans.length > 0);
        const srcFold = buildInlineFoldNode(
          'sources',
          summarizeSourcesFold(carveParts.sources.text),
          carveParts.sources.text,
          srcSpans,
          openByDefault
        );
        contentChildren.push(srcFold.node);
        if (!proseHasHit && srcSpans.length > 0) {
          autoOpenCallbacks.push(srcFold.ensureOpen);
        }
      }

      if (autoOpenCallbacks.length > 0) {
        const prevCtrl = workGroupControllers.get(tIdx);
        workGroupControllers.set(tIdx, () => {
          if (prevCtrl) prevCtrl();
          for (const fn of autoOpenCallbacks) fn();
        });
      }
    } else {
      const bodyDiv = el('div', { className: 'turn-body' });
      const lines = rawBody.split('\n');
      const shouldClip = isWork && lines.length > TOOL_CLIP_LINES;

      if (shouldClip) {
        const clippedText = lines.slice(0, TOOL_CLIP_LINES).join('\n');
        renderFormattedHighlighted(bodyDiv, clippedText, msg.highlights, isMatch ? state.terms : []);
        const moreCount = lines.length - TOOL_CLIP_LINES;
        const clipBtn = el(
          'button',
          {
            type: 'button',
            className: 'turn-clip-btn',
            onClick: () => {
              renderFormattedHighlighted(bodyDiv, rawBody, msg.highlights, isMatch ? state.terms : []);
            },
          },
          `… ${fmtNum(moreCount)} more line${moreCount === 1 ? '' : 's'} · Show all`
        );
        bodyDiv.appendChild(clipBtn);
      } else {
        renderFormattedHighlighted(bodyDiv, rawBody, msg.highlights, isMatch ? state.terms : []);
      }
      contentChildren.push(bodyDiv);
    }

    const itemClasses = [
      'turn-item',
      isUser ? 'is-user' : '',
      isAsst ? 'is-assistant' : '',
      isWork ? 'is-work' : '',
      isMatch ? 'is-match' : '',
      tIdx === jumpTurnIndex ? 'is-active-hit' : '',
    ]
      .filter(Boolean)
      .join(' ');

    return el(
      'article',
      {
        className: itemClasses,
        id: `reader-turn-${tIdx}`,
        dataset: { turnIndex: tIdx },
      },
      el(
        'div',
        { className: 'turn-head' },
        el(
          'div',
          { className: 'ep-head-left' },
          el('span', { className: 'turn-role-badge' }, roleLabel(role, sess.harness)),
          el('span', { className: 'ep-turns-quiet' }, `#${tIdx}`)
        ),
        msg.time ? el('time', { className: 'turn-time', title: msg.time }, fmtTime(msg.time)) : null
      ),
      contentChildren
    );
  }

  function renderReaderLineage(sess) {
    const lineageEl = document.getElementById('reader-lineage');
    if (!lineageEl) return;
    clear(lineageEl);

    const children = Array.isArray(sess.children) ? sess.children : [];
    const hasParent = Boolean(sess.parent && sess.parent.id);
    if (!hasParent && !children.length) {
      lineageEl.hidden = true;
      return;
    }

    lineageEl.hidden = false;
    const bar = el('div', { className: 'lineage-bar' });
    let drawer = null;

    if (hasParent) {
      bar.appendChild(
        el(
          'button',
          {
            type: 'button',
            className: 'lineage-parent-btn',
            onClick: () =>
              openSessionReader(sess.parent.harness || sess.harness, sess.parent.id, undefined, { pushHistory: true }),
          },
          `↑ Parent: ${sess.parent.title || sess.parent.short_id || sess.parent.id}`
        )
      );
    }

    if (children.length > 0) {
      const populateDrawer = () => {
        if (!drawer || drawer.childNodes.length > 0) return;
        const frag = document.createDocumentFragment();
        for (const ch of children) {
          frag.appendChild(
            el(
              'button',
              {
                type: 'button',
                className: 'subagent-row',
                onClick: () => openSessionReader(ch.harness || sess.harness, ch.id, undefined, { pushHistory: true }),
              },
              el('span', { className: 'harness-tag', hc: harnessColor(ch.harness || sess.harness) }, `[${cleanAgentLabel(ch)}]`),
              el('span', { className: 'subagent-title' }, ch.title || ch.short_id || ch.id),
              el('span', { className: 'facet-count' }, ch.short_id || String(ch.id || '').slice(0, 8))
            )
          );
        }
        drawer.appendChild(frag);
      };

      const toggleBtn = el(
        'button',
        {
          type: 'button',
          className: 'lineage-toggle',
          'aria-expanded': state.reader.lineageExpanded ? 'true' : 'false',
          onClick: () => {
            state.reader.lineageExpanded = !state.reader.lineageExpanded;
            const open = state.reader.lineageExpanded;
            toggleBtn.setAttribute('aria-expanded', open ? 'true' : 'false');
            toggleBtn.textContent = `${open ? '▾' : '▸'} ${fmtNum(children.length)} subagent${children.length === 1 ? '' : 's'}`;
            if (drawer) {
              if (open) populateDrawer();
              drawer.hidden = !open;
            }
          },
        },
        `${state.reader.lineageExpanded ? '▾' : '▸'} ${fmtNum(children.length)} subagent${children.length === 1 ? '' : 's'}`
      );
      bar.appendChild(toggleBtn);

      drawer = el('div', { className: 'lineage-drawer', hidden: !state.reader.lineageExpanded });
      if (state.reader.lineageExpanded) populateDrawer();
    }

    lineageEl.appendChild(bar);
    if (drawer) lineageEl.appendChild(drawer);
  }

  function renderSessionReader(jumpTurnIndex) {
    const sess = state.reader.session;
    if (!sess) return;
    workGroupControllers.clear();

    const hTag = document.getElementById('reader-harness');
    const titleEl = document.getElementById('reader-title');
    const metaEl = document.getElementById('reader-meta');
    const webLink = document.getElementById('reader-web-link');
    const turnsBox = document.getElementById('reader-turns');

    if (hTag) {
      hTag.textContent = `[${sess.harness || 'agent'}]`;
      hTag.style.setProperty('--hc', harnessColor(sess.harness, sess.harness_color));
    }
    if (titleEl) {
      titleEl.textContent = sess.title || sess.short_id || sess.id;
      titleEl.title = sess.title || sess.id;
    }
    if (metaEl) {
      const bits = [
        shortProject(sess.project) || '(unscoped)',
        fmtTime(sess.updated),
        `${fmtNum(sess.messages_total || (sess.messages || []).length)} turns`,
        sess.words ? `${fmtNum(sess.words)} words` : '',
        sess.short_id || String(sess.id || '').slice(0, 8),
      ].filter(Boolean);
      metaEl.textContent = bits.join(' · ');
    }

    const openBtn = document.getElementById('reader-open-btn');
    const canOpen = isOpenable(sess);
    showReaderOpenStatus('', '');
    if (openBtn) {
      delete openBtn.dataset.state;
      openBtn.disabled = false;
      openBtn.removeAttribute('aria-busy');
      if (canOpen) {
        openBtn.hidden = false;
        openBtn.title = openTooltip(sess, 'auto');
        openBtn.setAttribute('aria-label', openTooltip(sess, 'auto'));
      } else {
        openBtn.hidden = true;
      }
    }

    if (webLink) {
      delete webLink.dataset.state;
      webLink.disabled = false;
      webLink.removeAttribute('aria-busy');
      const safeURL = safeExternalURL(sess.web_url);
      const isAgyWeb = sess.harness === 'antigravity' && Boolean(safeURL);
      const isFallbackWeb = !canOpen && !isAgyWeb && Boolean(safeURL);
      if (isAgyWeb) {
        webLink.textContent = 'agy-web ↗';
        webLink.title = openTooltip(sess, 'agy-web');
        webLink.hidden = false;
      } else if (isFallbackWeb) {
        webLink.textContent = 'web ↗';
        webLink.title = safeURL;
        webLink.hidden = false;
      } else {
        webLink.hidden = true;
      }
    }

    const readerResumeBtn = document.getElementById('reader-copy-resume');
    if (readerResumeBtn) {
      const safeCmd = safeResumeCommand(sess);
      readerResumeBtn.hidden = !safeCmd;
      readerResumeBtn.title = safeCmd;
    }

    syncReaderFoldControls();
    renderReaderLineage(sess);

    if (!turnsBox) return;
    clear(turnsBox);
    const messages = Array.isArray(sess.messages) ? sess.messages : [];
    if (!messages.length) {
      turnsBox.appendChild(el('div', { className: 'empty-state' }, 'Session has no stored turns.'));
      return;
    }

    const frag = document.createDocumentFragment();
    let i = 0;
    while (i < messages.length) {
      const msg = messages[i];
      if (!state.reader.foldWork || !isFoldableTurnMsg(msg)) {
        frag.appendChild(buildTurnItemNode(msg, sess, jumpTurnIndex));
        i++;
        continue;
      }

      // Coalesce contiguous work/tool/aux messages into one quiet 1-line accordion
      const run = [];
      while (i < messages.length && isFoldableTurnMsg(messages[i])) {
        run.push(messages[i]);
        i++;
      }

      const startTurn = Number(run[0].turn_index ?? 0);
      const { label: groupLabel, scent, matchCount } = summarizeWorkRun(run);
      const scentSuffix = scent.length ? ` · ${scent.join(', ')}` : '';
      let isOpen = state.reader.expandedWorkGroups.has(startTurn);
      let renderedBody = false;

      const bodyWrap = el('div', { className: 'work-group-body', hidden: !isOpen });
      const summarySpan = el(
        'span',
        { className: 'work-group-summary' },
        `${isOpen ? '▾' : '▸'} ${groupLabel}${scentSuffix}`
      );
      const hitsSpan = matchCount > 0
        ? el('span', { className: 'work-group-hits' }, `· ${fmtNum(matchCount)} match${matchCount === 1 ? '' : 'es'}`)
        : null;

      const populateRun = () => {
        if (renderedBody) return;
        renderedBody = true;
        const runFrag = document.createDocumentFragment();
        for (const rMsg of run) {
          runFrag.appendChild(buildTurnItemNode(rMsg, sess, jumpTurnIndex));
        }
        bodyWrap.appendChild(runFrag);
      };

      let groupDiv = null;
      const toggleBtn = el(
        'button',
        {
          type: 'button',
          className: 'work-group-toggle',
          'aria-expanded': isOpen ? 'true' : 'false',
          onClick: () => {
            isOpen = !isOpen;
            if (isOpen) {
              state.reader.expandedWorkGroups.add(startTurn);
              populateRun();
            } else {
              state.reader.expandedWorkGroups.delete(startTurn);
            }
            bodyWrap.hidden = !isOpen;
            if (groupDiv) groupDiv.classList.toggle('is-open', isOpen);
            toggleBtn.setAttribute('aria-expanded', isOpen ? 'true' : 'false');
            summarySpan.textContent = `${isOpen ? '▾' : '▸'} ${groupLabel}${scentSuffix}`;
          },
        },
        summarySpan,
        hitsSpan
      );

      if (isOpen) populateRun();
      groupDiv = el(
        'div',
        {
          className: isOpen ? 'turn-work-group is-open' : 'turn-work-group',
          dataset: { startTurn },
        },
        toggleBtn,
        bodyWrap
      );

      const ensureOpen = () => {
        if (!isOpen) {
          isOpen = true;
          state.reader.expandedWorkGroups.add(startTurn);
          populateRun();
          bodyWrap.hidden = false;
          groupDiv.classList.add('is-open');
          toggleBtn.setAttribute('aria-expanded', 'true');
          summarySpan.textContent = `▾ ${groupLabel}${scentSuffix}`;
        }
      };

      for (const rMsg of run) {
        workGroupControllers.set(Number(rMsg.turn_index ?? 0), ensureOpen);
      }

      frag.appendChild(groupDiv);
    }

    turnsBox.appendChild(frag);

    if (jumpTurnIndex !== null && jumpTurnIndex !== undefined) {
      requestAnimationFrame(() => scrollToReaderTurn(jumpTurnIndex));
    }
  }

  function scrollToReaderTurn(turnIndex) {
    const turnsBox = document.getElementById('reader-turns');
    if (!turnsBox) return;
    const expandGroup = workGroupControllers.get(Number(turnIndex));
    if (expandGroup) expandGroup();

    turnsBox.querySelectorAll('.turn-item.is-active-hit').forEach((n) => n.classList.remove('is-active-hit'));
    const target = document.getElementById(`reader-turn-${turnIndex}`);
    if (!target) return;
    target.classList.add('is-active-hit');

    // Scroll #reader-turns directly via scrollTop so window.scrollY is NEVER hijacked,
    // and tall turns anchor at their header (or first <mark>) rather than off-top midpoints.
    const boxRect = turnsBox.getBoundingClientRect();
    const targetRect = target.getBoundingClientRect();
    const viewH = turnsBox.clientHeight || boxRect.height || 0;
    if (viewH <= 0) return;

    const currentScroll = turnsBox.scrollTop || 0;
    const relTop = targetRect.top - boxRect.top;
    let nextScroll;

    if (targetRect.height <= viewH * 0.8) {
      nextScroll = currentScroll + relTop - (viewH - targetRect.height) / 2;
    } else {
      nextScroll = currentScroll + relTop - 12;
      const firstMark = typeof target.querySelector === 'function' ? target.querySelector('mark') : null;
      if (firstMark && typeof firstMark.getBoundingClientRect === 'function') {
        const markRect = firstMark.getBoundingClientRect();
        const markOffsetInTurn = markRect.top - targetRect.top;
        if (markOffsetInTurn > viewH - 56) {
          nextScroll = currentScroll + (markRect.top - boxRect.top) - Math.round(viewH * 0.28);
        }
      }
    }

    turnsBox.scrollTop = Math.max(0, Math.round(nextScroll));
  }

  function stepReaderMatch(delta) {
    const matched = state.reader.matchedTurns;
    if (!state.reader.open || !matched.length) return;
    engageKeyboardNav();
    const len = matched.length;
    state.reader.matchCursor = ((state.reader.matchCursor + delta) % len + len) % len;
    const turnIdx = matched[state.reader.matchCursor];
    syncReaderFoldControls();
    scrollToReaderTurn(turnIdx);
  }

  function toggleReaderFoldWork() {
    if (!state.reader.open) return;
    const currentTurn = state.reader.matchedTurns[state.reader.matchCursor];
    state.reader.foldWork = !state.reader.foldWork;
    state.reader.matchedTurns = computeActiveReaderMatches();
    if (currentTurn !== undefined) {
      const nextIdx = state.reader.matchedTurns.indexOf(currentTurn);
      state.reader.matchCursor = nextIdx >= 0 ? nextIdx : (state.reader.matchedTurns.length ? 0 : -1);
    } else {
      state.reader.matchCursor = state.reader.matchedTurns.length ? 0 : -1;
    }
    const target = state.reader.matchCursor >= 0 ? state.reader.matchedTurns[state.reader.matchCursor] : null;
    renderSessionReader(target);
  }

  /* ── Self-Organizing Topics Directory (/api/topics) ── */

  function currentTopicsCacheKey() {
    return `${state.q}\u0000${state.topicKind}\u0000${state.topicSort}\u0000${state.includeSpawned ? '1' : '0'}`;
  }

  async function loadTopics() {
    if (topicsAbort) topicsAbort.abort();
    topicsAbort = new AbortController();
    const mySeq = ++topicsSeq;
    const reqKey = currentTopicsCacheKey();

    const params = new URLSearchParams({
      q: state.q || '',
      kind: state.topicKind || 'all',
      sort: state.topicSort || 'activity',
      include_spawned: state.includeSpawned ? '1' : '0',
    });

    try {
      const data = await fetchJSON(`/api/topics?${params.toString()}`, topicsAbort.signal);
      if (mySeq !== topicsSeq) return;
      state.topicsData = data;
      state.topicsCacheKey = reqKey;
      state.selectedTopicIndex = -1;
      renderTopics();
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      showStatus(`Topics load failed: ${err.message || 'error'}`, 'error');
    }
  }

  function buildTopicSparklineSVG(rawBins, burstLevel) {
    const bins = Array.isArray(rawBins) && rawBins.length > 0 ? rawBins.slice(0, 12) : new Array(12).fill(0);
    while (bins.length < 12) bins.unshift(0);
    let maxVal = 0;
    for (let i = 0; i < bins.length; i++) {
      const v = Number(bins[i] || 0);
      if (v > maxVal) maxVal = v;
    }

    const svg = svgEl(
      'svg',
      {
        class: 'topic-spark-svg',
        width: '88',
        height: '12',
        viewBox: '0 0 88 12',
        'shape-rendering': 'crispEdges',
        role: 'img',
        'aria-label': `12-week activity sparkline (${bins.join(', ')})`,
      },
      svgEl('line', { x1: '0', y1: '10.5', x2: '88', y2: '10.5', class: 'spark-baseline' })
    );

    if (maxVal <= 0) return svg;

    for (let b = 0; b < 12; b++) {
      const v = Number(bins[b] || 0);
      if (v <= 0) continue;
      const barH = Math.max(1, Math.round((v / maxVal) * 9));
      const y = 10 - barH;
      const isHot = Number(burstLevel || 0) >= 2 && b >= 10;
      svg.appendChild(
        svgEl('rect', {
          x: String(b * 7 + 2),
          y: String(y),
          width: '5',
          height: String(barH),
          class: isHot ? 'topic-spark-bar-hot' : 'topic-spark-bar',
        })
      );
    }
    return svg;
  }

  function topicTitleDistinctFromSlug(title, slug) {
    const normT = String(title || '').toLowerCase().replace(/[\s_-]+/g, '').trim();
    const normS = String(slug || '').toLowerCase().replace(/[\s_-]+/g, '').trim();
    return Boolean(normT && normT !== normS);
  }

  function navigateToTopic(topic) {
    if (!topic || !topic.slug) return;
    const targetQ = topic.query || `+topic:${topic.slug}`;
    if (state.reader.open) {
      closeSessionReader({ pushHistory: false });
    }
    state.view = 'episodes';
    state.q = targetQ;
    const input = document.getElementById('search-input');
    if (input) input.value = targetQ;
    updateControlStates();
    syncURL(true);
    window.scrollTo({ top: 0, behavior: 'instant' });
    runSearch(true);
  }

  function createTopicRow(t, index) {
    const isEmergent = t.kind === 'emergent';
    const driftCount = Number(t.drift_count || 0);
    const burstLevel = Number(t.burst_level || 0);
    const isSelected = index === state.selectedTopicIndex;
    const showDistinctTitle = topicTitleDistinctFromSlug(t.title, t.slug);

    const link = el(
      'a',
      {
        className: 'topic-row-link',
        href: buildTopicHref(t),
        onClick: (ev) => {
          if (!isPlainLeftClick(ev)) {
            ev.stopPropagation();
            return;
          }
          ev.preventDefault();
          ev.stopPropagation();
          navigateToTopic(t);
        },
      },
      `#${t.slug}`,
      showDistinctTitle ? el('span', { className: 'topic-row-title' }, t.title) : null
    );

    const left = el(
      'div',
      { className: 'topic-row-left' },
      link,
      el('span', { className: 'topic-kind-tag', dataset: { kind: isEmergent ? 'emergent' : 'curated' } }, isEmergent ? 'auto' : '5C'),
      t.domain ? el('span', { className: 'topic-row-domain' }, t.domain) : null,
      driftCount > 0
        ? el('span', { className: 'topic-drift-tag', title: `${fmtNum(driftCount)} newer sessions since 5C update` }, `▲ ${fmtNum(driftCount)} drift`)
        : burstLevel >= 2
        ? el('span', { className: 'topic-burst-tag', title: 'Recent burst of activity' }, '▲ surge')
        : null
    );

    const countTooltip = [
      `${fmtNum(t.episode_count || 0)} sessions`,
      t.unique_threads ? `${fmtNum(t.unique_threads)} unique threads` : '',
      t.recent_7d ? `${fmtNum(t.recent_7d)} in 7d` : '',
      t.recent_30d ? `${fmtNum(t.recent_30d)} in 30d` : '',
    ]
      .filter(Boolean)
      .join(' · ');

    const right = el(
      'div',
      { className: 'topic-row-right' },
      buildTopicSparklineSVG(t.bins, burstLevel),
      el('span', { className: 'topic-row-count', title: countTooltip }, `${fmtNum(t.episode_count || 0)}`),
      el('span', { className: 'ep-sep', 'aria-hidden': 'true' }, '·'),
      el(
        'time',
        { className: 'ep-time', datetime: t.last_active || '', title: fmtTime(t.last_active) },
        t.relative_time || fmtTime(t.last_active) || ''
      )
    );

    const headRow = el('div', { className: 'topic-row-head' }, left, right);

    const summaryText = String(t.summary || t.latest_conclusion || '').trim();
    let summaryNode = null;
    if (summaryText) {
      summaryNode = el('div', { className: 'topic-row-summary' });
      renderRichInline(summaryNode, summaryText);
    }

    const metaTokens = [];
    const seenMeta = new Set();
    const addMetaToken = (raw) => {
      const clean = String(raw || '').trim();
      if (!clean) return;
      const key = clean.toLowerCase();
      if (seenMeta.has(key)) return;
      seenMeta.add(key);
      metaTokens.push(clean);
    };

    (Array.isArray(t.subsumed_tags) ? t.subsumed_tags : []).slice(0, 4).forEach(addMetaToken);
    (Array.isArray(t.repos) ? t.repos : []).slice(0, 3).forEach((r) => {
      if (!seenMeta.has(`repo:${String(r).toLowerCase()}`)) addMetaToken(`repo:${r}`);
    });
    (Array.isArray(t.hosts) ? t.hosts : []).slice(0, 2).forEach((h) => {
      if (!seenMeta.has(`host:${String(h).toLowerCase()}`)) addMetaToken(`ssh ${h}`);
    });
    (Array.isArray(t.top_files) ? t.top_files : []).slice(0, 2).forEach((f) => addMetaToken(leafName(f)));
    (Array.isArray(t.top_commands) ? t.top_commands : []).slice(0, 1).forEach((c) => {
      const cleanCmd = cleanCommandDisplay(c) || c;
      addMetaToken(cleanCmd);
    });
    if (metaTokens.length < 3 && Array.isArray(t.signature_terms)) {
      t.signature_terms.slice(0, 4).forEach(addMetaToken);
    }

    let metaRow = null;
    if (metaTokens.length > 0) {
      metaRow = el('div', { className: 'topic-row-meta' });
      metaTokens.slice(0, 7).forEach((tok, i) => {
        if (i > 0) metaRow.appendChild(el('span', { className: 'ep-sep', 'aria-hidden': 'true' }, '·'));
        metaRow.appendChild(el('span', { className: 'ep-meta-item' }, tok));
      });
    }

    const rowClasses = ['topic-row', driftCount > 0 ? 'has-drift' : '', isSelected ? 'is-selected' : '']
      .filter(Boolean)
      .join(' ');

    return el(
      'article',
      {
        className: rowClasses,
        role: 'listitem',
        tabindex: '0',
        dataset: { topicIndex: index },
        onClick: () => navigateToTopic(t),
        onKeydown: (ev) => {
          if (ev.key === 'Enter') {
            if (ev.target instanceof Element && ev.target.closest('button, a')) return;
            ev.preventDefault();
            ev.stopPropagation();
            navigateToTopic(t);
          }
        },
      },
      headRow,
      summaryNode,
      metaRow
    );
  }

  function renderTopics() {
    const stream = document.getElementById('topics-stream');
    const summaryEl = document.getElementById('topics-summary');
    if (!stream) return;
    clear(stream);

    const data = state.topicsData || {};
    const items = Array.isArray(data.topics) ? data.topics : [];
    const curatedCount = Number(data.curated_count || 0);
    const emergentCount = Number(data.emergent_count || 0);
    const driftedCount = Number(data.drifted_count || 0);
    const allCount = curatedCount + emergentCount > 0 ? curatedCount + emergentCount : Number(data.total || items.length);

    document.querySelectorAll('[data-topic-kind]').forEach((btn) => {
      const k = btn.dataset.topicKind;
      btn.classList.toggle('is-active', k === state.topicKind);
      if (k === 'all') btn.textContent = `All (${fmtNum(allCount)})`;
      else if (k === 'emergent') btn.textContent = `Emergent (${fmtNum(emergentCount)})`;
      else if (k === 'drifted') btn.textContent = `Drifted (${fmtNum(driftedCount)})`;
      else if (k === 'curated') btn.textContent = `Curated 5C (${fmtNum(curatedCount)})`;
    });

    document.querySelectorAll('[data-topic-sort]').forEach((btn) => {
      btn.classList.toggle('is-active', btn.dataset.topicSort === state.topicSort);
    });

    if (summaryEl) {
      const ms = typeof data.elapsed_ms === 'number' ? data.elapsed_ms.toFixed(1) : '0.0';
      const covBits = [
        `${fmtNum(data.total ?? items.length)} topics`,
        data.visible_episodes ? `${fmtNum(data.covered_episodes || 0)} / ${fmtNum(data.visible_episodes)} sessions` : '',
        `${ms} ms`,
      ].filter(Boolean);
      summaryEl.textContent = covBits.join(' · ');
    }

    if (!items.length) {
      stream.appendChild(
        el(
          'div',
          { className: 'empty-state' },
          cloneMoodCat('tpl-mark-nothing'),
          el('p', { className: 'empty-title' }, 'no topics match'),
          el('p', { className: 'empty-sub' }, 'try switching to All or clearing the search query')
        )
      );
      return;
    }

    const frag = document.createDocumentFragment();
    items.forEach((t, idx) => {
      frag.appendChild(createTopicRow(t, idx));
    });
    stream.appendChild(frag);
  }

  function selectTopicRow(nextIdx, scrollRow) {
    const items = Array.isArray(state.topicsData && state.topicsData.topics) ? state.topicsData.topics : [];
    if (!items.length) {
      state.selectedTopicIndex = -1;
      return;
    }
    const clamped = Math.max(0, Math.min(items.length - 1, nextIdx));
    state.selectedTopicIndex = clamped;
    const rows = document.querySelectorAll('.topic-row');
    rows.forEach((r, idx) => {
      const active = idx === clamped;
      r.classList.toggle('is-selected', active);
      if (active && scrollRow) {
        r.scrollIntoView({ block: 'nearest', behavior: 'instant' });
      }
    });
  }

  /* ── Tufte / Marey High-Precision Non-Overlapping Swimlane SVG (/api/graph) ── */

  async function loadGraph() {
    if (graphAbort) graphAbort.abort();
    graphAbort = new AbortController();

    const params = new URLSearchParams({
      q: state.q || '',
      days: String(state.graphDays),
      max_lanes: '12',
      max_nodes: '360',
      include_spawned: state.includeSpawned ? '1' : '0',
    });

    try {
      const data = await fetchJSON(`/api/graph?${params.toString()}`, graphAbort.signal);
      state.graphData = data;
      renderSwimlaneGraph();
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      showStatus(`Timeline load failed: ${err.message || 'error'}`, 'error');
    }
  }

  function parseTimestampMs(rawStr) {
    if (!rawStr) return NaN;
    const s = String(rawStr).trim();
    const iso = s.length === 10 ? `${s}T12:00:00Z` : s.replace(' ', 'T');
    const t = Date.parse(iso);
    return Number.isNaN(t) ? NaN : t;
  }

  function cleanLaneTitle(rawLabel) {
    const s = String(rawLabel || '').trim();
    const colon = s.indexOf(':');
    if (colon > 0) {
      const ns = s.slice(0, colon);
      const val = s.slice(colon + 1);
      if (ns === 'repo') return val;
      if (ns === 'topic') return `#${val}`;
      return val;
    }
    return s;
  }

  function packLaneBeehive(laneNodes, maxAllowedBand) {
    const PAD = 1.4;
    const maxBand = maxAllowedBand || 54;
    const placed = [];

    laneNodes.forEach((item, idx) => {
      const { x, effR } = item;
      const neighbors = [];
      for (let i = placed.length - 1; i >= 0; i--) {
        const p = placed[i];
        if (x - p.x >= p.effR + effR + PAD) continue;
        neighbors.push(p);
      }

      if (!neighbors.length) {
        item.dy = 0;
        placed.push(item);
        return;
      }

      const candidates = [0];
      for (const p of neighbors) {
        const minDist = p.effR + effR + PAD;
        const dx = x - p.x;
        if (dx < minDist) {
          const vy = Math.sqrt(minDist * minDist - dx * dx);
          candidates.push(p.dy - vy, p.dy + vy);
        }
      }

      const validFree = [];
      for (const cand of candidates) {
        if (cand < -maxBand || cand > maxBand) continue;
        let ok = true;
        for (const p of neighbors) {
          if (Math.hypot(x - p.x, cand - p.dy) < p.effR + effR + PAD - 0.04) {
            ok = false;
            break;
          }
        }
        if (ok) validFree.push(cand);
      }

      if (validFree.length > 0) {
        const preferPositive = idx % 2 === 1;
        validFree.sort((a, b) => {
          const da = Math.abs(a);
          const db = Math.abs(b);
          if (Math.abs(da - db) > 0.25) return da - db;
          const aSignScore = preferPositive ? (a >= 0 ? 0 : 1) : (a <= 0 ? 0 : 1);
          const bSignScore = preferPositive ? (b >= 0 ? 0 : 1) : (b <= 0 ? 0 : 1);
          return aSignScore - bSignScore;
        });
        item.dy = validFree[0];
      } else {
        // Fine 25-step grid fallback minimizing overlap on extreme same-minute bursts
        let bestDy = 0;
        let bestCost = Infinity;
        for (let k = 0; k < 25; k++) {
          const cand = -maxBand + (k / 24) * (2 * maxBand);
          let overlapCost = Math.abs(cand) * 0.015;
          for (const p of neighbors) {
            const minDist = p.effR + effR + PAD;
            const d = Math.hypot(x - p.x, cand - p.dy);
            if (d < minDist) {
              overlapCost += (minDist - d) * (minDist - d);
            }
          }
          if (overlapCost < bestCost) {
            bestCost = overlapCost;
            bestDy = cand;
          }
        }
        item.dy = bestDy;
      }

      placed.push(item);
    });

    let maxExtent = 0;
    for (const it of laneNodes) {
      const ext = Math.abs(it.dy) + it.effR;
      if (ext > maxExtent) maxExtent = ext;
    }
    return Math.max(38, Math.min(124, Math.ceil((maxExtent + 6) * 2)));
  }

  function updateSelectedGraphNode() {
    const svg = document.getElementById('swimlane-svg');
    if (!svg) return;
    const activeId = state.reader.open ? state.reader.id : '';
    svg.querySelectorAll('.svg-node-group').forEach((g) => {
      g.classList.toggle('is-selected-node', Boolean(activeId && g.getAttribute('data-node-id') === activeId));
    });
  }

  function renderSwimlaneGraph() {
    const svg = document.getElementById('swimlane-svg');
    const summaryEl = document.getElementById('graph-summary');
    const legendEl = document.getElementById('graph-legend');
    const tooltip = document.getElementById('graph-tooltip');
    if (!svg) return;
    clear(svg);
    delete svg.dataset.hoverChain;
    if (tooltip) tooltip.hidden = true;

    const data = state.graphData || {};
    const rawLanes = Array.isArray(data.lanes) ? data.lanes : [];
    const nodes = Array.isArray(data.nodes) ? data.nodes : [];
    const edges = Array.isArray(data.edges) ? data.edges : [];

    // Filter out any empty lanes as defense-in-depth
    const nodesByLaneId = new Map();
    for (const n of nodes) {
      if (!nodesByLaneId.has(n.lane)) nodesByLaneId.set(n.lane, []);
      nodesByLaneId.get(n.lane).push(n);
    }
    const lanes = rawLanes.filter((l) => nodesByLaneId.has(l.id));

    if (summaryEl) {
      summaryEl.textContent = `${fmtNum(lanes.length)} lanes · ${fmtNum(nodes.length)} sessions · ${fmtNum(edges.length)} lineage arcs`;
    }

    if (legendEl) {
      clear(legendEl);
      const seenHarnesses = new Map();
      for (const n of nodes) {
        if (n.harness && !seenHarnesses.has(n.harness)) {
          seenHarnesses.set(n.harness, harnessColor(n.harness, n.harness_color));
        }
      }
      for (const [h, col] of seenHarnesses.entries()) {
        legendEl.appendChild(
          el('span', { className: 'legend-item' }, el('i', { className: 'legend-dot', hc: col }), h)
        );
      }
      legendEl.appendChild(el('span', { className: 'legend-item' }, el('i', { className: 'legend-dot' }), 'edits'));
      legendEl.appendChild(el('span', { className: 'legend-item' }, el('i', { className: 'legend-hollow' }), 'chat/read'));
      legendEl.appendChild(el('span', { className: 'legend-item' }, '◌ subagents'));
      legendEl.appendChild(el('span', { className: 'legend-item' }, '— lineage · -- continuation'));
    }

    if (!lanes.length || !nodes.length) {
      svg.setAttribute('viewBox', '0 0 800 160');
      svg.setAttribute('height', '160');
      svg.appendChild(
        svgEl('text', { x: 400, y: 86, 'text-anchor': 'middle', class: 'svg-axis-label' }, 'nothing in this time window')
      );
      return;
    }

    const LEFT_PAD = 224;
    const RIGHT_PAD = 32;
    const TOP_PAD = 32;
    const BOTTOM_PAD = 20;
    const W = 1120;
    const plotW = W - LEFT_PAD - RIGHT_PAD;

    let minMs = parseTimestampMs(data.date_start);
    let maxMs = parseTimestampMs(data.date_end);
    for (const n of nodes) {
      const t = parseTimestampMs(n.updated || n.day);
      if (!Number.isNaN(t)) {
        if (Number.isNaN(minMs) || t < minMs) minMs = t;
        if (Number.isNaN(maxMs) || t > maxMs) maxMs = t;
      }
    }
    if (Number.isNaN(minMs)) minMs = Date.now() - state.graphDays * 86400000;
    if (Number.isNaN(maxMs) || maxMs <= minMs) maxMs = minMs + 86400000;
    const spanMs = Math.max(86400000, maxMs - minMs);
    const includeYear = spanMs > 300 * 86400000;

    const xForMs = (ms) => LEFT_PAD + Math.max(0, Math.min(1, (ms - minMs) / spanMs)) * plotW;

    // Compute exact-X node items, adaptive lane heights (38 / 56 / 68px), and tangent beehive packing
    const laneLayouts = [];
    const coordsById = new Map();
    const positionedNodes = [];
    let currentY = TOP_PAD;

    for (const lane of lanes) {
      const rawGroup = nodesByLaneId.get(lane.id) || [];
      const items = rawGroup.map((n) => {
        const rawMs = parseTimestampMs(n.updated || n.day);
        const x = xForMs(Number.isNaN(rawMs) ? maxMs : rawMs);
        const weight = Math.max(1, Math.min(100, Number(n.weight || 1)));
        const r = 3.2 + 2.4 * Math.sqrt(weight / 100);
        const effR = r + (n.child_count > 0 ? 1.8 : 0);
        return { node: n, x, r, effR, dy: 0, y: 0 };
      });

      items.sort((a, b) => (a.x !== b.x ? a.x - b.x : (b.node.weight || 0) - (a.node.weight || 0)));

      const laneH = packLaneBeehive(items, 54);

      const y0 = currentY;
      const cy = y0 + laneH / 2;
      currentY += laneH;

      for (const it of items) {
        it.y = cy + it.dy;
        coordsById.set(it.node.id, it);
        positionedNodes.push(it);
      }

      laneLayouts.push({ lane, y0, cy, laneH, items });
    }

    const H = currentY + BOTTOM_PAD;
    svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
    svg.setAttribute('height', String(H));

    // Chronological X-axis ticks (compact dates, single --bg ground, zero zebra rects)
    const tickCount = 6;
    const axisGroup = svgEl('g');
    for (let i = 0; i <= tickCount; i++) {
      const frac = i / tickCount;
      const x = LEFT_PAD + frac * plotW;
      const dLabel = fmtCompactDateMs(minMs + frac * spanMs, includeYear);
      axisGroup.appendChild(svgEl('line', { x1: x.toFixed(1), y1: TOP_PAD, x2: x.toFixed(1), y2: currentY, class: 'svg-grid-line' }));
      axisGroup.appendChild(
        svgEl(
          'text',
          {
            x: x.toFixed(1),
            y: 20,
            'text-anchor': i === 0 ? 'start' : i === tickCount ? 'end' : 'middle',
            class: 'svg-axis-label',
          },
          dLabel
        )
      );
    }
    svg.appendChild(axisGroup);

    // Hairline lanes + left labels + 48x12px 24-bin lane spark-histograms
    const lanesGroup = svgEl('g');
    for (const lay of laneLayouts) {
      const { lane, y0, cy, items } = lay;
      lanesGroup.appendChild(svgEl('line', { x1: 0, y1: y0, x2: W, y2: y0, class: 'svg-lane-rule' }));

      const cleanName = cleanLaneTitle(lane.label || lane.id).slice(0, 20);
      lanesGroup.appendChild(
        svgEl(
          'text',
          {
            x: 12,
            y: cy - 2,
            class: 'svg-lane-label',
            onClick: () => {
              const laneStr = String(lane.id || '');
              const colon = laneStr.indexOf(':');
              if (colon > 0 && laneStr.slice(colon + 1) !== 'unscoped') {
                setActiveView('episodes', true);
                applyQueryChange(toggleFacetToken(state.q, laneStr.slice(0, colon), laneStr.slice(colon + 1), false), true);
              }
            },
          },
          cleanName
        )
      );

      const showTopic = Boolean(lane.topic_slug && `#${lane.topic_slug}` !== cleanName);
      lanesGroup.appendChild(
        svgEl(
          'text',
          { x: 12, y: cy + 11, class: 'svg-lane-count' },
          fmtNum(lane.count || items.length),
          showTopic ? svgEl('tspan', { class: 'svg-lane-topic' }, ` · #${lane.topic_slug}`) : null
        )
      );

      // 48x12px inline lane spark-histogram (x = 160..208, 24 bins @ 2px pitch)
      let bins = Array.isArray(lane.bins) && lane.bins.length === 24 ? lane.bins : null;
      if (!bins) {
        bins = new Array(24).fill(0);
        for (const it of items) {
          const b = Math.min(23, Math.max(0, Math.floor(((it.x - LEFT_PAD) / Math.max(1, plotW)) * 24)));
          bins[b]++;
        }
      }
      const maxBin = Math.max(1, ...bins);
      lanesGroup.appendChild(svgEl('line', { x1: 160, y1: (cy + 5.5).toFixed(1), x2: 208, y2: (cy + 5.5).toFixed(1), class: 'svg-lane-rule' }));
      for (let b = 0; b < 24; b++) {
        if (bins[b] <= 0) continue;
        const barH = Math.max(1, Math.round((bins[b] / maxBin) * 10));
        lanesGroup.appendChild(
          svgEl('rect', {
            x: String(160 + b * 2),
            y: (cy + 5 - barH).toFixed(1),
            width: '1',
            height: String(barH),
            class: 'svg-lane-spark',
          })
        );
      }
    }
    lanesGroup.appendChild(svgEl('line', { x1: 0, y1: currentY, x2: W, y2: currentY, class: 'svg-lane-rule' }));
    svg.appendChild(lanesGroup);

    // Directed lineage & continuation curves + full ancestor/descendant BFS adjacency
    const parentsOf = new Map();
    const childrenOf = new Map();
    const edgeGroup = svgEl('g');
    const edgeRecords = [];

    for (const e of edges) {
      const a = coordsById.get(e.from_id);
      const b = coordsById.get(e.to_id);
      if (!a || !b) continue;

      if (!childrenOf.has(e.from_id)) childrenOf.set(e.from_id, []);
      childrenOf.get(e.from_id).push(e.to_id);
      if (!parentsOf.has(e.to_id)) parentsOf.set(e.to_id, []);
      parentsOf.get(e.to_id).push(e.from_id);

      let dPath;
      if (Math.abs(a.y - b.y) < 8) {
        const midX = (a.x + b.x) / 2;
        const arcLift = Math.min(16, Math.max(8, Math.abs(b.x - a.x) * 0.14));
        dPath = `M ${a.x.toFixed(1)} ${a.y.toFixed(1)} Q ${midX.toFixed(1)} ${(a.y - arcLift).toFixed(1)} ${b.x.toFixed(1)} ${b.y.toFixed(1)}`;
      } else {
        const dx = Math.max(20, Math.abs(b.x - a.x) * 0.42);
        const c1x = a.x + (b.x >= a.x ? dx : -dx);
        const c2x = b.x - (b.x >= a.x ? dx : -dx);
        dPath = `M ${a.x.toFixed(1)} ${a.y.toFixed(1)} C ${c1x.toFixed(1)} ${a.y.toFixed(1)}, ${c2x.toFixed(1)} ${b.y.toFixed(1)}, ${b.x.toFixed(1)} ${b.y.toFixed(1)}`;
      }
      const pathNode = svgEl('path', {
        d: dPath,
        class: e.kind === 'lineage' ? 'svg-edge-lineage' : 'svg-edge-continuation',
      });
      edgeGroup.appendChild(pathNode);
      edgeRecords.push({ from: e.from_id, to: e.to_id, el: pathNode });
    }
    svg.appendChild(edgeGroup);

    const nodeElById = new Map();

    const illuminateChain = (focusId) => {
      const ancestors = new Set([focusId]);
      const upQueue = [focusId];
      while (upQueue.length > 0) {
        const cur = upQueue.shift();
        for (const p of parentsOf.get(cur) || []) {
          if (!ancestors.has(p)) {
            ancestors.add(p);
            upQueue.push(p);
          }
        }
      }

      const descendants = new Set([focusId]);
      const downQueue = [focusId];
      while (downQueue.length > 0) {
        const cur = downQueue.shift();
        for (const ch of childrenOf.get(cur) || []) {
          if (!descendants.has(ch)) {
            descendants.add(ch);
            downQueue.push(ch);
          }
        }
      }

      svg.dataset.hoverChain = '1';
      for (const [id, gNode] of nodeElById.entries()) {
        const inChain = ancestors.has(id) || descendants.has(id);
        gNode.classList.toggle('svg-node-chain', inChain);
        gNode.classList.toggle('svg-node-active', id === focusId);
      }
      for (const rec of edgeRecords) {
        const inChain =
          (ancestors.has(rec.from) && ancestors.has(rec.to)) ||
          (descendants.has(rec.from) && descendants.has(rec.to));
        rec.el.classList.toggle('svg-edge-chain', inChain);
        rec.el.classList.toggle('svg-edge-active', inChain);
      }
    };

    const clearChainIllumination = () => {
      delete svg.dataset.hoverChain;
      for (const gNode of nodeElById.values()) {
        gNode.classList.remove('svg-node-chain', 'svg-node-active');
      }
      for (const rec of edgeRecords) {
        rec.el.classList.remove('svg-edge-chain', 'svg-edge-active');
      }
    };

    // High-precision episode glyphs
    const nodeGroup = svgEl('g');
    const activeOpenId = state.reader.open ? state.reader.id : '';

    for (const item of positionedNodes) {
      const { node: n, x, y, r } = item;
      const hc = harnessColor(n.harness, n.harness_color);

      const showTip = (clientX, clientY) => {
        illuminateChain(n.id);
        if (!tooltip) return;
        clear(tooltip);
        tooltip.appendChild(
          el('div', { className: 'tt-meta' }, `[${n.harness || 'agent'}] ${n.short_id || String(n.id || '').slice(0, 8)} · ${cleanLaneTitle(n.lane)}`)
        );
        tooltip.appendChild(el('div', { className: 'tt-title' }, n.title || n.id));
        const statsBits = [
          fmtTime(n.updated || n.day || ''),
          n.touched_count ? `${fmtNum(n.touched_count)} files` : '',
          n.child_count ? `${fmtNum(n.child_count)} subagents` : '',
        ].filter(Boolean);
        if (statsBits.length) {
          tooltip.appendChild(el('div', { className: 'tt-meta' }, statsBits.join(' · ')));
        }
        tooltip.appendChild(el('div', { className: 'tt-hint' }, 'Click to read · Alt+Click to filter lane'));
        tooltip.hidden = false;

        const vw = window.innerWidth;
        const vh = window.innerHeight;
        const left = Math.min(vw - 348, Math.max(12, clientX + 14));
        const top = Math.min(vh - 132, Math.max(52, clientY + 14));
        tooltip.style.left = `${left}px`;
        tooltip.style.top = `${top}px`;
      };

      const hideTip = () => {
        clearChainIllumination();
        if (tooltip) tooltip.hidden = true;
      };

      const g = svgEl('g', {
        class: activeOpenId && activeOpenId === n.id ? 'svg-node-group is-selected-node' : 'svg-node-group',
        'data-node-id': n.id,
        tabindex: '0',
        role: 'button',
        'aria-label': `${n.harness || 'session'} ${n.title || n.short_id || n.id}`,
        onMouseenter: (ev) => showTip(ev.clientX, ev.clientY),
        onMousemove: (ev) => showTip(ev.clientX, ev.clientY),
        onMouseleave: hideTip,
        onFocus: () => {
          const rect = g.getBoundingClientRect();
          showTip(rect.right, rect.top);
        },
        onBlur: hideTip,
        onClick: (ev) => {
          if (ev.altKey && n.lane) {
            const laneStr = String(n.lane);
            const colon = laneStr.indexOf(':');
            if (colon > 0 && laneStr.slice(colon + 1) !== 'unscoped') {
              setActiveView('episodes', true);
              applyQueryChange(toggleFacetToken(state.q, laneStr.slice(0, colon), laneStr.slice(colon + 1), false), true);
              return;
            }
          }
          openSessionReader(n.harness, n.id, undefined, { pushHistory: true });
        },
        onKeydown: (ev) => {
          if (ev.key === 'Enter' || ev.key === ' ') {
            ev.preventDefault();
            openSessionReader(n.harness, n.id, undefined, { pushHistory: true });
          }
        },
      });

      if (n.child_count > 0) {
        g.appendChild(svgEl('circle', { cx: x.toFixed(1), cy: y.toFixed(1), r: (r + 2.2).toFixed(1), class: 'svg-node-halo' }));
      }
      g.appendChild(
        svgEl('circle', {
          cx: x.toFixed(1),
          cy: y.toFixed(1),
          r: r.toFixed(1),
          hc,
          class: n.has_edits ? 'svg-node-dot' : 'svg-node-hollow',
        })
      );
      nodeElById.set(n.id, g);
      nodeGroup.appendChild(g);
    }
    svg.appendChild(nodeGroup);
  }

  /* ── Hairline Notes & Recalls View (/api/notes) ── */

  async function loadNotes() {
    if (notesAbort) notesAbort.abort();
    notesAbort = new AbortController();

    try {
      const data = await fetchJSON('/api/notes', notesAbort.signal);
      state.notesData = data;
      renderNotesAndRecalls();
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      showStatus(`Failed to load notes: ${err.message || 'error'}`, 'error');
    }
  }

  function renderNotesAndRecalls() {
    const notesList = document.getElementById('notes-list');
    const recallsList = document.getElementById('recalls-list');
    const notesMeta = document.getElementById('notes-meta');
    const recallsMeta = document.getElementById('recalls-meta');
    if (!notesList || !recallsList) return;
    clear(notesList);
    clear(recallsList);

    const data = state.notesData || {};
    const allNotes = Array.isArray(data.notes) ? data.notes : [];
    const allRecalls = Array.isArray(data.recalls) ? data.recalls : [];
    const freeTerms = (Array.isArray(state.terms) && state.terms.length
      ? state.terms
      : tokenizeQuery(state.q).filter((t) => !t.isFacet).map((t) => t.raw.replace(/^"|"$/g, ''))
    )
      .map((s) => foldSearchJS(String(s || '').trim()))
      .filter(Boolean);

    if (notesMeta) {
      let msg = `${fmtNum(data.total_notes ?? allNotes.length)} promoted decisions`;
      if (data.notes_withheld > 0) msg += ` · ${fmtNum(data.notes_withheld)} withheld (${data.policy_rule || 'policy'})`;
      notesMeta.textContent = msg;
    }
    if (recallsMeta) {
      let msg = `${fmtNum(data.total_recalls ?? allRecalls.length)} recall injections`;
      if (data.recalls_withheld > 0) msg += ` · ${fmtNum(data.recalls_withheld)} withheld`;
      recallsMeta.textContent = msg;
    }

    const filteredNotes = allNotes.filter((n) => {
      if (state.noteState !== 'all' && n.state !== state.noteState) return false;
      if (!freeTerms.length) return true;
      const hay = foldSearchJS([n.project, n.state, n.title, n.text, ...(n.tags || [])].join(' '));
      return freeTerms.every((term) => hay.includes(term));
    });

    if (!filteredNotes.length) {
      notesList.appendChild(el('div', { className: 'empty-state' }, 'no promoted notes match'));
    } else {
      for (const n of filteredNotes) {
        const headText = n.text || n.title || '';
        const underQuestion = n.text && n.title && n.text !== n.title ? n.title : '';
        const tags = Array.isArray(n.tags) && n.tags.length ? ` · #${n.tags.join(' #')}` : '';

        const textNode = el('p', { className: 'note-text' });
        renderFormattedHighlighted(textNode, headText, null, freeTerms);

        notesList.appendChild(
          el(
            'article',
            { className: 'note-row' },
            el(
              'div',
              { className: 'note-head' },
              el(
                'div',
                { className: 'ep-meta-inline' },
                el('span', { className: 'ep-lifecycle', dataset: { state: n.state || 'accepted' } }, n.state || 'note'),
                n.project
                  ? el(
                      'button',
                      {
                        type: 'button',
                        className: 'ep-project-btn',
                        onClick: () => {
                          setActiveView('episodes', true);
                          applyQueryChange(toggleFacetToken('', 'repo', leafName(n.project) || n.project, false), true);
                        },
                      },
                      shortProject(n.project)
                    )
                  : null
              ),
              el('span', { className: 'ep-time' }, `${n.at || ''}${tags}`)
            ),
            textNode,
            underQuestion ? el('p', { className: 'note-question' }, underQuestion) : null
          )
        );
      }
    }

    const filteredRecalls = allRecalls.filter((r) => {
      if (!freeTerms.length) return true;
      const hay = foldSearchJS([r.kind, r.policy, r.digest, ...(r.terms || [])].join(' '));
      return freeTerms.every((term) => hay.includes(term));
    });

    if (!filteredRecalls.length) {
      recallsList.appendChild(el('div', { className: 'empty-state' }, 'no recalls recorded matching filter'));
    } else {
      for (const r of filteredRecalls) {
        const digestPre = el('pre', { className: 'recall-digest', hidden: true }, r.digest || '');
        const termsText = Array.isArray(r.terms) && r.terms.length ? ` · via: ${r.terms.join(', ')}` : '';
        recallsList.appendChild(
          el(
            'article',
            {
              className: 'recall-row',
              tabindex: '0',
              onClick: () => {
                digestPre.hidden = !digestPre.hidden;
              },
              onKeydown: (ev) => {
                if (ev.key === 'Enter' || ev.key === ' ') {
                  ev.preventDefault();
                  digestPre.hidden = !digestPre.hidden;
                }
              },
            },
            el(
              'div',
              { className: 'recall-head' },
              el('span', { className: 'harness-tag' }, `[${r.kind || 'recall'}] ${fmtNum(r.sessions)} sessions · ${fmtNum(r.bytes)} B`),
              el('span', { className: 'ep-time' }, `${r.time || ''}${r.policy ? ' · ' + r.policy : ''}${termsText}`)
            ),
            digestPre
          )
        );
      }
    }
  }

  /* ── View Switching, Universal popstate & Keyboard Cockpit ── */

  function setActiveView(nextView, pushHistory) {
    if (state.view === nextView) return;
    state.view = nextView;
    updateControlStates();
    syncURL(Boolean(pushHistory));
    if (nextView === 'topics') {
      if (state.topicsData && state.topicsCacheKey === currentTopicsCacheKey()) {
        renderTopics();
      } else {
        loadTopics();
      }
    } else if (nextView === 'graph') {
      loadGraph();
    } else if (nextView === 'notes') {
      if (!state.notesData) {
        loadNotes();
      } else {
        renderNotesAndRecalls();
      }
    }
  }

  function isEditableTarget(target) {
    if (!target || !(target instanceof Element)) return false;
    const tag = target.tagName;
    return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable;
  }

  function activeEpisodeForCopy() {
    if (state.reader.open && state.reader.session) {
      return state.reader.session;
    }
    if (state.view !== 'episodes') {
      return null;
    }
    if (state.selectedIndex >= 0 && state.selectedIndex < state.episodes.length) {
      return state.episodes[state.selectedIndex];
    }
    return state.episodes[0] || null;
  }

  function handlePopState() {
    const prevQ = state.q;
    const prevSort = state.sort;
    const prevSpawned = state.includeSpawned;
    const prevView = state.view;
    const prevS = currentSessionParam();

    const parsed = hydrateFromURL();
    const searchChanged =
      parsed.q !== prevQ || parsed.sort !== prevSort || parsed.includeSpawned !== prevSpawned;
    const viewChanged = parsed.view !== prevView;
    const sessionChanged = parsed.sParam !== prevS;

    if (sessionChanged) {
      const sTarget = parseSessionParam(parsed.sParam);
      if (sTarget && sTarget.id) {
        openSessionReader(sTarget.harness, sTarget.id, undefined, { pushHistory: false });
      } else if (state.reader.open) {
        closeSessionReader({ pushHistory: false });
      }
    }

    // 0ms instant Back/Forward when only the open session reader changed
    if (!searchChanged && !viewChanged) {
      return;
    }

    if (searchChanged || !state.episodes.length) {
      runSearch(true);
    }
    if (state.view === 'topics') {
      if (state.topicsData && state.topicsCacheKey === currentTopicsCacheKey()) {
        renderTopics();
      } else {
        loadTopics();
      }
    }
    if (state.view === 'graph' && (viewChanged || searchChanged || !state.graphData)) {
      loadGraph();
    }
    if (state.view === 'notes') {
      if (!state.notesData) loadNotes();
      else renderNotesAndRecalls();
    }
  }

  function bindEvents() {
    const form = document.getElementById('search-form');
    const input = document.getElementById('search-input');
    const clearBtn = document.getElementById('search-clear');
    const brandHome = document.getElementById('brand-home');
    const toggleFacetsBtn = document.getElementById('toggle-facets');
    const stream = document.getElementById('episodes-stream');

    document.addEventListener('pointermove', handlePointerMoveUnlock, { passive: true });
    bindDelegatedSparklineEvents(stream);

    if (form) {
      form.addEventListener('submit', (ev) => {
        ev.preventDefault();
        scheduleSearch(true, true);
      });
    }
    if (input) {
      input.addEventListener('input', () => {
        state.q = input.value;
        scheduleSearch(false, false);
      });
      input.addEventListener('keydown', (ev) => {
        if (ev.key === 'Escape') {
          input.blur();
        } else if (ev.key === 'ArrowDown' && state.view === 'episodes' && state.episodes.length > 0) {
          ev.preventDefault();
          input.blur();
          engageKeyboardNav();
          selectEpisode(state.selectedIndex < 0 ? 0 : state.selectedIndex, true);
        } else if (
          ev.key === 'ArrowDown' &&
          state.view === 'topics' &&
          state.topicsData &&
          Array.isArray(state.topicsData.topics) &&
          state.topicsData.topics.length > 0
        ) {
          ev.preventDefault();
          input.blur();
          engageKeyboardNav();
          selectTopicRow(state.selectedTopicIndex < 0 ? 0 : state.selectedTopicIndex, true);
        }
      });
    }
    if (clearBtn) {
      clearBtn.addEventListener('click', () => {
        applyQueryChange('', true);
        if (input) input.focus();
      });
    }
    if (brandHome) {
      brandHome.addEventListener('click', (ev) => {
        if (!isPlainLeftClick(ev)) return;
        ev.preventDefault();
        state.sort = 'relevance';
        state.includeSpawned = false;
        if (state.reader.open) {
          closeSessionReader({ pushHistory: false });
        }
        setActiveView('episodes', false);
        applyQueryChange('', true);
      });
    }
    if (toggleFacetsBtn) {
      toggleFacetsBtn.addEventListener('click', toggleFacetRail);
    }

    document.querySelectorAll('[data-sort]').forEach((btn) => {
      btn.addEventListener('click', () => {
        if (state.sort === btn.dataset.sort) return;
        state.sort = btn.dataset.sort;
        scheduleSearch(true, true);
      });
    });

    const spawnedBtn = document.getElementById('toggle-spawned');
    if (spawnedBtn) {
      spawnedBtn.addEventListener('click', () => {
        state.includeSpawned = !state.includeSpawned;
        scheduleSearch(true, true);
      });
    }

    document.querySelectorAll('.view-tab').forEach((tab) => {
      tab.addEventListener('click', () => setActiveView(tab.dataset.view, true));
    });

    document.querySelectorAll('[data-topic-kind]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const nextKind = btn.dataset.topicKind || 'all';
        if (state.topicKind === nextKind) return;
        state.topicKind = nextKind;
        document.querySelectorAll('[data-topic-kind]').forEach((b) => b.classList.toggle('is-active', b === btn));
        loadTopics();
      });
    });

    document.querySelectorAll('[data-topic-sort]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const nextSort = btn.dataset.topicSort || 'activity';
        if (state.topicSort === nextSort) return;
        state.topicSort = nextSort;
        document.querySelectorAll('[data-topic-sort]').forEach((b) => b.classList.toggle('is-active', b === btn));
        loadTopics();
      });
    });

    document.querySelectorAll('[data-days]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const d = Number(btn.dataset.days) || 90;
        if (state.graphDays === d) return;
        state.graphDays = d;
        document.querySelectorAll('[data-days]').forEach((b) => b.classList.toggle('is-active', b === btn));
        loadGraph();
      });
    });

    document.querySelectorAll('[data-note-state]').forEach((btn) => {
      btn.addEventListener('click', () => {
        state.noteState = btn.dataset.noteState || 'all';
        document.querySelectorAll('[data-note-state]').forEach((b) => b.classList.toggle('is-active', b === btn));
        renderNotesAndRecalls();
      });
    });

    const loadMoreBtn = document.getElementById('load-more-btn');
    if (loadMoreBtn) {
      loadMoreBtn.addEventListener('click', () => {
        state.offset = state.episodes.length;
        runSearch(false);
      });
    }

    // Reader controls
    const closeBtn = document.getElementById('reader-close');
    const prevBtn = document.getElementById('reader-prev-match');
    const nextBtn = document.getElementById('reader-next-match');
    const foldBtn = document.getElementById('reader-fold-work');
    const openBtn = document.getElementById('reader-open-btn');
    const webBtn = document.getElementById('reader-web-link');
    const copyResumeBtn = document.getElementById('reader-copy-resume');
    const copyIdBtn = document.getElementById('reader-copy-id');

    if (closeBtn) closeBtn.addEventListener('click', () => closeSessionReader({ pushHistory: true }));
    if (prevBtn) prevBtn.addEventListener('click', () => stepReaderMatch(-1));
    if (nextBtn) nextBtn.addEventListener('click', () => stepReaderMatch(1));
    if (foldBtn) foldBtn.addEventListener('click', toggleReaderFoldWork);
    if (openBtn) {
      openBtn.addEventListener('click', () => {
        const s = state.reader.session;
        if (s && isOpenable(s)) triggerOpenSession(s, 'auto', openBtn);
      });
    }
    if (webBtn) {
      webBtn.addEventListener('click', () => {
        const s = state.reader.session;
        if (!s) return;
        if (s.harness === 'antigravity') {
          triggerOpenSession(s, 'agy-web', webBtn);
        } else {
          const safeURL = safeExternalURL(s.web_url);
          if (safeURL) window.open(safeURL, '_blank', 'noopener,noreferrer');
        }
      });
    }
    if (copyResumeBtn) {
      copyResumeBtn.addEventListener('click', () => {
        const cmd = safeResumeCommand(state.reader.session);
        if (cmd) copyText(cmd, copyResumeBtn, 'Copied resume');
      });
    }
    if (copyIdBtn) {
      copyIdBtn.addEventListener('click', () => {
        const s = state.reader.session;
        if (s) copyText(s.id, copyIdBtn, 'Copied ID');
      });
    }

    // Shortcuts Help Dialog
    const helpDialog = document.getElementById('help-dialog');
    const helpTrigger = document.getElementById('help-trigger');
    const helpClose = document.getElementById('help-close');
    if (helpTrigger && helpDialog) {
      helpTrigger.addEventListener('click', () => {
        if (typeof helpDialog.showModal === 'function') helpDialog.showModal();
      });
    }
    if (helpClose && helpDialog) {
      helpClose.addEventListener('click', () => helpDialog.close());
    }
    if (helpDialog) {
      helpDialog.addEventListener('click', (ev) => {
        if (ev.target === helpDialog) helpDialog.close();
      });
    }

    // Global Keyboard Cockpit
    document.addEventListener('keydown', (ev) => {
      if ((ev.ctrlKey || ev.metaKey) && !ev.altKey && (ev.key.toLowerCase() === 'k' || ev.code === 'KeyK')) {
        ev.preventDefault();
        if (input) {
          input.focus();
          input.select();
        }
        return;
      }

      if (isEditableTarget(ev.target)) return;
      if (ev.ctrlKey || ev.metaKey || ev.altKey) return;

      if (ev.key === '/') {
        ev.preventDefault();
        if (input) input.focus();
        return;
      }

      if (ev.key === '?') {
        ev.preventDefault();
        if (helpDialog && typeof helpDialog.showModal === 'function') {
          if (helpDialog.open) helpDialog.close();
          else helpDialog.showModal();
        }
        return;
      }

      if (ev.key === 'Escape') {
        if (helpDialog && helpDialog.open) {
          helpDialog.close();
        } else if (state.facetsOverlay) {
          state.facetsOverlay = false;
          syncShellLayout();
        } else if (state.reader.open) {
          closeSessionReader({ pushHistory: true });
        }
        return;
      }

      if (ev.key === '1') {
        setActiveView('episodes', true);
        return;
      }
      if (ev.key === '2') {
        setActiveView('topics', true);
        return;
      }
      if (ev.key === '3') {
        setActiveView('graph', true);
        return;
      }
      if (ev.key === '4') {
        setActiveView('notes', true);
        return;
      }

      if (ev.key === 'f' || ev.code === 'KeyF') {
        ev.preventDefault();
        toggleFacetRail();
        return;
      }

      if ((ev.key === 't' || ev.code === 'KeyT') && state.reader.open) {
        ev.preventDefault();
        toggleReaderFoldWork();
        return;
      }

      if (state.reader.open && ev.key === 'N') {
        ev.preventDefault();
        stepReaderMatch(-1);
        return;
      }
      if (state.reader.open && (ev.key === 'n' || ev.code === 'KeyN') && !ev.shiftKey) {
        ev.preventDefault();
        stepReaderMatch(1);
        return;
      }
      if (state.reader.open && (ev.key === 'p' || ev.code === 'KeyP')) {
        ev.preventDefault();
        stepReaderMatch(-1);
        return;
      }

      if (ev.key === 'o' || ev.code === 'KeyO') {
        const target = activeEpisodeForCopy();
        if (target && isOpenable(target)) {
          ev.preventDefault();
          const btn = state.reader.open ? document.getElementById('reader-open-btn') : null;
          triggerOpenSession(target, 'auto', btn);
        } else if (target) {
          ev.preventDefault();
          showStatus('Session cannot be opened directly (press c to copy)', 'error');
        }
        return;
      }

      if (ev.key === 'c' || ev.code === 'KeyC') {
        const cmd = safeResumeCommand(activeEpisodeForCopy());
        if (cmd) {
          ev.preventDefault();
          copyText(cmd, null, 'Copied resume');
        }
        return;
      }

      if (state.view === 'topics') {
        const topicsList = Array.isArray(state.topicsData && state.topicsData.topics) ? state.topicsData.topics : [];
        if (ev.key === 'j' || ev.code === 'KeyJ' || ev.key === 'ArrowDown') {
          ev.preventDefault();
          engageKeyboardNav();
          selectTopicRow(state.selectedTopicIndex + 1, true);
        } else if (ev.key === 'k' || ev.code === 'KeyK' || ev.key === 'ArrowUp') {
          ev.preventDefault();
          engageKeyboardNav();
          selectTopicRow(state.selectedTopicIndex <= 0 ? 0 : state.selectedTopicIndex - 1, true);
        } else if (ev.key === 'Enter' && state.selectedTopicIndex >= 0 && topicsList[state.selectedTopicIndex]) {
          if (ev.target instanceof Element && ev.target.closest('button, a, summary, [role="button"]')) {
            return;
          }
          ev.preventDefault();
          navigateToTopic(topicsList[state.selectedTopicIndex]);
        }
        return;
      }

      if (state.view === 'episodes') {
        if (ev.key === 'j' || ev.code === 'KeyJ' || ev.key === 'ArrowDown') {
          ev.preventDefault();
          engageKeyboardNav();
          selectEpisode(state.selectedIndex + 1, true);
        } else if (ev.key === 'k' || ev.code === 'KeyK' || ev.key === 'ArrowUp') {
          ev.preventDefault();
          engageKeyboardNav();
          selectEpisode(state.selectedIndex <= 0 ? 0 : state.selectedIndex - 1, true);
        } else if (ev.key === 'Enter' && state.selectedIndex >= 0 && state.episodes[state.selectedIndex]) {
          if (ev.target instanceof Element && ev.target.closest('button, a, summary, [role="button"]')) {
            return;
          }
          ev.preventDefault();
          const ep = state.episodes[state.selectedIndex];
          openSessionReader(ep.harness, ep.id, hottestTurnForEpisode(ep), { pushHistory: true });
        }
      }
    });

    window.addEventListener('popstate', handlePopState);
  }

  /* ── Boot ── */

  function init() {
    const initial = hydrateFromURL();
    bindEvents();
    loadMeta();
    runSearch(true);
    if (state.view === 'topics') loadTopics();
    if (state.view === 'graph') loadGraph();
    if (state.view === 'notes') loadNotes();
    if (initial.sParam) {
      const target = parseSessionParam(initial.sParam);
      if (target && target.id) {
        openSessionReader(target.harness, target.id, undefined, { pushHistory: false });
      }
    }
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
