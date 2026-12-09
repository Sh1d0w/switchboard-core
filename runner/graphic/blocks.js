/* Switchboard's visual blocks: stats, flow, steps, timeline, compare, bars, layers, cards,
   swatches and diagram, drawn from lines of text (fields split by |). Shared by plan pages
   (internal/core/planpage.go puts icons.js, this file and pages/plan.js in one script) and
   graphics (graphic/engine.js). In-house, no dependencies; everything a block says is escaped.
   Plain script: defines SBB (needs SB_ICONS, sbOwn, sbIcon and sbIconFor from icons.js). */
var SBB = (function () {
  'use strict';
  function esc(s) { return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'); }

  // ---- inline -------------------------------------------------------------------------
  function inline(s) {
    var codes = [], hrefs = [];
    s = s.replace(/[\u0000\u0001]/g, '').replace(/`([^`]+)`/g, function (_, c) { codes.push(c); return '\u0000' + (codes.length - 1) + '\u0000'; });
    s = esc(s);
    s = s.replace(/!\[([^\]]*)\]\(([^)\s]+)\)/g, function (_, alt) { return '<span class="pill">' + alt + '</span>'; }) // (no images from a plan)
      .replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, function (_, t, u) {
        // (the address is kept aside: emphasis markers in it, __init__, aren't emphasis)
        var safe = /^(https?:|artifact:|#|mailto:)/i.test(u) ? u : '#';
        hrefs.push('<a href="' + safe + '"' + (/^https?:/i.test(u) ? ' target="_blank" rel="noopener"' : '') + '>');
        return '\u0001' + (hrefs.length - 1) + '\u0001' + t + '</a>';
      })
      .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
      .replace(/__([^_]+)__/g, '<strong>$1</strong>')
      .replace(/(^|[^*\w])\*([^*\s][^*]*?)\*(?!\w)/g, '$1<em>$2</em>')
      .replace(/(^|[^_\w])_([^_\s][^_]*?)_(?!\w)/g, '$1<em>$2</em>')
      .replace(/~~([^~]+)~~/g, '<del>$1</del>')
      .replace(/==([^=]+)==/g, '<mark>$1</mark>');
    s = s.replace(/\u0001(\d+)\u0001/g, function (_, i) { return hrefs[+i]; });
    return s.replace(/\u0000(\d+)\u0000/g, function (_, i) { return '<code>' + esc(codes[+i]) + '</code>'; });
  }
  function plain(s) { return s.replace(/[`*_~=]/g, ''); }

  // ---- pills: words that carry a state get a colour ------------------------------------
  var TONES = [
    [/^(done|complete(d)?|shipped|merged|yes|ok|low|easy|ready|approved|green|pass(ed)?|high confidence)$/i, 'good'],
    [/^(in progress|wip|doing|medium|med|moderate|partial|review|in review|amber|maybe)$/i, 'mid'],
    [/^(blocked|high|critical|severe|no|hard|failed|fail|red|risky|todo|to do|open|missing)$/i, 'bad'],
    [/^(new|added|proposed)$/i, 'new'],
    [/^(changed|updated|existing|current|info|planned|not started)$/i, 'info']
  ];
  // (high is bad for a risk or an effort, good for a confidence or a value: col, the column's name)
  var GOOD_HIGH = /confidence|certainty|quality|coverage|benefit/i; // (not impact: a risk's)
  function tone(t, col) {
    var k = plain(t).trim();
    if (col && GOOD_HIGH.test(col)) {
      if (/^high$/i.test(k)) return 'good';
      if (/^low$/i.test(k)) return 'bad';
    }
    for (var i = 0; i < TONES.length; i++) if (TONES[i][0].test(k)) return TONES[i][1];
    return '';
  }

  // fenced components: one item a line, fields split by |
  function fields(l) { return l.split('|').map(function (x) { return x.trim(); }); }
  // ":rocket: Deploy" names its icon (SB_ICONS, graphic/icons.js); otherwise the words pick one
  function takeIcon(s) {
    var m = s.match(/^\s*:([a-z0-9-]+):\s*/);
    if (m && sbOwn(SB_ICONS, m[1])) return [m[1], s.slice(m[0].length)];
    return [sbIconFor(plain(s)), s.replace(/^\s*:[a-z0-9-]+:\s*/, '')];
  }
  function ico(name, cls) { return name ? sbIcon(name, cls) : ''; }
  // a step's state, from a trailing "(done)" and the like
  var STATE = /\s*[\(\[](new|changed|removed|done|same|kept|now|current|active|next|blocked|waiting|wait|optional)[\)\]]\s*$/i;
  var STATE_OF = { current: 'now', active: 'now', wait: 'waiting', kept: 'same' };
  function takeState(s) {
    var t = s.match(STATE);
    if (!t) return ['', s];
    var k = t[1].toLowerCase();
    return [STATE_OF[k] || k, s.slice(0, t.index)];
  }
  // "you + me", "Backend, QA": people as chips, each with a colour of their own
  function who(s) {
    var names = plain(s).split(/\s*(?:\+|&|,|\/|\band\b|·)\s*/).filter(Boolean);
    if (!names.length || names.some(function (n) { return n.length > 28; })) return '<span class="who-t">' + inline(s) + '</span>';
    return names.map(function (n) {
      var h = 0;
      for (var i = 0; i < n.length; i++) h = (h * 31 + n.toLowerCase().charCodeAt(i)) >>> 0;
      return '<span class="who pc' + (h % 6) + '"><i>' + esc(n.charAt(0).toUpperCase()) + '</i>' + esc(n) + '</span>';
    }).join('');
  }
  // a value as a share of a whole: "45%", "3/7", "3 of 7"
  function share(v) {
    var s = plain(v).trim(), m = s.match(/^~?(\d+(?:[.,]\d+)?)\s*%$/);
    if (m) return Math.min(1, parseFloat(m[1].replace(',', '.')) / 100);
    m = s.match(/^(\d+(?:[.,]\d+)?)\s*(?:\/|of)\s*(\d+(?:[.,]\d+)?)$/);
    if (m && +m[2].replace(',', '.') > 0) return Math.min(1, parseFloat(m[1].replace(',', '.')) / parseFloat(m[2].replace(',', '.')));
    return -1;
  }
  function num(v) { var m = plain(v).replace(/,(?=\d{3}\b)/g, '').match(/-?\d+(?:\.\d+)?/); return m ? parseFloat(m[0]) : NaN; }
  var LOWER_BETTER = /\b(time|latency|p\d\d|duration|cost|price|spend|errors?|bugs?|crash(es)?|churn|size|wait|delay|ms|seconds?|minutes?|steps?|clicks?|quer(y|ies)|round ?trips?|calls?|incidents?|failures?|retries|downtime|memory|bounce( rate)?)\b/i;
  var LANE_OLD = /^(current|today|before|as[- ]is|now|old|existing)\b/i, LANE_NEW = /^(proposed|after|to[- ]be|new|future|target|planned)\b/i;

  function flowNode(n, no) {
    var st = takeState(n), parts = st[1].split(/\s*::\s*|\s+—\s+/), ic = takeIcon(parts[0]), sub = parts.slice(1).join(' — ');
    var tag = st[0] && st[0] !== 'same' ? '<span class="tag">' + esc(st[0]) + '</span>' : '';
    return '<div class="node' + (st[0] ? ' t-' + st[0] : '') + '">' + tag +
      (ic[0] ? '<span class="no">' + no + '</span><span class="ni">' + ico(ic[0]) + '</span>' : '<span class="ni"><b>' + no + '</b></span>') + '<div class="nt">' + inline(ic[1]) +
      (sub ? '<small>' + inline(sub) + '</small>' : '') + '</div></div>';
  }
  var FENCES = {
    stats: function (lines) {
      // balanced rows: 6 as 3 + 3, 8 as 4 + 4 (never one alone on a row)
      var n = lines.length;
      var cols = n <= 5 ? n : n % 3 === 0 ? 3 : n % 4 === 0 || n === 7 ? 4 : 5;
      return '<div class="stats" style="--cols:' + Math.max(cols, 1) + '">' + lines.map(function (l, k) {
        var f = fields(l), d = f[2] || '', dir = /^[+↑▲]/.test(d) ? 'up' : /^[-−↓▼]/.test(d) ? 'down' : '', ic = takeIcon(f[1] || ''), part = share(f[0]);
        if (dir && LOWER_BETTER.test(plain(f[1] || '') + ' ' + plain(f[0]))) dir = dir === 'up' ? 'down' : 'up'; // (a time or a cost going down is good)
        return '<div class="stat pc' + (k % 6) + '">' + (ic[0] ? '<span class="si">' + ico(ic[0]) + '</span>' : '') +
          '<div class="v">' + inline(f[0]) + '</div><div class="l">' + inline(ic[1]) + '</div>' +
          (part >= 0 ? '<span class="meter"><i style="width:' + Math.round(part * 100) + '%"></i></span>' : '') +
          (d ? '<div class="d ' + dir + '">' + inline(d) + '</div>' : '') + '</div>';
      }).join('') + '</div>';
    },
    flow: function (lines) {
      return '<div class="flow">' + lines.map(function (l, k) {
        var lane = '', m = l.match(/^\s*([^:>|`]{1,40}):\s+(.*)$/);
        if (m) { lane = m[1].trim(); l = m[2]; }
        var groups = l.split(/\s*(?:->|→|=>)\s*/).filter(function (g) { return g.trim(); });
        var html = groups.map(function (g, i) {
          var alts = g.split(/\s+\|\s+/);
          return '<div class="grp' + (alts.length > 1 ? ' par' : '') + '">' + alts.map(function (a) { return flowNode(a, i + 1); }).join('') + '</div>';
        }).join('');
        var kind = LANE_OLD.test(lane) ? ' old' : LANE_NEW.test(lane) ? ' new' : '';
        return '<div class="lane pc' + (k % 6) + kind + (lane ? '' : ' bare') + '">' + (lane ? '<div class="lt">' + inline(lane) + '</div>' : '') +
          '<div class="steps">' + html + '</div></div>';
      }).join('') + '</div>';
    },
    timeline: function (lines) {
      var row = lines.length <= 6 ? ' row' : '';
      return '<div class="timeline' + row + '" style="--n:' + lines.length + '">' + lines.map(function (l) {
        var f = fields(l), st = takeState(f[1] || ''), ic = takeIcon(st[1]), state = st[0];
        if (!state && f[3]) { var t = tone(f[3]); state = t === 'good' ? 'done' : t === 'mid' ? 'now' : ''; }
        return '<div class="tl' + (state ? ' s-' + state : '') + '"><span class="dot">' + (state === 'done' ? sbIcon('check') : ico(ic[0] || 'circle-dot')) + '</span>' +
          '<div class="tc"><div class="w">' + inline(f[0]) + (state && state !== 'done' ? ' <span class="pill ' + (state === 'now' ? 'mid' : state === 'blocked' ? 'bad' : 'info') + '">' + esc(state) + '</span>' : '') + '</div>' +
          '<div class="x">' + inline(ic[1]) + '</div>' + (f[2] ? '<div class="o">' + who(f[2]) + '</div>' : '') + '</div></div>';
      }).join('') + '</div>';
    },
    cards: function (lines) {
      return '<div class="cards">' + lines.map(function (l, k) {
        var f = fields(l), t = f[2] ? tone(f[2]) : '', ic = takeIcon(f[0]);
        return '<div class="c pc' + (k % 6) + (t ? ' tone-' + t : '') + '"><div class="ct">' + (ic[0] ? '<span class="ci">' + ico(ic[0]) + '</span>' : '') + '<span class="cn">' + inline(ic[1]) + '</span>' +
          (f[2] ? ' <span class="pill ' + (t || 'info') + '">' + inline(f[2]) + '</span>' : '') + '</div><p>' + inline(f[1] || '') + '</p></div>';
      }).join('') + '</div>';
    },
    // numbered steps: "title | detail | who or state" (a line with -> is a flow)
    steps: function (lines) {
      // (written as a flow: arrows and no fields; an arrow in a step's detail is text)
      if (lines.every(function (l) { return l.indexOf('|') < 0; }) && lines.some(function (l) { return /->|→|=>/.test(l); })) return FENCES.flow(lines);
      return '<ol class="stepper">' + lines.map(function (l, k) {
        var f = fields(l), st = takeState(f[0]), ic = takeIcon(st[1]), t = f[2] ? tone(f[2]) : '', state = st[0] || (t === 'good' ? 'done' : '');
        return '<li class="st' + (state ? ' s-' + state : '') + '"><span class="num">' + (state === 'done' ? sbIcon('check') : k + 1) + '</span><div class="sc">' +
          '<div class="sh">' + (ic[0] ? ico(ic[0]) : '') + '<b>' + inline(ic[1]) + '</b>' +
          (f[2] ? (t ? ' <span class="pill ' + t + '">' + inline(f[2]) + '</span>' : '<span class="o">' + who(f[2]) + '</span>') : '') + '</div>' +
          (f[1] ? '<p>' + inline(f[1]) + '</p>' : '') + '</div></li>';
      }).join('') + '</ol>';
    },
    // side by side: "| Today | Proposed" names the two, then "aspect | one | other"
    compare: function (lines) {
      var heads = ['Before', 'After'];
      if (/^\s*\|/.test(lines[0])) { var h = fields(lines.shift().replace(/^\s*\|/, '')); heads = [h[0] || heads[0], h[1] || heads[1]]; }
      var rows = lines.map(fields), aspect = rows.some(function (r) { return r.length >= 3; });
      var head = '<div class="ch"></div><div class="ch a">' + inline(heads[0]) + '</div><div class="ch b">' + sbIcon('sparkles') + inline(heads[1]) + '</div>';
      return '<div class="compare' + (aspect ? '' : ' two') + '">' + head + rows.map(function (r) {
        var a = aspect ? r[0] : '', x = aspect ? r[1] : r[0], y = aspect ? r[2] : r[1];
        return '<div class="ca">' + inline(a || '') + '</div><div class="cx a">' + inline(x || '—') + '</div><div class="cx b">' + inline(y || '—') + '</div>';
      }).join('') + '</div>';
    },
    // bar chart: "label | value | note"; values like 45% or 3/7 fill to their whole
    bars: function (lines) {
      var rows = lines.map(fields), max = 0;
      rows.forEach(function (r) { var v = num(r[1] || ''); if (share(r[1] || '') < 0 && v > max) max = v; });
      return '<div class="bars">' + rows.map(function (r, k) {
        var part = share(r[1] || ''), v = num(r[1] || ''), w = part >= 0 ? part : max > 0 && v > 0 ? v / max : 0;
        var ic = /^\s*:[a-z0-9-]+:/.test(r[0]) ? takeIcon(r[0]) : ['', r[0]]; // (an icon only where named: labels stay in line)
        return '<div class="br pc' + (k % 6) + '"><div class="bl">' + (ic[0] ? ico(ic[0]) : '') + '<span>' + inline(ic[1]) + (r[2] ? '<small>' + inline(r.slice(2).join(' · ')) + '</small>' : '') + '</span></div>' +
          '<div class="bt"><i style="width:' + Math.max(2, Math.round(w * 100)) + '%"></i></div><div class="bv">' + inline(r[1] || '') + '</div></div>';
      }).join('') + '</div>';
    },
    // an architecture, top to bottom: "Layer | part, part, part"
    layers: function (lines) {
      return '<div class="layers">' + lines.map(function (l, k) {
        var f = fields(l), ic = takeIcon(f[0]), parts = (f.slice(1).join(',')).split(/\s*,\s*/).filter(Boolean);
        return '<div class="ly pc' + (k % 6) + '"><div class="ln">' + ico(ic[0] || 'layers') + '<span>' + inline(ic[1]) + '</span></div><div class="lp">' +
          parts.map(function (p) { var pi = takeIcon(p); return '<span class="part">' + ico(pi[0] || 'box') + inline(pi[1]) + '</span>'; }).join('') + '</div></div>';
      }).join('') + '</div>';
    }
  };
  FENCES.swatches = function (lines) {
    return '<div class="swatches">' + lines.map(function (l) {
      var f = fields(l), m = f[0].match(/#(?:[0-9a-f]{3}|[0-9a-f]{6}|[0-9a-f]{8})\b/i), c = m ? m[0] : '';
      return '<div class="sw"><span class="chip-c" style="background:' + c + '"></span><div><div class="sn">' + inline(f[1] || c) +
        '</div><div class="sx"><code>' + esc(c || f[0]) + '</code>' + (f[2] ? ' · ' + inline(f.slice(2).join(' · ')) : '') + '</div></div></div>';
    }).join('') + '</div>';
  };
  FENCES.colors = FENCES.swatches; FENCES.colours = FENCES.swatches;
  FENCES.metrics = FENCES.stats; FENCES.kpis = FENCES.stats; FENCES.phases = FENCES.timeline; FENCES.milestones = FENCES.timeline;
  FENCES.roadmap = FENCES.timeline; FENCES.process = FENCES.flow; FENCES.versus = FENCES.compare; FENCES.chart = FENCES.bars;
  FENCES.stack = FENCES.layers;

  // ---- diagram: things (people, a browser, a phone, a server…) joined by labelled arrows --
  // "kind: Name :: detail" a thing; "A -> B : label" an arrow (--> dashed, <-> both ways). The
  // things fall into columns by the arrows (the first in each chain on the left); the arrows are
  // drawn once the page has laid them out (layout()).
  var KIND = { user: 'user', person: 'user', customer: 'user', users: 'users', team: 'users', people: 'users', browser: 'browser', web: 'browser',
    website: 'browser', site: 'browser', phone: 'phone', mobile: 'phone', app: 'phone', android: 'phone', ios: 'phone', laptop: 'laptop',
    desktop: 'laptop', computer: 'laptop', server: 'server', api: 'server', service: 'server', backend: 'server', database: 'database', db: 'database',
    cloud: 'cloud', agent: 'agent', bot: 'agent', ai: 'agent', model: 'agent', llm: 'agent' };
  var PROPS = {
    user: function () { return '<svg viewBox="0 0 64 64"><circle cx="32" cy="32" r="30" class="pf"/><circle cx="32" cy="25" r="10" class="pk"/><path d="M13 53c3-10 10-15 19-15s16 5 19 15" class="pk"/></svg>'; },
    users: function () { return '<svg viewBox="0 0 96 64"><circle cx="30" cy="34" r="22" class="pf"/><circle cx="66" cy="34" r="22" class="pf"/><circle cx="48" cy="30" r="26" class="pf pf2"/>' +
      '<circle cx="48" cy="24" r="9" class="pk"/><path d="M31 50c3-9 9-13 17-13s14 4 17 13" class="pk"/><circle cx="22" cy="30" r="6" class="pk pk2"/><circle cx="74" cy="30" r="6" class="pk pk2"/></svg>'; },
    browser: function (d) { return '<div class="pb"><div class="pbb"><i></i><i></i><i></i><span>' + (d ? inline(d) : '') + '</span></div><div class="pbc"><b></b><em></em><em></em><em class="s"></em></div></div>'; },
    phone: function () { return '<svg viewBox="0 0 52 88"><rect x="2" y="2" width="48" height="84" rx="10" class="pf ps"/><rect x="19" y="7" width="14" height="4" rx="2" class="pk"/>' +
      '<rect x="9" y="18" width="34" height="8" rx="3" class="pk"/><rect x="9" y="31" width="26" height="4" rx="2" class="pl"/><rect x="9" y="39" width="30" height="4" rx="2" class="pl"/><rect x="9" y="64" width="34" height="12" rx="6" class="pk"/></svg>'; },
    laptop: function () { return '<svg viewBox="0 0 104 70"><rect x="14" y="4" width="76" height="52" rx="5" class="pf ps"/><rect x="21" y="11" width="62" height="7" rx="2" class="pk"/>' +
      '<rect x="21" y="23" width="40" height="4" rx="2" class="pl"/><rect x="21" y="31" width="50" height="4" rx="2" class="pl"/><path d="M4 60h96l-6 7H10z" class="pf ps"/></svg>'; },
    server: function () { return '<svg viewBox="0 0 72 80"><g class="ps">' + [4, 29, 54].map(function (y) {
      return '<rect x="4" y="' + y + '" width="64" height="22" rx="5" class="pf"/><circle cx="16" cy="' + (y + 11) + '" r="3" class="pk"/><circle cx="26" cy="' + (y + 11) + '" r="3" class="pl"/><rect x="38" y="' + (y + 9) + '" width="22" height="4" rx="2" class="pl"/>'; }).join('') + '</g></svg>'; },
    database: function () { return '<svg viewBox="0 0 68 80"><path d="M4 14v52c0 6 13 11 30 11s30-5 30-11V14" class="pf ps"/><path d="M4 32c0 6 13 11 30 11s30-5 30-11M4 50c0 6 13 11 30 11s30-5 30-11" class="pn"/>' +
      '<ellipse cx="34" cy="14" rx="30" ry="11" class="pk ps"/></svg>'; },
    cloud: function () { return '<svg viewBox="0 0 96 64"><path d="M26 58h46a18 18 0 0 0 2-36 24 24 0 0 0-45-4 20 20 0 0 0-3 40z" class="pf ps"/><path d="M38 40l8-8 8 8M46 32v16" class="pn"/></svg>'; },
    agent: function () { return '<span class="pa">' + sbIcon('bot') + '<i>' + sbIcon('sparkles') + '</i></span>'; }
  };
  var diagN = 0;
  FENCES.diagram = function (lines) {
    var nodes = [], byName = Object.create(null), edges = [];
    function node(name, kind, detail) {
      var k = name.toLowerCase();
      if (byName[k] !== undefined) {
        if (kind) { nodes[byName[k]].kind = kind; nodes[byName[k]].detail = detail || nodes[byName[k]].detail; }
        return byName[k];
      }
      byName[k] = nodes.length;
      nodes.push({ name: name, kind: kind, detail: detail || '' });
      return nodes.length - 1;
    }
    var arrows = [];
    lines.forEach(function (l) {
      var e = l.match(/^\s*(.+?)\s*(<->|<-->|-->|->|→|=>|\.\.>)\s*(.+?)\s*(?::\s+(.*))?$/);
      if (e && e[1].indexOf(':') < 0) { arrows.push(e); return; }
      // a thing: "kind: Name :: detail", or ":icon: Name :: detail" (a box with that icon), or a name
      var m = l.match(/^\s*:([a-z0-9-]+):\s*(.+)$/) || l.match(/^\s*([\w-]+)\s*:\s*(.+)$/);
      var parts = (m ? m[2] : l.trim()).replace(/^:[a-z0-9-]+:\s*/, '').split(/\s*::\s*/);
      if (parts[0]) node(parts[0], m ? m[1].toLowerCase() : '', parts.slice(1).join(' · '));
    });
    // the arrows, once every thing is known: an end names a thing, or the one thing of a kind
    // ("browser -> server"), else it's a thing of its own
    var end = function (name) {
      var k = name.toLowerCase();
      if (byName[k] !== undefined) return byName[k];
      var of = nodes.filter(function (n) { return n.kind === k || sbOwn(KIND, n.kind) === (sbOwn(KIND, k) || k); });
      return of.length === 1 ? nodes.indexOf(of[0]) : node(name, '');
    };
    arrows.forEach(function (e) {
      edges.push({ f: end(e[1]), t: end(e[3]), label: e[4] || '', dash: /^--|\.\./.test(e[2]) || e[2] === '<-->', both: e[2].charAt(0) === '<' });
    });
    // columns: the longest chain of solid arrows into each thing (a dashed one is a way back or
    // an aside: it moves nothing; a cycle stops at the number of things)
    var rank = nodes.map(function () { return 0; });
    for (var pass = 0; pass < nodes.length; pass++) {
      var moved = false;
      edges.forEach(function (e) { if (!e.dash && e.f !== e.t && rank[e.t] < rank[e.f] + 1 && rank[e.f] + 1 < nodes.length) { rank[e.t] = rank[e.f] + 1; moved = true; } });
      if (!moved) break;
    }
    var cols = [];
    nodes.forEach(function (n, i) { (cols[rank[i]] = cols[rank[i]] || []).push(i); });
    cols = cols.filter(Boolean);
    var id = 'sbd' + (++diagN);
    var html = cols.map(function (c) {
      return '<div class="dcol">' + c.map(function (i) {
        var n = nodes[i], kind = sbOwn(KIND, n.kind) || '', prop;
        if (kind) prop = PROPS[kind](n.detail);
        else { var ic = takeIcon((sbOwn(SB_ICONS, n.kind) ? ':' + n.kind + ': ' : '') + n.name); prop = '<span class="pg">' + ico(ic[0] || 'box') + '</span>'; }
        return '<div class="dn k-' + (kind || 'thing') + ' pc' + (i % 6) + '" data-i="' + i + '"><div class="dp">' + prop + '</div><div class="dt">' + inline(n.name) + '</div>' +
          (n.detail && kind !== 'browser' ? '<small>' + inline(n.detail) + '</small>' : '') + '</div>';
      }).join('') + '</div>';
    }).join('');
    return '<div class="diagram" id="' + id + '" data-edges="' + esc(JSON.stringify(edges.map(function (e) { return [e.f, e.t, e.dash ? 1 : 0, e.both ? 1 : 0]; }))) + '">' +
      '<svg class="dw" aria-hidden="true"></svg>' + html + edges.map(function (e, k) { return e.label ? '<span class="dl" data-k="' + k + '">' + inline(e.label) + '</span>' : ''; }).join('') + '</div>';
  };
  // (architecture and system: a diagram when it has arrows or kinds, else the layers it used to be)
  FENCES.architecture = FENCES.system = function (lines) {
    var drawn = lines.some(function (l) { return /->|→|<->|^\s*[a-z]+\s*:/i.test(l) && !/\|/.test(l); });
    return (drawn ? FENCES.diagram : FENCES.layers)(lines);
  };

  // a diagram's arrows, from where its things are now (in the diagram's own units: a page
  // scaled with zoom or a transform draws them the same)
  function drawDiagram(d) {
    var box = d.getBoundingClientRect(), s = d.offsetWidth ? box.width / d.offsetWidth : 1, svg = d.querySelector('svg.dw');
    if (!svg || !box.width) return;
    var rect = function (el) { var r = el.getBoundingClientRect(); return { x: (r.left - box.left) / s, y: (r.top - box.top) / s, w: r.width / s, h: r.height / s }; };
    var nodes = {};
    var whole = {}; // (arrows join the props; labels keep off the whole thing, its name too)
    d.querySelectorAll('.dn').forEach(function (n) { nodes[n.getAttribute('data-i')] = rect(n.querySelector('.dp') || n); whole[n.getAttribute('data-i')] = rect(n); });
    var edges = JSON.parse(d.getAttribute('data-edges') || '[]'), mk = d.id + 'm', out = '', placed = [];
    // (every label measured before any is moved: one layout for the diagram, not one a label)
    var labels = {}, dw = d.offsetWidth, dh = d.offsetHeight;
    d.querySelectorAll('.dl').forEach(function (l) { labels[l.getAttribute('data-k')] = { el: l, w: l.offsetWidth, h: l.offsetHeight }; });
    var overlaps = function (a, b) { return a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h; };
    edges.forEach(function (e, k) {
      var a = nodes[e[0]], b = nodes[e[1]];
      if (!a || !b) return;
      var ax = a.x + a.w / 2, ay = a.y + a.h / 2, bx = b.x + b.w / 2, by = b.y + b.h / 2, p, q, c1, c2;
      if (Math.abs(bx - ax) > (a.w + b.w) / 2) { // (side by side: from the side of one to the side of the other)
        var dir = bx > ax ? 1 : -1;
        p = [ax + dir * (a.w / 2 + 8), ay]; q = [bx - dir * (b.w / 2 + 10), by];
        var mx = (q[0] - p[0]) / 2; c1 = [p[0] + mx, p[1]]; c2 = [q[0] - mx, q[1]];
      } else { // (one under the other: from under the upper one's name, not through it)
        var dv = by > ay ? 1 : -1, wa = whole[e[0]], wb = whole[e[1]];
        p = [ax, dv > 0 ? wa.y + wa.h + 6 : a.y - 8]; q = [bx, dv > 0 ? b.y - 10 : wb.y + wb.h + 8];
        var my = (q[1] - p[1]) / 2; c1 = [p[0], p[1] + my]; c2 = [q[0], q[1] - my];
      }
      out += '<path d="M' + p + 'C' + c1 + ' ' + c2 + ' ' + q + '"' + (e[2] ? ' stroke-dasharray="6 5"' : '') + ' marker-end="url(#' + mk + ')"' + (e[3] ? ' marker-start="url(#' + mk + ')"' : '') + '/>';
      var l = labels[k];
      if (l) { // (its label on the curve, or just above or below it: the place that covers the least of the things and the other labels)
        var lw = l.w, lh = l.h, at = null, best = Infinity;
        var area = function (r, o) { return Math.max(0, Math.min(r.x + r.w, o.x + o.w) - Math.max(r.x, o.x)) * Math.max(0, Math.min(r.y + r.h, o.y + o.h) - Math.max(r.y, o.y)); };
        [0.5, 0.38, 0.62, 0.28, 0.72, 0.2, 0.8].some(function (t) {
          var u = 1 - t, x = u * u * u * p[0] + 3 * u * u * t * c1[0] + 3 * u * t * t * c2[0] + t * t * t * q[0],
            y = u * u * u * p[1] + 3 * u * u * t * c1[1] + 3 * u * t * t * c2[1] + t * t * t * q[1];
          return [0, -1, 1].some(function (side) {
            var r = { x: x - lw / 2 - 4, y: y - lh / 2 - 4 + side * (lh + 6), w: lw + 8, h: lh + 8 }, cost = side ? 1 : 0; // (on the curve, all else equal)
            Object.keys(whole).forEach(function (i) { cost += 3 * area(r, whole[i]); });
            placed.forEach(function (o) { cost += 2 * area(r, o); });
            if (r.x < 0 || r.y < 0 || r.x + r.w > dw || r.y + r.h > dh) cost += 500;
            if (cost < best) { best = cost; at = r; }
            return cost === 0;
          });
        });
        placed.push(at);
        l.el.style.left = at.x + at.w / 2 + 'px'; l.el.style.top = at.y + at.h / 2 + 'px';
      }
    });
    svg.setAttribute('width', dw); svg.setAttribute('height', dh);
    svg.innerHTML = '<defs><marker id="' + mk + '" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0 0L10 5L0 10z"/></marker></defs>' + out;
  }

  // after the blocks are in the page (and whenever it's resized): a flow's steps that start a
  // new row get no arrow into them (their numbers keep the order; steps are centred, so a step
  // below the one before it starts a row); diagrams get their arrows
  function layout(root) {
    // (the arrows are drawn outside the steps' boxes, so they move nothing: every step is
    // measured, then every class set, in one layout)
    var starts = [];
    root.querySelectorAll('.steps').forEach(function (st) {
      var prev = null;
      [].forEach.call(st.children, function (g) { starts.push([g, !prev || g.offsetTop >= prev.offsetTop + prev.offsetHeight - 1]); prev = g; });
    });
    starts.forEach(function (s) { s[0].classList.toggle('rs', s[1]); });
    root.querySelectorAll('.diagram').forEach(drawDiagram);
  }

  // the block a fence names (```flow), or nothing: the fence is code
  function fence(lang) { return sbOwn(FENCES, lang); }

  return { esc: esc, inline: inline, plain: plain, tone: tone, fence: fence, layout: layout };
})();
