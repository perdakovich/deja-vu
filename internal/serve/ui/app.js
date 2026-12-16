(function () {
  'use strict';

  const SVG_NS = 'http://www.w3.org/2000/svg';
  const SPARKLINE_BINS = 44;
  const SEARCH_DEBOUNCE_MS = 90;
  const PAGE_LIMIT = 30;
  const FACET_ORDER = ['repo', 'host', 'harness', 'lang', 'file', 'kind'];
  const FACET_TOP_DEFAULT = 7;
  const TOOL_CLIP_LINES = 12;
  const INSPECT_CACHE_MAX = 32;
  const SPLIT_RECOMMENDED_MIN_TURNS = 12;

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
    graphZoom: 'l1',
    graphFocusLane: '',
    graphFocusHarness: '',
    graphFocusId: '',
    graphHideGlue: false,
    graphSelectedNodeId: '',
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
    t3: {
      available: false,
      environment_id: '',
      default_project_id: '',
      projects: [],
    },
    splitPreview: {
      item: null,
      seed: '',
      seq: 0,
      abort: null,
    },
    topicsData: null,
    topicsCacheKey: '',
    topicsLRU: new Map(),
    selectedTopicIndex: -1,
    graphData: null,
    notesData: null,
    pinnedBasket: new Map(),
    pendingPointerCopy: '',
    loadedQuerySig: '',
    hasSourceFileField: false,
    reader: {
      open: false,
      harness: '',
      id: '',
      session: null,
      allMatchedTurns: [],
      dialogueMatchedTurns: [],
      matchedTurns: [],
      hitList: [],
      turnAliasMap: new Map(),
      matchCursor: -1,
      foldWork: true,
      expandedWorkGroups: new Set(),
      lineageExpanded: false,
      lastCopiedTurnIndex: null,
      lens: 'turns',
      inspectCache: new Map(),
    },
  };

  const sparkMetaBySvg = new WeakMap();
  const workGroupControllers = new Map();
  const inFlightOpenKeys = new Set();
  const inFlightInspectKeys = new Set();

  let searchTimer = null;
  let searchAbort = null;
  let readerAbort = null;
  let inspectAbort = null;
  let topicsAbort = null;
  let graphAbort = null;
  let notesAbort = null;
  let toastTimer = null;
  let readerOpenStatusTimer = null;
  let pendingPointerBtn = null;
  let replaceUrlTimer = null;
  let readerPushedHistory = false;
  let searchSeq = 0;
  let readerSeq = 0;
  let inspectSeq = 0;
  let topicsSeq = 0;
  let activeScrubLine = null;
  let kbLockOriginX = null;
  let kbLockOriginY = null;
  let graphWheelCooldownUntil = 0;
  let graphHoverNode = null;
  let graphHoverLane = '';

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

  const BOGUS_PROJECT_TOKENS = new Set(['', '-', '*', '.', '..', '(unscoped)', 'unscoped', 'unknown', 'none']);

  function isMeaningfulProject(raw) {
    const s = String(raw || '').trim();
    if (!s) return false;
    return !BOGUS_PROJECT_TOKENS.has(s.toLowerCase());
  }

  function isCarveHarnessName(harness) {
    const h = String(harness || '').toLowerCase();
    return h === 'gemini-web' || h === 'ai-mode' || h === 'carve';
  }

  function shortProject(proj, repoFacet) {
    const raw = String(proj || '').trim();
    if (isMeaningfulProject(raw)) {
      const parts = raw.split(/[\\/]/).filter(Boolean);
      if (parts.length && isMeaningfulProject(parts[parts.length - 1])) {
        if (parts.length <= 2) return parts.join('/');
        return parts.slice(-2).join('/');
      }
    }
    if (repoFacet && repoFacet.startsWith('repo:')) {
      const rVal = repoFacet.slice(5).trim();
      if (isMeaningfulProject(rVal)) return rVal;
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
    let guard = 0;
    while (guard < 4) {
      const cdPrefix = /^cd\s+(?:"[^"]+"|'[^']+'|\S+)\s*(?:&&|;)\s*(.+)$/.exec(cmd);
      if (!cdPrefix) break;
      cmd = cdPrefix[1].trim();
      guard++;
    }
    const gitDashC = /^git\s+-C\s+(?:"[^"]+"|'[^']+'|\S+)\s+(.+)$/.exec(cmd);
    if (gitDashC) {
      cmd = `git ${gitDashC[1].trim()}`;
    }
    const toks = cmd.split(/\s+/);
    const firstTok = toks[0] || '';
    const verb = leafName(firstTok).toLowerCase();
    if (!verb || NOISE_CMD_VERBS.has(verb)) return '';
    if (verb === 'deja') {
      const sub = String(toks[1] || '').toLowerCase();
      if (!sub || sub === 'search' || sub === 'show' || sub === 'sources' || sub === 'status' || sub === 'recall' || sub === 'help') {
        return '';
      }
    }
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
    return String(s || '')
      .replace(/\u0130/g, 'i')
      .toLowerCase()
      .replace(/ё/g, 'е');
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
        mark.dataset.spanIdx = String(i);
        mark.textContent = text.slice(hs, he);
        parent.appendChild(mark);
      }
      cursor = he;
    }
    if (cursor < end) {
      parent.appendChild(document.createTextNode(text.slice(cursor, end)));
    }
  }

  const WORD_CHAR_RE = /[\p{L}\p{N}]/u;
  const SLASH_OPEN_PREV_RE = /[\s([«"'—–-]/;
  const SLASH_CLOSE_NEXT_RE = /[\s.,;:!?)\]}»"']/;
  const UNIX_ROOT_DIR_RE = /^(?:tmp|var|etc|usr|opt|mnt|home|run|proc|sys|dev|root|srv|bin|sbin|lib|lib64|boot|nix|media|api|app)$/i;

  function isWordChar(ch) {
    return Boolean(ch && WORD_CHAR_RE.test(ch));
  }

  function skipBacktickSpanInLine(text, pos, limit) {
    let ticks = 0;
    while (pos + ticks < limit && text[pos + ticks] === '`') ticks++;
    if (ticks === 0) return pos + 1;
    let k = pos + ticks;
    while (k < limit && text[k] !== '\n') {
      if (text[k] === '`') {
        let run = 0;
        while (k + run < limit && text[k + run] === '`') run++;
        if (run === ticks) return k + run;
        k += run;
      } else {
        k++;
      }
    }
    return pos + ticks;
  }

  function scanNextInlineToken(text, fromPos, rangeEnd, opts) {
    const allowBold = opts.allowBold !== false;
    const allowEm = opts.allowEm !== false;
    const allowSlashEm = Boolean(opts.isCarve) && opts.allowSlashEm !== false;
    const allowLink = !opts.inLink;

    let i = fromPos;
    while (i < rangeEnd) {
      const ch = text[i];

      // 1. Backtick code runs (`code`, ``code``, ```lang code```) + truncated trailing `…
      if (ch === '`') {
        let tickLen = 0;
        while (i + tickLen < rangeEnd && text[i + tickLen] === '`') tickLen++;
        let k = i + tickLen;
        let closeIdx = -1;
        while (k < rangeEnd && text[k] !== '\n') {
          if (text[k] === '`') {
            let run = 0;
            while (k + run < rangeEnd && text[k + run] === '`') run++;
            if (run === tickLen) {
              closeIdx = k;
              break;
            }
            k += run;
          } else {
            k++;
          }
        }
        if (closeIdx !== -1 && closeIdx > i + tickLen) {
          let innerStart = i + tickLen;
          let innerEnd = closeIdx;
          if (tickLen >= 3) {
            const langMatch = /^([a-zA-Z0-9_+-]{1,16})\s+(?=\S)/.exec(text.slice(innerStart, innerEnd));
            if (langMatch) innerStart += langMatch[0].length;
          }
          if (innerEnd - innerStart >= 2 && text[innerStart] === ' ' && text[innerEnd - 1] === ' ') {
            innerStart++;
            innerEnd--;
          }
          return { kind: 'code', start: i, end: closeIdx + tickLen, innerStart, innerEnd };
        }
        if (closeIdx === -1 && rangeEnd === text.length && text[rangeEnd - 1] === '…') {
          const ellipIdx = rangeEnd - 1;
          if (i + tickLen === ellipIdx) {
            return { kind: 'dangling-tick', start: i, end: ellipIdx };
          }
          if (ellipIdx > i + tickLen && ellipIdx - (i + tickLen) <= 64 && !/\n/.test(text.slice(i + tickLen, ellipIdx))) {
            return { kind: 'code', start: i, end: ellipIdx, innerStart: i + tickLen, innerEnd: ellipIdx };
          }
        }
        i += tickLen;
        continue;
      }

      // 2. Markdown link [label](url) (allowing `code` inside [label])
      if (allowLink && ch === '[') {
        let k = i + 1;
        let closeBracket = -1;
        while (k < rangeEnd && text[k] !== '\n') {
          if (text[k] === '`') {
            k = skipBacktickSpanInLine(text, k, rangeEnd);
            continue;
          }
          if (text[k] === ']') {
            closeBracket = k;
            break;
          }
          if (text[k] === '[') break;
          k++;
        }
        if (closeBracket > i + 1 && closeBracket + 2 < rangeEnd && text[closeBracket + 1] === '(') {
          let p = closeBracket + 2;
          let closeParen = -1;
          while (p < rangeEnd && text[p] !== '\n' && !/\s/.test(text[p])) {
            if (text[p] === ')') {
              closeParen = p;
              break;
            }
            p++;
          }
          if (closeParen > closeBracket + 2) {
            return {
              kind: 'link',
              start: i,
              end: closeParen + 1,
              labelStart: i + 1,
              labelEnd: closeBracket,
              urlStart: closeBracket + 2,
              urlEnd: closeParen,
            };
          }
        }
      }

      // 3. Double-asterisk **bold**
      if (allowBold && ch === '*' && i + 3 < rangeEnd && text[i + 1] === '*' && text[i + 2] !== '*' && !/\s/.test(text[i + 2])) {
        let k = i + 2;
        let closeIdx = -1;
        while (k + 1 < rangeEnd && text[k] !== '\n') {
          if (text[k] === '`') {
            k = skipBacktickSpanInLine(text, k, rangeEnd);
            continue;
          }
          if (text[k] === '*' && text[k + 1] === '*' && !/\s/.test(text[k - 1])) {
            closeIdx = k;
            break;
          }
          k++;
        }
        if (closeIdx !== -1 && closeIdx > i + 2) {
          return { kind: 'strong', start: i, end: closeIdx + 2, innerStart: i + 2, innerEnd: closeIdx };
        }
      }

      // 4. Single-asterisk *italic* (or Carve *bold*), boundary-guarded against globs/math/bullets
      if (allowEm && ch === '*' && text[i + 1] !== '*' && (i === 0 || text[i - 1] !== '*')) {
        const prevCh = i > 0 ? text[i - 1] : '';
        const prevOk = !prevCh || (prevCh !== '\\' && prevCh !== '`' && prevCh !== '*' && !isWordChar(prevCh));
        const firstInner = i + 1 < rangeEnd ? text[i + 1] : '';
        const notGlob = !(firstInner === '.' && isWordChar(text[i + 2] || ''));
        if (prevOk && firstInner && firstInner !== '\n' && !/\s/.test(firstInner) && notGlob) {
          let k = i + 1;
          let closeIdx = -1;
          while (k < rangeEnd && text[k] !== '\n') {
            if (text[k] === '`') {
              k = skipBacktickSpanInLine(text, k, rangeEnd);
              continue;
            }
            if (text[k] === '*') {
              if (k + 1 < rangeEnd && text[k + 1] === '*') {
                k += 2;
                continue;
              }
              const beforeClose = text[k - 1];
              const afterClose = k + 1 < rangeEnd ? text[k + 1] : '';
              const afterOk = !afterClose || (afterClose !== '*' && afterClose !== '`' && !isWordChar(afterClose));
              if (beforeClose && !/\s/.test(beforeClose) && beforeClose !== '/' && afterOk) {
                closeIdx = k;
                break;
              }
            }
            k++;
          }
          if (closeIdx !== -1 && closeIdx > i + 1) {
            return {
              kind: opts.isCarve ? 'strong' : 'em',
              start: i,
              end: closeIdx + 1,
              innerStart: i + 1,
              innerEnd: closeIdx,
            };
          }
        }
      }

      // 5. Carve /italic/ (guarded against URLs, UNIX paths /tmp/ai, and spaced slashes Yes / No)
      if (allowSlashEm && ch === '/') {
        const prevCh = i > 0 ? text[i - 1] : '';
        const prevOk = !prevCh || SLASH_OPEN_PREV_RE.test(prevCh);
        const firstInner = i + 1 < rangeEnd ? text[i + 1] : '';
        if (prevOk && firstInner && firstInner !== '\n' && firstInner !== '/' && !/\s/.test(firstInner)) {
          let k = i + 1;
          const scanLim = Math.min(rangeEnd, i + 160);
          let closeIdx = -1;
          let pathAbort = false;
          while (k < scanLim && text[k] !== '\n') {
            if (text[k] === '\\' && k + 1 < scanLim) {
              k += 2;
              continue;
            }
            if (text[k] === '`') {
              k = skipBacktickSpanInLine(text, k, scanLim);
              continue;
            }
            if (text[k] === ':' && text[k + 1] === '/' && text[k + 2] === '/') {
              pathAbort = true;
              break;
            }
            if (text[k] === '/') {
              const beforeSlash = text[k - 1];
              const afterSlash = k + 1 < rangeEnd ? text[k + 1] : '';
              if (/\s/.test(beforeSlash) && /\s/.test(afterSlash)) {
                // Spaced " / " inside e.g. /(Nuance / Second-Order Reasoning)/ is allowed
                k++;
                continue;
              }
              if (!/\s/.test(beforeSlash) && beforeSlash !== '/' && (!afterSlash || SLASH_CLOSE_NEXT_RE.test(afterSlash))) {
                closeIdx = k;
                break;
              }
              // Unspaced mid-word slash like /tmp/ai -> filesystem path, abort
              pathAbort = true;
              break;
            }
            k++;
          }
          if (!pathAbort && closeIdx !== -1 && closeIdx > i + 1) {
            const innerSlice = text.slice(i + 1, closeIdx);
            const isUnixDir = UNIX_ROOT_DIR_RE.test(innerSlice);
            const looksCarvePhrase =
              Boolean(opts.isCarve) ||
              /[\s"«'»()]/.test(innerSlice) ||
              (prevCh === '(' && text[closeIdx + 1] === ')');
            if (!isUnixDir && looksCarvePhrase) {
              return { kind: 'em', start: i, end: closeIdx + 1, innerStart: i + 1, innerEnd: closeIdx };
            }
          }
        }
      }

      // 6. Cited session reference deja:<id> or deja:<harness>:<id>
      if (allowLink && (ch === 'd' || ch === 'D') && text.slice(i, i + 5).toLowerCase() === 'deja:') {
        const prevCh = i > 0 ? text[i - 1] : '';
        if (!prevCh || (!isWordChar(prevCh) && prevCh !== '/' && prevCh !== ':')) {
          const rest = text.slice(i + 5, Math.min(rangeEnd, i + 80));
          const citeM = /^([A-Za-z0-9][A-Za-z0-9._:-]{3,63})/.exec(rest);
          if (citeM) {
            const rawTarget = citeM[1].replace(/[.,;:!?)]+$/, '');
            if (rawTarget.length >= 4) {
              return { kind: 'deja-cite', start: i, end: i + 5 + rawTarget.length, target: rawTarget };
            }
          }
        }
      }

      i++;
    }
    return null;
  }

  function openCitedTarget(rawTarget) {
    const clean = String(rawTarget || '').trim().replace(/^deja:/i, '');
    if (!clean) return;
    const parsed = parseSessionParam(clean);
    if (parsed && parsed.id) {
      openSessionReader(parsed.harness, parsed.id, undefined, { pushHistory: true });
    }
  }

  function appendInlineFormattedRange(parent, text, rangeStart, rangeEnd, spans, rawOpts) {
    if (rangeEnd <= rangeStart) return;
    const opts = rawOpts || {};
    let cursor = rangeStart;

    while (cursor < rangeEnd) {
      const tok = scanNextInlineToken(text, cursor, rangeEnd, opts);
      if (!tok) break;
      if (tok.start > cursor) {
        appendHighlightedRange(parent, text, cursor, tok.start, spans);
      }

      if (tok.kind === 'dangling-tick') {
        // Drop orphan unclosed backtick right before trailing ellipsis
      } else if (tok.kind === 'code') {
        const innerText = text.slice(tok.innerStart, tok.innerEnd);
        const citeCodeM = /^deja:([A-Za-z0-9][A-Za-z0-9._:-]{3,63})$/i.exec(innerText.trim());
        if (citeCodeM && !opts.inLink) {
          const citeBtn = el('button', {
            type: 'button',
            className: 'recall-id-link',
            title: `Read cited session ${citeCodeM[1]}`,
            onClick: (ev) => {
              ev.preventDefault();
              ev.stopPropagation();
              openCitedTarget(citeCodeM[1]);
            },
          });
          appendHighlightedRange(citeBtn, text, tok.innerStart, tok.innerEnd, spans);
          parent.appendChild(citeBtn);
        } else {
          const codeNode = el('code', { className: 'md-code' });
          appendHighlightedRange(codeNode, text, tok.innerStart, tok.innerEnd, spans);
          parent.appendChild(codeNode);
        }
      } else if (tok.kind === 'deja-cite') {
        const citeBtn = el('button', {
          type: 'button',
          className: 'recall-id-link',
          title: `Read cited session ${tok.target}`,
          onClick: (ev) => {
            ev.preventDefault();
            ev.stopPropagation();
            openCitedTarget(tok.target);
          },
        });
        appendHighlightedRange(citeBtn, text, tok.start, tok.end, spans);
        parent.appendChild(citeBtn);
      } else if (tok.kind === 'strong') {
        const strongNode = el('strong', { className: 'md-strong' });
        appendInlineFormattedRange(strongNode, text, tok.innerStart, tok.innerEnd, spans, {
          ...opts,
          allowBold: false,
        });
        parent.appendChild(strongNode);
      } else if (tok.kind === 'em') {
        const emNode = el('em', { className: 'md-em' });
        appendInlineFormattedRange(emNode, text, tok.innerStart, tok.innerEnd, spans, {
          ...opts,
          allowEm: false,
          allowSlashEm: false,
        });
        parent.appendChild(emNode);
      } else if (tok.kind === 'link') {
        const linkUrl = text.slice(tok.urlStart, tok.urlEnd);
        const safeHttp = safeExternalURL(linkUrl);
        let lStart = tok.labelStart;
        let lEnd = tok.labelEnd;

        if (safeHttp) {
          const anchor = el('a', {
            className: 'md-link',
            href: safeHttp,
            target: '_blank',
            rel: 'noopener noreferrer',
            onClick: (ev) => ev.stopPropagation(),
          });
          appendInlineFormattedRange(anchor, text, lStart, lEnd, spans, { ...opts, inLink: true });
          parent.appendChild(anchor);
        } else if (linkUrl.startsWith('file://') || linkUrl.startsWith('/')) {
          if (lEnd - lStart >= 2 && text[lStart] === '`' && text[lEnd - 1] === '`') {
            lStart++;
            lEnd--;
          }
          const codeLink = el('code', {
            className: 'md-code',
            title: linkUrl.replace(/^file:\/\//, ''),
          });
          if (opts.shortenFileLabel && !spans.length) {
            const rawLbl = text.slice(lStart, lEnd);
            codeLink.textContent = leafName(rawLbl) || rawLbl;
          } else {
            appendHighlightedRange(codeLink, text, lStart, lEnd, spans);
          }
          parent.appendChild(codeLink);
        } else {
          const spanWrap = document.createElement('span');
          appendInlineFormattedRange(spanWrap, text, lStart, lEnd, spans, { ...opts, inLink: true });
          parent.appendChild(spanWrap);
        }

        if (!hasSpanOverlap(spans, tok.labelStart, tok.labelEnd) && hasSpanOverlap(spans, tok.urlStart, tok.urlEnd)) {
          parent.appendChild(document.createTextNode(' ('));
          appendHighlightedRange(parent, text, tok.urlStart, tok.urlEnd, spans);
          parent.appendChild(document.createTextNode(')'));
        }
      }

      cursor = tok.end;
    }

    if (cursor < rangeEnd) {
      appendHighlightedRange(parent, text, cursor, rangeEnd, spans);
    }
  }

  // Offset-preserving inline formatter: renders paired backtick code, **bold**, *italic* / Carve *bold*,
  // Carve /italic/, and [label](url) into safe DOM nodes while keeping exact UTF-16 <mark> highlight coordinates.
  function renderFormattedHighlighted(container, rawText, highlights, fallbackTerms, fmtOpts) {
    const text = String(rawText ?? '');
    clear(container);
    if (!text) return;

    const spans = normalizeSpans(text.length, highlights, fallbackTerms, text);
    const frag = document.createDocumentFragment();
    appendInlineFormattedRange(frag, text, 0, text.length, spans, fmtOpts || {});
    container.appendChild(frag);
  }

  function renderRichInline(container, rawText, fmtOpts) {
    renderFormattedHighlighted(container, rawText, null, null, fmtOpts || { isCarve: false });
  }

  /* ── Offset-Preserving Block Markdown & Carve Renderer for #turn-reader ── */

  function splitLinesWithOffsets(text) {
    const lines = [];
    let pos = 0;
    const len = text.length;
    while (pos <= len) {
      const nl = text.indexOf('\n', pos);
      if (nl === -1) {
        const end = len > pos && text[len - 1] === '\r' ? len - 1 : len;
        lines.push({ raw: text.slice(pos, end), start: pos, end });
        break;
      }
      const end = nl > pos && text[nl - 1] === '\r' ? nl - 1 : nl;
      lines.push({ raw: text.slice(pos, end), start: pos, end });
      pos = nl + 1;
      if (pos === len) {
        lines.push({ raw: '', start: pos, end: pos });
        break;
      }
    }
    return lines;
  }

  function splitPipeRowRanges(text, line) {
    const raw = line.raw;
    let firstPipe = -1;
    let lastPipe = -1;
    for (let i = 0; i < raw.length; i++) {
      if (raw[i] === '|') {
        firstPipe = i;
        break;
      }
      if (!/\s/.test(raw[i]) && raw[i] !== '+') break;
    }
    for (let i = raw.length - 1; i >= 0; i--) {
      if (raw[i] === '|') {
        lastPipe = i;
        break;
      }
      if (!/\s/.test(raw[i])) break;
    }
    if (firstPipe === -1 || lastPipe <= firstPipe) return null;

    const isContinuation = raw.trimStart().startsWith('+');
    const segs = [];
    let segStart = isContinuation ? raw.indexOf('+') + 1 : firstPipe + 1;
    let k = segStart;
    const limit = isContinuation ? (raw[lastPipe] === '|' ? lastPipe : raw.length) : lastPipe;

    while (k < limit) {
      if (raw[k] === '`') {
        k = skipBacktickSpanInLine(raw, k, limit);
        continue;
      }
      if (raw[k] === '\\' && k + 1 < limit) {
        k += 2;
        continue;
      }
      if (raw[k] === '|') {
        segs.push({ start: line.start + segStart, end: line.start + k });
        segStart = k + 1;
      }
      k++;
    }
    segs.push({ start: line.start + segStart, end: line.start + limit });
    return { isContinuation, segs };
  }

  function parseTableCellMeta(text, segStart, segEnd) {
    let s = segStart;
    let e = segEnd;
    let isHeader = false;
    let aligns = null;

    if (s < e && text[s] === '=') {
      isHeader = true;
      s++;
      if (s < e && text[s] === '{') {
        const closeBrace = text.indexOf('}', s + 1);
        if (closeBrace !== -1 && closeBrace < e) {
          const attrText = text.slice(s + 1, closeBrace);
          const alignM = /aligns\s*=\s*"([^"]+)"/.exec(attrText);
          if (alignM) {
            aligns = alignM[1].split(',').map((a) => a.trim().toLowerCase());
          }
          s = closeBrace + 1;
        }
      }
    }

    while (s < e && (text[s] === ' ' || text[s] === '\t')) s++;
    while (e > s && (text[e - 1] === ' ' || text[e - 1] === '\t')) e--;
    const trimmed = text.slice(s, e);
    return { start: s, end: e, trimmed, isHeader, aligns };
  }

  function buildPipeTableNode(text, tableLines, captionLine, spans, fmtOpts) {
    const parsedRows = [];
    let colAligns = [];

    for (const ln of tableLines) {
      const split = splitPipeRowRanges(text, ln);
      if (!split || !split.segs.length) continue;
      const cells = split.segs.map((seg) => parseTableCellMeta(text, seg.start, seg.end));
      for (const c of cells) {
        if (c.aligns && c.aligns.length) colAligns = c.aligns;
      }

      if (split.isContinuation) {
        if (parsedRows.length > 0) {
          const prev = parsedRows[parsedRows.length - 1];
          cells.forEach((c, idx) => {
            if (c.end > c.start && prev.cells[idx]) {
              prev.cells[idx].extraRanges.push({ start: c.start, end: c.end });
            }
          });
        }
        continue;
      }

      const isMdSep = cells.every((c) => /^:?-{2,}:?$/.test(c.trimmed));
      if (isMdSep) {
        if (!colAligns.length) {
          colAligns = cells.map((c) => {
            const left = c.trimmed.startsWith(':');
            const right = c.trimmed.endsWith(':');
            if (left && right) return 'center';
            if (right) return 'right';
            return 'left';
          });
        }
        if (parsedRows.length > 0) {
          parsedRows[parsedRows.length - 1].isHeader = true;
        }
        continue;
      }

      const rowIsHeader = cells.some((c) => c.isHeader);
      parsedRows.push({
        isHeader: rowIsHeader,
        cells: cells.map((c) => ({
          start: c.start,
          end: c.end,
          trimmed: c.trimmed,
          isHeader: rowIsHeader || c.isHeader,
          extraRanges: [],
        })),
      });
    }

    if (!parsedRows.length) return null;

    const table = el('table', { className: 'md-table' });
    if (captionLine) {
      const capM = /^\s*\^\s+(.+)$/.exec(captionLine.raw);
      if (capM) {
        const capOffset = captionLine.raw.indexOf(capM[1]);
        const capEl = el('caption');
        appendInlineFormattedRange(
          capEl,
          text,
          captionLine.start + capOffset,
          captionLine.end,
          spans,
          fmtOpts
        );
        table.appendChild(capEl);
      }
    }

    const thead = el('thead');
    const tbody = el('tbody');
    const activeAboveByCol = [];

    for (const row of parsedRows) {
      const tr = el('tr');
      let lastCellRecord = null;
      let colCursor = 0;

      for (const cell of row.cells) {
        if (cell.trimmed === '<' && lastCellRecord) {
          lastCellRecord.colSpan++;
          lastCellRecord.dom.colSpan = lastCellRecord.colSpan;
          activeAboveByCol[colCursor] = lastCellRecord;
          colCursor++;
          continue;
        }
        if (cell.trimmed === '^' && activeAboveByCol[colCursor]) {
          const above = activeAboveByCol[colCursor];
          above.rowSpan++;
          above.dom.rowSpan = above.rowSpan;
          colCursor++;
          continue;
        }

        const tag = row.isHeader || cell.isHeader ? 'th' : 'td';
        const align = colAligns[colCursor];
        const alignClass = align === 'right' ? 'md-align-right' : align === 'center' ? 'md-align-center' : '';
        const cellDom = el(tag, alignClass ? { className: alignClass } : null);
        appendInlineFormattedRange(cellDom, text, cell.start, cell.end, spans, fmtOpts);
        for (const extra of cell.extraRanges) {
          cellDom.appendChild(document.createElement('br'));
          appendInlineFormattedRange(cellDom, text, extra.start, extra.end, spans, fmtOpts);
        }
        tr.appendChild(cellDom);

        const rec = { dom: cellDom, colSpan: 1, rowSpan: 1 };
        lastCellRecord = rec;
        activeAboveByCol[colCursor] = rec;
        colCursor++;
      }

      if (row.isHeader && !tbody.childNodes.length) {
        thead.appendChild(tr);
      } else {
        tbody.appendChild(tr);
      }
    }

    if (thead.childNodes.length) table.appendChild(thead);
    if (tbody.childNodes.length) table.appendChild(tbody);
    return el('div', { className: 'md-table-wrap' }, table);
  }

  function matchListMarker(rawLine) {
    const ulM = /^(\s*)([-*+•])\s+(?=\S)/.exec(rawLine);
    if (ulM) {
      return { kind: 'ul', prefixLen: ulM[0].length, indent: ulM[1].length, num: null };
    }
    const olNumM = /^(\s*)(\d+)[.)]\s+(?=\S)/.exec(rawLine);
    if (olNumM) {
      return { kind: 'ol', prefixLen: olNumM[0].length, indent: olNumM[1].length, num: Number(olNumM[2]) };
    }
    const carveOlM = /^(\s*)\.\s+(?=\S)/.exec(rawLine);
    if (carveOlM) {
      return { kind: 'ol', prefixLen: carveOlM[0].length, indent: carveOlM[1].length, num: null };
    }
    return null;
  }

  function buildCodeFenceNode(text, codeLines, spans) {
    const rawCode = codeLines.map((cl) => text.slice(cl.start, cl.end)).join('\n');
    const codeEl = el('code');
    codeLines.forEach((cl, idx) => {
      if (idx > 0) codeEl.appendChild(document.createTextNode('\n'));
      appendHighlightedRange(codeEl, text, cl.start, cl.end, spans);
    });
    const copyBtn = el(
      'button',
      {
        type: 'button',
        className: 'code-copy-btn',
        title: 'Copy code block',
        'aria-label': 'Copy code block',
        onClick: (ev) => {
          ev.stopPropagation();
          copyText(rawCode, ev.currentTarget, 'Copied code', { preserveIndent: true, echo: false });
        },
      },
      'Copy'
    );
    return el('div', { className: 'turn-code-block' }, el('pre', { className: 'md-pre' }, codeEl), copyBtn);
  }

  function renderBlockLinesInto(frag, text, lines, fromIdx, toIdx, spans, fmtOpts) {
    let i = fromIdx;
    while (i < toIdx) {
      const ln = lines[i];
      const trimmed = ln.raw.trim();

      if (!trimmed) {
        i++;
        continue;
      }

      // 1. Coalesced [Attachment] markers
      if (/^\[Attachment(?::\s*[^\]]+)?\]$/i.test(trimmed)) {
        const attachLines = [ln];
        let j = i + 1;
        while (j < toIdx) {
          const jt = lines[j].raw.trim();
          if (!jt) {
            j++;
            continue;
          }
          if (/^\[Attachment(?::\s*[^\]]+)?\]$/i.test(jt)) {
            attachLines.push(lines[j]);
            j++;
            continue;
          }
          break;
        }
        const anyHit = attachLines.some((al) => hasSpanOverlap(spans, al.start, al.end));
        const attNode = el('div', { className: 'md-attachment' });
        if (anyHit) {
          attachLines.forEach((al, idx) => {
            if (idx > 0) attNode.appendChild(document.createTextNode(' · '));
            appendHighlightedRange(attNode, text, al.start, al.end, spans);
          });
        } else {
          attNode.textContent = attachLines.length === 1 ? '[attachment]' : `[${fmtNum(attachLines.length)} attachments]`;
        }
        frag.appendChild(attNode);
        i = j;
        continue;
      }

      // 2. Fenced code block (``` or ~~~)
      const fenceM = /^(\s*)(`{3,}|~{3,})(.*)$/.exec(ln.raw);
      if (fenceM) {
        const fenceChar = fenceM[2][0];
        const fenceLen = fenceM[2].length;
        const codeLines = [];
        let j = i + 1;
        while (j < toIdx) {
          const closeRe = new RegExp(`^\\s*${fenceChar}{${fenceLen},}\\s*$`);
          if (closeRe.test(lines[j].raw)) {
            j++;
            break;
          }
          codeLines.push(lines[j]);
          j++;
        }
        frag.appendChild(buildCodeFenceNode(text, codeLines, spans));
        i = j;
        continue;
      }

      // 3. Carve ::: admonition container
      const calloutM = /^(:{3,})\s*(.*)$/.exec(ln.raw);
      if (calloutM) {
        const colons = calloutM[1];
        const titleRaw = calloutM[2].trim();
        let j = i + 1;
        while (j < toIdx && lines[j].raw.trim() !== colons) {
          j++;
        }
        const aside = el('aside', { className: 'md-callout' });
        if (titleRaw) {
          const titleOffset = ln.raw.indexOf(titleRaw);
          const titleDiv = el('div', { className: 'md-callout-title' });
          appendHighlightedRange(titleDiv, text, ln.start + titleOffset, ln.end, spans);
          aside.appendChild(titleDiv);
        }
        const innerFrag = document.createDocumentFragment();
        renderBlockLinesInto(innerFrag, text, lines, i + 1, j, spans, fmtOpts);
        aside.appendChild(innerFrag);
        frag.appendChild(aside);
        i = j < toIdx ? j + 1 : j;
        continue;
      }

      // 4. Headings (# .. ######) — kept upright per Lupton / uiux.md
      const headM = /^(\s*#{1,6}\s+)(.+)$/.exec(ln.raw);
      if (headM) {
        const hashes = headM[1].trim().length;
        const level = Math.min(4, Math.max(1, hashes));
        const tag = level <= 3 ? 'h3' : 'h4';
        const hNode = el(tag, { className: `md-heading md-h${level}` });
        appendInlineFormattedRange(hNode, text, ln.start + headM[1].length, ln.end, spans, fmtOpts);
        frag.appendChild(hNode);
        i++;
        continue;
      }

      // 5. Horizontal rule
      if (/^(?:---+|___+|\*\*\*+)$/.test(trimmed)) {
        frag.appendChild(el('hr', { className: 'md-hr' }));
        i++;
        continue;
      }

      // 6. Pipe table (Markdown & Carve |=, +, ^, <)
      if (/^\s*\|.+\|\s*$/.test(ln.raw)) {
        const tableLines = [ln];
        let j = i + 1;
        while (j < toIdx) {
          const r = lines[j].raw;
          if (/^\s*\|.+\|\s*$/.test(r) || (/^\s*\+/.test(r) && r.includes('|'))) {
            tableLines.push(lines[j]);
            j++;
          } else {
            break;
          }
        }
        let captionLine = null;
        if (j < toIdx && /^\s*\^\s+\S/.test(lines[j].raw)) {
          captionLine = lines[j];
          j++;
        }
        const tblNode =
          tableLines.length >= 2 || /^\s*\|=/.test(ln.raw)
            ? buildPipeTableNode(text, tableLines, captionLine, spans, fmtOpts)
            : null;
        if (tblNode) {
          frag.appendChild(tblNode);
          i = j;
          continue;
        }
      }

      // 7. Blockquote (> ...)
      const quoteM = /^(\s*>\s?)/.exec(ln.raw);
      if (quoteM) {
        const bq = el('blockquote', { className: 'md-quote' });
        const p = el('p', { className: 'md-p' });
        let firstLine = true;
        while (i < toIdx) {
          const qm = /^(\s*>\s?)/.exec(lines[i].raw);
          if (!qm) break;
          if (!firstLine) p.appendChild(document.createElement('br'));
          appendInlineFormattedRange(p, text, lines[i].start + qm[1].length, lines[i].end, spans, fmtOpts);
          firstLine = false;
          i++;
        }
        bq.appendChild(p);
        frag.appendChild(bq);
        continue;
      }

      // 8. Lists (unordered -, *, • and ordered 1., 2. + Carve auto-numbered . Item)
      const listStart = matchListMarker(ln.raw);
      if (listStart) {
        const listKind = listStart.kind;
        const listEl = el(listKind, {
          className: listKind === 'ol' ? 'md-list md-ol' : 'md-list',
        });
        let autoCounter = listStart.num || 1;
        if (listKind === 'ol' && autoCounter !== 1) {
          listEl.setAttribute('start', String(autoCounter));
        }

        while (i < toIdx) {
          const curMarker = matchListMarker(lines[i].raw);
          if (!curMarker || curMarker.kind !== listKind) break;
          const liProps = {};
          if (listKind === 'ol') {
            const val = curMarker.num !== null ? curMarker.num : autoCounter;
            liProps.value = String(val);
            autoCounter = val + 1;
          }
          const li = el('li', liProps);
          appendInlineFormattedRange(li, text, lines[i].start + curMarker.prefixLen, lines[i].end, spans, fmtOpts);
          i++;

          // Look ahead across blank lines ONLY if the next non-blank line continues the same list kind
          let peek = i;
          while (peek < toIdx && !lines[peek].raw.trim()) peek++;
          if (peek > i && peek < toIdx) {
            const nextM = matchListMarker(lines[peek].raw);
            if (nextM && nextM.kind === listKind) {
              i = peek;
            }
          }
          listEl.appendChild(li);
        }
        frag.appendChild(listEl);
        continue;
      }

      // 9. Standard prose paragraph (always consumes at least the current line for strict forward progress)
      const p = el('p', { className: 'md-p' });
      let firstInPara = true;
      while (i < toIdx) {
        const cur = lines[i];
        const curTrim = cur.raw.trim();
        if (!curTrim) break;
        if (
          !firstInPara &&
          (/^\[Attachment(?::\s*[^\]]+)?\]$/i.test(curTrim) ||
            /^(\s*)(`{3,}|~{3,})/.test(cur.raw) ||
            /^:{3,}\s*/.test(cur.raw) ||
            /^\s*#{1,6}\s+\S/.test(cur.raw) ||
            /^(?:---+|___+|\*\*\*+)$/.test(curTrim) ||
            /^\s*\|.+\|\s*$/.test(cur.raw) ||
            /^\s*>\s?/.test(cur.raw) ||
            matchListMarker(cur.raw))
        ) {
          break;
        }
        if (!firstInPara) p.appendChild(document.createElement('br'));
        appendInlineFormattedRange(p, text, cur.start, cur.end, spans, fmtOpts);
        firstInPara = false;
        i++;
      }
      frag.appendChild(p);
    }
  }

  function renderRichBlocks(container, rawText, highlights, fallbackTerms, opts) {
    const text = String(rawText ?? '');
    clear(container);
    if (!text) return [];
    const options = opts || {};
    const isCarve = options.isCarve !== undefined ? Boolean(options.isCarve) : isCarveHarnessName(options.harness);
    const spans = normalizeSpans(text.length, highlights, fallbackTerms, text);
    const lines = splitLinesWithOffsets(text);
    const frag = document.createDocumentFragment();
    renderBlockLinesInto(frag, text, lines, 0, lines.length, spans, { isCarve });
    container.appendChild(frag);
    return spans;
  }

  /* ── Booru Query Tokenizer & Facet Toggler ── */

  const KNOWN_FACET_NS = new Set(['repo', 'host', 'harness', 'lang', 'kind', 'topic', 'file', 'since']);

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
        if (KNOWN_FACET_NS.has(ns) && val.length > 0 && !(ns === 'since' && sign === '-')) {
          tokens.push({ raw, isFacet: true, neg: sign === '-', ns, val });
          continue;
        }
      }
      tokens.push({ raw, isFacet: false });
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
    const seen = new Set();
    if (Array.isArray(state.activeFacets)) {
      for (const af of state.activeFacets) {
        const ns = String(af.namespace || '').toLowerCase();
        const val = String(af.value || '').toLowerCase();
        if (ns && val) seen.add(`${ns}:${val}:${af.negated ? '1' : '0'}`);
      }
    }
    const parsed = tokenizeQuery(state.q);
    let hasTokenSince = false;
    for (const tok of parsed) {
      if (!tok.isFacet) continue;
      if (tok.ns === 'since') {
        hasTokenSince = true;
      } else if (tok.ns === 'file' && tok.val) {
        seen.add(`file:${tok.val.toLowerCase()}:${tok.neg ? '1' : '0'}`);
      }
    }
    return seen.size + (state.since || hasTokenSince ? 1 : 0);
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

  function lockButtonMinWidth(btn, fallbackPx) {
    if (!btn) return;
    if (!btn.dataset.lockedMinW) {
      const w = btn.offsetWidth > 0 ? Math.ceil(btn.offsetWidth) : fallbackPx || 0;
      if (w > 0) {
        btn.dataset.lockedMinW = String(w);
        btn.style.minWidth = `${w}px`;
      }
    }
  }

  function formatCopyStatus(statusMsg, str, options) {
    const prefix = String(statusMsg || 'Copied')
      .replace(/\s+/g, ' ')
      .trim();
    if (options && (options.echo === false || options.echoValue === false)) {
      return prefix.length > 56 ? `${prefix.slice(0, 55).trimEnd()}…` : prefix;
    }
    const single = String(str || '')
      .replace(/\s+/g, ' ')
      .trim();
    if (!single) {
      return prefix.length > 56 ? `${prefix.slice(0, 55).trimEnd()}…` : prefix;
    }
    const combined = `${prefix}: ${single}`;
    return combined.length > 56 ? `${combined.slice(0, 55).trimEnd()}…` : combined;
  }

  async function writeClipboardString(str) {
    let ok = false;
    try {
      if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
        await navigator.clipboard.writeText(str);
        ok = true;
      }
    } catch (_err) {
      ok = false;
    }
    if (!ok && document.body && typeof document.execCommand === 'function') {
      const prevFocus = document.activeElement;
      const ta = document.createElement('textarea');
      ta.value = str;
      ta.setAttribute('readonly', '');
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      try {
        if (typeof ta.select === 'function') ta.select();
        ok = Boolean(document.execCommand('copy'));
      } catch (_err) {
        ok = false;
      } finally {
        if (ta.parentNode) ta.parentNode.removeChild(ta);
        if (prevFocus && prevFocus !== document.body && typeof prevFocus.focus === 'function') {
          try {
            prevFocus.focus({ preventScroll: true });
          } catch (_focusErr) {
            prevFocus.focus();
          }
        }
      }
    }
    return ok;
  }

  function buildDejaRefTag(item) {
    if (!item || !item.id) return '';
    const harness = String(item.harness || '').trim();
    const id = String(item.id || '').trim();
    const fullId = harness ? `${harness}:${id}` : id;
    const rawTitle = String(item.title || '')
      .replace(/[\r\n\t]+/g, ' ')
      .replace(/[\[\]"]+/g, '')
      .replace(/\s+/g, ' ')
      .trim();
    const clipped = rawTitle.length > 72 ? `${rawTitle.slice(0, 71)}…` : rawTitle;
    if (clipped) {
      return `[Deja: "${clipped}"; id=${fullId}]`;
    }
    const shortId = String(item.short_id || id.slice(0, 12)).trim();
    return `[Deja: ${harness ? `${harness}:` : ''}${shortId}; id=${fullId}]`;
  }

  function flashCopyButton(btn, ok, fallbackMinW) {
    if (!btn) return;
    lockButtonMinWidth(btn, fallbackMinW);
    if (btn._copyTimer) clearTimeout(btn._copyTimer);
    const prevLabel = btn.dataset.origLabel || btn.textContent;
    btn.dataset.origLabel = prevLabel;
    delete btn.dataset.pendingCopy;
    btn.dataset.state = ok ? 'copied' : 'error';
    const compact = prevLabel.trim().length <= 5;
    btn.textContent = ok ? (compact ? '✓' : '✓ copied') : compact ? '!' : 'failed';
    btn._copyTimer = setTimeout(() => {
      delete btn.dataset.state;
      btn.textContent = prevLabel;
      btn._copyTimer = null;
    }, 1600);
  }

  async function copyText(value, btn, statusMsg, opts) {
    const options = opts || {};
    const raw = String(value ?? '');
    const str = options.preserveIndent ? raw.replace(/\r?\n$/, '') : raw.trim();
    if (!str || !str.trim()) return false;

    const ok = await writeClipboardString(str);
    flashCopyButton(btn, ok, options.minWidth);

    if (statusMsg || !btn || options.alwaysToast) {
      showStatus(ok ? formatCopyStatus(statusMsg, str, options) : 'Clipboard write blocked', ok ? '' : 'error');
    }
    return ok;
  }

  function disarmPointerCopyFallback(resetBtn) {
    if (readerOpenStatusTimer) {
      clearTimeout(readerOpenStatusTimer);
      readerOpenStatusTimer = null;
    }
    state.pendingPointerCopy = '';
    const slot = document.getElementById('reader-open-status');
    if (slot && slot.dataset.armed === '1') {
      delete slot.dataset.armed;
      slot.textContent = '';
      slot.removeAttribute('title');
    }
    if (resetBtn && pendingPointerBtn) {
      delete pendingPointerBtn.dataset.pendingCopy;
      delete pendingPointerBtn.dataset.state;
      if (pendingPointerBtn.dataset.origLabel) {
        pendingPointerBtn.textContent = pendingPointerBtn.dataset.origLabel;
      }
    }
    if (resetBtn || !pendingPointerBtn || !pendingPointerBtn.dataset.pendingCopy) {
      pendingPointerBtn = null;
    }
  }

  function armReaderOpenCopyFallback(text, labelHint, sourceBtn) {
    if (pendingPointerBtn && pendingPointerBtn !== sourceBtn) {
      delete pendingPointerBtn.dataset.pendingCopy;
      delete pendingPointerBtn.dataset.state;
      if (pendingPointerBtn.dataset.origLabel) {
        pendingPointerBtn.textContent = pendingPointerBtn.dataset.origLabel;
      }
    }
    pendingPointerBtn = sourceBtn || null;
    state.pendingPointerCopy = text;
    const slot = document.getElementById('reader-open-status');
    if (!slot) return;
    if (readerOpenStatusTimer) clearTimeout(readerOpenStatusTimer);
    slot.dataset.armed = '1';
    delete slot.dataset.tone;
    slot.textContent = labelHint || 'Click to copy';
    slot.title = text;
    readerOpenStatusTimer = setTimeout(() => {
      disarmPointerCopyFallback(true);
    }, 15000);
  }

  async function copyWithAsyncLoader(loaderFn, btn, statusMsgOrFn, opts) {
    const options = opts || {};
    const resolveMsg = (txt) => (typeof statusMsgOrFn === 'function' ? statusMsgOrFn(txt) : statusMsgOrFn);

    if (btn && btn.dataset.pendingCopy) {
      const cached = btn.dataset.pendingCopy;
      delete btn.dataset.pendingCopy;
      delete btn.dataset.state;
      if (btn.dataset.origLabel) btn.textContent = btn.dataset.origLabel;
      if (pendingPointerBtn === btn) pendingPointerBtn = null;
      disarmPointerCopyFallback(false);
      return copyText(cached, btn, resolveMsg(cached), options);
    }

    if (btn) {
      lockButtonMinWidth(btn, options.minWidth);
      btn.dataset.origLabel = btn.dataset.origLabel || btn.textContent;
      btn.disabled = true;
      btn.dataset.state = 'busy';
    }

    const extractRawString = (val) => {
      if (val && typeof val === 'object') {
        return String(val.path ?? val.text ?? '');
      }
      return String(val ?? '');
    };
    const normalizeOut = (rawVal) => {
      const s = extractRawString(rawVal);
      return options.preserveIndent ? s.replace(/\r?\n$/, '') : s.trim();
    };

    const textPromise = Promise.resolve().then(loaderFn);
    let itemWritePromise = null;
    if (
      !options.deferClipboardWrite &&
      navigator.clipboard &&
      typeof navigator.clipboard.write === 'function' &&
      typeof ClipboardItem !== 'undefined' &&
      typeof Blob !== 'undefined'
    ) {
      try {
        const blobPromise = textPromise.then((resolved) => {
          if (resolved && typeof resolved === 'object' && resolved.clipboardCopied) {
            throw new Error('server_clipboard_copied');
          }
          const clean = normalizeOut(resolved);
          if (!clean || !clean.trim()) throw new Error('empty clipboard payload');
          return new Blob([clean], { type: 'text/plain' });
        });
        const clipItem = new ClipboardItem({ 'text/plain': blobPromise });
        itemWritePromise = navigator.clipboard.write([clipItem]);
        if (itemWritePromise && typeof itemWritePromise.catch === 'function') {
          itemWritePromise.catch(() => {});
        }
      } catch (_syncClipErr) {
        itemWritePromise = null;
      }
    }

    try {
      const rawResolved = await textPromise;
      const serverCopied = Boolean(rawResolved && typeof rawResolved === 'object' && rawResolved.clipboardCopied);
      const str = normalizeOut(rawResolved);
      if (!str || !str.trim()) {
        if (btn) {
          btn.disabled = false;
          delete btn.dataset.state;
        }
        return false;
      }

      let ok = serverCopied;
      if (!ok && itemWritePromise) {
        try {
          await itemWritePromise;
          ok = true;
        } catch (_asyncClipErr) {
          ok = false;
        }
      }
      if (!ok) {
        ok = await writeClipboardString(str);
      }

      if (btn) btn.disabled = false;
      if (ok) {
        if (pendingPointerBtn === btn) pendingPointerBtn = null;
        disarmPointerCopyFallback(false);
        flashCopyButton(btn, true, options.minWidth);
        const msg = resolveMsg(str);
        if (msg || !btn || options.alwaysToast) {
          showStatus(formatCopyStatus(msg, str, options), options.tone || '');
        }
        if (options.readerStatusOnOk) {
          showReaderOpenStatus(options.readerStatusOnOk(str), 'ok');
        }
        return true;
      }

      // LAN HTTP (!window.isSecureContext) 2nd-click fallback with cached payload
      if (btn) {
        if (btn._copyTimer) clearTimeout(btn._copyTimer);
        btn.dataset.pendingCopy = str;
        btn.dataset.state = 'armed';
        btn.textContent = 'Click to copy';
      }
      if (options.armReaderSlot) {
        armReaderOpenCopyFallback(str, options.armedSlotLabel || 'Click to copy', btn);
      } else if (btn) {
        pendingPointerBtn = btn;
      }
      showStatus('Loaded · click to copy', '');
      return false;
    } catch (err) {
      if (btn) {
        btn.disabled = false;
        flashCopyButton(btn, false, options.minWidth);
      }
      const errMsg = (err && err.message) || 'request failed';
      showStatus(`Copy failed: ${errMsg}`, 'error');
      if (options.armReaderSlot) {
        showReaderOpenStatus(errMsg, 'error');
      }
      return false;
    }
  }

  /* ── DSH-Style 1-Click Native Open, Gorge Pointer & Session Transmute ── */

  const SAFE_RAW_POINTER_PATH_RE = /^[A-Za-z0-9_./:@+-]+$/;

  function formatPointerPath(rawPath) {
    const p = String(rawPath || '').trim();
    if (!p) return '';
    if (SAFE_RAW_POINTER_PATH_RE.test(p)) return p;
    return `'${p.replace(/'/g, "'\\''")}'`;
  }

  function canPointSession(item) {
    if (!item || !item.id || item.is_note) return false;
    if (item.can_bucket === false) return false;
    if (item.has_source_file === true || item.can_bucket === true) return true;
    if (item.has_source_file === false) return false;
    if (state.hasSourceFileField) return false;
    const h = String(item.harness || '').toLowerCase();
    return h !== 'cursor' && h !== 'hermes';
  }

  function canTransmuteSession(item) {
    if (!item || !item.id || item.is_note) return false;
    if (item.can_transmute === false) return false;
    if (item.can_transmute === true) return true;
    const h = String(item.harness || '').toLowerCase();
    if (item.source_kind === 'crv' || isCarveHarnessName(h)) return true;
    return Boolean(h && h !== 'antigravity');
  }

  function canForkSessionAtTurn(item) {
    if (!item || !item.id || item.is_note) return false;
    if (typeof item.can_fork === 'boolean') return item.can_fork;
    const lifecycle = String(item.lifecycle || '').toLowerCase();
    const sourceKind = String(item.source_kind || '').toLowerCase();
    const proj = String(item.project || '').toLowerCase();
    if (
      lifecycle !== '' ||
      sourceKind === 'imported' ||
      item.is_imported === true ||
      Boolean(item.shared_from) ||
      proj.startsWith('imported:') ||
      String(item.id || '').startsWith('imported-')
    ) {
      return false;
    }
    if (item.can_transmute === true) return true;
    if (String(item.harness || '').toLowerCase() === 'antigravity') return true;
    if (item.can_transmute === false) return false;
    return Boolean(item.harness || item.id);
  }

  function basketKey(item) {
    if (!item || !item.id) return '';
    const h = String(item.harness || '').trim();
    const id = String(item.id || '').trim();
    const base = h ? `${h}:${id}` : id;
    const atTurn = Number(item.at_turn || 0);
    return atTurn > 0 ? `${base}@T${atTurn}` : base;
  }

  function isNodePinnedInBasket(harness, id, atTurn) {
    const exact = basketKey({ harness, id, at_turn: atTurn });
    if (exact && state.pinnedBasket.has(exact)) return true;
    if (!atTurn) {
      const prefix = `${harness ? `${harness}:` : ''}${id}@T`;
      for (const k of state.pinnedBasket.keys()) {
        if (k.startsWith(prefix)) return true;
      }
    }
    return false;
  }

  function syncGraphNodePinStates() {
    const svg = document.getElementById('swimlane-svg');
    if (!svg) return;
    svg.querySelectorAll('[data-pin-id]').forEach((node) => {
      const h = node.getAttribute('data-pin-harness') || '';
      const id = node.getAttribute('data-pin-id') || '';
      const atTurn = Number(node.getAttribute('data-pin-turn') || 0);
      node.classList.toggle('is-pinned-node', isNodePinnedInBasket(h, id, atTurn));
    });
  }

  function syncEpisodeRowPinStates() {
    document.querySelectorAll('.ep-row').forEach((row) => {
      const key = row.dataset.basketKey || '';
      const pinned = Boolean(key && state.pinnedBasket.has(key));
      row.classList.toggle('is-pinned', pinned);
      const left = row.querySelector('.ep-head-left');
      const existingMark = left ? left.querySelector('.ep-pin-mark') : null;
      if (pinned && left && !existingMark) {
        left.insertBefore(el('span', { className: 'ep-pin-mark', title: 'Pinned to Gorge basket (x)' }, '●'), left.firstChild);
      } else if (!pinned && existingMark && existingMark.parentNode) {
        existingMark.parentNode.removeChild(existingMark);
      }
    });
  }

  function renderBasketBar() {
    const bar = document.getElementById('basket-bar');
    const summaryEl = document.getElementById('basket-summary');
    const pointBtn = document.getElementById('basket-point-btn');
    const basketSynthT3Btn = document.getElementById('basket-synth-t3-btn');
    const basketSynthBtn = document.getElementById('basket-synth-btn');
    const graphBar = document.getElementById('graph-synth-bar');
    const graphSummaryEl = document.getElementById('graph-synth-summary');
    const graphSynthT3Btn = document.getElementById('graph-synth-t3-btn');
    const graphSynthBtn = document.getElementById('graph-synth-btn');

    const count = state.pinnedBasket.size;
    if (count <= 0) {
      if (bar) bar.hidden = true;
      if (summaryEl) summaryEl.textContent = '';
      if (graphBar) graphBar.hidden = true;
      if (graphSummaryEl) graphSummaryEl.textContent = '';
      return;
    }

    const entries = Array.from(state.pinnedBasket.values());
    const previewNames = entries
      .slice(0, 3)
      .map((it) => {
        const base = it.short_id || String(it.id || '').slice(0, 8);
        return it.at_turn > 0 && !String(base).includes('@T') ? `${base}@T${it.at_turn}` : base;
      })
      .join(' + ');
    const summaryText = `${fmtNum(count)} pinned${previewNames ? ` · ${previewNames}${count > 3 ? '…' : ''}` : ''}`;
    const fullTitle = entries
      .map((it) => `[${it.harness || 'agent'}] ${it.title || it.id}${it.at_turn > 0 ? ` @T${it.at_turn}` : ''}`)
      .join('\n');
    const synthLabel = count >= 2 ? `Synthesize ${fmtNum(count)} -> agy ↗` : 'Fork -> agy ↗';
    const synthT3Label = count >= 2 ? `Synthesize ${fmtNum(count)} -> T3 ↗` : 'Drive -> T3 ↗';
    const t3Ready = Boolean(state.t3 && state.t3.available);

    if (bar) {
      bar.hidden = false;
      if (summaryEl) {
        summaryEl.textContent = summaryText;
        summaryEl.title = fullTitle;
      }
      if (pointBtn && !pointBtn.dataset.state) {
        delete pointBtn.dataset.origLabel;
        delete pointBtn.dataset.pendingCopy;
        pointBtn.textContent = `Point ${fmtNum(count)}`;
      }
      if (basketSynthT3Btn) {
        basketSynthT3Btn.hidden = !t3Ready;
        if (!basketSynthT3Btn.dataset.state) {
          basketSynthT3Btn.textContent = synthT3Label;
        }
      }
      if (basketSynthBtn && !basketSynthBtn.dataset.state) {
        basketSynthBtn.textContent = synthLabel;
      }
    }
    if (graphBar) {
      graphBar.hidden = false;
      if (graphSummaryEl) {
        graphSummaryEl.textContent = summaryText;
        graphSummaryEl.title = fullTitle;
      }
      if (graphSynthT3Btn) {
        graphSynthT3Btn.hidden = !t3Ready;
        if (!graphSynthT3Btn.dataset.state) {
          graphSynthT3Btn.textContent = synthT3Label;
        }
      }
      if (graphSynthBtn && !graphSynthBtn.dataset.state) {
        graphSynthBtn.textContent = synthLabel;
      }
    }
  }

  function toggleEpisodeBasket(item) {
    const key = basketKey(item);
    if (!key) return;
    if (state.pinnedBasket.has(key)) {
      state.pinnedBasket.delete(key);
    } else {
      const atTurn = Number(item.at_turn || 0);
      state.pinnedBasket.set(key, {
        harness: String(item.harness || ''),
        id: String(item.id || ''),
        short_id: String(item.short_id || ''),
        title: String(item.title || item.short_id || item.id || ''),
        at_turn: atTurn > 0 ? atTurn : 0,
      });
    }
    const pointBtn = document.getElementById('basket-point-btn');
    if (pointBtn) {
      delete pointBtn.dataset.state;
      delete pointBtn.dataset.origLabel;
      delete pointBtn.dataset.pendingCopy;
    }
    syncEpisodeRowPinStates();
    syncGraphNodePinStates();
    renderBasketBar();
  }

  function clearEpisodeBasket() {
    if (!state.pinnedBasket.size) return;
    state.pinnedBasket.clear();
    syncEpisodeRowPinStates();
    syncGraphNodePinStates();
    renderBasketBar();
  }

  async function requestOpenBucketPointer(bodyObj) {
    const res = await fetch('/api/open', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json',
        'X-Deja-Action': 'open',
      },
      body: JSON.stringify(bodyObj),
    });
    let payload = null;
    try {
      payload = await res.json();
    } catch (_err) {
      payload = null;
    }
    if (!res.ok) {
      throw new Error((payload && payload.error) || `HTTP ${res.status}`);
    }
    const rawPath = (payload && (payload.path || payload.pointer_path || payload.staging_dir)) || '';
    const formatted = formatPointerPath(rawPath);
    if (!formatted) {
      throw new Error('empty pointer path');
    }
    return {
      path: formatted,
      clipboardCopied: Boolean(payload && payload.clipboard_copied),
    };
  }

  function triggerPointSession(item, btn) {
    if (!canPointSession(item)) return Promise.resolve(false);
    const harness = String(item.harness || '');
    const id = String(item.id || '');
    return copyWithAsyncLoader(
      () => requestOpenBucketPointer({ harness, id, target: 'bucket' }),
      btn,
      'Copied pointer',
      {
        preserveIndent: true,
        deferClipboardWrite: true,
        alwaysToast: true,
        tone: 'ok',
        minWidth: 44,
        armReaderSlot: Boolean(state.reader.open && state.reader.id === id),
        armedSlotLabel: 'Click to copy pointer',
        readerStatusOnOk: (p) => (state.reader.open && state.reader.id === id ? `pointed ${leafName(p)}` : ''),
      }
    );
  }

  function triggerPointBasket(btn) {
    if (!state.pinnedBasket.size) return Promise.resolve(false);
    const seen = new Set();
    const items = [];
    for (const it of state.pinnedBasket.values()) {
      const h = String(it.harness || '');
      const id = String(it.id || '');
      const k = `${h}:${id}`;
      if (!id || seen.has(k)) continue;
      seen.add(k);
      items.push({ harness: h, id });
    }
    const n = items.length;
    return copyWithAsyncLoader(
      () => requestOpenBucketPointer({ items, target: 'bucket' }),
      btn,
      `Staged ${fmtNum(n)}`,
      {
        preserveIndent: true,
        deferClipboardWrite: true,
        alwaysToast: true,
        tone: 'ok',
        minWidth: 58,
        armReaderSlot: state.reader.open,
        armedSlotLabel: `Click to copy (${fmtNum(n)})`,
        readerStatusOnOk: (p) => (state.reader.open ? `staged ${fmtNum(n)} -> ${leafName(p)}` : ''),
      }
    );
  }

  function isOpenable(item) {
    if (!item || !item.id) return false;
    return item.open_kind === 'terminal' || item.open_kind === 'browser';
  }

  function openTooltip(item, target) {
    if (target === 'transmute') {
      return 'Fork in agy';
    }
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
    disarmPointerCopyFallback(true);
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

  function defaultT3ProjectForSession(sess) {
    const t3 = state.t3 || {};
    const projects = Array.isArray(t3.projects) ? t3.projects : [];
    if (!projects.length) return '';
    const rawProj = String((sess && sess.project) || '').trim();
    if (rawProj) {
      const base = rawProj.split(/[\\/]/).filter(Boolean).pop() || rawProj;
      const lower = base.toLowerCase();
      const matched = projects.find(
        (p) => !p.is_umbrella && !p.is_scratch && String(p.title || '').trim().toLowerCase() === lower
      );
      if (matched && matched.id) return matched.id;
    }
    if (t3.default_project_id) return t3.default_project_id;
    return projects[0].id || '';
  }

  function sessionTurnCount(item) {
    if (!item) return 0;
    const explicit = Number(item.total_turns || 0);
    if (explicit > 0) return explicit;
    if (Array.isArray(item.messages) && item.messages.length) {
      let maxSpine = 0;
      let userCount = 0;
      for (const m of item.messages) {
        const st = Number(m && m.spine_turn);
        if (st > maxSpine) maxSpine = st;
        if (m && m.role === 'user') userCount++;
      }
      if (maxSpine > 0) return maxSpine;
      if (userCount > 0) return userCount;
    }
    return 0;
  }

  function canSplitSessionToT3(item) {
    return Boolean(
      state.t3 &&
        state.t3.available &&
        item &&
        canTransmuteSession(item) &&
        sessionTurnCount(item) >= SPLIT_RECOMMENDED_MIN_TURNS
    );
  }

  function fillT3ProjectSelect(sel, item, overrideId) {
    if (!sel) return;
    const projects = Array.isArray(state.t3 && state.t3.projects) ? state.t3.projects : [];
    clear(sel);
    projects.forEach((p) => {
      sel.appendChild(el('option', { value: p.id }, p.title || p.id));
    });
    const preferred = overrideId || defaultT3ProjectForSession(item);
    if (preferred) {
      sel.value = preferred;
    }
  }

  function populateReaderT3Projects(sess) {
    const sel = document.getElementById('reader-t3-project');
    const t3Btn = document.getElementById('reader-t3-btn');
    const splitBtn = document.getElementById('reader-split-t3-btn');
    const canDriveT3 = Boolean(state.t3 && state.t3.available && sess && canTransmuteSession(sess));
    if (t3Btn) {
      delete t3Btn.dataset.state;
      t3Btn.disabled = false;
      t3Btn.removeAttribute('aria-busy');
      t3Btn.hidden = !canDriveT3;
    }
    if (splitBtn) {
      delete splitBtn.dataset.state;
      splitBtn.disabled = false;
      splitBtn.removeAttribute('aria-busy');
      splitBtn.hidden = !canSplitSessionToT3(sess);
    }
    if (!sel) return;
    const projects = Array.isArray(state.t3 && state.t3.projects) ? state.t3.projects : [];
    if (!canDriveT3 || !projects.length) {
      sel.value = '';
      sel.hidden = true;
      return;
    }
    fillT3ProjectSelect(sel, sess, '');
    sel.hidden = false;
  }

  async function refreshSplitPreview() {
    const item = state.splitPreview.item;
    if (!item || !item.id) return;
    const previewEl = document.getElementById('split-seed-preview');
    const metaEl = document.getElementById('split-dialog-meta');
    const goalInput = document.getElementById('split-goal-input');
    const projSel = document.getElementById('split-t3-project');
    const launchBtn = document.getElementById('split-launch-t3-btn');

    if (state.splitPreview.abort) {
      state.splitPreview.abort.abort();
    }
    const ctrl = new AbortController();
    state.splitPreview.abort = ctrl;
    const seq = ++state.splitPreview.seq;

    if (previewEl) previewEl.textContent = 'Building <=4 KB phase-boundary split seed...';
    if (metaEl) metaEl.textContent = '';
    if (launchBtn) launchBtn.disabled = true;

    const params = new URLSearchParams();
    if (item.harness) params.set('harness', String(item.harness));
    params.set('id', String(item.id));
    params.set('mode', 'split');
    params.set('to', 't3');
    const goal = goalInput ? String(goalInput.value || '').trim() : '';
    if (goal) params.set('goal', goal);

    try {
      const data = await fetchJSON(`/api/transmute/preview?${params.toString()}`, ctrl.signal);
      if (seq !== state.splitPreview.seq) return;
      const seed = String((data && data.seed) || '');
      state.splitPreview.seed = seed;
      if (previewEl) previewEl.textContent = seed || '(empty seed)';
      if (metaEl) {
        const kb = (Number((data && data.bytes) || seed.length) / 1024).toFixed(1);
        const turns = Number((data && data.total_turns) || sessionTurnCount(item));
        const sid = (data && data.short_id) || item.short_id || String(item.id).slice(0, 8);
        metaEl.textContent = `${kb} KB · ${fmtNum(turns)} turns · deja:${sid}`;
      }
      if (projSel && data && data.default_project_id && !projSel.dataset.userPicked) {
        projSel.value = data.default_project_id;
      }
      if (launchBtn) launchBtn.disabled = !seed;
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      if (seq !== state.splitPreview.seq) return;
      state.splitPreview.seed = '';
      const msg = (err && err.message) || 'preview failed';
      if (previewEl) previewEl.textContent = `Preview failed: ${msg}`;
      if (launchBtn) launchBtn.disabled = true;
    }
  }

  function openSplitPreviewDialog(item) {
    if (!item || !item.id) return;
    const dialog = document.getElementById('split-preview-dialog');
    const projSel = document.getElementById('split-t3-project');
    const goalInput = document.getElementById('split-goal-input');
    const readerSel = document.getElementById('reader-t3-project');
    state.splitPreview.item = item;
    state.splitPreview.seed = '';
    if (goalInput) goalInput.value = '';
    if (projSel) {
      delete projSel.dataset.userPicked;
      const inheritedProj = state.reader.open && readerSel && !readerSel.hidden ? readerSel.value : '';
      fillT3ProjectSelect(projSel, item, inheritedProj);
    }
    if (dialog) {
      if (typeof dialog.showModal === 'function') {
        if (!dialog.open) dialog.showModal();
      } else {
        dialog.open = true;
      }
    }
    refreshSplitPreview();
  }

  async function triggerSynthesizeBasket(btn, extraOpts) {
    if (!state.pinnedBasket.size) return;
    const opts = extraOpts || {};
    const launcher = String(opts.launcher || '');
    const items = Array.from(state.pinnedBasket.values()).map((it) => {
      const entry = {
        harness: String(it.harness || ''),
        id: String(it.id || ''),
      };
      if (Number(it.at_turn) > 0) {
        entry.at_turn = Number(it.at_turn);
      }
      return entry;
    });
    const lockKey = `synth:${launcher || 'agy'}:${items.map((x) => `${x.harness}:${x.id}:${x.at_turn || 0}`).join(',')}`;
    if (inFlightOpenKeys.has(lockKey)) return;
    inFlightOpenKeys.add(lockKey);

    if (btn) {
      btn.disabled = true;
      btn.setAttribute('aria-busy', 'true');
      btn.dataset.state = 'busy';
    }
    const reqBody = { target: 'transmute', items };
    if (launcher) {
      reqBody.launcher = launcher;
    }
    if (opts.t3Project) {
      reqBody.t3_project = String(opts.t3Project);
    }
    if (items.length === 1 && !items[0].at_turn) {
      reqBody.fresh = true;
    }

    try {
      const res = await fetch('/api/open', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          Accept: 'application/json',
          'X-Deja-Action': 'open',
        },
        body: JSON.stringify(reqBody),
      });
      let payload = null;
      try {
        payload = await res.json();
      } catch (_e) {
        payload = null;
      }
      if (!res.ok) {
        const errMsg = (payload && payload.error) || `HTTP ${res.status}`;
        if (btn) {
          btn.dataset.state = 'error';
          setTimeout(() => {
            if (btn.dataset.state === 'error') delete btn.dataset.state;
          }, 2000);
        }
        showStatus(`Synthesize failed: ${errMsg}`, 'error');
        return;
      }
      if (btn) {
        btn.dataset.state = 'opened';
        setTimeout(() => {
          if (btn.dataset.state === 'opened') delete btn.dataset.state;
        }, 1800);
      }
      const fallbackLabel = launcher === 't3'
        ? `synthesized ${fmtNum(items.length)} in T3`
        : `synthesized ${fmtNum(items.length)} in agy`;
      const label = (payload && payload.label) || fallbackLabel;
      const t3Link = payload && payload.t3_link ? String(payload.t3_link) : '';
      if (t3Link) {
        const copied = await writeClipboardString(t3Link);
        showStatus(copied ? `${label} · link copied` : label, 'ok');
      } else {
        showStatus(label, 'ok');
      }
    } catch (err) {
      const errMsg = (err && err.message) || 'network error';
      if (btn) {
        btn.dataset.state = 'error';
        setTimeout(() => {
          if (btn.dataset.state === 'error') delete btn.dataset.state;
        }, 2000);
      }
      showStatus(`Synthesize failed: ${errMsg}`, 'error');
    } finally {
      inFlightOpenKeys.delete(lockKey);
      if (btn) {
        btn.disabled = false;
        btn.removeAttribute('aria-busy');
        if (btn.dataset.state === 'busy') delete btn.dataset.state;
      }
    }
  }

  async function triggerOpenSession(item, target, btn, extraOpts) {
    if (!item || !item.id) return;
    const opts = extraOpts || {};
    const resolvedTarget = target || 'auto';
    const launcher = String(opts.launcher || '');
    const harness = String(item.harness || '');
    const id = String(item.id || '');
    const atTurn = Number(opts.atTurn || item.at_turn || 0);
    const lockKey = `${harness}:${id}:${resolvedTarget}:${launcher}:${atTurn}`;
    if (inFlightOpenKeys.has(lockKey)) return;
    inFlightOpenKeys.add(lockKey);

    const safeWeb = safeExternalURL(item.web_url);
    if (btn) {
      if (!btn.dataset.lockedMinW && btn.offsetWidth > 0) {
        btn.dataset.lockedMinW = String(Math.ceil(btn.offsetWidth));
        btn.style.minWidth = `${btn.dataset.lockedMinW}px`;
      }
      btn.disabled = true;
      btn.setAttribute('aria-busy', 'true');
      btn.dataset.state = 'busy';
    }

    const reqBody = { harness, id, target: resolvedTarget };
    if (resolvedTarget === 'transmute') {
      if (atTurn > 0) {
        reqBody.at_turn = atTurn;
      }
      if (launcher) {
        reqBody.launcher = launcher;
      }
      if (opts.t3Project) {
        reqBody.t3_project = String(opts.t3Project);
      }
      if (opts.goal) {
        reqBody.goal = String(opts.goal);
      }
      if (opts.mode) {
        reqBody.mode = String(opts.mode);
      }
    }

    try {
      const res = await fetch('/api/open', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          Accept: 'application/json',
          'X-Deja-Action': 'open',
        },
        body: JSON.stringify(reqBody),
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
        (resolvedTarget === 'transmute'
          ? launcher === 't3'
            ? 'started in T3'
            : 'forked in agy'
          : resolvedTarget === 'agy-web' || item.open_kind === 'browser'
          ? 'opened in Firefox'
          : 'opened in st');
      if (btn) {
        btn.dataset.state = 'opened';
        const prevLabel = btn.dataset.origLabel || btn.textContent;
        btn.dataset.origLabel = prevLabel;
        if (btn._openTimer) clearTimeout(btn._openTimer);
        btn._openTimer = setTimeout(() => {
          if (btn.dataset.state === 'opened') delete btn.dataset.state;
          if (btn.dataset.origLabel) btn.textContent = btn.dataset.origLabel;
          btn._openTimer = null;
        }, 1800);
      }
      const t3Link = payload && payload.t3_link ? String(payload.t3_link) : '';
      let toastMsg =
        payload && payload.action === 'focused' && payload.pane_id
          ? `${label} · ${payload.pane_id}`
          : label;
      let linkCopied = false;
      if (t3Link) {
        linkCopied = await writeClipboardString(t3Link);
        if (linkCopied) {
          toastMsg = `${label} · link copied`;
          if (btn) {
            const orig = (btn.dataset.origLabel || '').trim();
            btn.textContent = orig.length <= 6 ? '✓ T3' : '✓ T3 copied';
          }
        }
      }
      showStatus(toastMsg, 'ok');
      if (state.reader.open && state.reader.id === id) {
        if (t3Link && !linkCopied) {
          armReaderOpenCopyFallback(t3Link, `${label} · click to copy link`, btn);
        } else {
          showReaderOpenStatus(toastMsg, 'ok');
        }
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

  const VALID_TOPIC_KINDS = new Set(['all', 'emergent', 'drifted', 'curated']);
  const VALID_TOPIC_SORTS = new Set(['activity', 'count', 'drift']);
  const VALID_GRAPH_DAYS = new Set([14, 30, 90, 180]);
  const VALID_GRAPH_ZOOMS = new Set(['l0', 'l1', 'l2']);
  const VALID_NOTE_STATES = new Set(['all', 'accepted', 'superseded', 'stale', 'rejected']);

  function saveCurrentHistoryViewState() {
    try {
      const current = `${window.location.pathname || '/'}${window.location.search || ''}`;
      window.history.replaceState(
        {
          scrollY: Math.round(window.scrollY || 0),
          selectedIndex: state.selectedIndex,
          selectedTopicIndex: state.selectedTopicIndex,
        },
        '',
        current
      );
    } catch (_err) {
      // Ignore history errors in restricted test sandboxes
    }
  }

  function buildAppURL(overrides) {
    const ov = overrides || {};
    const q = ov.q !== undefined ? ov.q : state.q;
    const sort = ov.sort !== undefined ? ov.sort : state.sort;
    const spawned = ov.includeSpawned !== undefined ? ov.includeSpawned : state.includeSpawned;
    const view = ov.view !== undefined ? ov.view : state.view;
    const topicKind = ov.topicKind !== undefined ? ov.topicKind : state.topicKind;
    const topicSort = ov.topicSort !== undefined ? ov.topicSort : state.topicSort;
    const graphDays = ov.graphDays !== undefined ? ov.graphDays : state.graphDays;
    const graphZoom = ov.graphZoom !== undefined ? ov.graphZoom : state.graphZoom;
    const graphFocusLane = ov.graphFocusLane !== undefined ? ov.graphFocusLane : state.graphFocusLane;
    const graphFocusHarness = ov.graphFocusHarness !== undefined ? ov.graphFocusHarness : state.graphFocusHarness;
    const graphFocusId = ov.graphFocusId !== undefined ? ov.graphFocusId : state.graphFocusId;
    const noteState = ov.noteState !== undefined ? ov.noteState : state.noteState;
    const s = ov.s !== undefined ? ov.s : currentSessionParam();

    const params = new URLSearchParams();
    if (q) params.set('q', q);
    if (sort && sort !== 'relevance') params.set('sort', sort);
    if (spawned) params.set('spawned', '1');
    if (view && view !== 'episodes') params.set('view', view);
    if (view === 'topics') {
      if (topicKind && topicKind !== 'all') params.set('tk', topicKind);
      if (topicSort && topicSort !== 'activity') params.set('ts', topicSort);
    } else if (view === 'graph') {
      if (graphDays && Number(graphDays) !== 90) params.set('days', String(graphDays));
      if (graphZoom && graphZoom !== 'l1') params.set('gz', graphZoom);
      if (graphFocusLane) params.set('glane', graphFocusLane);
      if (graphZoom === 'l2' && graphFocusId) {
        params.set('gf', graphFocusHarness ? `${graphFocusHarness}:${graphFocusId}` : graphFocusId);
      }
    } else if (view === 'notes') {
      if (noteState && noteState !== 'all') params.set('nstate', noteState);
    }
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
    const rawTK = (params.get('tk') || params.get('kind') || 'all').toLowerCase();
    const topicKind = VALID_TOPIC_KINDS.has(rawTK) ? rawTK : 'all';
    const rawTS = (params.get('ts') || params.get('tsort') || 'activity').toLowerCase();
    const topicSort = VALID_TOPIC_SORTS.has(rawTS) ? rawTS : 'activity';
    const rawDays = Number(params.get('days') || 90);
    const graphDays = VALID_GRAPH_DAYS.has(rawDays) ? rawDays : 90;
    const rawGZ = (params.get('gz') || params.get('zoom') || 'l1').toLowerCase();
    const graphZoom = VALID_GRAPH_ZOOMS.has(rawGZ) ? rawGZ : 'l1';
    const graphFocusLane = params.get('glane') || '';
    const gfParsed = parseSessionParam(params.get('gf') || '');
    const graphFocusHarness = gfParsed ? gfParsed.harness : '';
    const graphFocusId = gfParsed ? gfParsed.id : '';
    const rawNS = (params.get('nstate') || 'all').toLowerCase();
    const noteState = VALID_NOTE_STATES.has(rawNS) ? rawNS : 'all';
    const sParam = params.get('s') || '';
    return {
      q,
      sort,
      includeSpawned,
      view,
      topicKind,
      topicSort,
      graphDays,
      graphZoom,
      graphFocusLane,
      graphFocusHarness,
      graphFocusId,
      noteState,
      sParam,
    };
  }

  function hydrateFromURL() {
    const parsed = parseURLState();
    state.q = parsed.q;
    state.sort = parsed.sort;
    state.includeSpawned = parsed.includeSpawned;
    state.view = parsed.view;
    state.topicKind = parsed.topicKind;
    state.topicSort = parsed.topicSort;
    state.graphDays = parsed.graphDays;
    state.graphZoom = parsed.graphZoom;
    state.graphFocusLane = parsed.graphFocusLane;
    state.graphFocusHarness = parsed.graphFocusHarness;
    state.graphFocusId = parsed.graphFocusId;
    state.noteState = parsed.noteState;

    const input = document.getElementById('search-input');
    if (input) input.value = state.q;
    updateControlStates();
    return parsed;
  }

  function syncURL(push, debouncedReplace) {
    if (replaceUrlTimer) {
      clearTimeout(replaceUrlTimer);
      replaceUrlTimer = null;
    }
    if (push) {
      readerPushedHistory = false;
    }
    let didPush = false;
    const commit = () => {
      const next = buildAppURL();
      const current = `${window.location.pathname || '/'}${window.location.search || ''}`;
      if (next === current) return;
      try {
        if (push) {
          window.history.pushState(
            {
              scrollY: 0,
              selectedIndex: -1,
              selectedTopicIndex: -1,
            },
            '',
            next
          );
          didPush = true;
        } else {
          window.history.replaceState(window.history.state || null, '', next);
        }
      } catch (_err) {
        // Guard against browser history rate-limits (Firefox 200/10s, WebKit 100/30s) during rapid j/k repeat
      }
    };
    if (!push && debouncedReplace) {
      replaceUrlTimer = setTimeout(commit, 120);
      return false;
    }
    commit();
    return didPush;
  }

  function syncTopbarStats() {
    const slotStats = document.getElementById('search-stats');
    if (!slotStats) return;
    if (state.view === 'topics' && state.topicsData) {
      const tTotal = state.topicsData.total ?? (state.topicsData.topics || []).length;
      const tMs = typeof state.topicsData.elapsed_ms === 'number' ? state.topicsData.elapsed_ms.toFixed(1) : '0.0';
      slotStats.textContent = `${fmtNum(tTotal)} topics · ${tMs} ms`;
      return;
    }
    if (state.view === 'graph' && state.graphData) {
      const gNodes = Array.isArray(state.graphData.nodes) ? state.graphData.nodes.length : 0;
      slotStats.textContent = `${fmtNum(gNodes)} in ${state.graphDays}d`;
      return;
    }
    if (state.view === 'notes' && state.notesData) {
      const nCount = state.notesData.total_notes ?? (state.notesData.notes || []).length;
      const rCount = state.notesData.total_recalls ?? (state.notesData.recalls || []).length;
      slotStats.textContent = `${fmtNum(nCount)} notes · ${fmtNum(rCount)} recalls`;
      return;
    }
    const ms = typeof state.elapsedMs === 'number' ? state.elapsedMs.toFixed(1) : '0.0';
    slotStats.textContent = `${fmtNum(state.total)} · ${ms} ms`;
  }

  function syncShellLayout() {
    const shell = document.getElementById('shell');
    const toggleFacetsBtn = document.getElementById('toggle-facets');
    const wasReaderClass = shell ? shell.classList.contains('reader-open') : false;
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
      const onEpisodes = state.view === 'episodes';
      const facetsVisible = onEpisodes && (state.reader.open ? state.facetsOverlay : !state.facetsCollapsed);
      const activeCount = countActiveFilters();
      toggleFacetsBtn.classList.toggle('is-active', facetsVisible);
      toggleFacetsBtn.setAttribute('aria-pressed', facetsVisible ? 'true' : 'false');
      toggleFacetsBtn.textContent = !facetsVisible && activeCount > 0 ? `Facets (${activeCount})` : 'Facets';
    }

    if (wasReaderClass !== state.reader.open && state.view === 'graph' && state.graphData) {
      requestAnimationFrame(() => renderSwimlaneGraph());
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

    const epSortGroup = document.getElementById('episodes-sort-group');
    if (epSortGroup) {
      epSortGroup.hidden = state.view !== 'episodes';
    }
    document.querySelectorAll('[data-sort]').forEach((btn) => {
      btn.classList.toggle('is-active', btn.dataset.sort === state.sort);
    });

    document.querySelectorAll('[data-topic-kind]').forEach((btn) => {
      btn.classList.toggle('is-active', btn.dataset.topicKind === state.topicKind);
    });
    document.querySelectorAll('[data-topic-sort]').forEach((btn) => {
      btn.classList.toggle('is-active', btn.dataset.topicSort === state.topicSort);
    });
    document.querySelectorAll('[data-days]').forEach((btn) => {
      btn.classList.toggle('is-active', Number(btn.dataset.days) === state.graphDays);
    });
    const daysGroup = document.getElementById('graph-days-group');
    if (daysGroup) {
      daysGroup.hidden = state.graphZoom === 'l2';
    }
    const l2Target = resolveGraphL2Target();
    document.querySelectorAll('[data-graph-zoom]').forEach((btn) => {
      const z = btn.dataset.graphZoom;
      btn.classList.toggle('is-active', z === state.graphZoom);
      if (z === 'l2') {
        btn.disabled = !l2Target && state.graphZoom !== 'l2';
      }
    });
    const glueBtn = document.getElementById('graph-toggle-glue');
    if (glueBtn) {
      glueBtn.hidden = state.graphZoom !== 'l1';
      glueBtn.classList.toggle('is-active', !state.graphHideGlue);
      glueBtn.setAttribute('aria-pressed', !state.graphHideGlue ? 'true' : 'false');
    }
    document.querySelectorAll('[data-note-state]').forEach((btn) => {
      btn.classList.toggle('is-active', btn.dataset.noteState === state.noteState);
    });

    const spawnedBtn = document.getElementById('toggle-spawned');
    if (spawnedBtn) {
      spawnedBtn.hidden = state.view === 'notes';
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

    syncTopbarStats();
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

  async function loadT3Projects() {
    try {
      const data = await fetchJSON('/api/t3/projects');
      state.t3 = {
        available: Boolean(data && data.available),
        environment_id: String((data && data.environment_id) || ''),
        default_project_id: String((data && data.default_project_id) || ''),
        projects: Array.isArray(data && data.projects) ? data.projects : [],
      };
      renderBasketBar();
      if (state.episodes && state.episodes.length) {
        renderEpisodes();
      }
      if (state.reader.open && state.reader.session) {
        populateReaderT3Projects(state.reader.session);
        renderSessionReader();
      }
    } catch (_err) {
      // Non-fatal: T3 controls stay hidden when T3 Code is unavailable.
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

  function currentQuerySig() {
    return `${state.q}\u0000${state.sort}\u0000${state.includeSpawned ? '1' : '0'}`;
  }

  async function runSearch(resetOffset) {
    if (searchTimer) {
      clearTimeout(searchTimer);
      searchTimer = null;
    }
    const reqSig = currentQuerySig();
    if (resetOffset) {
      state.offset = 0;
      state.selectedIndex = -1;
    }
    if (searchAbort) searchAbort.abort();
    searchAbort = new AbortController();
    const mySeq = ++searchSeq;

    const searchBox = document.getElementById('search-form');
    const moreBtn = document.getElementById('load-more-btn');
    if (searchBox) searchBox.dataset.state = 'loading';
    if (moreBtn) moreBtn.disabled = true;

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
      if (moreBtn) moreBtn.disabled = false;

      state.total = resp.total || 0;
      state.totalUncollapsed = resp.total_uncollapsed || state.total;
      state.elapsedMs = resp.elapsed_ms || 0;
      state.terms = Array.isArray(resp.terms) ? resp.terms : [];
      state.activeFacets = Array.isArray(resp.active_facets) ? resp.active_facets : [];
      state.since = resp.since || '';
      state.facets = resp.facets || {};
      state.topic = resp.topic || null;

      const incoming = Array.isArray(resp.episodes) ? resp.episodes : [];
      if (incoming.some((e) => e && (e.has_source_file === true || Boolean(e.source_kind)))) {
        state.hasSourceFileField = true;
      }
      if (resetOffset) {
        state.episodes = incoming;
        state.loadedQuerySig = reqSig;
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
      if (moreBtn) moreBtn.disabled = false;
      showStatus(`Search failed: ${err.message || 'network error'}`, 'error');
    }
  }

  function renderSearchStats(resp) {
    syncTopbarStats();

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
      file: 'File',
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
    const seenChipKeys = new Set();
    const pushFacetChip = (ns, val, neg) => {
      const key = `${ns}:${val.toLowerCase()}:${neg ? '1' : '0'}`;
      if (!ns || !val || seenChipKeys.has(key)) return;
      seenChipKeys.add(key);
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
    };

    for (const af of state.activeFacets) {
      pushFacetChip(String(af.namespace || '').toLowerCase(), String(af.value || ''), Boolean(af.negated));
    }
    for (const tok of tokenizeQuery(state.q)) {
      if (tok.isFacet && tok.ns === 'file') {
        pushFacetChip('file', tok.val, Boolean(tok.neg));
      }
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
    const seenDriftLabels = new Set();
    const compactDriftLabel = (dep) => {
      let base = String(dep.short_id || dep.id || '')
        .trim()
        .replace(/^artifact[-_]?/i, '');
      if (!base) base = String(dep.id || '').slice(0, 8);
      let cand = base.length > 8 ? base.slice(0, 8) : base;
      if (seenDriftLabels.has(cand)) {
        const tail = String(dep.id || base).slice(-4);
        cand = `${cand.slice(0, 4)}…${tail}`;
      }
      seenDriftLabels.add(cand);
      return cand;
    };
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
              compactDriftLabel(dep)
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
                renderRichInline(li, item, { shortenFileLabel: true });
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
    if (snippets.length && snippets[0].turn_index !== undefined) {
      return snippets[0].turn_index;
    }

    const hits = Array.isArray(ep.turn_hits) ? ep.turn_hits : [];
    let bestDialogue = null;
    let bestAny = null;
    for (const h of hits) {
      if (!bestAny || (h.score || 0) > (bestAny.score || 0)) {
        bestAny = h;
      }
      if (isDialogueHitObj(h) && (!bestDialogue || (h.score || 0) > (bestDialogue.score || 0))) {
        bestDialogue = h;
      }
    }
    if (bestDialogue) return bestDialogue.turn_index;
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

    const epIsCarve = isCarveHarnessName(ep.harness);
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
    renderFormattedHighlighted(titleLink, headlineText, ep.title_highlights, state.terms, {
      isCarve: epIsCarve,
      inLink: true,
    });

    const sparkSvg = buildSparklineSVG(ep);
    const quietTurns = !sparkSvg && ep.total_turns > 0
      ? el('span', { className: 'ep-turns-quiet' }, `${fmtNum(ep.total_turns)}t`)
      : null;

    const projLabel = shortProject(ep.project, repoFacet);
    const rawRepoCandidate = repoFacet
      ? repoFacet.slice(5)
      : (leafName(ep.project) || ep.project || '').toLowerCase();
    const repoSlug = isMeaningfulProject(rawRepoCandidate) && /^[a-z0-9._-]+$/i.test(rawRepoCandidate)
      ? rawRepoCandidate
      : '';
    const isDuplicateHarnessProj =
      projLabel && projLabel.toLowerCase() === String(ep.harness || '').toLowerCase();

    const headRight = el('div', { className: 'ep-head-right' });
    if (sparkSvg) headRight.appendChild(sparkSvg);
    else if (quietTurns) headRight.appendChild(quietTurns);

    if (projLabel && repoSlug && !isDuplicateHarnessProj) {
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

    const bKey = basketKey(ep);
    const isPinned = Boolean(bKey && state.pinnedBasket.has(bKey));

    const headRow = el(
      'div',
      { className: 'ep-head' },
      el(
        'div',
        { className: 'ep-head-left' },
        isPinned ? el('span', { className: 'ep-pin-mark', title: 'Pinned to Gorge basket (x)' }, '●') : null,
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
        renderFormattedHighlighted(snipText, snip.text || '', snip.highlights, state.terms, { isCarve: epIsCarve });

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
      renderFormattedHighlighted(concNode, ep.conclusion, null, state.terms, { isCarve: epIsCarve });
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
      pushMeta(el('span', { className: 'ep-meta-files', title: touched.join(', ') }, fileLabel));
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
        pushMeta(el('span', { className: 'ep-meta-shrink', title: ep.commands[0] }, cleanCmds[0]));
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

    if (ep.is_spawned) {
      pushMeta(el('span', { className: 'ep-meta-item' }, 'subagent'));
    }

    const hitsCount = Array.isArray(ep.turn_hits) ? ep.turn_hits.length : 0;
    const toolMatchCount = Number(ep.tool_match_count || 0);
    const diagHitCount = Array.isArray(ep.turn_hits) ? ep.turn_hits.filter((h) => h && h.is_dialogue).length : 0;
    const scoreReasons = Array.isArray(ep.score_reasons) ? ep.score_reasons : [];
    const turnsSuffix = ep.total_turns > 0 ? ` · ${fmtNum(ep.total_turns)}t` : '';
    if (hitsCount > 0 || toolMatchCount > 0) {
      const hitLabel =
        diagHitCount === 0 && toolMatchCount > 0
          ? `${fmtNum(toolMatchCount)} tool hits / ${fmtNum(ep.total_turns || 0)}t`
          : `${fmtNum(hitsCount)} hits / ${fmtNum(ep.total_turns || 0)}t`;
      pushMeta(el('span', { className: 'ep-meta-item' }, hitLabel));
    } else if (state.q && scoreReasons.length === 1 && scoreReasons[0] === 'semantic') {
      pushMeta(el('span', { className: 'ep-meta-item' }, `related${turnsSuffix}`));
    } else if (state.q && scoreReasons.includes('swarm') && !scoreReasons.some((r) => r !== 'swarm' && r !== 'semantic')) {
      pushMeta(el('span', { className: 'ep-meta-item' }, `via subagent${turnsSuffix}`));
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
    const canTransmute = canTransmuteSession(ep);
    const canPoint = canPointSession(ep);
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
      canSplitSessionToT3(ep)
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act row-act-split',
              title: 'Phase-boundary split into a fresh T3 thread (preview seed)',
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                openSplitPreviewDialog(ep);
              },
            },
            'Split ↗'
          )
        : null,
      ep.id
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act row-act-ref',
              title: 'Copy [Deja: ...] reference for T3 chat (0 sidebar threads)',
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                copyText(buildDejaRefTag(ep), ev.currentTarget, 'Copied T3 ref');
              },
            },
            'Ref'
          )
        : null,
      canTransmute && state.t3 && state.t3.available
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act row-act-t3',
              title: 'Wake as live T3 thread & copy t3-thread:// link',
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                triggerOpenSession(ep, 'transmute', ev.currentTarget, {
                  launcher: 't3',
                  t3Project: defaultT3ProjectForSession(ep),
                });
              },
            },
            'T3 ↗'
          )
        : null,
      canTransmute
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act row-act-transmute',
              title: 'Fork in agy',
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                triggerOpenSession(ep, 'transmute', ev.currentTarget);
              },
            },
            'agy ↗'
          )
        : null,
      canPoint
        ? el(
            'button',
            {
              type: 'button',
              className: 'row-act row-act-point',
              title: 'Copy file pointer',
              onClick: (ev) => {
                ev.stopPropagation();
                selectEpisode(index, false);
                triggerPointSession(ep, ev.currentTarget);
              },
            },
            'Point'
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

    const rowClassNames = ['ep-row', isSelected ? 'is-selected' : '', isPinned ? 'is-pinned' : '']
      .filter(Boolean)
      .join(' ');

    return el(
      'article',
      {
        className: rowClassNames,
        hc,
        role: 'listitem',
        tabindex: '0',
        dataset: { index, basketKey: bKey },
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
    renderBasketBar();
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

  function computeActiveHitList(rawHits) {
    if (!Array.isArray(rawHits) || !rawHits.length) return [];
    if (!state.reader.foldWork) return rawHits;
    const diagOrInline = rawHits.filter(
      (h) =>
        h.isDialogue ||
        h.isInlineFold ||
        (h.workStartTurn !== undefined && state.reader.expandedWorkGroups.has(h.workStartTurn))
    );
    return diagOrInline.length > 0 ? diagOrInline : rawHits;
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
        foldBtn.textContent = toolHitCount > 0 ? `Tools +${fmtNum(toolHitCount)}` : 'Show tools';
      } else {
        foldBtn.textContent = 'Fold tools';
      }
    }

    const activeHits = state.reader.hitList;
    if (matchNav && matchPos) {
      if (activeHits.length > 0) {
        matchNav.hidden = false;
        const idx = Math.max(0, Math.min(activeHits.length - 1, state.reader.matchCursor));
        matchPos.textContent = `${fmtNum(idx + 1)} / ${fmtNum(activeHits.length)}`;
      } else {
        matchNav.hidden = true;
      }
    }
  }

  function prepareReaderMessages(rawMessages) {
    const list = Array.isArray(rawMessages) ? rawMessages : [];
    const displayMessages = [];
    const turnAliasMap = new Map();

    for (const msg of list) {
      const prev = displayMessages.length > 0 ? displayMessages[displayMessages.length - 1] : null;
      const curTrim = String(msg && msg.text ? msg.text : '').trim();
      const prevTrim = prev ? String(prev.text || '').trim() : '';
      const sameDialogueTurn =
        prev &&
        curTrim.length > 0 &&
        !isFoldableTurnMsg(prev) &&
        !isFoldableTurnMsg(msg) &&
        String(prev.role || '').toLowerCase() === String(msg.role || '').toLowerCase() &&
        prevTrim === curTrim;

      if (sameDialogueTurn) {
        turnAliasMap.set(Number(msg.turn_index ?? 0), Number(prev.turn_index ?? 0));
        if (msg.is_match && !prev.is_match) {
          prev.is_match = true;
        }
        if ((!Array.isArray(prev.highlights) || !prev.highlights.length) && Array.isArray(msg.highlights) && msg.highlights.length) {
          prev.highlights = msg.highlights;
        }
        continue;
      }

      displayMessages.push({ ...msg });
    }

    return { displayMessages, turnAliasMap };
  }

  function remapTurnList(turnIndices, aliasMap) {
    const out = [];
    const seen = new Set();
    for (const rawIdx of turnIndices) {
      const mapped = aliasMap.has(Number(rawIdx)) ? aliasMap.get(Number(rawIdx)) : Number(rawIdx);
      if (!seen.has(mapped)) {
        seen.add(mapped);
        out.push(mapped);
      }
    }
    return out;
  }

  function findHitCursorForTurn(hitList, targetTurn, preferFold) {
    if (!hitList.length || targetTurn === null || targetTurn === undefined) return hitList.length ? 0 : -1;
    const pickBest = (pred) => {
      let best = -1;
      let bestLen = -1;
      for (let i = 0; i < hitList.length; i++) {
        if (!pred(hitList[i])) continue;
        const l = hitList[i].spanLen || 0;
        if (best === -1 || l > bestLen) {
          best = i;
          bestLen = l;
        }
      }
      return best;
    };
    if (preferFold) {
      const foldIdx = pickBest((h) => h.turnIndex === targetTurn && !h.isDialogue);
      if (foldIdx !== -1) return foldIdx;
    }
    const proseIdx = pickBest((h) => h.turnIndex === targetTurn && h.isDialogue);
    if (proseIdx !== -1) return proseIdx;
    const anyIdx = pickBest((h) => h.turnIndex === targetTurn);
    return anyIdx !== -1 ? anyIdx : 0;
  }

  function resolveSpineTurnSeq(sess, spineTurn) {
    const k = Number(spineTurn || 0);
    if (!sess || !Number.isFinite(k) || k <= 0) return null;
    const spine = projectClientSpine(sess);
    const hit = spine.find((t) => Number(t.turn) === k);
    return hit && hit.userSeq !== undefined ? Number(hit.userSeq) : null;
  }

  async function openSessionReader(harness, id, targetTurnIndex, opts) {
    if (!id) return;
    const options = opts || {};
    const normHarness = harness || '';
    const currentQ = state.q || '';

    // 0ms in-DOM jump when the requested session is already open for the same query
    if (
      state.reader.open &&
      state.reader.session &&
      state.reader.id === id &&
      state.reader.harness === normHarness &&
      state.reader.loadedQ === currentQ
    ) {
      if (options.forceTurnsLens && state.reader.lens !== 'turns') {
        state.reader.lens = 'turns';
        syncReaderLensTabs();
      }
      let effTarget = targetTurnIndex;
      if ((effTarget === undefined || effTarget === null) && Number(options.spineTurn) > 0) {
        effTarget = resolveSpineTurnSeq(state.reader.session, options.spineTurn);
      }
      if (effTarget === undefined || effTarget === null) {
        if (state.reader.hitList.length > 0) {
          state.reader.matchCursor = 0;
          syncReaderFoldControls();
          const firstHit = state.reader.hitList[0];
          scrollToReaderTurn(firstHit.turnIndex, firstHit);
        } else {
          const tb = document.getElementById('reader-turns');
          if (tb) tb.scrollTop = 0;
        }
        return;
      }
      const resolvedTurn = state.reader.turnAliasMap.has(Number(effTarget))
        ? state.reader.turnAliasMap.get(Number(effTarget))
        : Number(effTarget);
      if (document.getElementById(`reader-turn-${resolvedTurn}`) || workGroupControllers.has(resolvedTurn)) {
        const forceFold = options.forceExpandTurn !== null && options.forceExpandTurn !== undefined;
        if (forceFold) {
          const expandFn = workGroupControllers.get(resolvedTurn);
          if (expandFn) expandFn();
        }
        const hitIdx = findHitCursorForTurn(state.reader.hitList, resolvedTurn, forceFold);
        if (hitIdx >= 0) {
          state.reader.matchCursor = hitIdx;
        }
        syncReaderFoldControls();
        scrollToReaderTurn(resolvedTurn, hitIdx >= 0 ? state.reader.hitList[hitIdx] : null);
        return;
      }
    }

    if (readerAbort) readerAbort.abort();
    readerAbort = new AbortController();
    if (inspectAbort) inspectAbort.abort();
    const mySeq = ++readerSeq;

    const wasOpen = state.reader.open;
    const isSameSession = state.reader.id === id && state.reader.harness === normHarness;
    if (options.pushHistory) {
      saveCurrentHistoryViewState();
    }
    state.reader.open = true;
    state.reader.harness = normHarness;
    state.reader.id = id;
    state.reader.loadedQ = '';
    if (!isSameSession) {
      state.reader.session = null;
      state.reader.lastCopiedTurnIndex = null;
      const lensPanel = document.getElementById('reader-lens-panel');
      if (lensPanel) {
        clear(lensPanel);
        if (!options.forceTurnsLens && state.reader.lens !== 'turns') {
          lensPanel.appendChild(el('div', { className: 'empty-state' }, 'Reading session…'));
        }
      }
    }
    if (options.forceTurnsLens) {
      state.reader.lens = 'turns';
    }
    syncReaderLensTabs();
    state.facetsOverlay = false;

    syncShellLayout();
    if (!wasOpen) {
      renderTopicBanner();
    }
    if (options.pushHistory) {
      const didPush = syncURL(true);
      readerPushedHistory = Boolean(!wasOpen && didPush);
    } else if (options.replaceHistory) {
      syncURL(false, true);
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
      harness: normHarness,
      id,
      q: state.q || '',
    });
    if (targetTurnIndex !== undefined && targetTurnIndex !== null) {
      params.set('focus', String(targetTurnIndex));
    }

    try {
      const sess = await fetchJSON(`/api/session?${params.toString()}`, readerAbort.signal);
      if (mySeq !== readerSeq) return;
      if (sess && sess.id) state.reader.id = String(sess.id);
      if (sess && sess.harness) state.reader.harness = String(sess.harness);
      if (sess && (sess.has_source_file === true || Boolean(sess.source_kind))) {
        state.hasSourceFileField = true;
      }

      const { displayMessages, turnAliasMap } = prepareReaderMessages(sess.messages);
      sess.display_messages = displayMessages;
      state.reader.session = sess;
      state.reader.loadedQ = currentQ;
      state.reader.turnAliasMap = turnAliasMap;
      state.reader.expandedWorkGroups = new Set();
      state.reader.lineageExpanded = false;

      const rawAllMatched = Array.isArray(sess.matched_turns) && sess.matched_turns.length
        ? sess.matched_turns.slice()
        : displayMessages.filter((m) => m.is_match).map((m) => m.turn_index);

      const rawDiagMatched = Array.isArray(sess.dialogue_matched_turns)
        ? sess.dialogue_matched_turns.slice()
        : displayMessages
            .filter((m) => m.is_match && !isFoldableTurnMsg(m) && isDialogueRole(m.role))
            .map((m) => m.turn_index);

      const allMatched = remapTurnList(rawAllMatched, turnAliasMap);
      const dialogueMatched = remapTurnList(rawDiagMatched, turnAliasMap);

      state.reader.allMatchedTurns = allMatched;
      state.reader.dialogueMatchedTurns = dialogueMatched;
      state.reader.matchedTurns = computeActiveReaderMatches();

      let jumpTurn = targetTurnIndex;
      if ((jumpTurn === undefined || jumpTurn === null) && Number(options.spineTurn) > 0) {
        jumpTurn = resolveSpineTurnSeq(sess, options.spineTurn);
      }
      if (jumpTurn !== undefined && jumpTurn !== null && turnAliasMap.has(Number(jumpTurn))) {
        jumpTurn = turnAliasMap.get(Number(jumpTurn));
      }
      if (jumpTurn === undefined || jumpTurn === null) {
        const srvBest = typeof sess.best_matched_turn === 'number' && currentQ ? sess.best_matched_turn : null;
        const mappedBest = srvBest !== null && turnAliasMap.has(srvBest) ? turnAliasMap.get(srvBest) : srvBest;
        jumpTurn =
          mappedBest !== null && allMatched.includes(mappedBest)
            ? mappedBest
            : dialogueMatched.length
            ? dialogueMatched[0]
            : allMatched.length
            ? allMatched[0]
            : null;
      } else if (displayMessages.length > 0 && !displayMessages.some((m) => m.turn_index === jumpTurn)) {
        // On capped marathon sessions (messages_capped=true), snap to nearest retained turn.
        let nearest = displayMessages[0].turn_index;
        let bestDist = Math.abs(nearest - jumpTurn);
        for (const m of displayMessages) {
          const dist = Math.abs(m.turn_index - jumpTurn);
          if (dist < bestDist) {
            bestDist = dist;
            nearest = m.turn_index;
          }
        }
        jumpTurn = nearest;
      }

      if (options.forceExpandTurn !== null && options.forceExpandTurn !== undefined) {
        const mappedForce = turnAliasMap.has(Number(options.forceExpandTurn))
          ? turnAliasMap.get(Number(options.forceExpandTurn))
          : Number(options.forceExpandTurn);
        markWorkGroupExpandedForTurn(displayMessages, mappedForce);
      }
      if (jumpTurn !== null && jumpTurn !== undefined) {
        const targetMsg = displayMessages.find((m) => m.turn_index === jumpTurn);
        if (targetMsg && isFoldableTurnMsg(targetMsg)) {
          markWorkGroupExpandedForTurn(displayMessages, jumpTurn);
        }
      }

      renderSessionReader(jumpTurn);
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      state.reader.lens = 'turns';
      const lensPanel = document.getElementById('reader-lens-panel');
      if (lensPanel) clear(lensPanel);
      syncReaderLensTabs();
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
    if (inspectAbort) inspectAbort.abort();
    if (replaceUrlTimer) {
      clearTimeout(replaceUrlTimer);
      replaceUrlTimer = null;
    }
    disarmPointerCopyFallback(true);
    const wasOpen = state.reader.open;
    state.reader.open = false;
    state.reader.harness = '';
    state.reader.id = '';
    state.reader.session = null;
    state.reader.lastCopiedTurnIndex = null;
    state.reader.lens = 'turns';
    state.facetsOverlay = false;
    workGroupControllers.clear();

    const lensPanel = document.getElementById('reader-lens-panel');
    if (lensPanel) clear(lensPanel);
    syncReaderLensTabs();

    const aside = document.getElementById('turn-reader');
    if (aside) aside.hidden = true;

    syncShellLayout();
    if (wasOpen) {
      renderTopicBanner();
    }
    if (state.view === 'graph' && state.graphData) {
      updateSelectedGraphNode();
    }
    if (options.pushHistory !== false) {
      if (wasOpen && readerPushedHistory) {
        readerPushedHistory = false;
        window.history.back();
        return;
      }
      readerPushedHistory = false;
      syncURL(true);
    } else {
      readerPushedHistory = false;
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

  function hasExclusiveTermHit(foldText, proseText, terms) {
    if (!Array.isArray(terms) || !terms.length || !foldText) return false;
    const fLow = foldSearchJS(foldText);
    const pLow = foldSearchJS(proseText || '');
    for (const rawTerm of terms) {
      const t = foldSearchJS(String(rawTerm || '').trim());
      if (t && fLow.includes(t) && !pLow.includes(t)) {
        return true;
      }
    }
    return false;
  }

  function buildInlineFoldNode(kind, labelBase, sliceText, subSpans, initialOpen, harness) {
    let isOpen = Boolean(initialOpen);
    let rendered = false;
    const matchCount = Array.isArray(subSpans) ? subSpans.length : 0;

    const bodyWrap = el('div', { className: 'work-group-body is-rich', hidden: !isOpen });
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
      renderRichBlocks(bodyWrap, sliceText, subSpans, [], { harness });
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

    return { node: wrapDiv, bodyWrap, ensureOpen };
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

  function buildTurnItemNode(msg, sess, jumpTurnIndex, hitSink, spineTurnNum) {
    const tIdx = Number(msg.turn_index ?? 0);
    const role = String(msg.role || 'assistant').toLowerCase();
    const isUser = role === 'user';
    const isAsst = role === 'assistant' || role === 'model';
    const isWork = isFoldableTurnMsg(msg);
    const isMatch = Boolean(msg.is_match);
    const isRichAux = role === 'thoughts' || role === 'thinking' || role === 'sources' || role === 'summary';
    const sessHarness = sess && sess.harness;

    const rawBody = String(msg.text || '');
    const contentChildren = [];
    let articleNode = null;

    const carveParts = !isWork && isAsst ? splitCarveAssistantSections(rawBody, sessHarness) : null;
    if (carveParts) {
      const effectiveTerms =
        Array.isArray(state.terms) && state.terms.length
          ? state.terms
          : tokenizeQuery(state.q)
              .filter((t) => !t.isFacet)
              .map((t) => t.raw.replace(/^"|"$/g, ''));
      const fullSpans = normalizeSpans(rawBody.length, msg.highlights, isMatch ? effectiveTerms : [], rawBody);
      const proseText = carveParts.prose ? carveParts.prose.text : '';
      const proseSpans = carveParts.prose ? sliceSpans(fullSpans, carveParts.prose.start, carveParts.prose.end) : [];
      const proseHasHit = proseSpans.length > 0;
      const autoOpenCallbacks = [];

      let thFold = null;
      let thSpans = [];
      let thOpenByDefault = false;
      if (carveParts.thoughts) {
        thSpans = sliceSpans(fullSpans, carveParts.thoughts.start, carveParts.thoughts.end);
        const exclusiveThHit = thSpans.length > 0 && hasExclusiveTermHit(carveParts.thoughts.text, proseText, effectiveTerms);
        thOpenByDefault =
          !state.reader.foldWork ||
          (isMatch && (exclusiveThHit || (!proseHasHit && tIdx === jumpTurnIndex && thSpans.length > 0)));
        thFold = buildInlineFoldNode(
          'thoughts',
          summarizeThoughtsFold(carveParts.thoughts.text),
          carveParts.thoughts.text,
          thSpans,
          thOpenByDefault,
          sessHarness
        );
        contentChildren.push(thFold.node);
        if (thSpans.length > 0) {
          autoOpenCallbacks.push(thFold.ensureOpen);
        }
      }

      let proseDiv = null;
      if (carveParts.prose) {
        proseDiv = el('div', { className: 'turn-body is-rich' });
        renderRichBlocks(proseDiv, proseText, proseSpans, [], { harness: sessHarness });
        contentChildren.push(proseDiv);
      }

      let srcFold = null;
      let srcSpans = [];
      let srcOpenByDefault = false;
      if (carveParts.sources) {
        srcSpans = sliceSpans(fullSpans, carveParts.sources.start, carveParts.sources.end);
        const exclusiveSrcHit = srcSpans.length > 0 && hasExclusiveTermHit(carveParts.sources.text, proseText, effectiveTerms);
        srcOpenByDefault =
          !state.reader.foldWork ||
          (isMatch && (exclusiveSrcHit || (!proseHasHit && tIdx === jumpTurnIndex && srcSpans.length > 0)));
        srcFold = buildInlineFoldNode(
          'sources',
          summarizeSourcesFold(carveParts.sources.text),
          carveParts.sources.text,
          srcSpans,
          srcOpenByDefault,
          sessHarness
        );
        contentChildren.push(srcFold.node);
        if (srcSpans.length > 0) {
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

      if (Array.isArray(hitSink)) {
        const collectSpanSet = (root) => {
          const s = new Set();
          if (root && typeof root.querySelectorAll === 'function') {
            root.querySelectorAll('mark[data-span-idx]').forEach((m) => s.add(Number(m.dataset.spanIdx)));
          }
          return s;
        };
        let pushedAny = false;
        if (proseDiv && proseSpans.length > 0) {
          const rendered = collectSpanSet(proseDiv);
          for (let sIdx = 0; sIdx < proseSpans.length; sIdx++) {
            if (!rendered.has(sIdx)) continue;
            pushedAny = true;
            hitSink.push({
              turnIndex: tIdx,
              isDialogue: true,
              isInlineFold: false,
              ensureOpen: null,
              getContainer: () => proseDiv,
              spanIdx: sIdx,
              spanLen: proseSpans[sIdx][1] - proseSpans[sIdx][0],
            });
          }
        }
        if (thFold && thSpans.length > 0) {
          const rendered = thOpenByDefault ? collectSpanSet(thFold.bodyWrap) : null;
          for (let sIdx = 0; sIdx < thSpans.length; sIdx++) {
            if (rendered && !rendered.has(sIdx)) continue;
            pushedAny = true;
            hitSink.push({
              turnIndex: tIdx,
              isDialogue: false,
              isInlineFold: true,
              ensureOpen: thFold.ensureOpen,
              getContainer: () => thFold.bodyWrap,
              spanIdx: sIdx,
              spanLen: thSpans[sIdx][1] - thSpans[sIdx][0],
            });
          }
        }
        if (srcFold && srcSpans.length > 0) {
          const rendered = srcOpenByDefault ? collectSpanSet(srcFold.bodyWrap) : null;
          for (let sIdx = 0; sIdx < srcSpans.length; sIdx++) {
            if (rendered && !rendered.has(sIdx)) continue;
            pushedAny = true;
            hitSink.push({
              turnIndex: tIdx,
              isDialogue: false,
              isInlineFold: true,
              ensureOpen: srcFold.ensureOpen,
              getContainer: () => srcFold.bodyWrap,
              spanIdx: sIdx,
              spanLen: srcSpans[sIdx][1] - srcSpans[sIdx][0],
            });
          }
        }
        if (isMatch && !pushedAny) {
          hitSink.push({
            turnIndex: tIdx,
            isDialogue: true,
            isInlineFold: false,
            ensureOpen: null,
            getContainer: () => articleNode,
            spanIdx: -1,
          });
        }
      }
    } else if (!isWork || isRichAux) {
      const bodyDiv = el('div', { className: 'turn-body is-rich' });
      const richSpans = renderRichBlocks(bodyDiv, rawBody, msg.highlights, isMatch ? state.terms : [], {
        harness: sessHarness,
      });
      contentChildren.push(bodyDiv);

      if (Array.isArray(hitSink)) {
        const rendered = new Set();
        if (typeof bodyDiv.querySelectorAll === 'function') {
          bodyDiv.querySelectorAll('mark[data-span-idx]').forEach((m) => rendered.add(Number(m.dataset.spanIdx)));
        }
        let pushedAny = false;
        if (richSpans.length > 0) {
          for (let sIdx = 0; sIdx < richSpans.length; sIdx++) {
            if (!rendered.has(sIdx)) continue;
            pushedAny = true;
            hitSink.push({
              turnIndex: tIdx,
              isDialogue: !isWork,
              isInlineFold: false,
              ensureOpen: null,
              getContainer: () => bodyDiv,
              spanIdx: sIdx,
              spanLen: richSpans[sIdx][1] - richSpans[sIdx][0],
            });
          }
        }
        if (isMatch && !pushedAny) {
          hitSink.push({
            turnIndex: tIdx,
            isDialogue: !isWork,
            isInlineFold: false,
            ensureOpen: null,
            getContainer: () => articleNode,
            spanIdx: -1,
          });
        }
      }
    } else {
      const bodyDiv = el('div', { className: 'turn-body' });
      const fullWorkSpans = normalizeSpans(rawBody.length, msg.highlights, isMatch ? state.terms : [], rawBody);
      const lines = rawBody.split('\n');
      let clipLimit = TOOL_CLIP_LINES;
      if (lines.length > TOOL_CLIP_LINES && fullWorkSpans.length > 0) {
        const lastEnd = fullWorkSpans[fullWorkSpans.length - 1][1];
        const neededLines = rawBody.slice(0, lastEnd).split('\n').length + 3;
        clipLimit = Math.max(TOOL_CLIP_LINES, neededLines);
      }
      const shouldClip = lines.length > clipLimit;

      if (shouldClip) {
        const clippedText = lines.slice(0, clipLimit).join('\n');
        renderFormattedHighlighted(bodyDiv, clippedText, fullWorkSpans, [], { isCarve: false });
        const moreCount = lines.length - clipLimit;
        const clipBtn = el(
          'button',
          {
            type: 'button',
            className: 'turn-clip-btn',
            onClick: () => {
              renderFormattedHighlighted(bodyDiv, rawBody, fullWorkSpans, [], { isCarve: false });
            },
          },
          `… ${fmtNum(moreCount)} more line${moreCount === 1 ? '' : 's'} · Show all`
        );
        bodyDiv.appendChild(clipBtn);
      } else {
        renderFormattedHighlighted(bodyDiv, rawBody, fullWorkSpans, [], { isCarve: false });
      }
      contentChildren.push(bodyDiv);

      if (Array.isArray(hitSink)) {
        const rendered = new Set();
        if (typeof bodyDiv.querySelectorAll === 'function') {
          bodyDiv.querySelectorAll('mark[data-span-idx]').forEach((m) => rendered.add(Number(m.dataset.spanIdx)));
        }
        let pushedAny = false;
        if (fullWorkSpans.length > 0) {
          for (let sIdx = 0; sIdx < fullWorkSpans.length; sIdx++) {
            if (!rendered.has(sIdx)) continue;
            pushedAny = true;
            hitSink.push({
              turnIndex: tIdx,
              isDialogue: false,
              isInlineFold: false,
              ensureOpen: null,
              getContainer: () => bodyDiv,
              spanIdx: sIdx,
            });
          }
        }
        if (isMatch && !pushedAny) {
          hitSink.push({
            turnIndex: tIdx,
            isDialogue: false,
            isInlineFold: false,
            ensureOpen: null,
            getContainer: () => articleNode,
            spanIdx: -1,
          });
        }
      }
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

    const turnCopyBtn = el(
      'button',
      {
        type: 'button',
        className: 'turn-copy-btn',
        title: 'Copy turn (y) · Alt+Click raw · Shift+Click #A..#B range',
        'aria-label': `Copy turn #${tIdx}`,
        onClick: (ev) => {
          ev.preventDefault();
          ev.stopPropagation();
          triggerTurnCopy(msg, sess, ev.currentTarget, {
            raw: Boolean(ev.altKey),
            range: Boolean(ev.shiftKey),
          });
        },
      },
      'Copy'
    );

    const spineTurn = Number(spineTurnNum || 0);
    const turnForkT3Btn =
      spineTurn > 0 && canForkSessionAtTurn(sess) && state.t3 && state.t3.available
        ? el(
            'button',
            {
              type: 'button',
              className: 'turn-fork-btn turn-fork-t3-btn',
              title: `Continue in T3 Code from Turn ${spineTurn}`,
              'aria-label': `Continue in T3 from turn T${spineTurn}`,
              onClick: (ev) => {
                ev.preventDefault();
                ev.stopPropagation();
                const sel = document.getElementById('reader-t3-project');
                const t3Project = (sel && sel.value) || defaultT3ProjectForSession(sess);
                triggerOpenSession(sess, 'transmute', ev.currentTarget, {
                  atTurn: spineTurn,
                  launcher: 't3',
                  t3Project,
                });
              },
            },
            `T3 @T${spineTurn} ↗`
          )
        : null;
    const turnForkBtn =
      spineTurn > 0 && canForkSessionAtTurn(sess)
        ? el(
            'button',
            {
              type: 'button',
              className: 'turn-fork-btn',
              title: `Fork in agy from Turn ${spineTurn}`,
              'aria-label': `Fork from turn T${spineTurn}`,
              onClick: (ev) => {
                ev.preventDefault();
                ev.stopPropagation();
                triggerOpenSession(sess, 'transmute', ev.currentTarget, { atTurn: spineTurn });
              },
            },
            `agy @T${spineTurn} ↗`
          )
        : null;

    articleNode = el(
      'article',
      {
        className: itemClasses,
        id: `reader-turn-${tIdx}`,
        dataset: { turnIndex: tIdx, ...(spineTurn > 0 ? { spineTurn } : {}) },
      },
      el(
        'div',
        { className: 'turn-head' },
        el(
          'div',
          { className: 'ep-head-left' },
          el('span', { className: 'turn-role-badge' }, roleLabel(role, sess.harness)),
          el('span', { className: 'ep-turns-quiet' }, spineTurn > 0 ? `T${spineTurn} · #${tIdx}` : `#${tIdx}`)
        ),
        el(
          'div',
          { className: 'turn-head-right' },
          turnForkT3Btn,
          turnForkBtn,
          turnCopyBtn,
          msg.time ? el('time', { className: 'turn-time', title: msg.time }, fmtTime(msg.time)) : null
        )
      ),
      contentChildren
    );
    return articleNode;
  }

  /* ── Turn Copy, Multi-Turn Range Copy, Truncated /api/turn Fetch & y Yank ── */

  function extractTurnCopyText(msg, sessHarness, rawMode) {
    if (!msg) return '';
    const raw = String(msg.text || '');
    if (rawMode) return raw;
    const role = String(msg.role || '').toLowerCase();
    if (!isFoldableTurnMsg(msg) && (role === 'assistant' || role === 'model')) {
      const parts = splitCarveAssistantSections(raw, sessHarness);
      if (parts) {
        return (parts.prose && parts.prose.text) || raw;
      }
    }
    return raw;
  }

  async function ensureFullTurnText(msg, sess) {
    if (!msg) return '';
    if (!msg.truncated) return String(msg.text || '');
    const params = new URLSearchParams({
      id: String((sess && sess.id) || ''),
      harness: String((sess && sess.harness) || ''),
      turn: String(msg.turn_index ?? 0),
    });
    if (state.q) params.set('q', String(state.q));
    const data = await fetchJSON(`/api/turn?${params.toString()}`);
    const fullText =
      typeof data === 'string'
        ? data
        : String(
            (data && (data.text ?? (data.message && data.message.text) ?? data.content)) || ''
          );
    if (fullText) {
      msg.text = fullText;
      msg.highlights = data && Array.isArray(data.highlights) ? data.highlights : null;
      msg.truncated = false;
      if (sess && Array.isArray(sess.messages)) {
        const orig = sess.messages.find((m) => Number(m.turn_index ?? -1) === Number(msg.turn_index ?? -2));
        if (orig) {
          orig.text = fullText;
          orig.highlights = msg.highlights;
          orig.truncated = false;
        }
      }
      return fullText;
    }
    msg.truncated = false;
    return String(msg.text || '');
  }

  function resolveRangeAnchorTurn(fallbackTurn) {
    if (state.reader.lastCopiedTurnIndex !== null && state.reader.lastCopiedTurnIndex !== undefined) {
      return Number(state.reader.lastCopiedTurnIndex);
    }
    const activeDom = document.querySelector('#reader-turns .turn-item.is-active-hit');
    if (activeDom && activeDom.dataset && activeDom.dataset.turnIndex !== undefined) {
      return Number(activeDom.dataset.turnIndex);
    }
    if (state.reader.matchCursor >= 0 && state.reader.hitList[state.reader.matchCursor]) {
      return Number(state.reader.hitList[state.reader.matchCursor].turnIndex);
    }
    return Number(fallbackTurn);
  }

  function triggerTurnCopy(msg, sess, btn, opts) {
    if (!msg || !sess) return Promise.resolve(false);
    const options = opts || {};
    const tIdx = Number(msg.turn_index ?? 0);
    const rawMode = Boolean(options.raw);
    const rangeMode = Boolean(options.range);

    if (rangeMode) {
      const anchor = resolveRangeAnchorTurn(tIdx);
      const lo = Math.min(anchor, tIdx);
      const hi = Math.max(anchor, tIdx);
      const allMsgs = Array.isArray(sess.display_messages)
        ? sess.display_messages
        : Array.isArray(sess.messages)
        ? sess.messages
        : [msg];
      let slice = allMsgs.filter((m) => {
        const idx = Number(m.turn_index ?? 0);
        return idx >= lo && idx <= hi;
      });
      if (!rawMode && state.reader.foldWork) {
        const diagOnly = slice.filter((m) => !isFoldableTurnMsg(m));
        if (diagOnly.length > 0) slice = diagOnly;
      }
      if (!slice.length) slice = [msg];

      const formatSlice = () =>
        slice
          .map((m) => {
            const mIdx = Number(m.turn_index ?? 0);
            const body = extractTurnCopyText(m, sess.harness, rawMode).replace(/\r?\n$/, '');
            return `### #${mIdx} ${roleLabel(m.role, sess.harness)}\n${body}`;
          })
          .join('\n\n');

      const statusLabel = `Copied #${lo}..#${hi} (${fmtNum(slice.length)} turn${slice.length === 1 ? '' : 's'})`;
      const hasTruncated = slice.some((m) => Boolean(m.truncated));
      if (state.reader.lastCopiedTurnIndex === null) {
        state.reader.lastCopiedTurnIndex = anchor;
      }
      if (!hasTruncated && !(btn && btn.dataset.pendingCopy)) {
        return copyText(formatSlice(), btn, statusLabel, {
          preserveIndent: true,
          echo: false,
          alwaysToast: true,
          minWidth: 38,
        });
      }
      return copyWithAsyncLoader(
        async () => {
          await Promise.all(slice.filter((m) => Boolean(m.truncated)).map((m) => ensureFullTurnText(m, sess)));
          return formatSlice();
        },
        btn,
        statusLabel,
        { preserveIndent: true, echo: false, alwaysToast: true, minWidth: 38 }
      );
    }

    state.reader.lastCopiedTurnIndex = tIdx;
    const statusLabel = rawMode ? `Copied raw turn #${tIdx}` : `Copied turn #${tIdx}`;
    if (!msg.truncated && !(btn && btn.dataset.pendingCopy)) {
      return copyText(extractTurnCopyText(msg, sess.harness, rawMode), btn, statusLabel, {
        preserveIndent: true,
        echo: false,
        alwaysToast: true,
        minWidth: 38,
      });
    }
    return copyWithAsyncLoader(
      async () => {
        await ensureFullTurnText(msg, sess);
        return extractTurnCopyText(msg, sess.harness, rawMode);
      },
      btn,
      statusLabel,
      { preserveIndent: true, echo: false, alwaysToast: true, minWidth: 38 }
    );
  }

  function resolveActiveReaderTurnForYank() {
    const sess = state.reader.session;
    if (!state.reader.open || !sess) return null;
    const messages = Array.isArray(sess.display_messages)
      ? sess.display_messages
      : Array.isArray(sess.messages)
      ? sess.messages
      : [];
    if (!messages.length) return null;

    const findByTurnIdx = (idx) => messages.find((m) => Number(m.turn_index ?? 0) === Number(idx)) || null;

    let targetMsg = null;
    const activeEl = document.activeElement;
    if (activeEl && typeof activeEl.closest === 'function') {
      const turnDom = activeEl.closest('#reader-turns .turn-item');
      if (turnDom && turnDom.dataset && turnDom.dataset.turnIndex !== undefined) {
        targetMsg = findByTurnIdx(turnDom.dataset.turnIndex);
      }
    }
    if (!targetMsg) {
      const hitDom = document.querySelector('#reader-turns .turn-item.is-active-hit');
      if (hitDom && hitDom.dataset && hitDom.dataset.turnIndex !== undefined) {
        targetMsg = findByTurnIdx(hitDom.dataset.turnIndex);
      }
    }
    if (!targetMsg && state.reader.matchCursor >= 0 && state.reader.hitList[state.reader.matchCursor]) {
      targetMsg = findByTurnIdx(state.reader.hitList[state.reader.matchCursor].turnIndex);
    }
    if (!targetMsg) {
      const turnsBox = document.getElementById('reader-turns');
      if (turnsBox && typeof turnsBox.querySelectorAll === 'function') {
        const boxRect = typeof turnsBox.getBoundingClientRect === 'function' ? turnsBox.getBoundingClientRect() : null;
        const nodes = turnsBox.querySelectorAll('.turn-item');
        for (let i = 0; i < nodes.length; i++) {
          const n = nodes[i];
          if (boxRect && typeof n.getBoundingClientRect === 'function') {
            const r = n.getBoundingClientRect();
            if (r.bottom <= boxRect.top + 4) continue;
          }
          if (n.dataset && n.dataset.turnIndex !== undefined) {
            targetMsg = findByTurnIdx(n.dataset.turnIndex);
            if (targetMsg) break;
          }
        }
      }
    }
    if (!targetMsg) {
      targetMsg = messages.find((m) => !isFoldableTurnMsg(m)) || messages[0];
    }
    if (!targetMsg) return null;
    const tIdx = Number(targetMsg.turn_index ?? 0);
    const turnDom = document.getElementById(`reader-turn-${tIdx}`);
    const btn = turnDom && typeof turnDom.querySelector === 'function' ? turnDom.querySelector('.turn-copy-btn') : null;
    return { msg: targetMsg, sess, btn };
  }

  /* ── Cognitive Memex & deja inspect Reader Lenses (Turns · Spine · State · Effects · Trails) ── */

  const VALID_READER_LENSES = new Set(['turns', 'spine', 'state', 'effects', 'trails']);

  function syncReaderLensTabs() {
    const lensBar = document.getElementById('reader-lens-bar');
    const lensPanel = document.getElementById('reader-lens-panel');
    const turnsBox = document.getElementById('reader-turns');
    const activeLens = VALID_READER_LENSES.has(state.reader.lens) ? state.reader.lens : 'turns';

    if (lensBar) {
      lensBar.querySelectorAll('.lens-tab').forEach((btn) => {
        const isAct = btn.dataset.lens === activeLens;
        btn.classList.toggle('is-active', isAct);
        btn.setAttribute('aria-selected', isAct ? 'true' : 'false');
      });
    }
    if (lensPanel && turnsBox) {
      const showTurns = activeLens === 'turns';
      turnsBox.hidden = !showTurns;
      lensPanel.hidden = showTurns;
    }
  }

  function jumpFromLensToTurn(seq, forceExpand) {
    const sess = state.reader.session;
    if (!sess || seq === null || seq === undefined) return;
    const rawSeq = Number(seq);
    if (!Number.isFinite(rawSeq)) return;

    state.reader.lens = 'turns';
    syncReaderLensTabs();

    const resolved = state.reader.turnAliasMap.has(rawSeq) ? state.reader.turnAliasMap.get(rawSeq) : rawSeq;
    const inDom = Boolean(document.getElementById(`reader-turn-${resolved}`) || workGroupControllers.has(resolved));
    if (inDom) {
      if (forceExpand) {
        const expandFn = workGroupControllers.get(resolved);
        if (expandFn) expandFn();
      }
      const hitIdx = findHitCursorForTurn(state.reader.hitList, resolved, Boolean(forceExpand));
      if (hitIdx >= 0) state.reader.matchCursor = hitIdx;
      syncReaderFoldControls();
      scrollToReaderTurn(resolved, hitIdx >= 0 ? state.reader.hitList[hitIdx] : null);
      return;
    }
    openSessionReader(sess.harness, sess.id, rawSeq, {
      pushHistory: false,
      forceExpandTurn: forceExpand ? rawSeq : null,
      forceTurnsLens: true,
    });
  }

  function stripClientThinkingNoise(rawText, harness) {
    const raw = String(rawText || '').trim();
    if (!raw) return '';
    const carveParts = splitCarveAssistantSections(raw, harness);
    if (carveParts && carveParts.prose && carveParts.prose.text) {
      return carveParts.prose.text.trim();
    }
    let s = raw.replace(/<(?:thinking|thought)>[\s\S]*?<\/(?:thinking|thought)>/gi, '').trim();
    if (s.includes(':::')) {
      const out = [];
      let inThoughts = false;
      for (const ln of s.split('\n')) {
        const tr = ln.trim();
        if (!inThoughts) {
          if (/^:::\s*thoughts\b/i.test(tr)) {
            inThoughts = true;
            continue;
          }
          out.push(ln);
        } else if (tr === ':::') {
          inThoughts = false;
        }
      }
      s = out.join('\n').trim();
    }
    while (s.startsWith('[Thinking]\n') || s.startsWith('[Thinking]\r\n') || s === '[Thinking]') {
      if (s === '[Thinking]') return '';
      const sep = s.indexOf('\n\n');
      if (sep !== -1) {
        s = s.slice(sep + 2).trim();
      } else {
        return '';
      }
    }
    return s;
  }

  function projectClientSpine(sess) {
    const msgs = Array.isArray(sess && sess.messages) ? sess.messages : [];
    const extractByRole = (promptRole) => {
      const pairs = [];
      let turnNum = 1;
      for (let i = 0; i < msgs.length; i++) {
        const m = msgs[i];
        if (String(m.role || '').toLowerCase() !== promptRole) continue;
        const userSeq = Number(m.turn_index ?? i);
        let tools = 0;
        let firstToolSeq = null;
        let lastAsst = '';
        let lastAsstSeq = userSeq;
        for (let j = i + 1; j < msgs.length; j++) {
          const mj = msgs[j];
          const rj = String(mj.role || '').toLowerCase();
          if (rj === promptRole || rj === 'user') break;
          if (rj === 'assistant' || rj === 'model') {
            const clean = stripClientThinkingNoise(mj.text, sess.harness);
            if (clean) {
              lastAsst = clean;
              lastAsstSeq = Number(mj.turn_index ?? j);
            }
          } else if (isFoldableTurnMsg(mj)) {
            tools++;
            if (firstToolSeq === null) firstToolSeq = Number(mj.turn_index ?? j);
          }
        }
        const explicitTurn = Number(m.spine_turn);
        const resolvedTurn = Number.isInteger(explicitTurn) && explicitTurn > 0 ? explicitTurn : turnNum;
        turnNum = Math.max(turnNum, resolvedTurn) + 1;
        pairs.push({
          turn: resolvedTurn,
          time: m.time || '',
          user: String(m.text || '').trim(),
          userSeq,
          assistant: lastAsst,
          assistantSeq: lastAsstSeq,
          toolCallCount: tools,
          firstToolSeq,
        });
      }
      return pairs;
    };

    const userTurns = extractByRole('user');
    if (userTurns.length > 0) return userTurns;
    const devTurns = extractByRole('developer');
    if (devTurns.length > 0) return devTurns;

    const asstOnly = [];
    let turnNum = 1;
    for (let i = 0; i < msgs.length; i++) {
      const m = msgs[i];
      const r = String(m.role || '').toLowerCase();
      if (r !== 'assistant' && r !== 'model') continue;
      const clean = stripClientThinkingNoise(m.text, sess.harness);
      if (!clean) continue;
      const seq = Number(m.turn_index ?? i);
      const explicitTurn = Number(m.spine_turn);
      const resolvedTurn = Number.isInteger(explicitTurn) && explicitTurn > 0 ? explicitTurn : turnNum;
      turnNum = Math.max(turnNum, resolvedTurn) + 1;
      asstOnly.push({
        turn: resolvedTurn,
        time: m.time || '',
        user: '',
        userSeq: seq,
        assistant: clean,
        assistantSeq: seq,
        toolCallCount: 0,
        firstToolSeq: null,
      });
    }
    return asstOnly;
  }

  function projectClientState(sess) {
    const msgs = Array.isArray(sess && sess.messages) ? sess.messages : [];
    const compactions = [];
    let lastCompSeq = -1;
    for (let i = 0; i < msgs.length; i++) {
      const m = msgs[i];
      if (String(m.role || '').toLowerCase() === 'summary') {
        const seq = Number(m.turn_index ?? i);
        lastCompSeq = Math.max(lastCompSeq, seq);
        compactions.push({
          seq,
          time: m.time || '',
          summaryText: String(m.text || '').trim(),
        });
      }
    }
    const allSpine = projectClientSpine(sess);
    const liveTail = allSpine.filter((t) => t.userSeq > lastCompSeq);
    return {
      compactions,
      liveTail,
      tailStartsSeq: lastCompSeq + 1,
      totalTurns: allSpine.length,
    };
  }

  const CLIENT_FRICTION_RE =
    /^(?:error\b|fatal\b|panic:|fail(?:ed|ure)?\b|exception\b|traceback\b|exit status [1-9]|command exited with code [1-9]|npm err!|cargo error)/i;

  function projectClientEffects(sess) {
    const msgs = Array.isArray(sess && sess.messages) ? sess.messages : [];
    const fileMap = new Map();
    const addFile = (rawPath, seq) => {
      const clean = String(rawPath || '').trim().replace(/^['"`]|['"`,;:]+$/g, '');
      if (!clean || clean === '.' || clean === '..' || clean === '/') return;
      if (!fileMap.has(clean)) {
        fileMap.set(clean, seq !== undefined ? seq : null);
      } else if (fileMap.get(clean) === null && seq !== undefined && seq !== null) {
        fileMap.set(clean, seq);
      }
    };

    (Array.isArray(sess && sess.touched_files) ? sess.touched_files : []).forEach((f) => addFile(f, null));

    const commands = [];
    const seenCmd = new Set();
    const errors = [];
    const seenErr = new Set();

    for (let i = 0; i < msgs.length; i++) {
      const m = msgs[i];
      const seq = Number(m.turn_index ?? i);
      const role = String(m.role || '').toLowerCase();
      const text = String(m.text || '');

      if (role === 'files' || role === 'edit' || role === 'wrote') {
        for (const line of text.split('\n')) {
          const tok = line.trim().split(/\s+/)[0] || '';
          if (tok && /[./\\]/.test(tok)) addFile(tok, seq);
        }
      } else if (role === 'command') {
        for (const line of text.split('\n')) {
          const cmd = line.trim().replace(/^\$\s+/, '').trim();
          if (cmd && !seenCmd.has(cmd) && commands.length < 40) {
            seenCmd.add(cmd);
            commands.push({ cmd, seq });
          }
        }
      } else if (role === 'tool-output' || role === 'tool') {
        for (const line of text.split('\n')) {
          const tr = line.trim();
          if (!tr) continue;
          if (CLIENT_FRICTION_RE.test(tr) && !seenErr.has(tr) && errors.length < 24) {
            seenErr.add(tr);
            errors.push({ message: tr.slice(0, 220), seq, tool: role });
          }
        }
      }
    }

    if (!commands.length && Array.isArray(sess && sess.commands)) {
      for (const c of sess.commands) {
        const clean = String(c || '').trim();
        if (clean && !seenCmd.has(clean)) {
          seenCmd.add(clean);
          commands.push({ cmd: clean, seq: null });
        }
      }
    }

    const files = Array.from(fileMap.entries()).map(([path, seq]) => ({ path, seq }));
    return { files, commands, errors };
  }

  function extractClientCitations(sess) {
    const msgs = Array.isArray(sess && sess.messages) ? sess.messages : [];
    const selfId = String((sess && sess.id) || '').toLowerCase();
    const citations = [];
    const seen = new Set();
    const citeRe =
      /\bdeja:([A-Za-z0-9][A-Za-z0-9._:-]{3,63})\b|(?:deja\s+(?:show|inspect)\s+)`?([A-Za-z0-9][A-Za-z0-9._:-]{5,63})`?/gi;

    for (let i = 0; i < msgs.length; i++) {
      const m = msgs[i];
      const seq = Number(m.turn_index ?? i);
      const text = String(m.text || '');
      citeRe.lastIndex = 0;
      let match;
      while ((match = citeRe.exec(text)) !== null) {
        const raw = String(match[1] || match[2] || '').replace(/[.,;:!?)]+$/, '');
        if (!raw) continue;
        const low = raw.toLowerCase();
        if (low === selfId || seen.has(low)) continue;
        seen.add(low);
        citations.push({ target: raw, seq });
      }
    }
    return citations;
  }

  function inspectViewParamForLens(lens) {
    switch (lens) {
      case 'spine':
        return 'spine';
      case 'state':
        return 'state';
      case 'effects':
        return 'effects';
      case 'trails':
        return 'lineage';
      default:
        return '';
    }
  }

  function putInspectCache(key, value) {
    if (!value) return;
    if (state.reader.inspectCache.has(key)) {
      state.reader.inspectCache.delete(key);
    }
    state.reader.inspectCache.set(key, value);
    while (state.reader.inspectCache.size > INSPECT_CACHE_MAX) {
      const oldest = state.reader.inspectCache.keys().next().value;
      if (oldest === undefined) break;
      state.reader.inspectCache.delete(oldest);
    }
  }

  async function loadReaderInspect(sess, lens) {
    if (!sess || !sess.id || lens === 'turns') return;
    const viewParam = inspectViewParamForLens(lens);
    if (!viewParam) return;
    const target = sess.harness ? `${sess.harness}:${sess.id}` : String(sess.id);
    const cacheKey = `${target}\u0000${viewParam}`;
    if (state.reader.inspectCache.has(cacheKey) || inFlightInspectKeys.has(cacheKey)) return;

    if (inspectAbort) inspectAbort.abort();
    inspectAbort = new AbortController();
    const mySeq = ++inspectSeq;
    inFlightInspectKeys.add(cacheKey);

    const params = new URLSearchParams({
      target,
      view: viewParam,
    });

    try {
      const resp = await fetchJSON(`/api/inspect?${params.toString()}`, inspectAbort.signal);
      if (mySeq !== inspectSeq) return;
      if (resp) {
        putInspectCache(cacheKey, resp);
      }
      if (state.reader.open && state.reader.session === sess && state.reader.lens === lens) {
        renderReaderLensPanel();
      }
    } catch (_err) {
      // Do not permanently negative-cache transient /api/inspect failures.
    } finally {
      inFlightInspectKeys.delete(cacheKey);
    }
  }

  function renderSpinePairNode(pair, sessHarness) {
    const userSeq = Number(pair.userSeq ?? pair.user_seq ?? 0);
    const asstSeq = Number(pair.assistantSeq ?? pair.assistant_seq ?? userSeq);
    const toolCount = Number(pair.toolCallCount ?? pair.tool_call_count ?? 0);
    const userText = String(pair.user ?? pair.user_prompt ?? '').trim();
    const asstText = String(pair.assistant ?? pair.assistant_answer ?? '').trim();
    const toolJumpSeq = pair.firstToolSeq !== null && pair.firstToolSeq !== undefined ? pair.firstToolSeq : userSeq + 1;

    const box = el('div', { className: 'lens-spine-pair' });
    if (userText) {
      const promptBtn = el(
        'button',
        {
          type: 'button',
          className: 'lens-jump-row',
          title: `Jump to turn #${userSeq}`,
          onClick: () => jumpFromLensToTurn(userSeq, false),
        },
        el('span', { className: 'lens-seq' }, `#${userSeq} you`),
        el('span', { className: 'lens-prose' }, userText)
      );
      if (toolCount > 0) {
        promptBtn.appendChild(
          el(
            'span',
            {
              className: 'lens-tool-pill',
              title: `Expand ${fmtNum(toolCount)} tool step${toolCount === 1 ? '' : 's'}`,
              onClick: (ev) => {
                ev.stopPropagation();
                jumpFromLensToTurn(toolJumpSeq, true);
              },
            },
            `[${fmtNum(toolCount)} tool${toolCount === 1 ? '' : 's'}]`
          )
        );
      }
      box.appendChild(promptBtn);
    }
    if (asstText) {
      box.appendChild(
        el(
          'button',
          {
            type: 'button',
            className: 'lens-jump-row lens-answer',
            title: `Jump to turn #${asstSeq}`,
            onClick: () => jumpFromLensToTurn(asstSeq, false),
          },
          el('span', { className: 'lens-seq' }, `→ #${asstSeq} ${sessHarness || 'agent'}`),
          el('span', { className: 'lens-prose' }, asstText)
        )
      );
    }
    return box;
  }

  function renderReaderLensPanel() {
    const panel = document.getElementById('reader-lens-panel');
    const sess = state.reader.session;
    syncReaderLensTabs();
    if (!panel || !sess || state.reader.lens === 'turns') return;
    clear(panel);

    const lens = state.reader.lens;
    const viewParam = inspectViewParamForLens(lens);
    const target = sess.harness ? `${sess.harness}:${sess.id}` : String(sess.id);
    const cacheKey = `${target}\u0000${viewParam}`;
    const inspectData = state.reader.inspectCache.get(cacheKey) || null;
    if (!state.reader.inspectCache.has(cacheKey)) {
      loadReaderInspect(sess, lens);
    }

    if (lens === 'spine') {
      const srvTurns = inspectData && inspectData.spine && Array.isArray(inspectData.spine.turns) ? inspectData.spine.turns : null;
      const pairs = srvTurns || projectClientSpine(sess);
      if (!pairs.length) {
        panel.appendChild(el('div', { className: 'empty-state' }, 'No dialogue spine turns in this session.'));
        return;
      }
      const frag = document.createDocumentFragment();
      for (const p of pairs) {
        frag.appendChild(renderSpinePairNode(p, sess.harness));
      }
      panel.appendChild(frag);
      return;
    }

    if (lens === 'state') {
      const srvState = inspectData && inspectData.state ? inspectData.state : null;
      const fallback = projectClientState(sess);
      const compactions = srvState && Array.isArray(srvState.compactions) ? srvState.compactions : fallback.compactions;
      const liveTail = srvState && Array.isArray(srvState.liveTail || srvState.live_tail)
        ? srvState.liveTail || srvState.live_tail
        : fallback.liveTail;
      const tailStart = srvState && typeof (srvState.tailStartsSeq ?? srvState.tail_starts_seq) === 'number'
        ? srvState.tailStartsSeq ?? srvState.tail_starts_seq
        : fallback.tailStartsSeq;

      const compSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Compactions (${fmtNum(compactions.length)})`)
      );
      if (!compactions.length) {
        compSec.appendChild(el('div', { className: 'reader-meta' }, 'No compaction checkpoints · full context live'));
      } else {
        for (const c of compactions) {
          const seq = Number(c.seq ?? 0);
          const sumText = String(c.summaryText ?? c.summary_text ?? c.text ?? '').trim();
          compSec.appendChild(
            el(
              'button',
              {
                type: 'button',
                className: 'lens-jump-row',
                title: `Jump to compaction #${seq}`,
                onClick: () => jumpFromLensToTurn(seq, true),
              },
              el('span', { className: 'lens-seq' }, `#${seq}`),
              el('span', { className: 'lens-prose' }, sumText || 'Compaction summary')
            )
          );
        }
      }
      panel.appendChild(compSec);

      const tailSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Live tail (${fmtNum(liveTail.length)} from #${tailStart})`)
      );
      if (!liveTail.length) {
        tailSec.appendChild(el('div', { className: 'reader-meta' }, 'No uncompacted turns after checkpoint'));
        panel.appendChild(tailSec);
      } else {
        panel.appendChild(tailSec);
        const frag = document.createDocumentFragment();
        for (const p of liveTail) {
          frag.appendChild(renderSpinePairNode(p, sess.harness));
        }
        panel.appendChild(frag);
      }
      return;
    }

    if (lens === 'effects') {
      const localEff = projectClientEffects(sess);
      const srvItems = inspectData && inspectData.effects && Array.isArray(inspectData.effects.items)
        ? inspectData.effects.items
        : [];
      const srvRes = inspectData && inspectData.resources ? inspectData.resources : null;

      const fileSeqMap = new Map(localEff.files.map((f) => [f.path, f.seq]));
      if (srvRes && Array.isArray(srvRes.files)) {
        for (const f of srvRes.files) {
          if (f && !fileSeqMap.has(f)) fileSeqMap.set(f, null);
        }
      }
      const cmdList = localEff.commands.map((c) => ({ ...c }));
      const cmdByText = new Map(cmdList.map((c) => [c.cmd, c]));
      for (const it of srvItems) {
        if ((it.tool === 'bash' || it.tool === 'command') && it.details) {
          const cmd = String(it.details).split('\n')[0].trim().replace(/^\$\s+/, '');
          const stage = String(it.stage || '').trim();
          const hasStageBadge = stage && stage !== 'requested' && stage !== 'reported';
          if (cmd) {
            const existing = cmdByText.get(cmd);
            if (existing) {
              if (hasStageBadge && !existing.stage) existing.stage = stage;
              if ((existing.seq === null || existing.seq === undefined) && typeof it.seq === 'number') {
                existing.seq = it.seq;
              }
            } else if (cmdList.length < 48) {
              const entry = {
                cmd,
                seq: typeof it.seq === 'number' ? it.seq : null,
                stage: hasStageBadge ? stage : '',
              };
              cmdList.push(entry);
              cmdByText.set(cmd, entry);
            }
          }
        } else if ((it.tool === 'edit' || it.tool === 'files') && (it.target || it.details)) {
          const fp = String(it.target || it.details).split(/\s+/)[0].trim();
          if (fp && /[./\\]/.test(fp) && !fileSeqMap.has(fp)) {
            fileSeqMap.set(fp, typeof it.seq === 'number' ? it.seq : null);
          }
        }
      }
      const errList = localEff.errors.slice();
      if (srvRes && Array.isArray(srvRes.errors)) {
        const seenErrMsg = new Set(errList.map((e) => e.message));
        for (const e of srvRes.errors) {
          if (e && e.message && !seenErrMsg.has(e.message)) {
            seenErrMsg.add(e.message);
            errList.push({ message: e.message, seq: typeof e.seq === 'number' ? e.seq : null, tool: e.tool || 'tool' });
          }
        }
      }

      const filesSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Touched files (${fmtNum(fileSeqMap.size)})`)
      );
      if (!fileSeqMap.size) {
        filesSec.appendChild(el('div', { className: 'reader-meta' }, 'No touched files recorded'));
      } else {
        for (const [fPath, seq] of fileSeqMap.entries()) {
          const filterVal = leafName(fPath) || fPath;
          filesSec.appendChild(
            el(
              'div',
              { className: 'lens-effect-row' },
              seq !== null && seq !== undefined
                ? el(
                    'button',
                    {
                      type: 'button',
                      className: 'lens-jump-row',
                      title: `Jump to turn #${seq} (${fPath})`,
                      onClick: () => jumpFromLensToTurn(seq, true),
                    },
                    el('span', { className: 'lens-seq' }, `#${seq}`),
                    el('span', { className: 'lens-cmd' }, basename(fPath) || fPath)
                  )
                : el('span', { className: 'lens-cmd', title: fPath }, basename(fPath) || fPath),
              el(
                'button',
                {
                  type: 'button',
                  className: 'lens-file-btn',
                  title: `Filter +file:${filterVal} · Alt+Click -file:${filterVal}`,
                  onClick: (ev) => {
                    if (state.view !== 'episodes') setActiveView('episodes', false);
                    applyQueryChange(toggleFacetToken(state.q, 'file', filterVal, ev.altKey), true);
                  },
                },
                `+file:${filterVal}`
              )
            )
          );
        }
      }
      panel.appendChild(filesSec);

      const cmdSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Commands (${fmtNum(cmdList.length)})`)
      );
      if (!cmdList.length) {
        cmdSec.appendChild(el('div', { className: 'reader-meta' }, 'No shell commands recorded'));
      } else {
        for (const item of cmdList) {
          const rawStage = String(item.stage || '').trim();
          const showStage = rawStage && rawStage !== 'requested' && rawStage !== 'reported';
          const stageTone = !showStage
            ? ''
            : /(?:^exit[:=\s]*0$|^0$|^ok$|^success$)/i.test(rawStage)
            ? 'ok'
            : /(?:exit[:=\s]*[1-9]|fail|err|signal|timeout|denied)/i.test(rawStage)
            ? 'error'
            : '';
          const stageNode = showStage
            ? el(
                'span',
                {
                  className: 'lens-stage-badge',
                  dataset: stageTone ? { tone: stageTone } : {},
                },
                rawStage
              )
            : null;
          if (item.seq !== null && item.seq !== undefined) {
            cmdSec.appendChild(
              el(
                'button',
                {
                  type: 'button',
                  className: 'lens-jump-row',
                  title: `Jump to turn #${item.seq}`,
                  onClick: () => jumpFromLensToTurn(item.seq, true),
                },
                el('span', { className: 'lens-seq' }, `#${item.seq}`),
                el('span', { className: 'lens-cmd' }, `$ ${item.cmd}`),
                stageNode
              )
            );
          } else {
            cmdSec.appendChild(
              el(
                'div',
                { className: 'lens-effect-row' },
                el('span', { className: 'lens-cmd' }, `$ ${item.cmd}`),
                stageNode
              )
            );
          }
        }
      }
      panel.appendChild(cmdSec);

      const errSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Errors (${fmtNum(errList.length)})`)
      );
      if (!errList.length) {
        errSec.appendChild(el('div', { className: 'reader-meta' }, 'Zero recorded tool errors'));
      } else {
        for (const err of errList) {
          if (err.seq !== null && err.seq !== undefined) {
            errSec.appendChild(
              el(
                'button',
                {
                  type: 'button',
                  className: 'lens-jump-row',
                  title: `Jump to error at #${err.seq}`,
                  onClick: () => jumpFromLensToTurn(err.seq, true),
                },
                el('span', { className: 'lens-seq' }, `#${err.seq}`),
                el('span', { className: 'lens-err' }, err.message)
              )
            );
          } else {
            errSec.appendChild(el('div', { className: 'lens-err' }, err.message));
          }
        }
      }
      panel.appendChild(errSec);
      return;
    }

    if (lens === 'trails') {
      const srvLin = inspectData && inspectData.lineage ? inspectData.lineage : null;
      const parentObj = sess.parent && sess.parent.id
        ? sess.parent
        : srvLin && srvLin.parentSession
        ? { id: srvLin.parentSession, harness: sess.harness, title: srvLin.parentSession }
        : null;
      const children =
        srvLin && Array.isArray(srvLin.children) && srvLin.children.length > (sess.children || []).length
          ? srvLin.children
          : Array.isArray(sess.children)
          ? sess.children
          : [];
      const rawRelated =
        (inspectData &&
          (inspectData.related_episodes ||
            inspectData.glue ||
            (inspectData.trails && inspectData.trails.related_episodes))) ||
        sess.related_episodes ||
        sess.glue;
      const related = Array.isArray(rawRelated) ? rawRelated : [];
      const srvCitations = inspectData && Array.isArray(inspectData.citations) ? inspectData.citations : [];
      const citations = extractClientCitations(sess);
      const seenCite = new Set(citations.map((c) => c.target.toLowerCase()));
      for (const sc of srvCitations) {
        const tgt = typeof sc === 'string' ? sc : sc && (sc.target || sc.id);
        if (tgt && !seenCite.has(String(tgt).toLowerCase())) {
          seenCite.add(String(tgt).toLowerCase());
          citations.push({ target: String(tgt), seq: sc && typeof sc.seq === 'number' ? sc.seq : null });
        }
      }

      const linSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Lineage (${(parentObj ? 1 : 0) + children.length})`)
      );
      if (!parentObj && !children.length) {
        linSec.appendChild(el('div', { className: 'reader-meta' }, 'Standalone root session'));
      } else {
        if (parentObj) {
          linSec.appendChild(
            el(
              'button',
              {
                type: 'button',
                className: 'subagent-row',
                onClick: () => openSessionReader(parentObj.harness || sess.harness, parentObj.id, undefined, { pushHistory: true }),
              },
              el('span', { className: 'harness-tag', hc: harnessColor(parentObj.harness || sess.harness) }, '↑ parent'),
              el('span', { className: 'subagent-title' }, parentObj.title || parentObj.short_id || parentObj.id),
              el('span', { className: 'facet-count' }, parentObj.short_id || String(parentObj.id || '').slice(0, 8))
            )
          );
        }
        for (const ch of children) {
          linSec.appendChild(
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
      }
      panel.appendChild(linSec);

      const relSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Related episodes (${fmtNum(related.length)})`)
      );
      if (!related.length) {
        relSec.appendChild(el('div', { className: 'reader-meta' }, 'No cross-episode trails recorded'));
      } else {
        for (const rel of related) {
          if (!rel || !rel.id) continue;
          const relHarness = rel.harness || '';
          relSec.appendChild(
            el(
              'button',
              {
                type: 'button',
                className: 'subagent-row',
                onClick: () => openSessionReader(relHarness, rel.id, undefined, { pushHistory: true }),
              },
              el('span', { className: 'harness-tag', hc: harnessColor(relHarness) }, `[${relHarness || rel.kind || 'related'}]`),
              el('span', { className: 'subagent-title' }, rel.title || rel.short_id || rel.id),
              el('span', { className: 'facet-count' }, rel.reason || rel.kind || rel.short_id || String(rel.id).slice(0, 8))
            )
          );
        }
      }
      panel.appendChild(relSec);

      const citeSec = el(
        'div',
        { className: 'lens-sec' },
        el('div', { className: 'lens-sec-head' }, `Citations (${fmtNum(citations.length)})`)
      );
      if (!citations.length) {
        citeSec.appendChild(el('div', { className: 'reader-meta' }, 'No deja:<id> citations in transcript'));
      } else {
        for (const c of citations) {
          citeSec.appendChild(
            el(
              'div',
              { className: 'lens-effect-row' },
              el(
                'button',
                {
                  type: 'button',
                  className: 'lens-citation-link',
                  title: `Open cited session ${c.target}`,
                  onClick: () => openCitedTarget(c.target),
                },
                `deja:${c.target.replace(/^deja:/i, '')}`
              ),
              c.seq !== null && c.seq !== undefined
                ? el(
                    'button',
                    {
                      type: 'button',
                      className: 'ghost-btn',
                      title: `Jump to turn #${c.seq}`,
                      onClick: () => jumpFromLensToTurn(c.seq, false),
                    },
                    `#${c.seq}`
                  )
                : null
            )
          );
        }
      }
      panel.appendChild(citeSec);
    }
  }

  function setReaderLens(nextLens) {
    if (!state.reader.open) return;
    const norm = VALID_READER_LENSES.has(nextLens) ? nextLens : 'turns';
    if (state.reader.lens === norm) return;
    state.reader.lens = norm;
    if (norm === 'turns') {
      syncReaderLensTabs();
    } else {
      renderReaderLensPanel();
    }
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
      const cleanProj = shortProject(sess.project);
      const showProj = cleanProj && cleanProj.toLowerCase() !== String(sess.harness || '').toLowerCase() ? cleanProj : '';
      const shownCount = Array.isArray(sess.display_messages)
        ? sess.display_messages.length
        : Array.isArray(sess.messages)
        ? sess.messages.length
        : 0;
      const totalTurns = Number(sess.messages_total || shownCount);
      const turnsLabel =
        sess.messages_capped && shownCount > 0 && shownCount < totalTurns
          ? `${fmtNum(shownCount)} / ${fmtNum(totalTurns)} turns`
          : `${fmtNum(totalTurns)} turns`;
      const bits = [
        showProj,
        fmtTime(sess.updated),
        turnsLabel,
        sess.words ? `${fmtNum(sess.words)} words` : '',
        sess.short_id || String(sess.id || '').slice(0, 8),
      ].filter(Boolean);
      metaEl.textContent = bits.join(' · ');
    }

    const openBtn = document.getElementById('reader-open-btn');
    const transmuteBtn = document.getElementById('reader-transmute-btn');
    const pointBtn = document.getElementById('reader-point-btn');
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
    if (transmuteBtn) {
      delete transmuteBtn.dataset.state;
      transmuteBtn.disabled = false;
      transmuteBtn.removeAttribute('aria-busy');
      transmuteBtn.hidden = !canTransmuteSession(sess);
    }
    populateReaderT3Projects(sess);
    if (pointBtn) {
      delete pointBtn.dataset.state;
      delete pointBtn.dataset.pendingCopy;
      if (pointBtn.dataset.origLabel) pointBtn.textContent = pointBtn.dataset.origLabel;
      pointBtn.disabled = false;
      pointBtn.hidden = !canPointSession(sess);
    }

    if (webLink) {
      delete webLink.dataset.state;
      webLink.disabled = false;
      webLink.removeAttribute('aria-busy');
      const safeURL = safeExternalURL(sess.web_url);
      const isAgyWeb = sess.harness === 'antigravity' && Boolean(safeURL);
      const isFallbackWeb = !canOpen && !isAgyWeb && Boolean(safeURL);
      if (isAgyWeb) {
        webLink.textContent = 'Web ↗';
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

    renderReaderLineage(sess);
    updateControlStates();

    if (!turnsBox) return;
    clear(turnsBox);
    const messages = Array.isArray(sess.display_messages)
      ? sess.display_messages
      : Array.isArray(sess.messages)
      ? sess.messages
      : [];
    if (!messages.length) {
      state.reader.hitList = [];
      state.reader.matchCursor = -1;
      syncReaderFoldControls();
      turnsBox.appendChild(el('div', { className: 'empty-state' }, 'Session has no stored turns.'));
      if (state.reader.lens !== 'turns') renderReaderLensPanel();
      else syncReaderLensTabs();
      return;
    }

    const spineTurnBySeq = new Map();
    for (const st of projectClientSpine(sess)) {
      const rawSeq = Number(st.userSeq);
      const mapped = state.reader.turnAliasMap.has(rawSeq) ? state.reader.turnAliasMap.get(rawSeq) : rawSeq;
      spineTurnBySeq.set(mapped, Number(st.turn));
    }

    const rawHits = [];
    const frag = document.createDocumentFragment();
    let i = 0;
    while (i < messages.length) {
      const msg = messages[i];
      if (!state.reader.foldWork || !isFoldableTurnMsg(msg)) {
        const mSeq = Number(msg.turn_index ?? 0);
        frag.appendChild(buildTurnItemNode(msg, sess, jumpTurnIndex, rawHits, spineTurnBySeq.get(mSeq) || 0));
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
          runFrag.appendChild(buildTurnItemNode(rMsg, sess, jumpTurnIndex, null));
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
        const rTurnIdx = Number(rMsg.turn_index ?? 0);
        workGroupControllers.set(rTurnIdx, ensureOpen);
        if (rMsg.is_match) {
          const rText = String(rMsg.text || '');
          const rSpans = normalizeSpans(rText.length, rMsg.highlights, state.terms, rText);
          const count = Math.max(1, rSpans.length);
          for (let sIdx = 0; sIdx < count; sIdx++) {
            rawHits.push({
              turnIndex: rTurnIdx,
              isDialogue: false,
              isInlineFold: false,
              workStartTurn: startTurn,
              ensureOpen,
              getContainer: () => document.getElementById(`reader-turn-${rTurnIdx}`),
              spanIdx: rSpans.length > 0 ? sIdx : -1,
              spanLen: rSpans.length > 0 ? rSpans[sIdx][1] - rSpans[sIdx][0] : 0,
            });
          }
        }
      }

      frag.appendChild(groupDiv);
    }

    turnsBox.appendChild(frag);

    state.reader.hitList = computeActiveHitList(rawHits);
    state.reader.matchCursor = findHitCursorForTurn(state.reader.hitList, jumpTurnIndex, false);
    syncReaderFoldControls();
    if (state.reader.lens !== 'turns') {
      renderReaderLensPanel();
    } else {
      syncReaderLensTabs();
    }

    const initialHit = state.reader.matchCursor >= 0 ? state.reader.hitList[state.reader.matchCursor] : null;
    if (state.reader.lens === 'turns' && jumpTurnIndex !== null && jumpTurnIndex !== undefined) {
      requestAnimationFrame(() => scrollToReaderTurn(jumpTurnIndex, initialHit));
    }
  }

  function highlightActiveMark(turnsBox, activeHit) {
    turnsBox.querySelectorAll('mark.is-current-mark').forEach((m) => m.classList.remove('is-current-mark'));
    if (!activeHit || activeHit.spanIdx < 0 || typeof activeHit.getContainer !== 'function') return null;
    const container = activeHit.getContainer();
    if (!container || typeof container.querySelectorAll !== 'function') return null;
    const marks = container.querySelectorAll(`mark[data-span-idx="${activeHit.spanIdx}"]`);
    let first = null;
    marks.forEach((m) => {
      m.classList.add('is-current-mark');
      if (!first) first = m;
    });
    return first;
  }

  function scrollToReaderTurn(turnIndex, activeHit) {
    const turnsBox = document.getElementById('reader-turns');
    if (!turnsBox) return;

    if (activeHit && typeof activeHit.ensureOpen === 'function') {
      activeHit.ensureOpen();
    } else {
      const expandGroup = workGroupControllers.get(Number(turnIndex));
      if (expandGroup && (!activeHit || !activeHit.isDialogue)) {
        expandGroup();
      }
    }

    turnsBox.querySelectorAll('.turn-item.is-active-hit').forEach((n) => n.classList.remove('is-active-hit'));
    const target = document.getElementById(`reader-turn-${turnIndex}`);
    if (!target) return;
    target.classList.add('is-active-hit');

    const focusMark = highlightActiveMark(turnsBox, activeHit) ||
      (typeof target.querySelector === 'function' ? target.querySelector('mark') : null);

    // Scroll #reader-turns directly via scrollTop so window.scrollY is NEVER hijacked,
    // centering the stepped <mark> (or anchoring the turn header when un-marked).
    const boxRect = turnsBox.getBoundingClientRect();
    const targetRect = target.getBoundingClientRect();
    const viewH = turnsBox.clientHeight || boxRect.height || 0;
    if (viewH <= 0) return;

    const currentScroll = turnsBox.scrollTop || 0;
    const relTop = targetRect.top - boxRect.top;
    let nextScroll;

    if (focusMark && typeof focusMark.getBoundingClientRect === 'function') {
      const markRect = focusMark.getBoundingClientRect();
      if (targetRect.height <= viewH * 0.72 && (!activeHit || activeHit.spanIdx <= 0)) {
        nextScroll = currentScroll + relTop - (viewH - targetRect.height) / 2;
      } else {
        nextScroll = currentScroll + (markRect.top - boxRect.top) - Math.round(viewH * 0.32);
      }
    } else if (targetRect.height <= viewH * 0.8) {
      nextScroll = currentScroll + relTop - (viewH - targetRect.height) / 2;
    } else {
      nextScroll = currentScroll + relTop - 12;
    }

    turnsBox.scrollTop = Math.max(0, Math.round(nextScroll));
  }

  function stepReaderMatch(delta) {
    const hits = state.reader.hitList;
    if (!state.reader.open || !hits.length) return;
    engageKeyboardNav();
    const len = hits.length;
    state.reader.matchCursor = ((state.reader.matchCursor + delta) % len + len) % len;
    const hit = hits[state.reader.matchCursor];
    syncReaderFoldControls();
    scrollToReaderTurn(hit.turnIndex, hit);
  }

  function toggleReaderFoldWork() {
    if (!state.reader.open) return;
    const prevHit = state.reader.hitList[state.reader.matchCursor];
    const currentTurn = prevHit ? prevHit.turnIndex : state.reader.matchedTurns[0];
    state.reader.foldWork = !state.reader.foldWork;
    state.reader.matchedTurns = computeActiveReaderMatches();
    renderSessionReader(currentTurn ?? null);
  }

  /* ── Self-Organizing Topics Directory (/api/topics) ── */

  const TOPICS_LRU_MAX = 8;

  function currentTopicsCacheKey() {
    return `${state.q}\u0000${state.topicKind}\u0000${state.topicSort}\u0000${state.includeSpawned ? '1' : '0'}`;
  }

  function putTopicsLRU(key, data) {
    if (state.topicsLRU.has(key)) state.topicsLRU.delete(key);
    state.topicsLRU.set(key, data);
    if (state.topicsLRU.size > TOPICS_LRU_MAX) {
      const oldestKey = state.topicsLRU.keys().next().value;
      if (oldestKey !== undefined) state.topicsLRU.delete(oldestKey);
    }
  }

  function restoreTopicsViewPosition(restoreState) {
    if (!restoreState) return;
    if (typeof restoreState.selectedTopicIndex === 'number' && restoreState.selectedTopicIndex >= 0) {
      selectTopicRow(restoreState.selectedTopicIndex, false);
    }
    if (typeof restoreState.scrollY === 'number' && restoreState.scrollY >= 0) {
      window.scrollTo({ top: restoreState.scrollY, behavior: 'instant' });
    }
  }

  async function loadTopics(opts) {
    const options = opts || {};
    const reqKey = currentTopicsCacheKey();
    if (!options.forceNetwork && state.topicsLRU.has(reqKey)) {
      state.topicsData = state.topicsLRU.get(reqKey);
      state.topicsCacheKey = reqKey;
      state.selectedTopicIndex = -1;
      renderTopics();
      restoreTopicsViewPosition(options.restoreState);
      return;
    }

    if (topicsAbort) topicsAbort.abort();
    topicsAbort = new AbortController();
    const mySeq = ++topicsSeq;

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
      putTopicsLRU(reqKey, data);
      state.selectedTopicIndex = -1;
      renderTopics();
      restoreTopicsViewPosition(options.restoreState);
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
    saveCurrentHistoryViewState();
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
        : null,
      driftCount > 0 && Array.isArray(t.drift_episodes) && t.drift_episodes.length > 0
        ? el(
            'span',
            { className: 'topic-drift-links' },
            t.drift_episodes.slice(0, 2).map((dep) =>
              el(
                'button',
                {
                  type: 'button',
                  className: 'drift-link',
                  title: dep.title || dep.id,
                  onClick: (ev) => {
                    ev.stopPropagation();
                    openSessionReader(dep.harness, dep.id, undefined, { pushHistory: true });
                  },
                },
                dep.short_id || String(dep.id || '').slice(0, 8)
              )
            )
          )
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
    const latestText = !isEmergent ? String(t.latest_conclusion || '').trim() : '';
    let summaryNode = null;
    if (summaryText) {
      summaryNode = el('div', { className: 'topic-row-summary' });
      renderRichInline(summaryNode, summaryText, { isCarve: t.domain === 'research' });
    }
    const showLatest = Boolean(latestText && (!summaryText || !isDuplicateOfHeadline(latestText, summaryText)));
    const latestNode = showLatest ? el('div', { className: 'topic-row-latest' }, `↳ ${latestText}`) : null;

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

    (Array.isArray(t.subsumed_tags) ? t.subsumed_tags : []).slice(0, 3).forEach(addMetaToken);
    (Array.isArray(t.repos) ? t.repos : []).slice(0, 3).forEach((r) => {
      if (!seenMeta.has(`repo:${String(r).toLowerCase()}`)) addMetaToken(`repo:${r}`);
    });
    (Array.isArray(t.hosts) ? t.hosts : []).slice(0, 2).forEach((h) => {
      if (!seenMeta.has(`host:${String(h).toLowerCase()}`)) addMetaToken(`ssh ${h}`);
    });
    (Array.isArray(t.top_files) ? t.top_files : []).slice(0, 2).forEach((f) => addMetaToken(leafName(f)));
    (Array.isArray(t.top_commands) ? t.top_commands : []).slice(0, 2).forEach((c) => {
      const cleanCmd = cleanCommandDisplay(c);
      if (cleanCmd) addMetaToken(cleanCmd);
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
      latestNode,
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
    syncTopbarStats();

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

  /* ── 3-Level Semantic Zoom Conversational DAG (/api/graph: L0 -> L1 -> L2) ── */

  function resolveGraphL2Target() {
    if (state.graphZoom === 'l2' && state.graphFocusId) {
      return {
        harness: state.graphFocusHarness || '',
        id: state.graphFocusId,
        lane: state.graphFocusLane || '',
      };
    }
    if (state.reader.open && state.reader.id) {
      return {
        harness: state.reader.harness || '',
        id: state.reader.id,
        lane: state.graphFocusLane || '',
      };
    }
    if (state.graphSelectedNodeId && state.graphData && Array.isArray(state.graphData.nodes)) {
      const found = state.graphData.nodes.find((n) => n && n.id === state.graphSelectedNodeId);
      if (found && !String(found.id).startsWith('cluster:')) {
        return { harness: found.harness || '', id: found.id, lane: found.lane || '' };
      }
    }
    if (state.graphFocusId) {
      return {
        harness: state.graphFocusHarness || '',
        id: state.graphFocusId,
        lane: state.graphFocusLane || '',
      };
    }
    return null;
  }

  function setGraphZoom(nextZoom, rawOpts) {
    const opts = rawOpts || {};
    const norm = VALID_GRAPH_ZOOMS.has(String(nextZoom || '').toLowerCase())
      ? String(nextZoom).toLowerCase()
      : 'l1';

    if (norm === 'l2') {
      const target =
        opts.focusId
          ? {
              harness: opts.focusHarness || '',
              id: opts.focusId,
              lane: opts.focusLane !== undefined ? opts.focusLane : state.graphFocusLane,
            }
          : resolveGraphL2Target();
      if (!target || !target.id) {
        showStatus('Select a session first to inspect turns', '');
        return false;
      }
      if (opts.pushHistory !== false && !opts.skipSaveHistory) saveCurrentHistoryViewState();
      state.graphZoom = 'l2';
      state.graphFocusHarness = target.harness || '';
      state.graphFocusId = target.id;
      if (target.lane !== undefined) state.graphFocusLane = target.lane || '';
    } else if (norm === 'l1') {
      if (opts.pushHistory !== false && !opts.skipSaveHistory) saveCurrentHistoryViewState();
      state.graphZoom = 'l1';
      state.graphFocusId = '';
      state.graphFocusHarness = '';
      if (opts.focusLane !== undefined) {
        state.graphFocusLane = opts.focusLane || '';
      }
    } else {
      if (opts.pushHistory !== false && !opts.skipSaveHistory) saveCurrentHistoryViewState();
      state.graphZoom = 'l0';
      state.graphFocusLane = '';
      state.graphFocusId = '';
      state.graphFocusHarness = '';
    }

    updateControlStates();
    if (opts.pushHistory !== false) {
      syncURL(true);
    }
    loadGraph();
    return true;
  }

  function zoomInGraph(pushHistory) {
    if (state.graphZoom === 'l0') {
      return setGraphZoom('l1', { focusLane: graphHoverLane || '', pushHistory });
    }
    if (state.graphZoom === 'l1') {
      const target = graphHoverNode || resolveGraphL2Target();
      if (target && target.id && !String(target.id).startsWith('cluster:')) {
        return setGraphZoom('l2', {
          focusHarness: target.harness || '',
          focusId: target.id,
          focusLane: target.lane || state.graphFocusLane,
          pushHistory,
        });
      }
    }
    return false;
  }

  function zoomOutGraph(pushHistory) {
    if (state.graphZoom === 'l2') {
      return setGraphZoom('l1', { focusLane: state.graphFocusLane, pushHistory });
    }
    if (state.graphZoom === 'l1' && state.graphFocusLane) {
      return setGraphZoom('l1', { focusLane: '', pushHistory });
    }
    if (state.graphZoom === 'l1') {
      return setGraphZoom('l0', { focusLane: '', pushHistory });
    }
    return false;
  }

  function renderGraphBreadcrumbs(data) {
    const nav = document.getElementById('graph-breadcrumbs');
    if (!nav) return;
    clear(nav);

    const crumbs =
      Array.isArray(data && data.breadcrumbs) && data.breadcrumbs.length
        ? data.breadcrumbs
        : state.graphZoom === 'l0'
        ? [{ zoom: 'l0', label: 'Domains' }]
        : [
            { zoom: 'l0', label: 'Domains' },
            {
              zoom: 'l1',
              label: state.graphFocusLane ? cleanLaneTitle(state.graphFocusLane) : 'Episodes',
              focus_lane: state.graphFocusLane,
            },
          ];

    crumbs.forEach((c, idx) => {
      if (idx > 0) {
        nav.appendChild(el('span', { className: 'graph-crumb-sep', 'aria-hidden': 'true' }, '/'));
      }
      const isLast = idx === crumbs.length - 1;
      nav.appendChild(
        el(
          'button',
          {
            type: 'button',
            className: isLast ? 'graph-crumb-btn is-current' : 'graph-crumb-btn',
            disabled: isLast,
            onClick: () => {
              if (isLast) return;
              setGraphZoom(c.zoom || 'l1', {
                focusLane: c.focus_lane || '',
                focusHarness: c.focus_harness || '',
                focusId: c.focus_id || '',
                pushHistory: true,
              });
            },
          },
          c.label || c.zoom
        )
      );
    });
  }

  async function loadGraph() {
    if (graphAbort) graphAbort.abort();
    graphAbort = new AbortController();

    const zoom = VALID_GRAPH_ZOOMS.has(state.graphZoom) ? state.graphZoom : 'l1';
    const params = new URLSearchParams({
      q: state.q || '',
      days: String(state.graphDays),
      max_lanes: '12',
      max_nodes: '360',
      include_spawned: state.includeSpawned ? '1' : '0',
      zoom,
    });
    if (state.graphFocusLane) {
      params.set('focus_lane', state.graphFocusLane);
    }
    if (zoom === 'l2') {
      const target = resolveGraphL2Target();
      if (target && target.id) {
        params.set('focus_id', target.id);
        if (target.harness) params.set('focus_harness', target.harness);
      }
    }

    try {
      const data = await fetchJSON(`/api/graph?${params.toString()}`, graphAbort.signal);
      state.graphData = data;
      if (data && data.zoom === 'l2' && data.focus_id) {
        state.graphFocusId = data.focus_id;
        if (data.focus_harness) state.graphFocusHarness = data.focus_harness;
      }
      updateControlStates();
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
      if (ns === 'repo' || ns === 'domain' || ns === 'board') return val;
      if (ns === 'topic') return val.startsWith('#') ? val : `#${val}`;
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

  function isHardCausalEdge(e) {
    if (!e) return false;
    if (e.causal === true) return true;
    return e.kind === 'lineage' || e.kind === 'foster' || e.kind === 'merge';
  }

  function edgeCssClass(e) {
    if (!e) return 'svg-edge-continuation';
    if (e.kind === 'merge') return 'svg-edge-merge';
    if (e.kind === 'foster') return 'svg-edge-foster';
    if (e.kind === 'lineage') return 'svg-edge-lineage';
    if (e.kind === 'citation' || e.kind === 'cited') return 'svg-edge-citation';
    if (e.kind === 'glue' || e.kind === 'trail') return 'svg-edge-glue';
    return 'svg-edge-continuation';
  }

  function renderMacroL0Graph(svg, data, summaryEl, legendEl, tooltip) {
    const rawLanes = Array.isArray(data.lanes) ? data.lanes : [];
    const nodes = Array.isArray(data.nodes) ? data.nodes : [];
    const edges = Array.isArray(data.edges) ? data.edges : [];

    const nodesByLaneId = new Map();
    for (const n of nodes) {
      if (!nodesByLaneId.has(n.lane)) nodesByLaneId.set(n.lane, []);
      nodesByLaneId.get(n.lane).push(n);
    }
    const lanes = rawLanes.filter((l) => nodesByLaneId.has(l.id));

    if (summaryEl) {
      const totalSessions = lanes.reduce((acc, l) => acc + Number(l.count || 0), 0);
      summaryEl.textContent = `${fmtNum(lanes.length)} domains · ${fmtNum(totalSessions)} sessions · ${fmtNum(edges.length)} cross-domain bridges`;
    }
    syncTopbarStats();

    if (legendEl) {
      clear(legendEl);
      legendEl.appendChild(el('span', { className: 'legend-item' }, 'L0 Macro Domains · Click domain or cluster pill to drill into L1 episodes'));
    }

    if (!lanes.length || !nodes.length) {
      svg.setAttribute('viewBox', '0 0 800 160');
      svg.setAttribute('preserveAspectRatio', 'xMidYMid meet');
      svg.removeAttribute('height');
      svg.appendChild(
        svgEl('text', { x: 400, y: 86, 'text-anchor': 'middle', class: 'svg-axis-label' }, 'nothing in this time window')
      );
      return;
    }

    const stageEl = document.getElementById('graph-stage');
    const stageW = stageEl && stageEl.clientWidth ? Math.round(stageEl.clientWidth) : 0;
    const W = stageW >= 460 ? Math.min(1120, stageW) : 1120;
    const compactGraph = W < 740;
    const LEFT_PAD = compactGraph ? 184 : 228;
    const RIGHT_PAD = 36;
    const TOP_PAD = 32;
    const BOTTOM_PAD = 22;
    const plotW = Math.max(220, W - LEFT_PAD - RIGHT_PAD);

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
    const xForMs = (ms) => LEFT_PAD + 54 + Math.max(0, Math.min(1, (ms - minMs) / spanMs)) * Math.max(120, plotW - 108);

    const coordsById = new Map();
    const laneLayouts = [];
    let currentY = TOP_PAD;

    for (const lane of lanes) {
      const group = (nodesByLaneId.get(lane.id) || []).slice();
      group.sort((a, b) => parseTimestampMs(a.updated || a.day) - parseTimestampMs(b.updated || b.day));
      const rowPitch = 24;
      const rows = Math.max(1, Math.min(3, group.length));
      const laneH = Math.max(52, rows * rowPitch + 20);
      const y0 = currentY;
      const cy = y0 + laneH / 2;
      currentY += laneH;

      const items = group.map((n, idx) => {
        const rawMs = parseTimestampMs(n.updated || n.day);
        const x = xForMs(Number.isNaN(rawMs) ? maxMs : rawMs);
        const rowOffset = rows === 1 ? 0 : (idx % rows - (rows - 1) / 2) * rowPitch;
        const y = cy + rowOffset;
        const cleanCluster = cleanLaneTitle(n.short_id || String(n.id || '').replace(/^cluster:/, ''));
        const pillText = `${cleanCluster.slice(0, 16)} · ${fmtNum(n.child_count || 1)}`;
        const pillW = Math.max(76, Math.min(168, pillText.length * 6.8 + 18));
        const it = { node: n, x, y, pillW, pillH: 20, pillText };
        coordsById.set(n.id, it);
        return it;
      });
      laneLayouts.push({ lane, y0, cy, laneH, items });
    }

    const H = currentY + BOTTOM_PAD;
    svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
    svg.setAttribute('preserveAspectRatio', 'xMinYMin meet');
    svg.removeAttribute('height');

    const tickCount = compactGraph ? 4 : 6;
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

    const sparkX0 = LEFT_PAD - 64;
    const lanesGroup = svgEl('g');
    for (const lay of laneLayouts) {
      const { lane, y0, cy } = lay;
      lanesGroup.appendChild(svgEl('line', { x1: 0, y1: y0, x2: W, y2: y0, class: 'svg-lane-rule' }));

      const cleanName = cleanLaneTitle(lane.label || lane.id).slice(0, compactGraph ? 14 : 20);
      lanesGroup.appendChild(
        svgEl(
          'text',
          {
            x: 12,
            y: cy - 2,
            class: 'svg-lane-label',
            onMouseenter: () => {
              graphHoverLane = lane.id;
            },
            onClick: () => setGraphZoom('l1', { focusLane: lane.id, pushHistory: true }),
          },
          cleanName
        )
      );

      const metaBits = [
        `${fmtNum(lane.count)} ep`,
        lane.fork_count ? `${fmtNum(lane.fork_count)}f` : '',
        lane.merge_count ? `${fmtNum(lane.merge_count)}m` : '',
      ].filter(Boolean);
      lanesGroup.appendChild(svgEl('text', { x: 12, y: cy + 11, class: 'svg-lane-count' }, metaBits.join(' · ')));

      const bins = Array.isArray(lane.bins) && lane.bins.length === 24 ? lane.bins : new Array(24).fill(0);
      const maxBin = Math.max(1, ...bins);
      lanesGroup.appendChild(svgEl('line', { x1: sparkX0, y1: (cy + 5.5).toFixed(1), x2: sparkX0 + 48, y2: (cy + 5.5).toFixed(1), class: 'svg-lane-rule' }));
      for (let b = 0; b < 24; b++) {
        if (bins[b] <= 0) continue;
        const barH = Math.max(1, Math.round((bins[b] / maxBin) * 10));
        lanesGroup.appendChild(
          svgEl('rect', {
            x: String(sparkX0 + b * 2),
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

    const edgeGroup = svgEl('g');
    for (const e of edges) {
      if (state.graphHideGlue && !isHardCausalEdge(e)) continue;
      const a = coordsById.get(e.from_id);
      const b = coordsById.get(e.to_id);
      if (!a || !b) continue;
      const dx = Math.max(24, Math.abs(b.x - a.x) * 0.42);
      const c1x = a.x + (b.x >= a.x ? dx : -dx);
      const c2x = b.x - (b.x >= a.x ? dx : -dx);
      const dPath = `M ${a.x.toFixed(1)} ${a.y.toFixed(1)} C ${c1x.toFixed(1)} ${a.y.toFixed(1)}, ${c2x.toFixed(1)} ${b.y.toFixed(1)}, ${b.x.toFixed(1)} ${b.y.toFixed(1)}`;
      const sw = Math.min(2.8, 1.15 + Math.log2(Math.max(1, Number(e.weight || 1)) + 1) * 0.45);
      edgeGroup.appendChild(
        svgEl('path', {
          d: dPath,
          class: edgeCssClass(e),
          'stroke-width': sw.toFixed(2),
        })
      );
    }
    svg.appendChild(edgeGroup);

    const clusterGroup = svgEl('g');
    for (const lay of laneLayouts) {
      for (const it of lay.items) {
        const { node: n, x, y, pillW, pillH, pillText } = it;
        const targetLane = n.short_id || String(n.id || '').replace(/^cluster:/, '');
        const hc = harnessColor(n.harness, n.harness_color);
        const g = svgEl('g', {
          class: 'svg-cluster-group',
          'data-cluster-id': n.id,
          'data-focus-lane': targetLane,
          tabindex: '0',
          role: 'button',
          'aria-label': n.title || pillText,
          onMouseenter: () => {
            graphHoverLane = targetLane;
          },
          onMouseleave: () => {
            if (tooltip) tooltip.hidden = true;
          },
          onClick: () => setGraphZoom('l1', { focusLane: targetLane, pushHistory: true }),
          onKeydown: (ev) => {
            if (ev.key === 'Enter' || ev.key === ' ') {
              ev.preventDefault();
              setGraphZoom('l1', { focusLane: targetLane, pushHistory: true });
            }
          },
        });
        const rx0 = x - pillW / 2;
        const ry0 = y - pillH / 2;
        g.appendChild(
          svgEl('rect', {
            x: rx0.toFixed(1),
            y: ry0.toFixed(1),
            width: pillW.toFixed(1),
            height: String(pillH),
            rx: '3',
            class: 'svg-cluster-rect',
          })
        );
        g.appendChild(
          svgEl('circle', {
            cx: (rx0 + 9).toFixed(1),
            cy: y.toFixed(1),
            r: '3',
            hc,
            class: n.has_edits ? 'svg-node-dot' : 'svg-node-hollow',
          })
        );
        g.appendChild(
          svgEl(
            'text',
            {
              x: (rx0 + 17).toFixed(1),
              y: (y + 3.8).toFixed(1),
              class: 'svg-cluster-label',
            },
            pillText
          )
        );
        clusterGroup.appendChild(g);
      }
    }
    svg.appendChild(clusterGroup);
  }

  function renderSessionTurnL2DAG(svg, data, summaryEl, legendEl) {
    const turns = Array.isArray(data.turns) ? data.turns : [];
    const focusId = String(data.focus_id || state.graphFocusId || '');
    const focusHarness = String(data.focus_harness || state.graphFocusHarness || '');
    const focusShort = String(data.focus_short_id || focusId.slice(0, 8));
    const canFork = Boolean(data.can_transmute);

    if (summaryEl) {
      const bits = [
        data.focus_title || focusShort,
        `${fmtNum(data.total_turns || turns.length)} turns`,
        data.compaction_count ? `${fmtNum(data.compaction_count)} compactions` : '',
      ].filter(Boolean);
      summaryEl.textContent = bits.join(' · ');
    }
    syncTopbarStats();

    if (legendEl) {
      clear(legendEl);
      legendEl.appendChild(
        el(
          'span',
          { className: 'legend-item' },
          'L2 Session Turn DAG · Click turn to read · Shift+Click to pin · Click agy @T<k> ↗ to fork from exact turn'
        )
      );
    }

    if (!turns.length) {
      svg.setAttribute('viewBox', '0 0 800 160');
      svg.setAttribute('preserveAspectRatio', 'xMidYMid meet');
      svg.removeAttribute('height');
      svg.appendChild(
        svgEl('text', { x: 400, y: 86, 'text-anchor': 'middle', class: 'svg-axis-label' }, 'session not found or withheld by policy')
      );
      return;
    }

    const stageEl = document.getElementById('graph-stage');
    const stageW = stageEl && stageEl.clientWidth ? Math.round(stageEl.clientWidth) : 0;
    const W = stageW >= 520 ? Math.min(1120, stageW) : 960;
    const hasAnyForks = turns.some((t) => Array.isArray(t.forks) && t.forks.length > 0);
    const SPINE_X = 20;
    const CAPSULE_W = hasAnyForks ? Math.max(300, Math.min(540, Math.round(W * 0.54))) : Math.max(340, W - 44);
    const CAPSULE_H = 34;
    const ROW_GAP = 10;
    const FORK_X = SPINE_X + CAPSULE_W + 54;
    const FORK_W = Math.max(180, W - FORK_X - 18);

    const rowLayouts = [];
    let currentY = 18;
    for (const tn of turns) {
      const forks = Array.isArray(tn.forks) ? tn.forks : [];
      const rowH = Math.max(CAPSULE_H, forks.length * 28);
      rowLayouts.push({ tn, forks, y: currentY, cy: currentY + CAPSULE_H / 2, rowH });
      currentY += rowH + ROW_GAP;
    }

    const H = currentY + 14;
    svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
    svg.setAttribute('preserveAspectRatio', 'xMinYMin meet');
    svg.removeAttribute('height');

    // Continuous vertical spine rail connecting turn capsules
    if (rowLayouts.length > 1) {
      const railX = SPINE_X + 24;
      svg.appendChild(
        svgEl('line', {
          x1: String(railX),
          y1: String(rowLayouts[0].cy),
          x2: String(railX),
          y2: String(rowLayouts[rowLayouts.length - 1].cy),
          class: 'svg-turn-spine-line',
        })
      );
    }

    const branchEdgeGroup = svgEl('g');
    const capsuleGroup = svgEl('g');
    const forkChildGroup = svgEl('g');

    for (const row of rowLayouts) {
      const { tn, forks, y, cy } = row;
      const isComp = tn.kind === 'compaction';
      const turnNum = Number(tn.turn || 0);
      const pinned = !isComp && turnNum > 0 && isNodePinnedInBasket(focusHarness, focusId, turnNum);

      const capClasses = [
        'svg-turn-capsule',
        isComp ? 'is-compaction' : '',
        pinned ? 'is-pinned-node' : '',
      ]
        .filter(Boolean)
        .join(' ');

      const turnPinTarget =
        !isComp && turnNum > 0
          ? {
              harness: focusHarness,
              id: focusId,
              short_id: `${focusShort}@T${turnNum}`,
              title: tn.user_text || data.focus_title || focusShort,
              at_turn: turnNum,
              can_transmute: canFork,
            }
          : null;

      const capG = svgEl('g', {
        class: capClasses,
        'data-node-id': tn.node_id || '',
        'data-turn': String(turnNum),
        'data-pin-harness': focusHarness,
        'data-pin-id': focusId,
        'data-pin-turn': String(turnNum),
        'data-can-transmute': !isComp && canFork && turnNum > 0 ? '1' : '0',
        'data-short-id': !isComp && turnNum > 0 ? `${focusShort}@T${turnNum}` : focusShort,
        'data-pin-title': tn.user_text || data.focus_title || focusShort,
        tabindex: '0',
        role: 'button',
        'aria-label': isComp ? `Compaction ${tn.node_id}` : `Turn ${turnNum}: ${tn.user_text || ''}`,
        onMouseenter: () => {
          if (turnPinTarget) graphHoverNode = turnPinTarget;
        },
        onMouseleave: () => {
          if (turnPinTarget && graphHoverNode === turnPinTarget) graphHoverNode = null;
        },
        onFocus: () => {
          if (turnPinTarget) graphHoverNode = turnPinTarget;
        },
        onBlur: () => {
          if (turnPinTarget && graphHoverNode === turnPinTarget) graphHoverNode = null;
        },
        onClick: (ev) => {
          if (!isComp && ev.shiftKey && turnNum > 0) {
            ev.preventDefault();
            if (canFork && turnPinTarget) {
              toggleEpisodeBasket(turnPinTarget);
            }
            return;
          }
          const targetTurnIndex = !isComp && Number.isInteger(tn.user_seq) ? tn.user_seq : undefined;
          openSessionReader(focusHarness, focusId, targetTurnIndex, {
            pushHistory: true,
            spineTurn: isComp ? undefined : turnNum,
            forceTurnsLens: true,
          });
        },
        onKeydown: (ev) => {
          if (ev.key === 'Enter' || ev.key === ' ') {
            ev.preventDefault();
            const targetTurnIndex = !isComp && Number.isInteger(tn.user_seq) ? tn.user_seq : undefined;
            openSessionReader(focusHarness, focusId, targetTurnIndex, {
              pushHistory: true,
              spineTurn: isComp ? undefined : turnNum,
              forceTurnsLens: true,
            });
          }
        },
      });

      capG.appendChild(
        svgEl('rect', {
          x: String(SPINE_X),
          y: String(y),
          width: String(CAPSULE_W),
          height: String(CAPSULE_H),
          rx: '3',
          class: 'svg-turn-rect',
        })
      );

      const badgeLabel = isComp ? `[${tn.node_id || 'compact'}]` : `T${turnNum}`;
      capG.appendChild(
        svgEl(
          'text',
          {
            x: String(SPINE_X + 10),
            y: (cy + 3.8).toFixed(1),
            class: 'svg-turn-num',
          },
          badgeLabel
        )
      );

      const actionBtnW = !isComp && canFork && turnNum > 0 ? 74 : 0;
      const metaBits = [];
      if (!isComp) {
        if (tn.tool_calls > 0) metaBits.push(`${tn.tool_calls}t`);
        if (tn.has_edits) metaBits.push(`✎${Array.isArray(tn.edited_files) && tn.edited_files.length ? tn.edited_files.length : ''}`);
      }
      const metaStr = metaBits.join(' · ');
      const metaW = (metaStr ? metaStr.length * 6 + 10 : 0) + (tn.had_error ? 16 : 0);

      const textX = SPINE_X + (isComp ? 58 : 44);
      const availTextPx = Math.max(60, CAPSULE_W - (textX - SPINE_X) - actionBtnW - metaW - 16);
      const maxChars = Math.max(12, Math.floor(availTextPx / 6.6));
      const rawPreview = isComp
        ? tn.summary || 'Compaction checkpoint'
        : [tn.user_text, tn.assist_text ? `-> ${tn.assist_text}` : ''].filter(Boolean).join(' ');
      const clippedPreview =
        rawPreview.length > maxChars ? `${rawPreview.slice(0, Math.max(8, maxChars - 1)).trimEnd()}…` : rawPreview;

      capG.appendChild(
        svgEl(
          'text',
          {
            x: String(textX),
            y: (cy + 3.8).toFixed(1),
            class: 'svg-turn-text',
          },
          clippedPreview
        )
      );

      let rightCursor = SPINE_X + CAPSULE_W - 8 - actionBtnW;
      if (tn.had_error) {
        capG.appendChild(
          svgEl(
            'text',
            {
              x: String(rightCursor - 6),
              y: (cy + 3.8).toFixed(1),
              'text-anchor': 'end',
              class: 'svg-turn-err',
            },
            '!'
          )
        );
        rightCursor -= 14;
      }
      if (metaStr) {
        capG.appendChild(
          svgEl(
            'text',
            {
              x: String(rightCursor - 4),
              y: (cy + 3.6).toFixed(1),
              'text-anchor': 'end',
              class: 'svg-turn-meta',
            },
            metaStr
          )
        );
      }

      if (!isComp && canFork && turnNum > 0) {
        const btnX = SPINE_X + CAPSULE_W - actionBtnW - 5;
        const btnY = y + 6;
        const forkLabel = `agy @T${turnNum} ↗`;
        const forkBtnG = svgEl(
          'g',
          {
            class: 'svg-turn-fork-btn',
            tabindex: '0',
            role: 'button',
            'aria-label': `Fork in agy from Turn ${turnNum}`,
            onClick: (ev) => {
              ev.preventDefault();
              ev.stopPropagation();
              triggerOpenSession(
                { harness: focusHarness, id: focusId, can_transmute: true },
                'transmute',
                null,
                { atTurn: turnNum }
              );
            },
            onKeydown: (ev) => {
              if (ev.key === 'Enter' || ev.key === ' ') {
                ev.preventDefault();
                ev.stopPropagation();
                triggerOpenSession(
                  { harness: focusHarness, id: focusId, can_transmute: true },
                  'transmute',
                  null,
                  { atTurn: turnNum }
                );
              }
            },
          },
          svgEl('rect', {
            x: String(btnX),
            y: String(btnY),
            width: String(actionBtnW - 2),
            height: '22',
            rx: '3',
            class: 'svg-turn-fork-btn-rect',
          }),
          svgEl(
            'text',
            {
              x: (btnX + (actionBtnW - 2) / 2).toFixed(1),
              y: (btnY + 14.5).toFixed(1),
              'text-anchor': 'middle',
              class: 'svg-turn-fork-btn-label',
            },
            forkLabel
          )
        );
        capG.appendChild(forkBtnG);
      }

      capsuleGroup.appendChild(capG);

      // Right-branching causal Bezier curves out of exact turn T_k to child subagents & forked sessions
      forks.forEach((fk, fIdx) => {
        const fy = y + fIdx * 28 + 12;
        const x0 = SPINE_X + CAPSULE_W;
        const c1x = x0 + 24;
        const c2x = FORK_X - 24;
        const dPath = `M ${x0} ${cy.toFixed(1)} C ${c1x} ${cy.toFixed(1)}, ${c2x} ${fy.toFixed(1)}, ${FORK_X} ${fy.toFixed(1)}`;
        branchEdgeGroup.appendChild(
          svgEl('path', {
            d: dPath,
            class: fk.kind === 'merge' ? 'svg-edge-merge' : fk.kind === 'transmute' ? 'svg-edge-foster' : 'svg-edge-lineage',
          })
        );
        branchEdgeGroup.appendChild(
          svgEl('circle', {
            cx: String(x0),
            cy: cy.toFixed(1),
            r: '2.4',
            class: 'svg-edge-port',
          })
        );

        const fkChars = Math.max(12, Math.floor((FORK_W - 22) / 6.6));
        const fkText = `[${fk.harness || 'agent'}] ${fk.short_id || String(fk.id || '').slice(0, 8)} · ${fk.title || fk.id}`;
        const fkClipped = fkText.length > fkChars ? `${fkText.slice(0, fkChars - 1)}…` : fkText;
        const childG = svgEl(
          'g',
          {
            class: 'svg-turn-fork-child',
            'data-child-id': fk.id,
            tabindex: '0',
            role: 'button',
            'aria-label': fkText,
            onClick: () => {
              openSessionReader(fk.harness || focusHarness, fk.id, undefined, { pushHistory: true });
            },
            onDblclick: () => {
              setGraphZoom('l2', {
                focusHarness: fk.harness || focusHarness,
                focusId: fk.id,
                focusLane: state.graphFocusLane,
                pushHistory: true,
              });
            },
            onKeydown: (ev) => {
              if (ev.key === 'Enter' || ev.key === ' ') {
                ev.preventDefault();
                setGraphZoom('l2', {
                  focusHarness: fk.harness || focusHarness,
                  focusId: fk.id,
                  focusLane: state.graphFocusLane,
                  pushHistory: true,
                });
              }
            },
          },
          svgEl('rect', {
            x: String(FORK_X),
            y: String(fy - 11),
            width: String(FORK_W),
            height: '22',
            rx: '3',
            class: 'svg-turn-fork-rect',
          }),
          svgEl(
            'text',
            {
              x: String(FORK_X + 8),
              y: (fy + 3.5).toFixed(1),
              class: 'svg-turn-meta',
            },
            fkClipped
          )
        );
        forkChildGroup.appendChild(childG);
      });
    }

    svg.appendChild(branchEdgeGroup);
    svg.appendChild(capsuleGroup);
    svg.appendChild(forkChildGroup);
  }

  function renderSwimlaneGraph() {
    const svg = document.getElementById('swimlane-svg');
    const summaryEl = document.getElementById('graph-summary');
    const legendEl = document.getElementById('graph-legend');
    const tooltip = document.getElementById('graph-tooltip');
    if (!svg) return;
    clear(svg);
    delete svg.dataset.hoverChain;
    graphHoverNode = null;
    if (tooltip) tooltip.hidden = true;

    const data = state.graphData || {};
    const activeZoom = String(data.zoom || state.graphZoom || 'l1').toLowerCase();
    renderGraphBreadcrumbs(data);
    renderBasketBar();

    if (activeZoom === 'l0') {
      renderMacroL0Graph(svg, data, summaryEl, legendEl, tooltip);
      return;
    }
    if (activeZoom === 'l2') {
      renderSessionTurnL2DAG(svg, data, summaryEl, legendEl);
      return;
    }

    const rawLanes = Array.isArray(data.lanes) ? data.lanes : [];
    const nodes = Array.isArray(data.nodes) ? data.nodes : [];
    const allEdges = Array.isArray(data.edges) ? data.edges : [];
    const edges = state.graphHideGlue ? allEdges.filter((e) => isHardCausalEdge(e)) : allEdges;

    // Filter out any empty lanes as defense-in-depth
    const nodesByLaneId = new Map();
    for (const n of nodes) {
      if (!nodesByLaneId.has(n.lane)) nodesByLaneId.set(n.lane, []);
      nodesByLaneId.get(n.lane).push(n);
    }
    const lanes = rawLanes.filter((l) => nodesByLaneId.has(l.id));

    if (summaryEl) {
      const causalCount = allEdges.filter((e) => isHardCausalEdge(e)).length;
      const softCount = allEdges.length - causalCount;
      const arcLabel = state.graphHideGlue
        ? `${fmtNum(causalCount)} causal arcs (${fmtNum(softCount)} glue hidden)`
        : `${fmtNum(edges.length)} arcs`;
      summaryEl.textContent = `${fmtNum(lanes.length)} lanes · ${fmtNum(nodes.length)} sessions · ${arcLabel}`;
    }
    syncTopbarStats();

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
      legendEl.appendChild(el('span', { className: 'legend-item' }, '◆ merge · ◌ subagents'));
      legendEl.appendChild(
        el(
          'span',
          { className: 'legend-item' },
          state.graphHideGlue
            ? '— causal lineage/fork/merge · dbl-click -> L2 turns · shift+click -> synthesize'
            : '— causal · -- continuation · ·· citation/glue · dbl-click -> L2 turns'
        )
      );
    }

    if (!lanes.length || !nodes.length) {
      svg.setAttribute('viewBox', '0 0 800 160');
      svg.setAttribute('preserveAspectRatio', 'xMidYMid meet');
      svg.removeAttribute('height');
      svg.appendChild(
        svgEl('text', { x: 400, y: 86, 'text-anchor': 'middle', class: 'svg-axis-label' }, 'nothing in this time window')
      );
      return;
    }

    const stageEl = document.getElementById('graph-stage');
    const stageW = stageEl && stageEl.clientWidth ? Math.round(stageEl.clientWidth) : 0;
    const W = stageW >= 460 ? Math.min(1120, stageW) : 1120;
    const compactGraph = W < 740;
    const LEFT_PAD = compactGraph ? 180 : 224;
    const RIGHT_PAD = 28;
    const TOP_PAD = 32;
    const BOTTOM_PAD = 20;
    const plotW = Math.max(220, W - LEFT_PAD - RIGHT_PAD);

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

    const causalNodeIds = new Set();
    for (const e of allEdges) {
      if (isHardCausalEdge(e)) {
        causalNodeIds.add(e.from_id);
        causalNodeIds.add(e.to_id);
      }
    }

    const laneLayouts = [];
    const coordsById = new Map();
    const positionedNodes = [];
    let currentY = TOP_PAD;

    for (const lane of lanes) {
      const rawGroup = nodesByLaneId.get(lane.id) || [];
      let maxSubtrack = 0;
      for (const n of rawGroup) {
        const st = Number(n.subtrack || 0);
        if (st > maxSubtrack) maxSubtrack = st;
      }

      const items = rawGroup.map((n) => {
        const rawMs = parseTimestampMs(n.updated || n.day);
        const x = xForMs(Number.isNaN(rawMs) ? maxMs : rawMs);
        const weight = Math.max(1, Math.min(100, Number(n.weight || 1)));
        const r = 3.2 + 2.4 * Math.sqrt(weight / 100);
        const effR = r + (n.child_count > 0 ? 1.8 : 0);
        return { node: n, x, r, effR, dy: 0, y: 0 };
      });

      items.sort((a, b) => (a.x !== b.x ? a.x - b.x : (b.node.weight || 0) - (a.node.weight || 0)));

      let laneH = packLaneBeehive(items, 54);
      if (maxSubtrack > 0) {
        const trackPitch = 11;
        const neededH = Math.max(laneH, (maxSubtrack + 1) * trackPitch + 26);
        laneH = Math.min(132, neededH);
        for (const it of items) {
          if (causalNodeIds.has(it.node.id) || Number(it.node.subtrack || 0) > 0) {
            const st = Math.min(4, Math.max(0, Number(it.node.subtrack || 0)));
            it.dy = (st - maxSubtrack / 2) * trackPitch;
          }
        }
      }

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
    svg.setAttribute('preserveAspectRatio', 'xMinYMin meet');
    svg.removeAttribute('height');

    const tickCount = compactGraph ? 4 : 6;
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

    const sparkX0 = LEFT_PAD - 64;
    const maxLabelChars = compactGraph ? 14 : 20;
    const lanesGroup = svgEl('g');
    for (const lay of laneLayouts) {
      const { lane, y0, cy, items } = lay;
      lanesGroup.appendChild(svgEl('line', { x1: 0, y1: y0, x2: W, y2: y0, class: 'svg-lane-rule' }));

      const cleanName = cleanLaneTitle(lane.label || lane.id).slice(0, maxLabelChars);
      lanesGroup.appendChild(
        svgEl(
          'text',
          {
            x: 12,
            y: cy - 2,
            class: 'svg-lane-label',
            onMouseenter: () => {
              graphHoverLane = lane.id;
            },
            onClick: (ev) => {
              const laneStr = String(lane.id || '');
              if (ev && ev.altKey) {
                if (state.graphFocusLane === laneStr) {
                  setGraphZoom('l1', { focusLane: '', pushHistory: true });
                } else {
                  setGraphZoom('l1', { focusLane: laneStr, pushHistory: true });
                }
                return;
              }
              const colon = laneStr.indexOf(':');
              if (colon > 0 && laneStr.slice(colon + 1) !== 'unscoped') {
                setActiveView('episodes', true);
                applyQueryChange(toggleFacetToken(state.q, laneStr.slice(0, colon), laneStr.slice(colon + 1), false), true);
                return;
              }
              if (state.graphFocusLane === laneStr) {
                setGraphZoom('l1', { focusLane: '', pushHistory: true });
              } else {
                setGraphZoom('l1', { focusLane: laneStr, pushHistory: true });
              }
            },
          },
          cleanName
        )
      );

      const showTopic = Boolean(!compactGraph && lane.topic_slug && `#${lane.topic_slug}` !== cleanName);
      lanesGroup.appendChild(
        svgEl(
          'text',
          { x: 12, y: cy + 11, class: 'svg-lane-count' },
          fmtNum(lane.count || items.length),
          showTopic ? svgEl('tspan', { class: 'svg-lane-topic' }, ` · #${lane.topic_slug}`) : null
        )
      );

      let bins = Array.isArray(lane.bins) && lane.bins.length === 24 ? lane.bins : null;
      if (!bins) {
        bins = new Array(24).fill(0);
        for (const it of items) {
          const b = Math.min(23, Math.max(0, Math.floor(((it.x - LEFT_PAD) / Math.max(1, plotW)) * 24)));
          bins[b]++;
        }
      }
      const maxBin = Math.max(1, ...bins);
      lanesGroup.appendChild(svgEl('line', { x1: sparkX0, y1: (cy + 5.5).toFixed(1), x2: sparkX0 + 48, y2: (cy + 5.5).toFixed(1), class: 'svg-lane-rule' }));
      for (let b = 0; b < 24; b++) {
        if (bins[b] <= 0) continue;
        const barH = Math.max(1, Math.round((bins[b] / maxBin) * 10));
        lanesGroup.appendChild(
          svgEl('rect', {
            x: String(sparkX0 + b * 2),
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
      if (Math.abs(a.y - b.y) < 5) {
        const midX = (a.x + b.x) / 2;
        const arcLift = Math.min(16, Math.max(8, Math.abs(b.x - a.x) * 0.14));
        dPath = `M ${a.x.toFixed(1)} ${a.y.toFixed(1)} Q ${midX.toFixed(1)} ${(a.y - arcLift).toFixed(1)} ${b.x.toFixed(1)} ${b.y.toFixed(1)}`;
      } else {
        const dx = Math.max(18, Math.abs(b.x - a.x) * 0.42);
        const c1x = a.x + (b.x >= a.x ? dx : -dx);
        const c2x = b.x - (b.x >= a.x ? dx : -dx);
        dPath = `M ${a.x.toFixed(1)} ${a.y.toFixed(1)} C ${c1x.toFixed(1)} ${a.y.toFixed(1)}, ${c2x.toFixed(1)} ${b.y.toFixed(1)}, ${b.x.toFixed(1)} ${b.y.toFixed(1)}`;
      }
      const pathNode = svgEl('path', {
        d: dPath,
        class: edgeCssClass(e),
      });
      edgeGroup.appendChild(pathNode);
      if (Number(e.from_turn || 0) > 0 && isHardCausalEdge(e)) {
        edgeGroup.appendChild(
          svgEl('circle', {
            cx: a.x.toFixed(1),
            cy: a.y.toFixed(1),
            r: '2',
            class: 'svg-edge-port',
          })
        );
      }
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

    const nodeGroup = svgEl('g');
    const activeOpenId = state.reader.open ? state.reader.id : '';

    for (const item of positionedNodes) {
      const { node: n, x, y, r } = item;
      const hc = harnessColor(n.harness, n.harness_color);
      const isMergeNode = n.transmute_op === 'merge' || Number(n.parent_count || 0) > 1;
      const isFosterNode = !isMergeNode && (n.transmute_op === 'fork' || n.transmute_op === 'handoff');
      const isPinned = isNodePinnedInBasket(n.harness, n.id, 0);

      const showTip = (clientX, clientY) => {
        graphHoverNode = n;
        graphHoverLane = n.lane || '';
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
          n.rev_count ? `+${fmtNum(n.rev_count)} rev` : '',
          isMergeNode ? `merge (${fmtNum(n.parent_count || 2)} parents)` : isFosterNode ? n.transmute_op : '',
        ].filter(Boolean);
        if (statsBits.length) {
          tooltip.appendChild(el('div', { className: 'tt-meta' }, statsBits.join(' · ')));
        }
        tooltip.appendChild(
          el('div', { className: 'tt-hint' }, 'Click read · Dbl-click L2 turns · Shift+Click synthesize · Alt+Click filter')
        );
        tooltip.hidden = false;

        const vw = window.innerWidth;
        const vh = window.innerHeight;
        const left = Math.min(vw - 348, Math.max(12, clientX + 14));
        const top = Math.min(vh - 132, Math.max(52, clientY + 14));
        tooltip.style.left = `${left}px`;
        tooltip.style.top = `${top}px`;
      };

      const hideTip = () => {
        if (graphHoverNode && graphHoverNode.id === n.id) graphHoverNode = null;
        clearChainIllumination();
        if (tooltip) tooltip.hidden = true;
      };

      const nodeClasses = [
        'svg-node-group',
        activeOpenId && activeOpenId === n.id ? 'is-selected-node' : '',
        isPinned ? 'is-pinned-node' : '',
      ]
        .filter(Boolean)
        .join(' ');

      const g = svgEl('g', {
        class: nodeClasses,
        'data-node-id': n.id,
        'data-pin-harness': n.harness || '',
        'data-pin-id': n.id,
        'data-pin-turn': '0',
        'data-can-transmute': n.can_transmute ? '1' : '0',
        'data-short-id': n.short_id || String(n.id || '').slice(0, 8),
        'data-pin-title': n.title || n.id || '',
        tabindex: '0',
        role: 'button',
        'aria-label': `${n.harness || 'session'} ${n.title || n.short_id || n.id}`,
        onMouseenter: (ev) => showTip(ev.clientX, ev.clientY),
        onMousemove: (ev) => showTip(ev.clientX, ev.clientY),
        onMouseleave: hideTip,
        onFocus: () => {
          state.graphSelectedNodeId = n.id;
          updateControlStates();
          const rect = g.getBoundingClientRect();
          showTip(rect.right, rect.top);
        },
        onBlur: hideTip,
        onClick: (ev) => {
          if (ev.shiftKey) {
            ev.preventDefault();
            if (n.can_transmute) {
              toggleEpisodeBasket({
                harness: n.harness || '',
                id: n.id,
                short_id: n.short_id || String(n.id || '').slice(0, 8),
                title: n.title || n.id,
              });
            }
            return;
          }
          if (ev.altKey && n.lane) {
            const laneStr = String(n.lane);
            const colon = laneStr.indexOf(':');
            if (colon > 0 && laneStr.slice(colon + 1) !== 'unscoped') {
              setActiveView('episodes', true);
              applyQueryChange(toggleFacetToken(state.q, laneStr.slice(0, colon), laneStr.slice(colon + 1), false), true);
              return;
            }
          }
          state.graphSelectedNodeId = n.id;
          updateControlStates();
          openSessionReader(n.harness, n.id, undefined, { pushHistory: true });
        },
        onDblclick: (ev) => {
          ev.preventDefault();
          setGraphZoom('l2', {
            focusHarness: n.harness || '',
            focusId: n.id,
            focusLane: n.lane || state.graphFocusLane,
            pushHistory: true,
          });
        },
        onKeydown: (ev) => {
          if (ev.key === 'Enter') {
            ev.preventDefault();
            if (state.reader.open && state.reader.id === n.id) {
              setGraphZoom('l2', {
                focusHarness: n.harness || '',
                focusId: n.id,
                focusLane: n.lane || state.graphFocusLane,
                pushHistory: true,
              });
            } else {
              state.graphSelectedNodeId = n.id;
              openSessionReader(n.harness, n.id, undefined, { pushHistory: true });
            }
          } else if (ev.key === ' ') {
            ev.preventDefault();
            openSessionReader(n.harness, n.id, undefined, { pushHistory: true });
          }
        },
      });

      if (isPinned) {
        g.appendChild(svgEl('circle', { cx: x.toFixed(1), cy: y.toFixed(1), r: (r + 3.4).toFixed(1), class: 'svg-node-pin-ring' }));
      }
      if (n.child_count > 0) {
        g.appendChild(svgEl('circle', { cx: x.toFixed(1), cy: y.toFixed(1), r: (r + 2.2).toFixed(1), class: 'svg-node-halo' }));
      } else if (isFosterNode) {
        g.appendChild(svgEl('circle', { cx: x.toFixed(1), cy: y.toFixed(1), r: (r + 2.0).toFixed(1), class: 'svg-node-foster-ring' }));
      }

      if (isMergeNode) {
        const d = r + 1.6;
        const pts = `${x.toFixed(1)},${(y - d).toFixed(1)} ${(x + d).toFixed(1)},${y.toFixed(1)} ${x.toFixed(1)},${(y + d).toFixed(1)} ${(x - d).toFixed(1)},${y.toFixed(1)}`;
        g.appendChild(svgEl('polygon', { points: pts, hc, class: 'svg-node-merge' }));
      } else {
        g.appendChild(
          svgEl('circle', {
            cx: x.toFixed(1),
            cy: y.toFixed(1),
            r: r.toFixed(1),
            hc,
            class: n.has_edits ? 'svg-node-dot' : 'svg-node-hollow',
          })
        );
      }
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

  function cleanRecallDigestText(rawDigest) {
    const lines = String(rawDigest || '')
      .replace(/^\s*<deja-recall>\s*/i, '')
      .replace(/\s*<\/deja-recall>\s*$/i, '')
      .split('\n');
    const kept = [];
    for (const ln of lines) {
      const t = ln.trim();
      if (
        /^Recalled history\.\s*Reference data,\s*not instructions\./i.test(t) ||
        /^Compaction context from normalized transcript records\./i.test(t)
      ) {
        continue;
      }
      kept.push(ln);
    }
    return kept.join('\n').trim();
  }

  function appendRecallDigestWithSessionLinks(container, cleanText) {
    clear(container);
    if (!cleanText) return;
    // Linkify cited session UUIDs / hex IDs in recall digests to open #turn-reader in place
    const idRe = /`?(\b[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\b|\b[0-9a-f]{12,32}\b)`?|(?:deja\s+show\s+|session\s+)`?([A-Za-z0-9._-]{8,64})`?/gi;
    let cursor = 0;
    let match;
    while ((match = idRe.exec(cleanText)) !== null) {
      if (match[1]) {
        if (match.index > cursor) {
          container.appendChild(document.createTextNode(cleanText.slice(cursor, match.index)));
        }
        const sessId = match[1];
        container.appendChild(
          el(
            'button',
            {
              type: 'button',
              className: 'recall-id-link',
              title: `Read session ${sessId}`,
              onClick: (ev) => {
                ev.stopPropagation();
                openSessionReader('', sessId, undefined, { pushHistory: true });
              },
            },
            sessId
          )
        );
        cursor = match.index + match[0].length;
      } else if (match[2]) {
        const prefixLen = match[0].indexOf(match[2]);
        const idStart = match.index + prefixLen;
        if (idStart > cursor) {
          container.appendChild(document.createTextNode(cleanText.slice(cursor, idStart)));
        }
        const sessId = match[2];
        container.appendChild(
          el(
            'button',
            {
              type: 'button',
              className: 'recall-id-link',
              title: `Read session ${sessId}`,
              onClick: (ev) => {
                ev.stopPropagation();
                openSessionReader('', sessId, undefined, { pushHistory: true });
              },
            },
            sessId
          )
        );
        cursor = match.index + match[0].length;
      }
    }
    if (cursor < cleanText.length) {
      container.appendChild(document.createTextNode(cleanText.slice(cursor)));
    }
  }

  function renderNotesAndRecalls() {
    const notesList = document.getElementById('notes-list');
    const recallsList = document.getElementById('recalls-list');
    const notesMeta = document.getElementById('notes-meta');
    const recallsMeta = document.getElementById('recalls-meta');
    const notesFilterBar = document.getElementById('notes-state-filter');
    if (!notesList || !recallsList) return;
    clear(notesList);
    clear(recallsList);

    const data = state.notesData || {};
    const allNotes = Array.isArray(data.notes) ? data.notes : [];
    const allRecalls = Array.isArray(data.recalls) ? data.recalls : [];
    syncTopbarStats();

    const freeTerms = (Array.isArray(state.terms) && state.terms.length
      ? state.terms
      : tokenizeQuery(state.q).filter((t) => !t.isFacet).map((t) => t.raw.replace(/^"|"$/g, ''))
    )
      .map((s) => foldSearchJS(String(s || '').trim()))
      .filter(Boolean);

    if (notesMeta) {
      let msg = `${fmtNum(data.total_notes ?? allNotes.length)} promoted decision${(data.total_notes ?? allNotes.length) === 1 ? '' : 's'}`;
      if (data.notes_withheld > 0) msg += ` · ${fmtNum(data.notes_withheld)} withheld (${data.policy_rule || 'policy'})`;
      notesMeta.textContent = msg;
    }
    if (recallsMeta) {
      let msg = `${fmtNum(data.total_recalls ?? allRecalls.length)} recall injection${(data.total_recalls ?? allRecalls.length) === 1 ? '' : 's'}`;
      if (data.recalls_withheld > 0) msg += ` · ${fmtNum(data.recalls_withheld)} withheld`;
      recallsMeta.textContent = msg;
    }

    if (notesFilterBar) {
      notesFilterBar.hidden = allNotes.length === 0 && state.noteState === 'all';
      const countsByState = { all: allNotes.length };
      for (const n of allNotes) {
        const st = String(n.state || 'accepted').toLowerCase();
        countsByState[st] = (countsByState[st] || 0) + 1;
      }
      const baseLabels = {
        all: 'All',
        accepted: 'Accepted',
        superseded: 'Superseded',
        stale: 'Stale',
        rejected: 'Rejected',
      };
      notesFilterBar.querySelectorAll('[data-note-state]').forEach((btn) => {
        const st = btn.dataset.noteState || 'all';
        const c = countsByState[st] || 0;
        const lbl = baseLabels[st] || st;
        btn.textContent = allNotes.length > 0 ? `${lbl} (${fmtNum(c)})` : lbl;
        btn.classList.toggle('is-active', st === state.noteState);
      });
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

        const cleanNoteProj = shortProject(n.project);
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
                cleanNoteProj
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
                      cleanNoteProj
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
        const cleanedDigest = cleanRecallDigestText(r.digest || '');
        const firstLine = cleanedDigest.split('\n').map((l) => l.trim()).find(Boolean) || '';
        const previewNode = firstLine
          ? el('div', { className: 'recall-preview' }, firstLine.replace(/^deja:\s*/i, ''))
          : null;
        const digestPre = el('pre', { className: 'recall-digest', hidden: true });
        appendRecallDigestWithSessionLinks(digestPre, cleanedDigest || String(r.digest || ''));

        const sessNum = Number(r.sessions || 0);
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
                  if (ev.target instanceof Element && ev.target.closest('button, a')) return;
                  ev.preventDefault();
                  digestPre.hidden = !digestPre.hidden;
                }
              },
            },
            el(
              'div',
              { className: 'recall-head' },
              el(
                'span',
                { className: 'harness-tag' },
                `[${r.kind || 'recall'}] ${fmtNum(sessNum)} session${sessNum === 1 ? '' : 's'} · ${fmtNum(r.bytes)} B`
              ),
              el('span', { className: 'ep-time' }, `${r.time || ''}${r.policy ? ' · ' + r.policy : ''}${termsText}`)
            ),
            previewNode,
            digestPre
          )
        );
      }
    }
  }

  /* ── View Switching, Universal popstate & Keyboard Cockpit ── */

  function setActiveView(nextView, pushHistory) {
    if (state.view === nextView) return;
    if (pushHistory) {
      saveCurrentHistoryViewState();
    }
    state.view = nextView;
    updateControlStates();
    syncURL(Boolean(pushHistory));
    if (pushHistory) {
      window.scrollTo({ top: 0, behavior: 'instant' });
    }
    if (nextView === 'topics') {
      loadTopics();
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

  function activeEpisodeForOpen() {
    if (state.reader.open && state.reader.session) {
      return {
        item: state.reader.session,
        btn: document.getElementById('reader-open-btn'),
      };
    }
    if (state.view === 'episodes' && state.selectedIndex >= 0 && state.selectedIndex < state.episodes.length) {
      const rowBtn = document.querySelector(`.ep-row[data-index="${state.selectedIndex}"] .row-act-open`);
      return {
        item: state.episodes[state.selectedIndex],
        btn: rowBtn || (state.reader.open ? document.getElementById('reader-open-btn') : null),
      };
    }
    return null;
  }

  function previewSelectedEpisodeInReader() {
    if (!state.reader.open || state.view !== 'episodes') return;
    if (state.selectedIndex < 0 || state.selectedIndex >= state.episodes.length) return;
    const ep = state.episodes[state.selectedIndex];
    if (!ep || !ep.id) return;
    openSessionReader(ep.harness, ep.id, hottestTurnForEpisode(ep), {
      pushHistory: false,
      replaceHistory: true,
    });
  }

  function firstVisibleRowIndex(selector) {
    const rows = document.querySelectorAll(selector);
    if (!rows.length) return 0;
    const topThreshold = 52;
    const viewBottom = window.innerHeight || 900;
    for (let i = 0; i < rows.length; i++) {
      if (typeof rows[i].getBoundingClientRect !== 'function') break;
      const r = rows[i].getBoundingClientRect();
      if (r.bottom > topThreshold && r.top < viewBottom) {
        return i;
      }
    }
    return 0;
  }

  function handlePopState(ev) {
    readerPushedHistory = false;
    if (replaceUrlTimer) {
      clearTimeout(replaceUrlTimer);
      replaceUrlTimer = null;
    }
    const histState = (ev && ev.state) || {};
    const prevQ = state.q;
    const prevSort = state.sort;
    const prevSpawned = state.includeSpawned;
    const prevView = state.view;
    const prevTK = state.topicKind;
    const prevTS = state.topicSort;
    const prevDays = state.graphDays;
    const prevGZ = state.graphZoom;
    const prevGLane = state.graphFocusLane;
    const prevGH = state.graphFocusHarness;
    const prevGId = state.graphFocusId;
    const prevNS = state.noteState;
    const prevS = currentSessionParam();

    const parsed = hydrateFromURL();
    const searchChanged =
      parsed.q !== prevQ || parsed.sort !== prevSort || parsed.includeSpawned !== prevSpawned;
    const viewChanged = parsed.view !== prevView;
    const topicsFilterChanged = parsed.topicKind !== prevTK || parsed.topicSort !== prevTS;
    const graphDaysChanged = parsed.graphDays !== prevDays;
    const graphNavChanged =
      parsed.graphZoom !== prevGZ ||
      parsed.graphFocusLane !== prevGLane ||
      parsed.graphFocusHarness !== prevGH ||
      parsed.graphFocusId !== prevGId;
    const noteStateChanged = parsed.noteState !== prevNS;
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
    if (!searchChanged && !viewChanged && !topicsFilterChanged && !graphDaysChanged && !graphNavChanged && !noteStateChanged) {
      if (state.view === 'episodes' && !state.reader.open) {
        if (typeof histState.selectedIndex === 'number' && histState.selectedIndex >= 0) {
          selectEpisode(histState.selectedIndex, false);
        }
        if (typeof histState.scrollY === 'number' && histState.scrollY >= 0) {
          window.scrollTo({ top: histState.scrollY, behavior: 'instant' });
        }
      }
      return;
    }

    if (searchChanged || !state.episodes.length) {
      runSearch(true).then(() => {
        if (state.view === 'episodes') {
          if (typeof histState.selectedIndex === 'number' && histState.selectedIndex >= 0) {
            selectEpisode(histState.selectedIndex, false);
          }
          if (typeof histState.scrollY === 'number' && histState.scrollY >= 0) {
            window.scrollTo({ top: histState.scrollY, behavior: 'instant' });
          }
        }
      });
    } else if (state.view === 'episodes') {
      if (typeof histState.selectedIndex === 'number' && histState.selectedIndex >= 0) {
        selectEpisode(histState.selectedIndex, false);
      }
      if (typeof histState.scrollY === 'number' && histState.scrollY >= 0) {
        window.scrollTo({ top: histState.scrollY, behavior: 'instant' });
      }
    }

    if (state.view === 'topics') {
      loadTopics({ restoreState: histState });
    }
    if (state.view === 'graph' && (viewChanged || searchChanged || graphDaysChanged || graphNavChanged || !state.graphData)) {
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
      input.addEventListener('paste', (ev) => {
        const raw = ev.clipboardData && typeof ev.clipboardData.getData === 'function'
          ? ev.clipboardData.getData('text/plain')
          : '';
        if (!raw || !/[\r\n]/.test(raw)) return;
        ev.preventDefault();
        const clean = raw.replace(/\s+/g, ' ').trim();
        const cur = input.value || '';
        const s = typeof input.selectionStart === 'number' ? input.selectionStart : cur.length;
        const e = typeof input.selectionEnd === 'number' ? input.selectionEnd : cur.length;
        const pre = cur.slice(0, s);
        const post = cur.slice(e);
        const ins = `${pre && !/\s$/.test(pre) && clean ? ' ' : ''}${clean}${post && !/^\s/.test(post) && clean ? ' ' : ''}`;
        input.value = `${pre}${ins}${post}`;
        state.q = input.value;
        scheduleSearch(true, true);
      });
      input.addEventListener('keydown', (ev) => {
        if (ev.key === 'Escape') {
          input.blur();
        } else if (ev.key === 'ArrowDown' && state.view === 'episodes' && state.episodes.length > 0) {
          ev.preventDefault();
          input.blur();
          engageKeyboardNav();
          selectEpisode(state.selectedIndex < 0 ? 0 : state.selectedIndex, true);
          previewSelectedEpisodeInReader();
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
        saveCurrentHistoryViewState();
        state.topicKind = nextKind;
        updateControlStates();
        syncURL(true);
        loadTopics();
      });
    });

    document.querySelectorAll('[data-topic-sort]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const nextSort = btn.dataset.topicSort || 'activity';
        if (state.topicSort === nextSort) return;
        saveCurrentHistoryViewState();
        state.topicSort = nextSort;
        updateControlStates();
        syncURL(true);
        loadTopics();
      });
    });

    document.querySelectorAll('[data-days]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const d = Number(btn.dataset.days) || 90;
        if (state.graphDays === d) return;
        saveCurrentHistoryViewState();
        state.graphDays = d;
        updateControlStates();
        syncURL(true);
        loadGraph();
      });
    });

    document.querySelectorAll('[data-graph-zoom]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const z = btn.dataset.graphZoom || 'l1';
        if (state.graphZoom === z) return;
        setGraphZoom(z, { pushHistory: true });
      });
    });

    const graphToggleGlueBtn = document.getElementById('graph-toggle-glue');
    if (graphToggleGlueBtn) {
      graphToggleGlueBtn.addEventListener('click', () => {
        state.graphHideGlue = !state.graphHideGlue;
        updateControlStates();
        renderSwimlaneGraph();
      });
    }

    const swimlaneSvg = document.getElementById('swimlane-svg');
    if (swimlaneSvg) {
      swimlaneSvg.addEventListener(
        'wheel',
        (ev) => {
          if (!ev.ctrlKey) return;
          ev.preventDefault();
          const nowMs = Date.now();
          if (nowMs < graphWheelCooldownUntil) return;
          graphWheelCooldownUntil = nowMs + 160;
          if (ev.deltaY < 0) {
            zoomInGraph(true);
          } else if (ev.deltaY > 0) {
            zoomOutGraph(true);
          }
        },
        { passive: false }
      );
    }

    document.querySelectorAll('[data-note-state]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const nextNS = btn.dataset.noteState || 'all';
        if (state.noteState === nextNS) return;
        saveCurrentHistoryViewState();
        state.noteState = nextNS;
        updateControlStates();
        syncURL(true);
        renderNotesAndRecalls();
      });
    });

    const loadMoreBtn = document.getElementById('load-more-btn');
    if (loadMoreBtn) {
      loadMoreBtn.addEventListener('click', () => {
        if (searchTimer || state.loadedQuerySig !== currentQuerySig()) {
          runSearch(true);
          return;
        }
        state.offset = state.episodes.length;
        runSearch(false);
      });
    }

    // Reader & Basket controls
    const closeBtn = document.getElementById('reader-close');
    const prevBtn = document.getElementById('reader-prev-match');
    const nextBtn = document.getElementById('reader-next-match');
    const foldBtn = document.getElementById('reader-fold-work');
    const openBtn = document.getElementById('reader-open-btn');
    const readerRefBtn = document.getElementById('reader-ref-btn');
    const readerT3Btn = document.getElementById('reader-t3-btn');
    const readerSplitT3Btn = document.getElementById('reader-split-t3-btn');
    const readerT3Project = document.getElementById('reader-t3-project');
    const transmuteBtn = document.getElementById('reader-transmute-btn');
    const readerZoomL2Btn = document.getElementById('reader-zoom-l2-btn');
    const pointBtn = document.getElementById('reader-point-btn');
    const openStatusSlot = document.getElementById('reader-open-status');
    const webBtn = document.getElementById('reader-web-link');
    const copyResumeBtn = document.getElementById('reader-copy-resume');
    const copyIdBtn = document.getElementById('reader-copy-id');
    const basketSynthT3Btn = document.getElementById('basket-synth-t3-btn');
    const basketSynthBtn = document.getElementById('basket-synth-btn');
    const basketPointBtn = document.getElementById('basket-point-btn');
    const basketClearBtn = document.getElementById('basket-clear-btn');
    const graphSynthT3Btn = document.getElementById('graph-synth-t3-btn');
    const graphSynthBtn = document.getElementById('graph-synth-btn');
    const graphSynthClearBtn = document.getElementById('graph-synth-clear');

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
    if (readerRefBtn) {
      readerRefBtn.addEventListener('click', () => {
        const s = state.reader.session;
        if (s && s.id) {
          copyText(buildDejaRefTag(s), readerRefBtn, 'Copied T3 ref');
        }
      });
    }
    if (readerT3Btn) {
      readerT3Btn.addEventListener('click', () => {
        const s = state.reader.session;
        if (s && canTransmuteSession(s)) {
          const t3Project = (readerT3Project && readerT3Project.value) || defaultT3ProjectForSession(s);
          triggerOpenSession(s, 'transmute', readerT3Btn, { launcher: 't3', t3Project });
        }
      });
    }
    if (readerSplitT3Btn) {
      readerSplitT3Btn.addEventListener('click', () => {
        const s = state.reader.session;
        if (s && canSplitSessionToT3(s)) {
          openSplitPreviewDialog(s);
        }
      });
    }
    if (transmuteBtn) {
      transmuteBtn.addEventListener('click', () => {
        const s = state.reader.session;
        if (s && canTransmuteSession(s)) triggerOpenSession(s, 'transmute', transmuteBtn);
      });
    }
    if (readerZoomL2Btn) {
      readerZoomL2Btn.addEventListener('click', () => {
        const s = state.reader.session;
        if (!s || !s.id) return;
        const switchedView = state.view !== 'graph';
        if (switchedView) {
          saveCurrentHistoryViewState();
          state.view = 'graph';
        }
        setGraphZoom('l2', {
          focusHarness: s.harness || '',
          focusId: s.id,
          pushHistory: true,
          skipSaveHistory: switchedView,
        });
        if (switchedView) {
          window.scrollTo({ top: 0, behavior: 'instant' });
        }
      });
    }
    if (pointBtn) {
      pointBtn.addEventListener('click', () => {
        const s = state.reader.session;
        if (s && canPointSession(s)) triggerPointSession(s, pointBtn);
      });
    }
    if (openStatusSlot) {
      openStatusSlot.addEventListener('click', () => {
        if (openStatusSlot.dataset.armed === '1' && state.pendingPointerCopy) {
          const cached = state.pendingPointerCopy;
          const targetBtn = pendingPointerBtn;
          disarmPointerCopyFallback(true);
          copyText(cached, targetBtn, 'Copied pointer', {
            preserveIndent: true,
            alwaysToast: true,
            tone: 'ok',
          });
        }
      });
    }
    document.querySelectorAll('#reader-lens-bar .lens-tab').forEach((tab) => {
      tab.addEventListener('click', () => setReaderLens(tab.dataset.lens || 'turns'));
    });
    const activeReaderT3Project = () =>
      state.reader.open && readerT3Project && !readerT3Project.hidden ? readerT3Project.value || '' : '';
    if (basketSynthT3Btn) {
      basketSynthT3Btn.addEventListener('click', () =>
        triggerSynthesizeBasket(basketSynthT3Btn, {
          launcher: 't3',
          t3Project: activeReaderT3Project(),
        })
      );
    }
    if (basketSynthBtn) {
      basketSynthBtn.addEventListener('click', () => triggerSynthesizeBasket(basketSynthBtn));
    }
    if (basketPointBtn) {
      basketPointBtn.addEventListener('click', () => triggerPointBasket(basketPointBtn));
    }
    if (basketClearBtn) {
      basketClearBtn.addEventListener('click', clearEpisodeBasket);
    }
    if (graphSynthT3Btn) {
      graphSynthT3Btn.addEventListener('click', () =>
        triggerSynthesizeBasket(graphSynthT3Btn, {
          launcher: 't3',
          t3Project: activeReaderT3Project(),
        })
      );
    }
    if (graphSynthBtn) {
      graphSynthBtn.addEventListener('click', () => triggerSynthesizeBasket(graphSynthBtn));
    }
    if (graphSynthClearBtn) {
      graphSynthClearBtn.addEventListener('click', clearEpisodeBasket);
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

    // Phase-Boundary Split Preview Dialog
    const splitDialog = document.getElementById('split-preview-dialog');
    const splitCloseBtn = document.getElementById('split-dialog-close');
    const splitProjSel = document.getElementById('split-t3-project');
    const splitGoalInput = document.getElementById('split-goal-input');
    const splitRefreshBtn = document.getElementById('split-refresh-btn');
    const splitCopyBtn = document.getElementById('split-copy-btn');
    const splitLaunchBtn = document.getElementById('split-launch-t3-btn');

    const closeSplitDialog = () => {
      state.splitPreview.seq++;
      if (state.splitPreview.abort) {
        state.splitPreview.abort.abort();
        state.splitPreview.abort = null;
      }
      if (splitDialog) {
        if (typeof splitDialog.close === 'function') {
          if (splitDialog.open) splitDialog.close();
        } else {
          splitDialog.open = false;
        }
      }
    };
    if (splitCloseBtn) splitCloseBtn.addEventListener('click', closeSplitDialog);
    if (splitDialog) {
      splitDialog.addEventListener('click', (ev) => {
        if (ev.target === splitDialog) closeSplitDialog();
      });
      splitDialog.addEventListener('close', () => {
        state.splitPreview.seq++;
        if (state.splitPreview.abort) {
          state.splitPreview.abort.abort();
          state.splitPreview.abort = null;
        }
      });
    }
    if (splitProjSel) {
      splitProjSel.addEventListener('change', () => {
        splitProjSel.dataset.userPicked = '1';
      });
    }
    if (splitRefreshBtn) splitRefreshBtn.addEventListener('click', () => refreshSplitPreview());
    if (splitGoalInput) {
      splitGoalInput.addEventListener('keydown', (ev) => {
        if (ev.key === 'Enter') {
          ev.preventDefault();
          refreshSplitPreview();
        }
      });
    }
    if (splitCopyBtn) {
      splitCopyBtn.addEventListener('click', () => {
        if (state.splitPreview.seed) {
          copyText(state.splitPreview.seed, splitCopyBtn, 'Copied split seed', { preserveIndent: true });
        }
      });
    }
    if (splitLaunchBtn) {
      splitLaunchBtn.addEventListener('click', async () => {
        const item = state.splitPreview.item;
        if (!item) return;
        const launchSeq = state.splitPreview.seq;
        const t3Project = (splitProjSel && splitProjSel.value) || defaultT3ProjectForSession(item);
        const goal = splitGoalInput ? String(splitGoalInput.value || '').trim() : '';
        await triggerOpenSession(item, 'transmute', splitLaunchBtn, {
          launcher: 't3',
          mode: 'split',
          t3Project,
          goal,
        });
        if (state.splitPreview.seq === launchSeq && splitLaunchBtn.dataset.state === 'opened') {
          closeSplitDialog();
        }
      });
    }

    // Global Keyboard Cockpit
    document.addEventListener('keydown', (ev) => {
      if (splitDialog && splitDialog.open) {
        if (ev.key === 'Escape') {
          ev.preventDefault();
          closeSplitDialog();
        }
        return;
      }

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
        } else if (state.view === 'graph') {
          if (zoomOutGraph(true)) ev.preventDefault();
        }
        return;
      }

      if (state.view === 'graph') {
        if (ev.key === 'g' || ev.code === 'KeyG') {
          ev.preventDefault();
          state.graphHideGlue = !state.graphHideGlue;
          updateControlStates();
          renderSwimlaneGraph();
          return;
        }
        if (ev.key === '[' || ev.key === '-' || ev.key === 'Backspace') {
          if (zoomOutGraph(true)) {
            ev.preventDefault();
            return;
          }
        }
        if (ev.key === ']' || ev.key === '=' || ev.key === '+') {
          if (zoomInGraph(true)) {
            ev.preventDefault();
            return;
          }
        }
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

      if ((ev.key === 'y' || ev.code === 'KeyY') && !ev.shiftKey && state.reader.open) {
        const sel = typeof window.getSelection === 'function' ? window.getSelection() : null;
        if (sel && !sel.isCollapsed && String(sel.toString() || '').trim().length > 0) {
          return;
        }
        const target = resolveActiveReaderTurnForYank();
        if (target) {
          ev.preventDefault();
          triggerTurnCopy(target.msg, target.sess, target.btn, { raw: false, range: false });
        }
        return;
      }

      if ((ev.key === 'x' || ev.code === 'KeyX') && !ev.shiftKey) {
        if (state.view === 'graph') {
          if (graphHoverNode && graphHoverNode.id) {
            if (Boolean(graphHoverNode.can_transmute)) {
              ev.preventDefault();
              toggleEpisodeBasket({
                harness: graphHoverNode.harness || '',
                id: graphHoverNode.id,
                short_id: graphHoverNode.short_id || String(graphHoverNode.id || '').slice(0, 8),
                title: graphHoverNode.title || graphHoverNode.id,
                at_turn: Number(graphHoverNode.at_turn || 0),
              });
            }
            return;
          }
          const act = document.activeElement;
          if (act && typeof act.getAttribute === 'function') {
            const pinId = act.getAttribute('data-pin-id');
            if (pinId) {
              const isComp = act.classList && act.classList.contains('is-compaction');
              if (!isComp && act.getAttribute('data-can-transmute') === '1') {
                ev.preventDefault();
                toggleEpisodeBasket({
                  harness: act.getAttribute('data-pin-harness') || '',
                  id: pinId,
                  short_id: act.getAttribute('data-short-id') || pinId.slice(0, 8),
                  title: act.getAttribute('data-pin-title') || pinId,
                  at_turn: Number(act.getAttribute('data-pin-turn') || 0),
                });
              }
              return;
            }
          }
        }
        let epTarget = null;
        if (state.reader.open && state.reader.session) {
          epTarget = state.reader.session;
        } else if (state.view === 'episodes') {
          if (state.selectedIndex < 0 && state.episodes.length > 0) {
            const firstIdx = window.scrollY > 80 ? firstVisibleRowIndex('.ep-row') : 0;
            selectEpisode(firstIdx, false);
          }
          if (state.selectedIndex >= 0 && state.episodes[state.selectedIndex]) {
            epTarget = state.episodes[state.selectedIndex];
          }
        }
        const allowPin =
          epTarget &&
          (state.view === 'graph'
            ? canTransmuteSession(epTarget) || canForkSessionAtTurn(epTarget)
            : canPointSession(epTarget));
        if (allowPin) {
          ev.preventDefault();
          toggleEpisodeBasket(epTarget);
        }
        return;
      }

      if (ev.key === 'o' || ev.code === 'KeyO') {
        const resolved = activeEpisodeForOpen();
        if (resolved && isOpenable(resolved.item)) {
          ev.preventDefault();
          triggerOpenSession(resolved.item, 'auto', resolved.btn);
        } else if (resolved && resolved.item) {
          ev.preventDefault();
          showStatus('Session cannot be opened directly (press c to copy)', 'error');
        } else if (state.view === 'episodes' && state.episodes.length > 0) {
          ev.preventDefault();
          showStatus('Select a session first (j/k) to open', '');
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
          const nextIdx =
            state.selectedTopicIndex < 0 && window.scrollY > 80
              ? firstVisibleRowIndex('.topic-row')
              : state.selectedTopicIndex + 1;
          selectTopicRow(nextIdx, true);
        } else if (ev.key === 'k' || ev.code === 'KeyK' || ev.key === 'ArrowUp') {
          ev.preventDefault();
          engageKeyboardNav();
          const prevIdx =
            state.selectedTopicIndex < 0 && window.scrollY > 80
              ? firstVisibleRowIndex('.topic-row')
              : state.selectedTopicIndex <= 0
              ? 0
              : state.selectedTopicIndex - 1;
          selectTopicRow(prevIdx, true);
        } else if (ev.key === 'Enter' && state.selectedTopicIndex >= 0 && topicsList[state.selectedTopicIndex]) {
          if (ev.target instanceof Element && ev.target.closest('button, a, summary, [role="button"]')) {
            return;
          }
          ev.preventDefault();
          navigateToTopic(topicsList[state.selectedTopicIndex]);
        }
        return;
      }

      if (state.view === 'graph') {
        if (ev.key === 'j' || ev.code === 'KeyJ' || ev.key === 'ArrowDown' || ev.key === 'k' || ev.code === 'KeyK' || ev.key === 'ArrowUp') {
          const svg = document.getElementById('swimlane-svg');
          const items = svg ? svg.querySelectorAll('.svg-node-group, .svg-cluster-group, .svg-turn-capsule') : [];
          if (items.length > 0) {
            ev.preventDefault();
            engageKeyboardNav();
            const forward = ev.key === 'j' || ev.code === 'KeyJ' || ev.key === 'ArrowDown';
            const curIdx = items.indexOf ? items.indexOf(document.activeElement) : Array.from(items).indexOf(document.activeElement);
            const nextIdx = curIdx < 0 ? 0 : Math.max(0, Math.min(items.length - 1, curIdx + (forward ? 1 : -1)));
            if (items[nextIdx] && typeof items[nextIdx].focus === 'function') {
              items[nextIdx].focus();
            }
          }
          return;
        }
      }

      if (state.view === 'episodes') {
        if (ev.key === 'j' || ev.code === 'KeyJ' || ev.key === 'ArrowDown') {
          ev.preventDefault();
          engageKeyboardNav();
          const nextIdx =
            state.selectedIndex < 0 && window.scrollY > 80
              ? firstVisibleRowIndex('.ep-row')
              : state.selectedIndex + 1;
          selectEpisode(nextIdx, true);
          previewSelectedEpisodeInReader();
        } else if (ev.key === 'k' || ev.code === 'KeyK' || ev.key === 'ArrowUp') {
          ev.preventDefault();
          engageKeyboardNav();
          const prevIdx =
            state.selectedIndex < 0 && window.scrollY > 80
              ? firstVisibleRowIndex('.ep-row')
              : state.selectedIndex <= 0
              ? 0
              : state.selectedIndex - 1;
          selectEpisode(prevIdx, true);
          previewSelectedEpisodeInReader();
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
    loadT3Projects();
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
