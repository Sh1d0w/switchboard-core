/* Switchboard plan page: renders the plan's markdown (in #sb-plan-src) into a structured,
   interactive page. In-house, no dependencies, no network, no storage. Every piece of the
   source is escaped: the page never runs or embeds what the plan says. */
(function () {
  'use strict';
  var src = document.getElementById('sb-plan-src');
  var md = src ? src.textContent : '';

  function esc(s) { return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'); }
  function slug(s, used) {
    var b = s.toLowerCase().replace(/<[^>]+>/g, '').replace(/&[a-z]+;/g, '').replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'section';
    var id = b, n = 2;
    while (used[id]) id = b + '-' + n++;
    used[id] = 1;
    return id;
  }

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
  var PILL_COL = /(status|state|risk|severity|impact|likelihood|probability|priority|confidence|complexity|difficulty|type|change|level)/i;
  var SIZE_COL = /(size|effort|estimate|t-?shirt|points|days|cost|time)/i;

  // effort text → [lo, hi] days, if it has a number with a unit or the column is in days
  function days(t, inDays) {
    var s = plain(t).toLowerCase().replace(/,/g, '.');
    var m = s.match(/(\d+(?:\.\d+)?)\s*(?:[-–—to]+\s*(\d+(?:\.\d+)?))?\s*(d|day|days|w|wk|week|weeks|h|hr|hrs|hour|hours|pd|sp)?\b/);
    if (!m || (!m[3] && !inDays)) return null;
    var lo = +m[1], hi = m[2] ? +m[2] : lo, u = m[3] || 'd';
    var f = /^w/.test(u) ? 5 : /^h/.test(u) ? 1 / 8 : 1;
    return [lo * f, hi * f, /^sp$/.test(u) ? 'points' : 'days'];
  }
  function sizeTag(t) {
    var m = plain(t).trim().match(/^(XS|S|M|L|XL|XXL)\b/i);
    return m ? m[1].toUpperCase() : '';
  }

  // ---- blocks ---------------------------------------------------------------------------
  // callouts' icons (SB_ICONS: graphic/icons.js, put before this file)
  var ICONS = { note: 'info', tip: 'lightbulb', important: 'triangle-alert', warning: 'triangle-alert', caution: 'circle-x', decision: 'check',
    question: 'circle-help', risk: 'triangle-alert', done: 'check', blocker: 'ban', assumption: 'info' };
  var CALLOUT = /^\s*\[!(note|tip|important|warning|caution|decision|question|risk|done|blocker|assumption)\]\s*(.*)$/i;
  var CALLOUT_WORD = /^\s*\*\*(note|tip|important|warning|caution|decision|question|risk|blocker|assumption|open question)s?:?\*\*:?\s*/i;

  function callout(kind, title, bodyLines) {
    kind = kind.toLowerCase().replace('open question', 'question');
    var label = kind.charAt(0).toUpperCase() + kind.slice(1);
    if (title && !bodyLines.some(function (l) { return l.trim(); })) bodyLines = ['**' + title + '**'];
    else if (title) label = title;
    return '<div class="callout ' + kind + '"><span class="ic">' + sbIcon(ICONS[kind] || 'info') + '</span><div><div class="t">' +
      inline(label) + '</div>' + blocks(bodyLines) + '</div></div>';
  }

  function splitRow(l) {
    l = l.trim().replace(/^\|/, '').replace(/\|$/, '');
    var out = [], cur = '', code = false;
    for (var i = 0; i < l.length; i++) {
      var c = l[i];
      if (c === '`') code = !code;
      if (c === '\\' && l[i + 1] === '|') { cur += '|'; i++; continue; }
      if (c === '|' && !code) { out.push(cur.trim()); cur = ''; continue; }
      cur += c;
    }
    out.push(cur.trim());
    return out;
  }

  var tableN = 0;
  function table(head, rows) {
    var id = 't' + (++tableN), n = head.length;
    var kinds = head.map(function (h) { return SIZE_COL.test(h) ? 'size' : PILL_COL.test(h) ? 'pill' : ''; });
    var long = rows.some(function (r) { return r.some(function (c) { return c.length > 140; }); });
    var totals = head.map(function () { return null; });
    var cell = function (c, i) {
      var k = kinds[i], html = inline(c), cls = '';
      if (k === 'size') {
        var tag = sizeTag(c), d = days(c, /days/i.test(head[i]));
        if (d) { totals[i] = totals[i] || [0, 0, d[2]]; totals[i][0] += d[0]; totals[i][1] += d[1]; }
        if (tag) html = '<span class="size ' + tag.toLowerCase() + '">' + tag + '</span> ' + inline(c.replace(/^\s*\**(XS|S|M|L|XL|XXL)\**\b\s*/i, ''));
      } else if (k === 'pill' || (c.length < 22 && tone(c, head[i]) && !/^[a-z]$/i.test(plain(c).trim()))) {
        var parts = plain(c).trim().match(/^(\S+(?: \S+)?)(.*)$/), t = tone(c, head[i]) || (parts && tone(parts[1], head[i]));
        if (t) html = '<span class="pill ' + t + '">' + inline(c.length < 22 ? c : parts[1]) + '</span>' + (c.length < 22 ? '' : inline(parts[2]));
      }
      if (/^[\d.,%$€£\s~+-]+$/.test(c) && c.trim()) cls = 'num';
      else if (k === 'size' && c.length <= 24) cls = 'nowrap';
      else if (c.length > 80) cls = 'long';
      return '<td' + (cls ? ' class="' + cls + '"' : '') + '>' + html + '</td>';
    };
    var body = rows.map(function (r) {
      var cells = [];
      for (var i = 0; i < n; i++) cells.push(cell(r[i] || '', i));
      return '<tr>' + cells.join('') + '</tr>';
    }).join('');
    var foot = '';
    if (totals.some(function (t) { return t; })) {
      foot = '<tfoot><tr>' + head.map(function (h, i) {
        var t = totals[i];
        if (!t) return '<td>' + (i === 0 ? 'Total' : '') + '</td>';
        var r = function (x) { return Math.round(x * 10) / 10; };
        return '<td>' + (t[0] === t[1] ? r(t[0]) : r(t[0]) + '–' + r(t[1])) + ' ' + t[2] + '</td>';
      }).join('') + '</tr></tfoot>';
    }
    var cards = rows.map(function (r) {
      var dl = '';
      for (var i = 1; i < n; i++) if (r[i]) dl += '<dt>' + inline(head[i]) + '</dt><dd>' + cell(r[i], i).replace(/^<td[^>]*>|<\/td>$/g, '') + '</dd>';
      return '<div class="rowcard"><div class="h">' + inline(r[0] || '') + '</div><dl>' + dl + '</dl></div>';
    }).join('');
    var asCards = long && n >= 4;
    return '<div class="tbl' + (asCards ? ' as-cards' : '') + '" id="' + id + '"><div class="bar"><span>' + rows.length + ' row' + (rows.length === 1 ? '' : 's') +
      '</span><span class="sp"></span><button class="btn" data-view="' + id + '">' + (asCards ? 'Table view' : 'Card view') + '</button></div>' +
      '<div class="scroll"><table><thead><tr>' + head.map(function (h, i) { return '<th data-col="' + i + '">' + inline(h) + '<span class="s">↕</span></th>'; }).join('') +
      '</tr></thead><tbody>' + body + '</tbody>' + foot + '</table></div><div class="rows">' + cards + '</div></div>';
  }

  // fenced components: one item a line, fields split by |
  function fields(l) { return l.split('|').map(function (x) { return x.trim(); }); }
  // ":rocket: Deploy" names its icon (SB_ICONS, graphic/icons.js); otherwise the words pick one
  function takeIcon(s) {
    var m = s.match(/^\s*:([a-z0-9-]+):\s*/);
    if (m && SB_ICONS[m[1]]) return [m[1], s.slice(m[0].length)];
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
  var LOWER_BETTER = /\b(time|latency|p\d\d|duration|cost|price|spend|errors?|bugs?|crash(es)?|churn|size|wait|delay|ms|seconds?|minutes?|steps?|clicks?|queries)\b/i;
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
  FENCES.stack = FENCES.layers; FENCES.architecture = FENCES.layers;

  var listN = 0;
  function list(lines) {
    // lines: the list's raw lines; nested by indent
    var items = [], ordered = /^\s*\d+[.)]\s/.test(lines[0]), base = lines[0].match(/^\s*/)[0].length;
    var start = ordered ? parseInt(lines[0].match(/\d+/)[0], 10) : 1; // (a list that starts at 3, or at 2024, keeps its numbers)
    lines.forEach(function (l) {
      var ind = l.match(/^\s*/)[0].length, m = l.match(/^\s*(?:[-*+]|\d+[.)])\s+(.*)$/);
      if (m && ind <= base + 1) items.push({ text: m[1], sub: [] });
      else if (items.length) items[items.length - 1].sub.push(l);
    });
    var tasks = items.length && items.every(function (it) { return /^\[[ xX]\]\s/.test(it.text); });
    var html = items.map(function (it) {
      var sub = it.sub.length ? blocks(it.sub.map(function (s) { return s.replace(new RegExp('^\\s{0,' + (base + 4) + '}'), ''); })) : '';
      if (tasks) {
        var done = /^\[[xX]\]/.test(it.text);
        return '<li' + (done ? ' class="done"' : '') + '><input type="checkbox"' + (done ? ' checked' : '') + '><span>' + inline(it.text.slice(4)) + sub + '</span></li>';
      }
      return '<li>' + inline(it.text) + sub + '</li>';
    }).join('');
    if (tasks) {
      var id = 'l' + (++listN), d = items.filter(function (it) { return /^\[[xX]\]/.test(it.text); }).length;
      return '<div class="taskbar" data-for="' + id + '"><span class="meter"><i style="width:' + Math.round(100 * d / items.length) + '%"></i></span><span>' +
        d + ' of ' + items.length + ' done</span></div><ul class="tasks" id="' + id + '">' + html + '</ul>';
    }
    return ordered ? '<ol' + (start !== 1 ? ' start="' + start + '"' : '') + '>' + html + '</ol>' : '<ul>' + html + '</ul>';
  }

  function blocks(lines) {
    var out = [], i = 0;
    while (i < lines.length) {
      var l = lines[i];
      if (/^\s*$/.test(l)) { i++; continue; }
      var fence = l.match(/^\s*(```+|~~~+)\s*([\w-]*)/);
      if (fence) {
        var body = [], j = i + 1;
        while (j < lines.length && lines[j].trim().indexOf(fence[1]) !== 0) body.push(lines[j++]);
        var lang = fence[2].toLowerCase(), f = FENCES[lang];
        out.push(f ? f(body.filter(function (x) { return x.trim(); })) : '<pre><code>' + esc(body.join('\n')) + '</code></pre>');
        i = j + 1;
        continue;
      }
      var h = l.match(/^(#{3,6})\s+(.*)$/);
      if (h) { out.push('<h' + Math.min(h[1].length, 4) + '>' + inline(h[2].replace(/\s*#+\s*$/, '')) + '</h' + Math.min(h[1].length, 4) + '>'); i++; continue; }
      if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(l)) { out.push('<hr>'); i++; continue; }
      if (/^\s*>/.test(l)) {
        var q = [];
        while (i < lines.length && /^\s*>/.test(lines[i])) q.push(lines[i++].replace(/^\s*>\s?/, ''));
        var c = q[0].match(CALLOUT), w = q[0].match(CALLOUT_WORD);
        if (c) out.push(callout(c[1], c[2], q.slice(1)));
        else if (w) out.push(callout(w[1], '', [q[0].replace(CALLOUT_WORD, '')].concat(q.slice(1))));
        else out.push('<blockquote>' + blocks(q) + '</blockquote>');
        continue;
      }
      if (/^\s*\|.*\|\s*$/.test(l) && i + 1 < lines.length && /^\s*\|?\s*:?-{2,}/.test(lines[i + 1])) {
        var head = splitRow(l), rows = [];
        i += 2;
        while (i < lines.length && /^\s*\|/.test(lines[i])) rows.push(splitRow(lines[i++]));
        out.push(table(head, rows));
        continue;
      }
      if (/^\s*(?:[-*+]|\d+[.)])\s+/.test(l)) {
        // a blank line goes on with the list when an indented line follows, or an item of the
        // same kind ("1. a", blank, "2. b" is one numbered list, not three lists of one)
        var li = [], same = /^\s*\d/.test(l) ? /^\d+[.)]\s+/ : /^[-*+]\s+/;
        while (i < lines.length && (/^\s*(?:[-*+]|\d+[.)])\s+/.test(lines[i]) || (/^\s{2,}\S/.test(lines[i]) && li.length) ||
          (/^\s*$/.test(lines[i]) && i + 1 < lines.length && (/^\s+(?:[-*+]|\d+[.)])\s+|^\s{2,}\S/.test(lines[i + 1]) || same.test(lines[i + 1]))))) {
          if (lines[i].trim()) li.push(lines[i]);
          i++;
        }
        out.push(list(li));
        continue;
      }
      var w2 = l.match(CALLOUT_WORD);
      var p = [];
      while (i < lines.length && lines[i].trim() && !/^\s*(#{1,6}\s|```|~~~|>|\|.*\|\s*$|(?:[-*+]|\d+[.)])\s+)/.test(lines[i])) p.push(lines[i++].trim());
      if (!p.length) { p.push(lines[i++].trim()); }
      if (w2) out.push(callout(w2[1], '', [p.join(' ').replace(CALLOUT_WORD, '')]));
      else out.push('<p>' + inline(p.join(' ')) + '</p>');
    }
    return out.join('\n');
  }

  // ---- document: title, lede, meta chips, then a card per ## section ---------------------
  var lines = md.replace(/\r\n?/g, '\n').split('\n');
  var title = document.title || 'Plan', lede = '', chips = [], i = 0;
  while (i < lines.length && !lines[i].trim()) i++;
  var t1 = lines[i] && lines[i].match(/^#\s+(.*)$/);
  if (t1) { title = t1[1]; i++; }
  // meta: "Key: value" lines (or a list of them) right after the title, and a first paragraph or quote as the lede
  var pre = [];
  while (i < lines.length && !/^##\s/.test(lines[i])) pre.push(lines[i++]);
  var rest = [];
  var META = /^(status|effort|estimate|owner|author|updated|date|version|scope|team|target|source|repos?|ticket|issue|priority|size|stage|deadline|due|reviewers?|sponsor)$/i;
  pre.forEach(function (l) {
    // "Key: value" lines become chips (a known key anywhere above the first section; another
    // only before any text), several on one line split by " · " or "  "
    var parts = l.split(/\s+[·•|]\s+(?=\*{0,2}[A-Z][\w /-]{1,24}\*{0,2}:)/), got = [];
    parts.forEach(function (p) {
      var m = p.match(/^\s*(?:[-*]\s+)?\*{0,2}([A-Z][\w /-]{1,24}?)\*{0,2}:\*{0,2}\s+(.{1,160})$/);
      if (m && !/[.!?]$/.test(m[2].trim()) && (META.test(m[1].trim()) || !rest.some(function (x) { return x.trim(); }))) got.push([m[1].trim(), m[2].trim()]);
    });
    if (got.length === parts.length && got.length && chips.length + got.length <= 10) chips = chips.concat(got);
    else rest.push(l);
  });
  while (rest.length && !rest[0].trim()) rest.shift();
  var firstPara = [];
  while (rest.length && rest[0].trim() && !/^\s*(\||```|[-*]\s)/.test(rest[0])) firstPara.push(rest.shift());
  lede = firstPara.join(' ').replace(/^\s*>\s?/, '').replace(/\n>\s?/g, ' ');
  var sections = [], cur = null, used = {};
  if (rest.some(function (l) { return l.trim(); })) sections.push(cur = { title: 'Overview', lines: rest });
  for (; i < lines.length; i++) {
    var h2 = lines[i].match(/^##\s+(.*)$/);
    if (h2) { sections.push(cur = { title: h2[1].replace(/\s*#+\s*$/, ''), lines: [] }); continue; }
    if (cur) cur.lines.push(lines[i]);
  }

  var toc = '', main = '';
  sections.forEach(function (s, n) {
    var num = s.title.match(/^\s*((?:\d+|[A-Z])(?:\.\d+)*)[.):]?\s+(.*)$/), label = num ? num[2] : s.title, mark = num ? num[1] : String(n + 1);
    var id = slug(label, used), summary = /^(summary|tl;?dr|overview|at a glance|executive summary)\b/i.test(plain(label));
    var subs = '';
    s.lines.forEach(function (l, k) {
      var h3 = l.match(/^###\s+(.*)$/);
      if (h3) { var sid = slug(plain(h3[1]), used); s.lines[k] = '### ' + h3[1] + ' {#' + sid + '}'; subs += '<li class="sub"><a href="#' + sid + '" data-sub="1">' + inline(plain(h3[1])) + '</a></li>'; }
    });
    toc += '<li><a href="#' + id + '"><span class="n">' + esc(mark) + '</span><span>' + inline(plain(label)) + '</span></a></li>' + subs;
    var body = blocks(s.lines).replace(/<h3>(.*?) \{#([\w-]+)\}<\/h3>/g, '<h3 id="$2">$1</h3>');
    main += '<section class="card' + (summary ? ' summary' : '') + '" id="' + id + '"><header><span class="n">' + esc(mark) + '</span><h2>' + inline(label) +
      '</h2>' + sbIcon('chevron-down', 'chev') + '</header><div class="body">' + body + '</div></section>';
  });

  var root = document.getElementById('sb-plan');
  root.innerHTML =
    '<div class="hero"><div class="kicker">Plan</div><h1>' + inline(title) + '</h1>' + (lede ? '<p class="lede">' + inline(lede) + '</p>' : '') +
    (chips.length ? '<div class="chips">' + chips.map(function (c) { return '<span class="chip">' + inline(c[0]) + ' <b>' + inline(c[1]) + '</b></span>'; }).join('') + '</div>' : '') + '</div>' +
    '<nav class="toc"><div class="tools"><input id="q" type="search" placeholder="Filter…" aria-label="Filter the plan"><button class="btn" id="fold" title="Collapse or expand every section">Collapse</button></div>' +
    '<ol>' + toc + '</ol><div class="progress" id="prog" hidden></div></nav>' +
    '<main>' + main + '<div class="empty" id="empty">Nothing matches.</div></main>';
  document.title = plain(title);
  if (location.hash) { var target = document.getElementById(decodeURIComponent(location.hash.slice(1))); if (target) setTimeout(function () { target.scrollIntoView(); }, 0); }

  // ---- interactions ---------------------------------------------------------------------
  var cards = [].slice.call(root.querySelectorAll('section.card'));
  cards.forEach(function (c) { c.querySelector('header').addEventListener('click', function () { c.classList.toggle('shut'); }); });
  // flows: a step that starts a new row gets no arrow into it (its number keeps the order); a
  // step below the one before it starts a row (steps are centred, so tops differ within a row)
  function flowRows() {
    root.querySelectorAll('.steps').forEach(function (st) {
      var prev = null;
      [].forEach.call(st.children, function (g) { g.classList.toggle('rs', !prev || g.offsetTop >= prev.offsetTop + prev.offsetHeight - 1); prev = g; });
    });
  }
  flowRows();
  if (window.ResizeObserver) new ResizeObserver(flowRows).observe(root); else window.addEventListener('resize', flowRows);
  document.getElementById('fold').addEventListener('click', function () {
    var shut = !cards.every(function (c) { return c.classList.contains('shut'); });
    cards.forEach(function (c) { c.classList.toggle('shut', shut); });
    this.textContent = shut ? 'Expand' : 'Collapse';
  });
  root.querySelectorAll('.toc a').forEach(function (a) {
    a.addEventListener('click', function (e) {
      var el = document.getElementById(a.getAttribute('href').slice(1));
      if (!el) return;
      e.preventDefault();
      var card = el.closest('section.card');
      if (card) card.classList.remove('shut');
      el.scrollIntoView({ block: 'start' });
      el.classList.remove('hl'); void el.offsetWidth; el.classList.add('hl');
    });
  });
  // scrollspy
  var links = {};
  root.querySelectorAll('.toc li:not(.sub) a').forEach(function (a) { links[a.getAttribute('href').slice(1)] = a; });
  function spy() {
    var best = null;
    cards.forEach(function (c) { if (!c.classList.contains('hide') && c.getBoundingClientRect().top < 120) best = c.id; });
    if (!best && cards[0]) best = cards[0].id;
    Object.keys(links).forEach(function (k) { links[k].classList.toggle('on', k === best); });
  }
  window.addEventListener('scroll', spy, { passive: true });
  spy();
  // tasks: tick, count
  function recount() {
    var all = root.querySelectorAll('ul.tasks input'), done = 0;
    root.querySelectorAll('ul.tasks').forEach(function (ul) {
      var b = ul.querySelectorAll('input'), d = ul.querySelectorAll('input:checked').length, bar = root.querySelector('.taskbar[data-for="' + ul.id + '"]');
      if (bar) { bar.querySelector('i').style.width = Math.round(100 * d / b.length) + '%'; bar.lastChild.textContent = d + ' of ' + b.length + ' done'; }
    });
    all.forEach(function (x) { if (x.checked) done++; x.closest('li').classList.toggle('done', x.checked); });
    var p = document.getElementById('prog');
    if (all.length) { p.hidden = false; p.innerHTML = '<b>' + done + '</b> of ' + all.length + ' tasks ticked<span class="meter"><i style="width:' + Math.round(100 * done / all.length) + '%"></i></span>'; }
  }
  root.addEventListener('change', function (e) { if (e.target.matches('ul.tasks input')) recount(); });
  recount();
  // tables: sort by a header click, switch table/cards
  root.querySelectorAll('.tbl').forEach(function (tb) {
    var dir = {};
    tb.querySelectorAll('th').forEach(function (th) {
      th.addEventListener('click', function () {
        var col = +th.getAttribute('data-col'), body = tb.querySelector('tbody'), rows = [].slice.call(body.rows);
        dir[col] = -(dir[col] || -1);
        var key = function (r) { var t = r.cells[col] ? r.cells[col].textContent.trim() : ''; var n = parseFloat(t.replace(/[^\d.-]/g, '')); return isNaN(n) ? t.toLowerCase() : n; };
        rows.sort(function (a, b) { var x = key(a), y = key(b); return (x > y ? 1 : x < y ? -1 : 0) * dir[col]; });
        rows.forEach(function (r) { body.appendChild(r); });
      });
    });
    var b = tb.querySelector('[data-view]');
    b.addEventListener('click', function () { var on = tb.classList.toggle('as-cards'); b.textContent = on ? 'Table view' : 'Card view'; });
  });
  // filter: sections, then table rows and cards, by text
  var q = document.getElementById('q');
  q.addEventListener('input', function () {
    var v = q.value.trim().toLowerCase(), any = false;
    cards.forEach(function (c) {
      var hit = !v || c.textContent.toLowerCase().indexOf(v) >= 0;
      c.classList.toggle('hide', !hit);
      if (hit) { any = true; if (v) c.classList.remove('shut'); }
      c.querySelectorAll('tbody tr, .rowcard').forEach(function (r) { r.style.display = !v || r.textContent.toLowerCase().indexOf(v) >= 0 ? '' : 'none'; });
    });
    document.getElementById('empty').style.display = any ? 'none' : 'block';
    spy();
  });
})();
