/* Switchboard plan page: renders the plan's markdown (in #sb-plan-src) into a structured,
   interactive page. In-house, no dependencies, no network, no storage. Every piece of the
   source is escaped: the page never runs or embeds what the plan says. */
(function () {
  'use strict';
  var src = document.getElementById('sb-plan-src');
  var md = src ? src.textContent : '';

  var esc = SBB.esc, inline = SBB.inline, plain = SBB.plain, tone = SBB.tone;
  function slug(s, used) { // (used: a map without a prototype, so a heading "Constructor" is free)
    var b = s.toLowerCase().replace(/<[^>]+>/g, '').replace(/&[a-z]+;/g, '').replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'section';
    var id = b, n = 2;
    while (used[id]) id = b + '-' + n++;
    used[id] = 1;
    return id;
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
    // a short table with a size column reads as steps: a badge, the title, the rest on a line
    // under it, risk-like pills and the size at the right (every cell is still shown)
    var sizeAt = kinds.indexOf('size'), stepish = sizeAt > 0 && n <= 6 && rows.length <= 15 && !long;
    var steps = '';
    if (stepish) {
      steps = rows.map(function (r, k) {
        var badge = String(k + 1), first = 0;
        if (n > 2 && r[0] && plain(r[0]).trim().length <= 3) { badge = plain(r[0]).trim(); first = 1; }
        var sub = [], right = '';
        for (var i = 0; i < n; i++) {
          if (i === first || (first === 1 && i === 0) || !r[i]) continue;
          if (i === sizeAt) {
            var tag = sizeTag(r[i]), restText = r[i].replace(/^\s*\**(XS|S|M|L|XL|XXL)\**\b\s*[·•|-]?\s*/i, '');
            if (tag) right += '<span class="size ' + tag.toLowerCase() + '">' + tag + '</span>';
            if (!tag || restText.trim()) sub.unshift(inline(tag ? restText : r[i]));
          } else if (kinds[i] === 'pill' && r[i].length < 22 && tone(r[i], head[i])) {
            right = '<span class="pill ' + tone(r[i], head[i]) + '">' + inline(r[i]) + '</span>' + right;
          } else sub.push(inline(r[i]));
        }
        return '<div class="srow"><span class="sn">' + esc(badge) + '</span><div class="stx"><b>' + inline(r[first] || '') + '</b>' +
          (sub.length ? '<small>' + sub.join(' · ') + '</small>' : '') + '</div><span class="sr">' + right + '</span></div>';
      }).join('');
    }
    var asCards = long && n >= 4, view = stepish ? ' as-steps' : asCards ? ' as-cards' : '';
    var t = '<div class="tbl' + view + '" id="' + id + '"><div class="bar"><span>' + rows.length + ' row' + (rows.length === 1 ? '' : 's') +
      '</span><span class="sp"></span><button class="btn" data-view="' + id + '"' + (stepish ? ' data-alt="as-steps"' : '') + '>' +
      (stepish || asCards ? 'Table view' : 'Card view') + '</button></div>' +
      '<div class="scroll"><table><thead><tr>' + head.map(function (h, i) { return '<th data-col="' + i + '">' + inline(h) + '<span class="s">↕</span></th>'; }).join('') +
      '</tr></thead><tbody>' + body + '</tbody>' + foot + '</table></div><div class="rows">' + cards + '</div>' +
      (stepish ? '<div class="steprows">' + steps + (foot ? '<div class="stot">' + foot.replace(/<\/?(tfoot|tr)>/g, '').replace(/<td>(.*?)<\/td>/g, function (m, x) { return x ? '<span>' + x + '</span>' : ''; }) + '</div>' : '') + '</div>' : '') + '</div>';
    // a long reference table (no sizes, no states) starts folded
    if (!stepish && rows.length > 8 && !kinds.some(function (k) { return k; }))
      t = '<details class="fold"><summary>' + sbIcon('chevron-down', 'chev') + '<span>' + inline(lastHeading || curSection || 'Reference') + ' (' + rows.length + ' rows)</span><span class="f">folded</span></summary>' + t + '</details>';
    return t;
  }
  var lastHeading = '', curSection = '';

  // the visual blocks (fenced: ```flow and the others): graphic/blocks.js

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
        var lang = fence[2].toLowerCase(), f = SBB.fence(lang);
        out.push(f ? f(body.filter(function (x) { return x.trim(); })) : '<pre><code>' + esc(body.join('\n')) + '</code></pre>');
        i = j + 1;
        continue;
      }
      var h = l.match(/^(#{3,6})\s+(.*)$/);
      if (h) { lastHeading = plain(h[2]).replace(/\s*\{#[\w-]+\}\s*$/, '').replace(/\s*#+\s*$/, ''); out.push('<h' + Math.min(h[1].length, 4) + '>' + inline(h[2].replace(/\s*#+\s*$/, '')) + '</h' + Math.min(h[1].length, 4) + '>'); i++; continue; }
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
  var sections = [], cur = null, used = Object.create(null);
  if (rest.some(function (l) { return l.trim(); })) sections.push(cur = { title: 'Overview', lines: rest });
  for (; i < lines.length; i++) {
    var h2 = lines[i].match(/^##\s+(.*)$/);
    if (h2) { sections.push(cur = { title: h2[1].replace(/\s*#+\s*$/, ''), lines: [] }); continue; }
    if (cur) cur.lines.push(lines[i]);
  }

  // ---- the lead: what the page opens on (facts, the decision, a flow), moved up out of its section
  // take(s, at): the block starting at line at of section s (a fence, a quote or a paragraph), cut out
  function take(s, at) {
    var L = s.lines, j = at + 1, f = L[at].match(/^\s*(```+|~~~+)/);
    if (f) { while (j < L.length && L[j].trim().indexOf(f[1]) !== 0) j++; j++; }
    else if (/^\s*>/.test(L[at])) while (j < L.length && /^\s*>/.test(L[j])) j++;
    else while (j < L.length && L[j].trim() && !/^\s*(#{1,6}\s|```|~~~|>|\|.*\|\s*$|(?:[-*+]|\d+[.)])\s+)/.test(L[j])) j++;
    return L.splice(at, Math.min(j, L.length) - at);
  }
  // find(test): the first section and line where test(line) holds, outside code
  function find(test, only) {
    for (var k = 0; k < sections.length; k++) {
      if (only && k !== only[0]) continue;
      var L = sections[k].lines, fence = null;
      for (var j = 0; j < L.length; j++) {
        var f = L[j].match(/^\s*(```+|~~~+)/);
        if (fence) { if (f && L[j].trim().indexOf(fence) === 0) fence = null; continue; }
        if (test(L[j], j, L)) return [k, j];
        if (f) fence = f[1];
      }
    }
    return null;
  }
  function secLabel(s) { var m = s.title.match(/^\s*(?:(?:\d+|[A-Z])(?:\.\d+)*)[.):]?\s+(.*)$/); return m ? m[1] : s.title; }
  var tiles = '', decision = '', flow = '';
  var summaryAt = sections.length && /^(summary|tl;?dr|overview|at a glance|executive summary)\b/i.test(plain(secLabel(sections[0]))) ? [0] : null;
  var at = summaryAt && find(function (l) { return /^\s*(```+|~~~+)\s*(stats|metrics|kpis)\s*$/i.test(l); }, summaryAt);
  if (at) tiles = blocks(take(sections[at[0]], at[1]));
  at = find(function (l, j, L) {
    if (/^\s*>/.test(l) && (j === 0 || !/^\s*>/.test(L[j - 1]))) { var q = l.replace(/^\s*>\s?/, ''), c = q.match(CALLOUT), w = q.match(CALLOUT_WORD); return (c && /decision/i.test(c[1])) || (w && /decision/i.test(w[1])); }
    return /^\s*\*\*decisions?:?\*\*/i.test(l) && (j === 0 || !L[j - 1].trim());
  });
  if (at) decision = blocks(take(sections[at[0]], at[1])).replace('class="callout', 'class="callout lead')
    .replace(/<div class="t">Decisions?<\/div>/, '').replace('<div>', '<div><div class="k">Decision for you</div>');
  at = find(function (l) { return /^\s*(```+|~~~+)\s*(flow|process)\s*$/i.test(l); });
  if (at) {
    var fl = take(sections[at[0]], at[1]), body = fl.slice(1, -1).filter(function (x) { return x.trim(); });
    var chain = body.length === 1 && !/^\s*[^:>|`]{1,40}:\s+/.test(body[0]) && !/\|/.test(body[0]);
    flow = '<div class="leadflow"><div class="cap">' + inline(secLabel(sections[at[0]])) + '</div>' + (chain ? '<div class="chain">' + body[0].split(/\s*(?:->|→|=>)\s*/).filter(function (g) { return g.trim(); }).map(function (g, k, all) {
      var st = g.match(/\s*[\(\[](new|changed|removed|done|now|current|blocked)[\)\]]\s*$/i), txt = st ? g.slice(0, st.index) : g;
      return '<span class="node2' + (st ? ' t-' + st[1].toLowerCase().replace('current', 'now') : k === all.length - 1 ? ' last' : '') + '">' + inline(txt.split(/\s*::\s*/)[0]) + '</span>' +
        (k < all.length - 1 ? sbIcon('arrow-right', 'arr') : '');
    }).join('') + '</div>' : blocks(fl)) + '</div>';
  }
  // a section the lead emptied goes
  sections = sections.filter(function (s) { return s.lines.some(function (l) { return l.trim(); }); });

  // header: title, status and version on one line; the plan's other fields as tiles (short ones)
  // or one line of meta, unless its summary has stats of its own
  var status = null, ver = '', facts = [], meta = [];
  chips.forEach(function (c) {
    if (/^(status|stage|state)$/i.test(c[0]) && !status) status = c;
    else if (/^(version|updated|date)$/i.test(c[0])) meta.push(c[1]);
    else if (!tiles && facts.length < 4 && plain(c[1]).length <= 22) facts.push(c);
    else meta.push(c[0] + ' ' + c[1]);
  });
  if (!tiles && facts.length < 2) { meta = facts.map(function (c) { return c[0] + ' ' + c[1]; }).concat(meta); facts = []; }
  if (facts.length) tiles = '<div class="facts">' + facts.map(function (c) {
    var t = tone(c[1], c[0]), sz = /^(size|effort|estimate)$/i.test(c[0]) && sizeTag(c[1]);
    var v = sz ? sz : c[1].replace(/\s*[·•]\s*.*$/, ''), more = sz ? c[1].replace(/^\s*\**(XS|S|M|L|XL|XXL)\**\b\s*[·•|-]?\s*/i, '') : c[1].slice(v.length).replace(/^\s*[·•]\s*/, '');
    return '<div class="fact"><b' + (t ? ' class="' + t + '"' : '') + '>' + inline(v) + '</b><span>' + inline(c[0].toLowerCase()) + (more ? ' · ' + inline(more) : '') + '</span></div>';
  }).join('') + '</div>';
  var root = document.getElementById('sb-plan');
  var version = root.getAttribute && root.getAttribute('data-version'), byYou = root.getAttribute && root.getAttribute('data-by') === 'user';
  if (version && +version > 0) ver = 'v' + (+version) + (byYou ? ' · edited by you' : '');
  else if (byYou) ver = 'edited by you';
  var lead = tiles + decision + flow;

  var toc = '', main = '';
  sections.forEach(function (s, n) {
    var num = s.title.match(/^\s*((?:\d+|[A-Z])(?:\.\d+)*)[.):]?\s+(.*)$/), label = num ? num[2] : s.title, mark = num ? num[1] : String(n + 1);
    var id = slug(label, used), summary = /^(summary|tl;?dr|overview|at a glance|executive summary)\b/i.test(plain(label));
    var ref = /^(reference|appendix|glossary|fields?|schema|field reference|raw data)\b/i.test(plain(label));
    curSection = plain(label); lastHeading = '';
    var subs = '';
    s.lines.forEach(function (l, k) {
      var h3 = l.match(/^###\s+(.*)$/);
      if (h3) { var sid = slug(plain(h3[1]), used); s.lines[k] = '### ' + h3[1] + ' {#' + sid + '}'; subs += '<li class="sub"><a href="#' + sid + '" data-sub="1">' + inline(plain(h3[1])) + '</a></li>'; }
    });
    toc += '<li><a href="#' + id + '"><span class="n">' + esc(mark) + '</span><span>' + inline(plain(label)) + '</span></a></li>' + subs;
    var body = blocks(s.lines).replace(/<h3>(.*?) \{#([\w-]+)\}<\/h3>/g, '<h3 id="$2">$1</h3>');
    main += '<section class="card' + (summary ? ' summary' : '') + (ref ? ' shut' : '') + '" id="' + id + '"><header><span class="n">' + esc(mark) + '</span><h2>' + inline(label) +
      '</h2>' + sbIcon('chevron-down', 'chev') + '</header><div class="body">' + body + '</div></section>';
  });

  root.innerHTML =
    '<header class="top"><div class="line"><h1>' + inline(title) + '</h1>' +
    (status ? '<span class="pill ' + (tone(status[1]) || 'info') + '">' + inline(status[1]) + '</span>' : '') +
    (ver ? '<span class="ver">' + esc(ver) + '</span>' : '') + '</div>' +
    (meta.length ? '<div class="meta">' + meta.map(inline).join('<i>·</i>') + '</div>' : '') +
    (lede ? '<p class="lede">' + inline(lede) + '</p>' : '') + '</header>' +
    '<nav class="toc"><div class="tools"><input id="q" type="search" placeholder="Filter…" aria-label="Filter the plan"><button class="btn" id="fold" title="Collapse or expand every section">Collapse</button></div>' +
    '<ol>' + toc + '</ol><div class="progress" id="prog" hidden></div></nav>' +
    '<main>' + (lead ? '<div class="opener">' + lead + '</div>' : '') + main + '<div class="empty" id="empty">Nothing matches.</div></main>';
  document.title = plain(title);
  if (location.hash) { var target = document.getElementById(decodeURIComponent(location.hash.slice(1))); if (target) setTimeout(function () { target.scrollIntoView(); }, 0); }

  // ---- interactions ---------------------------------------------------------------------
  var cards = [].slice.call(root.querySelectorAll('section.card'));
  cards.forEach(function (c) { c.querySelector('header').addEventListener('click', function () { c.classList.toggle('shut'); }); });
  // the flows' rows and the diagrams' arrows, now and whenever the page's size changes (a resize,
  // a section opened, a font that arrived): once a frame at most. Drawing them changes no size,
  // so the observer doesn't call itself.
  var framed = false;
  function relayout() {
    if (framed) return;
    framed = true;
    requestAnimationFrame(function () { framed = false; SBB.layout(root); });
  }
  SBB.layout(root);
  if (window.ResizeObserver) new ResizeObserver(relayout).observe(root); else window.addEventListener('resize', relayout);
  if (document.fonts && document.fonts.ready) document.fonts.ready.then(relayout);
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
    var dir = {}, tbody = tb.querySelector('tbody');
    var alts = [tb.querySelector('.rows'), tb.querySelector('.steprows')].filter(Boolean).map(function (box) { return [box, [].slice.call(box.querySelectorAll('.rowcard, .srow'))]; });
    [].slice.call(tbody.rows).forEach(function (r, k) { r.setAttribute('data-i', k); });
    tb.querySelectorAll('th').forEach(function (th) {
      th.addEventListener('click', function () {
        var col = +th.getAttribute('data-col'), body = tb.querySelector('tbody'), rows = [].slice.call(body.rows);
        dir[col] = -(dir[col] || -1);
        var key = function (r) { var t = r.cells[col] ? r.cells[col].textContent.trim() : ''; var n = parseFloat(t.replace(/[^\d.-]/g, '')); return isNaN(n) ? t.toLowerCase() : n; };
        rows.sort(function (a, b) { var x = key(a), y = key(b); return (x > y ? 1 : x < y ? -1 : 0) * dir[col]; });
        rows.forEach(function (r) { body.appendChild(r); });
        alts.forEach(function (a) {
          var tot = a[0].querySelector('.stot');
          rows.forEach(function (r) { var el = a[1][+r.getAttribute('data-i')]; if (el) a[0].insertBefore(el, tot); });
        });
      });
    });
    var b = tb.querySelector('[data-view]');
    var alt = b.getAttribute('data-alt') || 'as-cards', name = alt === 'as-steps' ? 'Step view' : 'Card view';
    b.addEventListener('click', function () { var on = tb.classList.toggle(alt); b.textContent = on ? 'Table view' : name; });
  });
  // filter: sections, then table rows and cards, by text
  var q = document.getElementById('q');
  q.addEventListener('input', function () {
    var v = q.value.trim().toLowerCase(), any = false, opener = root.querySelector('.opener');
    if (opener) { var lit = !v || opener.textContent.toLowerCase().indexOf(v) >= 0; opener.classList.toggle('hide', !lit); any = any || lit; }
    cards.forEach(function (c) {
      var hit = !v || c.textContent.toLowerCase().indexOf(v) >= 0;
      c.classList.toggle('hide', !hit);
      if (hit) { any = true; if (v) { c.classList.remove('shut'); c.querySelectorAll('details.fold').forEach(function (d) { d.open = true; }); } }
      c.querySelectorAll('tbody tr, .rowcard, .srow').forEach(function (r) { r.style.display = !v || r.textContent.toLowerCase().indexOf(v) >= 0 ? '' : 'none'; });
    });
    document.getElementById('empty').style.display = any ? 'none' : 'block';
    spy();
  });
})();
