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

  // ---- a diagram's arrow labels: where each goes ------------------------------------------
  // A label is its arrow's caption: on the arrow or right beside it, never further than
  // LABEL_FAR from it. The things (each one's picture, name and detail), the labels placed so
  // far, the diagram's edge and every arrow's two ends (its head and its first and last
  // LABEL_END px) are walls.
  //  - A row of level arrows (a chain) is captioned one way: every label on the middle of its
  //    arrow as written when they all fit there, else all of them in one lane just above the
  //    arrows, each centred on its arrow, in the row's first size that fits them all (as
  //    written, a step smaller, then wrapped to two lines).
  //  - Any other arrow (a curve between two heights, one under another): on it or beside it,
  //    the clear place nearest its middle, in the first of its shapes that has one; not over
  //    most of its own arrow or on another one when there's room elsewhere.
  //  - No clear place within LABEL_FAR: the place there that covers the least, told in bad (the
  //    graphic's report says it; drawDiagram gives the diagram more room first).
  //   o: { w, h, things: [{x,y,w,h}], curves: [[p, c1, c2, q] | null] (by arrow),
  //        labels: [{ k: its arrow, shapes: [{w, h, small, wrap}] }] (shapes: as written first) }
  //   → { at: { k: {x, y, w, h, shape} }, bad: [k], poor: [k], mixed }   (in the diagram's own units)
  // poor: clear, but over most of its arrow or on another one: more room would help. mixed: the rows
  // too tight to caption one way (their labels placed one at a time): more width would help.
  var LABEL_GAP = 3, LABEL_FAR = 10, LABEL_END = 12, LABEL_T = [0.5, 0.42, 0.58, 0.34, 0.66, 0.26, 0.74, 0.18, 0.82];
  function bez(c, t) {
    var u = 1 - t, a = u * u * u, b = 3 * u * u * t, e = 3 * u * t * t, f = t * t * t;
    return [a * c[0][0] + b * c[1][0] + e * c[2][0] + f * c[3][0], a * c[0][1] + b * c[1][1] + e * c[2][1] + f * c[3][1]];
  }
  function shared(r, o) { return Math.max(0, Math.min(r.x + r.w, o.x + o.w) - Math.max(r.x, o.x)) * Math.max(0, Math.min(r.y + r.h, o.y + o.h) - Math.max(r.y, o.y)); }
  function placeLabels(o) {
    var N = 48, along = o.curves.map(function (c) { var s = []; if (c) for (var i = 0; i <= N; i++) s.push(bez(c, i / N)); return s; });
    var on = function (r, pts) { // the share of an arrow under r
      var n = 0;
      pts.forEach(function (p) { if (p[0] > r.x && p[0] < r.x + r.w && p[1] > r.y && p[1] < r.y + r.h) n++; });
      return pts.length ? n / pts.length : 0;
    };
    var away = function (r, pts) { // how far r is from an arrow
      var d = Infinity;
      pts.forEach(function (p) { var dx = Math.max(r.x - p[0], 0, p[0] - r.x - r.w), dy = Math.max(r.y - p[1], 0, p[1] - r.y - r.h); d = Math.min(d, Math.sqrt(dx * dx + dy * dy)); });
      return d;
    };
    // every arrow's ends: the box round its first and its last LABEL_END px (the head is 5 px to each side)
    var ends = [];
    along.forEach(function (pts) {
      if (!pts.length) return;
      [pts, pts.slice().reverse()].forEach(function (ps) {
        var len = 0, x0 = ps[0][0], x1 = x0, y0 = ps[0][1], y1 = y0;
        for (var i = 1; i < ps.length && len < LABEL_END; i++) {
          len += Math.sqrt(Math.pow(ps[i][0] - ps[i - 1][0], 2) + Math.pow(ps[i][1] - ps[i - 1][1], 2));
          x0 = Math.min(x0, ps[i][0]); x1 = Math.max(x1, ps[i][0]); y0 = Math.min(y0, ps[i][1]); y1 = Math.max(y1, ps[i][1]);
        }
        ends.push({ x: x0 - 5, y: y0 - 5, w: x1 - x0 + 10, h: y1 - y0 + 10 });
      });
    });
    var whole = { x: 0, y: 0, w: o.w, h: o.h };
    var box = function (cx, cy, sh) { return { x: cx - sh.w / 2 - LABEL_GAP, y: cy - sh.h / 2 - LABEL_GAP, w: sh.w + 2 * LABEL_GAP, h: sh.h + 2 * LABEL_GAP }; };
    var tight = function (r) { return { x: r.x + LABEL_GAP, y: r.y + LABEL_GAP, w: r.w - 2 * LABEL_GAP, h: r.h - 2 * LABEL_GAP }; };
    // how much of r is on a wall (r: a label with LABEL_GAP round it; an arrow's end counts under the label itself)
    var walls = function (r, placed) {
      var hard = r.w * r.h - shared(r, whole), t = tight(r);
      o.things.forEach(function (th) { hard += shared(r, th); });
      placed.forEach(function (p) { hard += shared(r, p); });
      ends.forEach(function (e) { hard += 3 * shared(t, e); });
      return hard > 0.5 ? hard : 0;
    };
    var others = function (r, k) { var m = 0; along.forEach(function (pts, j) { if (j !== k) m = Math.max(m, on(r, pts)); }); return m; };

    var placed = [], at = {}, done = {}, mixed = 0;
    var put = function (k, r, si) { placed.push(r); var t = tight(r); at[k] = { x: t.x, y: t.y, w: t.w, h: t.h, shape: si }; done[k] = true; };
    // rows of level arrows, each captioned one way
    var rows = {};
    o.labels.forEach(function (l) {
      var c = o.curves[l.k];
      if (!c || Math.abs(c[3][1] - c[0][1]) > 8 || Math.abs(c[3][0] - c[0][0]) < 3 * Math.abs(c[3][1] - c[0][1]) + 1 || Math.abs(c[1][1] - c[0][1]) > 1) return;
      var y = Math.round((c[0][1] + c[3][1]) / 2), key = Object.keys(rows).filter(function (ky) { return Math.abs(ky - y) <= 8; })[0];
      (rows[key === undefined ? y : key] = rows[key === undefined ? y : key] || []).push(l);
    });
    Object.keys(rows).forEach(function (key) {
      var row = rows[key], lane = Infinity;
      row.forEach(function (l) { var c = o.curves[l.k]; lane = Math.min(lane, c[0][1], c[3][1]); });
      // each way: for a label, the shapes to try in order, and where it goes
      var first = function (l, small, wrap) { for (var i = 0; i < l.shapes.length; i++) if (!!l.shapes[i].small === small && !!l.shapes[i].wrap === wrap) return i; return -1; };
      var ways = [{ on: true, small: false, wraps: [false] }, { small: false, wraps: [false] }, { small: true, wraps: [false] }, { small: false, wraps: [false, true] }, { small: true, wraps: [false, true] }];
      ways.some(function (way) {
        var mine = [], ok = row.every(function (l) {
          var c = o.curves[l.k], mid = bez(c, 0.5);
          return way.wraps.some(function (wrap) {
            var si = first(l, way.small, wrap), sh = l.shapes[si];
            if (!sh) return false;
            var r = way.on ? box(mid[0], mid[1], sh) : box((c[0][0] + c[3][0]) / 2, lane - 6 - sh.h / 2, sh);
            if (walls(r, placed.concat(mine.map(function (m) { return m[1]; }))) || others(r, l.k) > 0.25 || (way.on && on(r, along[l.k]) > 0.7)) return false;
            mine.push([l.k, r, si]);
            return true;
          });
        });
        if (ok) mine.forEach(function (m) { put(m[0], m[1], m[2]); });
        return ok;
      }) || mixed++;
    });

    // the rest, one at a time: the clear place on or beside its arrow nearest the arrow's middle
    var rest = o.labels.filter(function (l) { return !done[l.k] && o.curves[l.k]; });
    var run = function (order) {
      var mine = [], res = { at: {}, bad: [], poor: [], covered: 0 };
      order.forEach(function (l) {
        var c = o.curves[l.k], best = null, taken = placed.concat(mine);
        l.shapes.forEach(function (sh, si) {
          var moves = [[0, 0]];
          [6, LABEL_FAR].forEach(function (d) { moves.push([0, -(sh.h / 2 + d)], [0, sh.h / 2 + d], [sh.w / 2 + d, 0], [-(sh.w / 2 + d), 0]); });
          LABEL_T.forEach(function (t) {
            var pt = bez(c, t);
            moves.forEach(function (mv, mi) {
              var r = box(pt[0] + mv[0], pt[1] + mv[1], sh);
              if (away(tight(r), along[l.k]) > LABEL_FAR + 0.5) return;
              var hard = walls(r, taken), own = on(r, along[l.k]), other = others(r, l.k);
              // (above before below, right before left: the labels of a diagram sit the same way)
              var cost = hard ? 1e6 + hard : Math.abs(t - 0.5) * 90 + si * 14 + (mi ? 4 + (mi % 4 === 2 || mi % 4 === 0 ? 3 : 0) : 0) + Math.max(0, own - 0.5) * 240 + other * 300;
              if (!best || cost < best.cost) best = { cost: cost, hard: hard, r: r, shape: si, poor: own > 0.7 || other > 0.25 };
            });
          });
        });
        mine.push(best.r);
        var t = tight(best.r);
        res.at[l.k] = { x: t.x, y: t.y, w: t.w, h: t.h, shape: best.shape };
        if (best.hard) { res.bad.push(l.k); res.covered += best.hard; }
        else if (best.poor) res.poor.push(l.k);
      });
      return res;
    };
    var res = run(rest);
    if (res.bad.length) { // (the ones with no room first: the others have more places to go)
      var again = run(rest.filter(function (l) { return res.bad.indexOf(l.k) >= 0; }).concat(rest.filter(function (l) { return res.bad.indexOf(l.k) < 0; })));
      if (again.bad.length < res.bad.length || (again.bad.length === res.bad.length && again.covered < res.covered)) res = again;
    }
    Object.keys(res.at).forEach(function (k) { at[k] = res.at[k]; });
    var byK = function (a, b) { return a - b; };
    return { at: at, bad: res.bad.sort(byK), poor: res.poor.sort(byK), mixed: mixed };
  }

  // a diagram's arrows, from where its things are now (in the diagram's own units: a page
  // scaled with zoom or a transform draws them the same), and their labels (placeLabels). A
  // diagram whose labels have no clear place gets more room, a step at a time (--dg: its padding
  // and the space between its rows, blocks.css), and keeps the first size where they all fit.
  var GROW = 5, GROW_POOR = 2;
  function drawDiagram(d) {
    var svg = d.querySelector('svg.dw');
    if (!svg || !d.offsetWidth) return;
    var edges = JSON.parse(d.getAttribute('data-edges') || '[]'), mk = d.id + 'm';
    var box, s, ox, oy;
    var frame = function () { box = d.getBoundingClientRect(); s = box.width / d.offsetWidth || 1; ox = box.left + d.clientLeft * s; oy = box.top + d.clientTop * s; };
    var rect = function (el) { var r = el.getBoundingClientRect(); return { x: (r.left - ox) / s, y: (r.top - oy) / s, w: r.width / s, h: r.height / s }; };
    // the labels' sizes: as written (one line, or wrapped at the widest a label goes), wrapped
    // to two lines, and both a step smaller (.dl.s), for a gap the first doesn't fit. A wrapped
    // label's box is as wide as its longest line, not as wide as it may go. (All measured
    // before any is moved.)
    var labels = [];
    // (from the diagram's corner: a label left near its edge from the last time would wrap sooner)
    d.querySelectorAll('.dl').forEach(function (el) { el.style.width = ''; el.style.maxWidth = ''; el.style.left = '0'; el.style.top = '0'; el.classList.remove('s'); labels.push({ k: +el.getAttribute('data-k'), el: el, shapes: [] }); });
    d.style.setProperty('--dg', 0);
    frame();
    var size = function (l) {
      var range = document.createRange(), lo = Infinity, hi = -Infinity, cs = getComputedStyle(l.el);
      range.selectNodeContents(l.el);
      [].forEach.call(range.getClientRects(), function (r) { if (r.width) { lo = Math.min(lo, r.left); hi = Math.max(hi, r.right); } });
      var frameW = parseFloat(cs.paddingLeft) + parseFloat(cs.paddingRight) + parseFloat(cs.borderLeftWidth) + parseFloat(cs.borderRightWidth);
      // (a word longer than the label may go sticks out of it: the label is as wide as the word)
      return { w: hi > lo ? Math.ceil((hi - lo) / s + frameW) + 1 : l.el.offsetWidth, h: l.el.offsetHeight, lines: Math.round(l.el.clientHeight / (parseFloat(cs.lineHeight) || l.el.clientHeight)) };
    };
    [false, true].forEach(function (small) {
      labels.forEach(function (l) { l.el.classList.toggle('s', small); });
      var base = {};
      labels.forEach(function (l) { var z = size(l); z.small = small; z.wrap = false; base[l.k] = z; l.shapes.push(z); });
      var two = labels.filter(function (l) { return base[l.k].lines === 1 && /\s/.test(l.el.textContent.trim()); });
      two.forEach(function (l) { l.el.style.maxWidth = Math.max(40, Math.ceil(base[l.k].w * 0.62)) + 'px'; });
      two.forEach(function (l) { var z = size(l); z.small = small; z.wrap = true; if (z.w < base[l.k].w - 6 && z.lines === 2) l.shapes.push(z); });
      two.forEach(function (l) { l.el.style.maxWidth = ''; });
    });
    labels.forEach(function (l) { l.el.classList.remove('s'); });
    // (things one to a column, a chain: their pictures in one line, so its arrows are level; blocks.css)
    d.classList.toggle('chain', [].every.call(d.querySelectorAll('.dcol'), function (c) { return c.children.length === 1; }));

    // the things and the arrows at one size of the diagram, and the labels' places there
    var stacked = getComputedStyle(d).flexDirection === 'column'; // (a narrow page: the columns are rows)
    var lay = function (g) {
      d.style.setProperty('--dg', g);
      frame();
      var nodes = {}, whole = {}, things = [];
      d.querySelectorAll('.dn').forEach(function (n) {
        var i = n.getAttribute('data-i');
        nodes[i] = rect(n.querySelector('.dp') || n); whole[i] = rect(n); // (arrows join the pictures)
        // (an agent's badge sticks out of its picture's corner)
        n.querySelectorAll('.dp, .dp .pa i, .dt, small').forEach(function (el) { var r = rect(el); if (r.w && r.h) things.push(r); });
      });
      // (two arrows between the same two things, there and back: side by side, not one on the other)
      var pairs = {}, nth = {};
      edges.forEach(function (e) { var key = Math.min(e[0], e[1]) + '-' + Math.max(e[0], e[1]); pairs[key] = (pairs[key] || 0) + 1; });
      var curves = edges.map(function (e) {
        var a = nodes[e[0]], b = nodes[e[1]];
        if (!a || !b) return null;
        if (e[0] === e[1]) { // (back to itself: a loop from its top round to its side)
          var top = [a.x + a.w * 0.7, a.y - 6], side = [a.x + a.w + 10, a.y + a.h * 0.4];
          return [top, [top[0], top[1] - 30], [side[0] + 34, side[1]], side];
        }
        var key = Math.min(e[0], e[1]) + '-' + Math.max(e[0], e[1]), j = nth[key] = (nth[key] || 0) + 1, off = (j - (pairs[key] + 1) / 2) * 16;
        var ax = a.x + a.w / 2, ay = a.y + a.h / 2, bx = b.x + b.w / 2, by = b.y + b.h / 2, wa = whole[e[0]], wb = whole[e[1]], p, q, c1, c2;
        var apart = wa.y + wa.h <= wb.y || wb.y + wb.h <= wa.y; // (one wholly above the other)
        if (Math.abs(bx - ax) > (a.w + b.w) / 2 && !(stacked && apart)) { // (side by side: from the side of one to the side of the other)
          var dir = bx > ax ? 1 : -1;
          p = [ax + dir * (a.w / 2 + 8), ay + off]; q = [bx - dir * (b.w / 2 + 10), by + off];
          var mx = (q[0] - p[0]) / 2; c1 = [p[0] + mx, p[1]]; c2 = [q[0] - mx, q[1]];
        } else { // (one under the other: from under the upper one's name, not through it)
          var dv = by > ay ? 1 : -1;
          p = [ax + off, dv > 0 ? wa.y + wa.h + 6 : a.y - 8]; q = [bx + off, dv > 0 ? b.y - 10 : wb.y + wb.h + 8];
          var my = (q[1] - p[1]) / 2; c1 = [p[0], p[1] + my]; c2 = [q[0], q[1] - my];
        }
        return [p, c1, c2, q];
      });
      var res = placeLabels({ w: d.clientWidth, h: d.clientHeight, things: things, curves: curves, labels: labels });
      return { g: g, curves: curves, at: res.at, bad: res.bad.length, mixed: res.mixed, score: res.bad.length * 1000 + res.poor.length * 10 + g * 4, clear: !res.bad.length && !res.poor.length };
    };
    var best = null, last = 0;
    for (var g = 0; g <= GROW; g++) {
      var l = lay(g);
      last = g;
      if (!best || l.score < best.score) best = l;
      if (l.clear || (!l.bad && g >= GROW_POOR)) break; // (labels only on their arrows' middles: a little more room, not a diagram twice as tall)
    }
    if (best.g !== last) best = lay(best.g);

    d.setAttribute('data-tight', best.mixed); // (the graphic lays a diagram with tight rows out wider: engine.js)
    var out = '';
    edges.forEach(function (e, k) {
      var c = best.curves[k];
      if (c) out += '<path data-k="' + k + '" d="M' + c[0] + 'C' + c[1] + ' ' + c[2] + ' ' + c[3] + '"' + (e[2] ? ' stroke-dasharray="6 5"' : '') + ' marker-end="url(#' + mk + ')"' + (e[3] ? ' marker-start="url(#' + mk + ')"' : '') + '/>';
    });
    labels.forEach(function (l) {
      var at = best.at[l.k];
      if (!at) return;
      // (its width pinned: a label near the diagram's edge wraps as it was measured)
      l.el.classList.toggle('s', !!l.shapes[at.shape].small);
      l.el.style.maxWidth = 'none'; l.el.style.width = at.w + 'px';
      l.el.style.left = at.x + at.w / 2 + 'px'; l.el.style.top = at.y + at.h / 2 + 'px';
    });
    svg.setAttribute('width', d.clientWidth); svg.setAttribute('height', d.clientHeight);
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

  return { esc: esc, inline: inline, plain: plain, tone: tone, fence: fence, layout: layout, placeLabels: placeLabels };
})();
