/* Switchboard graphics: draws a graphic (a store screenshot, a feature graphic, an infographic, a
   diagram) from a short source the agent writes, with the plan blocks (blocks.js) for its visuals.
   graphic/tool.ts puts icons.js, blocks.js and this file in one page with the source (#sb-src) and
   its pictures (SB_ASSETS: path → data URI); location.hash "#p=N" picks the page to draw. When it's
   drawn, window.SB_REPORT holds { w, h, problems: [...] }: what doesn't fit, what's clipped, what's
   blurry. Nothing the source says runs: text goes through SBB.inline (escaped).

   Source: pages split by a line "---"; in a page, "key: value" settings, "# Title", a paragraph
   (the subtitle) and fenced blocks. Settings carry over to later pages unless set again: size,
   theme, accent, font, brand, logo, device. */
(function () {
  'use strict';
  var inline = SBB.inline, esc = SBB.esc;

  var SIZES = {
    phone: [1080, 1920], story: [1080, 1920], portrait: [1080, 1350], square: [1080, 1080], wide: [1920, 1080], slide: [1920, 1080],
    feature: [1024, 500], og: [1200, 630], banner: [1500, 500], tablet: [1600, 2560]
  };
  // themes: page colours for the blocks (the plan page's names) and the graphic's own
  var THEMES = {
    midnight: { dark: 1, bg: '#0b1020', bg2: '#151b34', surface: '#161d33', surface2: '#1e2742', text: '#c9d2ea', strong: '#f4f6fd', muted: '#8a95b5', line: '#2a3454', accent: '#7c9cff', glow: ['#4f6bff', '#9b5cff', '#22d3ee'], font: 'Sora' },
    aurora: { dark: 1, bg: '#06141a', bg2: '#0b2530', surface: '#0f242d', surface2: '#15313c', text: '#c6e3e6', strong: '#f0fbfb', muted: '#7ea3aa', line: '#1f3d47', accent: '#34d399', glow: ['#10b981', '#06b6d4', '#a855f7'], font: 'Manrope' },
    sunset: { dark: 1, bg: '#1a0b1f', bg2: '#2e1030', surface: '#2a1230', surface2: '#36193c', text: '#f0d6e4', strong: '#fff5fa', muted: '#b78aa3', line: '#4a2648', accent: '#ff8a5b', glow: ['#ff5f6d', '#ffc371', '#c445ff'], font: 'Sora' },
    ocean: { dark: 0, bg: '#eef5ff', bg2: '#dbeafe', surface: '#ffffff', surface2: '#eef3fb', text: '#29405e', strong: '#0b1b33', muted: '#61779a', line: '#d4e0f2', accent: '#2563eb', glow: ['#60a5fa', '#a78bfa', '#22d3ee'], font: 'Manrope' },
    paper: { dark: 0, bg: '#f7f3ea', bg2: '#efe7d6', surface: '#fffdf8', surface2: '#f3ede0', text: '#3b352b', strong: '#1d1a14', muted: '#7d7464', line: '#e3d9c6', accent: '#d9480f', glow: ['#f59f00', '#e8590c', '#74b816'], font: 'Inter' },
    mint: { dark: 0, bg: '#effcf6', bg2: '#d3f9e7', surface: '#ffffff', surface2: '#eefaf4', text: '#20453a', strong: '#0b2a20', muted: '#5f8577', line: '#cdeee0', accent: '#0e9f6e', glow: ['#34d399', '#60a5fa', '#fbbf24'], font: 'Manrope' },
    candy: { dark: 0, bg: '#fff1f8', bg2: '#f3e8ff', surface: '#ffffff', surface2: '#fbf0fa', text: '#4a2a4f', strong: '#2a0f30', muted: '#8f6b94', line: '#f0d9ee', accent: '#d946ef', glow: ['#f472b6', '#a78bfa', '#38bdf8'], font: 'Sora' },
    mono: { dark: 0, bg: '#fafafa', bg2: '#eeeeee', surface: '#ffffff', surface2: '#f2f2f2', text: '#333333', strong: '#0a0a0a', muted: '#737373', line: '#e2e2e2', accent: '#111111', glow: ['#d4d4d4', '#a3a3a3', '#e5e5e5'], font: 'Inter' },
    carbon: { dark: 1, bg: '#0a0a0b', bg2: '#141416', surface: '#161618', surface2: '#1f1f22', text: '#cfcfd4', strong: '#fafafa', muted: '#8b8b93', line: '#2a2a2e', accent: '#f5c542', glow: ['#f5c542', '#f97316', '#6366f1'], font: 'Inter' }
  };
  var FONTS = { sora: 'Sora', inter: 'Inter', manrope: 'Manrope', montserrat: 'Montserrat', lato: 'Lato', 'open sans': 'Open Sans', bebas: 'Bebas Neue', 'league spartan': 'League Spartan', comfortaa: 'Comfortaa' };
  var KEYS = /^(size|theme|accent|font|brand|logo|layout|kicker|image|device|url|note|badges|footer|align)$/i;
  var CARRY = ['size', 'theme', 'accent', 'font', 'brand', 'logo', 'device'];

  function parse(src) {
    var pages = [], cur = null, fence = null, body = [], prev = {};
    function start() { cur = { set: {}, notes: [], title: '', sub: [], blocks: [] }; pages.push(cur); }
    start();
    src.replace(/\r\n?/g, '\n').split('\n').forEach(function (l) {
      if (fence) {
        if (l.trim().indexOf(fence.mark) === 0) { cur.blocks.push({ lang: fence.lang, lines: body.filter(function (x) { return x.trim(); }) }); fence = null; body = []; }
        else body.push(l);
        return;
      }
      var f = l.match(/^\s*(```+|~~~+)\s*([\w-]*)/);
      if (f) { fence = { mark: f[1], lang: f[2].toLowerCase() }; return; }
      if (/^\s*-{3,}\s*$/.test(l)) { start(); return; }
      var t = l.match(/^\s*#\s+(.+)$/);
      if (t) { cur.title = t[1].trim(); return; }
      var k = l.match(/^\s*([A-Za-z]+)\s*:\s*(.*)$/);
      if (k && KEYS.test(k[1])) {
        var key = k[1].toLowerCase(), v = k[2].trim();
        if (key === 'note') cur.notes.push(v); else cur.set[key] = v;
        return;
      }
      if (l.trim()) cur.sub.push(l.trim());
    });
    if (fence) cur.blocks.push({ lang: fence.lang, lines: body.filter(function (x) { return x.trim(); }) });
    pages = pages.filter(function (p) { return p.title || p.sub.length || p.blocks.length || p.set.image; });
    pages.forEach(function (p) {
      CARRY.forEach(function (k) { if (p.set[k] === undefined && prev[k] !== undefined) p.set[k] = prev[k]; });
      CARRY.forEach(function (k) { if (p.set[k] !== undefined) prev[k] = p.set[k]; });
    });
    return pages;
  }

  function sizeOf(s) {
    var m = String(s || '').toLowerCase().match(/^(\d{2,4})\s*[x×]\s*(\d{2,4})$/);
    if (m) return [Math.min(4096, Math.max(64, +m[1])), Math.min(4096, Math.max(64, +m[2]))];
    return sbOwn(SIZES, String(s || '').toLowerCase()) || SIZES.phone;
  }
  function hex(c) { return /^#([0-9a-f]{3}|[0-9a-f]{6})$/i.test(String(c || '').trim()) ? String(c).trim() : ''; }

  // a picture from the source: a path the tool inlined, or nothing
  function asset(p) { return sbOwn(window.SB_ASSETS || {}, String(p || '').trim()) || ''; }

  function deviceHTML(kind, img, url, title) {
    var pic = img ? '<img class="shot" src="' + img + '" alt="">' : '<div class="shot none"></div>';
    if (kind === 'browser') return '<div class="dev browser"><div class="bar"><i></i><i></i><i></i><span class="url">' + sbIcon('lock') + esc(url || '') + '</span></div><div class="scr">' + pic + '</div></div>';
    if (kind === 'laptop') return '<div class="dev laptop"><div class="lid"><div class="scr">' + pic + '</div></div><div class="base"></div></div>';
    if (kind === 'window') return '<div class="dev window"><div class="bar"><i></i><i></i><i></i><span class="wt">' + esc(title || '') + '</span></div><div class="scr">' + pic + '</div></div>';
    if (kind === 'none' || kind === 'plain') return '<div class="dev plain"><div class="scr">' + pic + '</div></div>';
    return '<div class="dev phone"><div class="scr">' + pic + '<span class="island"></span></div></div>';
  }

  var ANCHOR = { 'top-left': [0.22, 0.14], top: [0.5, 0.12], 'top-right': [0.78, 0.14], left: [0.2, 0.5], center: [0.5, 0.5], right: [0.8, 0.5],
    'bottom-left': [0.22, 0.84], bottom: [0.5, 0.86], 'bottom-right': [0.78, 0.84] };

  function draw(page, pic) {
    var set = page.set, size = sizeOf(set.size), W = size[0], H = size[1];
    var theme = sbOwn(THEMES, String(set.theme || '').toLowerCase()) || THEMES.midnight, accent = hex(set.accent) || theme.accent;
    // (a brand's accent colours the glows and the headline's gradient too, in its own hue: a green
    // brand on midnight isn't green running into the theme's violet; the theme keeps its surfaces)
    var glow = hex(set.accent) ? [accent, 'color-mix(in oklab, ' + accent + ' 80%, ' + theme.strong + ')', 'color-mix(in oklab, ' + accent + ' 70%, ' + theme.muted + ')'] : theme.glow;
    var font = sbOwn(FONTS, String(set.font || '').toLowerCase()) || theme.font;
    var img = asset(set.image);
    // (no device named: the picture's shape says which: a tall screen is a phone's)
    var device = String(set.device || (img ? (pic && pic.h > pic.w * 1.25 ? 'phone' : pic ? 'browser' : W < H ? 'phone' : 'browser') : '')).toLowerCase();
    var portrait = H > W * 1.1, landscape = W > H * 1.3;
    var layout = String(set.layout || '').toLowerCase();
    var shows = !!(img || set.image || page.blocks.length);
    if (!/^(card|banner|poster|center)$/.test(layout) || !shows) {
      // (nothing to show beside or under the text: the text in the middle; a layout named for a
      // picture that isn't there is said in the report)
      if (layout && layout !== 'center' && !shows) page.unused = layout;
      // (one block beside the text only on a strip, twice as wide as tall: on a 1200×630 card it would be shrunk to fit beside the headline)
      layout = !shows ? 'center' : landscape && (img || set.image || (page.blocks.length <= 1 && W > H * 2)) ? 'banner' : portrait && (img || set.image) ? 'card' : 'poster';
    }
    var u = Math.sqrt(W * H) / 1440;
    var root = document.getElementById('gx');
    var vars = ['--bg:' + theme.bg, '--bg2:' + theme.bg2, '--surface:' + theme.surface, '--surface2:' + theme.surface2, '--text:' + theme.text, '--strong:' + theme.strong,
      '--muted:' + theme.muted, '--line:' + theme.line, '--accent:' + accent, '--on-accent:' + (theme.dark ? '#0b0d14' : '#ffffff'), '--g1:' + glow[0], '--g2:' + glow[1], '--g3:' + glow[2],
      '--font:"' + font + '", Inter, "Noto Sans", sans-serif', '--body:Inter, "Noto Sans", sans-serif', '--u:' + u.toFixed(4), 'width:' + W + 'px', 'height:' + H + 'px'];
    var brand = set.brand ? '<div class="brand">' + (asset(set.logo) ? '<img src="' + asset(set.logo) + '" alt="">' : '') + '<span>' + inline(set.brand) + '</span></div>' : '';
    var badges = set.badges ? '<div class="badges">' + set.badges.split(/\s*[·•|,]\s*/).filter(Boolean).map(function (b) { return '<span class="badge">' + sbIcon('check') + inline(b) + '</span>'; }).join('') + '</div>' : '';
    var head = '<header class="gx-h">' + (layout === 'poster' || layout === 'center' ? '' : brand) + (set.kicker ? '<div class="kicker">' + inline(set.kicker) + '</div>' : '') +
      (page.title ? '<h1>' + inline(page.title) + '</h1>' : '') + (page.sub.length ? '<p class="sub">' + inline(page.sub.join(' ')) + '</p>' : '') + badges + '</header>';
    var vis = '';
    if (img || set.image) vis = '<div class="stage">' + deviceHTML(device, img, set.url, page.title) + '</div>';
    else if (page.blocks.length) vis = '<div class="blocks"><div class="bz">' + page.blocks.map(function (b) {
      var f = SBB.fence(b.lang);
      return f ? f(b.lines.slice()) : '<pre>' + esc(b.lines.join('\n')) + '</pre>';
    }).join('') + '</div></div>';
    var foot = (layout === 'poster' || layout === 'center') && (brand || set.footer) ? '<footer class="gx-f">' + brand + (set.footer ? '<span class="ft">' + inline(set.footer) + '</span>' : '') + '</footer>' :
      set.footer ? '<footer class="gx-f"><span class="ft">' + inline(set.footer) + '</span></footer>' : '';
    root.className = 'gx L-' + layout + (theme.dark ? ' dark' : ' light') + (String(set.align || '').toLowerCase() === 'center' ? ' A-center' : '') + (img ? ' has-img' : '') + ' D-' + (device || 'none');
    root.setAttribute('style', vars.join(';'));
    root.innerHTML = '<div class="gx-bg"><i class="g1"></i><i class="g2"></i><i class="g3"></i><span class="dots"></span></div>' +
      '<div class="gx-in">' + head + (vis ? '<div class="gx-v">' + vis + '<svg class="notes-w"></svg></div>' : '') + foot + '</div>';
    return { W: W, H: H, layout: layout, device: device, notes: page.notes, u: u };
  }

  // ---- fit: type, the blocks' scale, the device's size; then the checks ----------------------
  function fit(g) {
    var root = document.getElementById('gx'), problems = [];
    var h1 = root.querySelector('h1'), sub = root.querySelector('.sub'), v = root.querySelector('.gx-v');
    var lines = 3, base = g.layout === 'banner' ? 64 : 86, min = base * 0.5;
    if (h1) {
      var fs = base * g.u * (h1.textContent.length < 22 ? 1.12 : 1);
      h1.style.fontSize = fs + 'px';
      while (fs > min * g.u && (h1.scrollHeight > fs * 1.12 * lines + 2 || h1.scrollWidth > h1.clientWidth + 1)) { fs -= 2; h1.style.fontSize = fs + 'px'; }
      if (h1.scrollHeight > fs * 1.12 * lines + 2) problems.push('the title takes more than ' + lines + ' lines at the smallest size: shorten it (' + h1.textContent.length + ' characters)');
    }
    if (sub && sub.scrollHeight > parseFloat(getComputedStyle(sub).lineHeight) * 4 + 2) problems.push('the subtitle is over 4 lines: keep it to one or two short sentences');
    var bz = root.querySelector('.bz');
    if (bz && v) {
      // laid out at a fixed width (portrait 480 px, square 640, landscape 860: the blocks' own breakpoints), then
      // scaled to fill the space: as wide as it is, or as tall, whichever comes first (zoom: measured
      // with getBoundingClientRect, which is the drawn size)
      var avail = v.clientHeight, width = v.clientWidth, L = g.W > g.H * 1.2 ? 860 : g.H > g.W * 1.2 ? 480 : 640, z;
      var at = function (w) {
        bz.style.zoom = 1; bz.style.width = w + 'px';
        SBB.layout(bz); // (a diagram takes the room its labels need: before it's measured)
        var natural = bz.getBoundingClientRect().height || 1;
        z = Math.min(width / w, avail / natural, 2.6);
        bz.style.zoom = z;
        SBB.layout(bz);
        var tight = 0;
        root.querySelectorAll('.diagram').forEach(function (d) { tight += +d.getAttribute('data-tight') || 0; });
        return labelProblems(root).length * 10 + tight;
      };
      // (a diagram whose labels have no room between its things, or not all in one lane over a row, is laid out wider, so a little
      // smaller, in two steps: not across the width where its columns become rows)
      var tries = L > 560 ? [L, Math.round(L * 1.15), Math.round(L * 1.3)] : [L], counts = [], pick = 0;
      for (var ti = 0; ti < tries.length; ti++) { counts.push(at(tries[ti])); if (counts[ti] < counts[pick]) pick = ti; if (!counts[ti]) break; }
      if (pick !== counts.length - 1) at(tries[pick]);
      var drawn = bz.getBoundingClientRect().height;
      // (blocks shorter than their space, under a header: right under it, the two in the middle of
      // the page together, not the blocks alone in the middle of what the header left)
      if (drawn < avail - 1 && g.layout !== 'banner') { v.style.flex = 'none'; v.style.height = Math.ceil(drawn) + 'px'; root.classList.add('fit-v'); avail = Math.ceil(drawn); }
      if (drawn > avail + 1) problems.push('the blocks don\'t fit (' + Math.round(drawn) + ' of ' + avail + ' px tall): fewer items or shorter words, or a taller size');
      if (z < 1.25 * g.u) problems.push('the blocks are scaled to ' + Math.round(z * 100) + '% to fit, so their text reads small: put fewer items on this page or split it in two');
    }
    var dev = root.querySelector('.dev');
    if (dev && v) {
      var aw = v.clientWidth, ah = v.clientHeight, ratio = g.device === 'phone' ? 0.48 : g.device === 'laptop' ? 1.6 : 1.45, bleed = g.layout === 'card' && g.device === 'phone';
      var shot = dev.querySelector('img.shot');
      // (the frame takes the picture's shape: nothing of it is cut off at the sides)
      if (shot && shot.naturalWidth) {
        var pr = shot.naturalWidth / shot.naturalHeight;
        ratio = g.device === 'phone' ? Math.max(0.42, Math.min(0.62, pr)) : Math.max(0.5, Math.min(2.4, g.device === 'laptop' ? pr * 1.1 : g.device === 'plain' ? pr : pr * 0.94));
      }
      var dh = ah * (bleed ? 1.12 : 0.96), dw = dh * ratio;
      if (dw > aw * (g.device === 'phone' ? 0.78 : 0.98)) { dw = aw * (g.device === 'phone' ? 0.78 : 0.98); dh = dw / ratio; }
      dev.style.width = dw + 'px'; dev.style.height = dh + 'px';
      if (shot) {
        if (!shot.naturalWidth) problems.push('the picture didn\'t load: give a PNG, JPEG or WebP path under /work');
        else if (shot.naturalWidth < shot.clientWidth * 0.7) problems.push('the picture is ' + shot.naturalWidth + ' px wide but shows at ' + Math.round(shot.clientWidth) + ': it looks blurry; take it at a larger size (or scale 2)');
      }
      notes(g, v, dev, problems);
    }
    // everything inside the canvas, nothing on top of anything else (but a phone's bleed off the bottom)
    var page = root.getBoundingClientRect(), parts = [].slice.call(root.querySelectorAll('.gx-h > *, .gx-f, .note'));
    parts.forEach(function (el) {
      var r = el.getBoundingClientRect();
      if (r.left < page.left - 1 || r.right > page.right + 1 || r.top < page.top - 1 || r.bottom > page.bottom + 1) problems.push(what(el) + ' goes past the edge of the graphic');
    });
    var h = root.querySelector('.gx-h'), f = root.querySelector('.gx-f');
    if (h && v && overlap(h.getBoundingClientRect(), v.getBoundingClientRect())) problems.push('the header runs into the picture: shorten the title or subtitle');
    if (f && v && overlap(f.getBoundingClientRect(), v.getBoundingClientRect())) problems.push('the footer runs into the picture');
    var ns = [].slice.call(root.querySelectorAll('.note'));
    ns.forEach(function (a, i) { ns.slice(i + 1).forEach(function (b) { if (overlap(a.getBoundingClientRect(), b.getBoundingClientRect())) problems.push('notes "' + a.textContent + '" and "' + b.textContent + '" overlap: anchor them apart'); }); });
    // a diagram is things and the arrows between them
    root.querySelectorAll('.diagram').forEach(function (d) {
      if ((d.getAttribute('data-edges') || '[]') === '[]') problems.push('the diagram has no arrows: add lines "A -> B : label" between its things (names as written in "kind: Name")');
    });
    labelProblems(root).forEach(function (p) { problems.push(p); });
    // text cut off inside the blocks (a name that doesn't fit its box)
    root.querySelectorAll('.node, .stat .v, .dt, .cx, .bl, .part, .badge').forEach(function (el) {
      if (el.scrollWidth > el.clientWidth + 2) problems.push(what(el) + ' is cut off: shorten it');
    });
    return problems;
  }
  // a diagram's arrow labels, measured as drawn (not as blocks.js placed them): one on a thing (its
  // picture, its name, its detail), on another label or an arrowhead, cut off at the diagram's edge,
  // or further from its arrow than a caption sits
  function labelProblems(root) {
    var problems = [];
    root.querySelectorAll('.diagram').forEach(function (d) {
      var ls = [].slice.call(d.querySelectorAll('.dl')), on = {};
      var box = d.getBoundingClientRect(), svg = d.querySelector('svg.dw'), sb = svg.getBoundingClientRect(), ds = d.offsetWidth ? box.width / d.offsetWidth : 1;
      // (every arrow as drawn: points along it, in the page's px)
      var arrows = [].map.call(svg.querySelectorAll('path[data-k]'), function (p) {
        var len = p.getTotalLength(), pts = [];
        for (var j = 0; j <= 40; j++) { var pt = p.getPointAtLength(len * j / 40); pts.push([sb.left + pt.x * ds, sb.top + pt.y * ds]); }
        return { k: p.getAttribute('data-k'), pts: pts, heads: [pts[40]].concat(p.getAttribute('marker-start') ? [pts[0]] : []) };
      });
      ls.forEach(function (l, i) {
        var r = l.getBoundingClientRect();
        arrows.forEach(function (a) {
          if (a.heads.some(function (h) { return h[0] > r.left && h[0] < r.right && h[1] > r.top && h[1] < r.bottom; })) problems.push('the arrow label ' + what(l) + ' covers an arrowhead: shorten the label, or give the diagram fewer things or a larger size');
          if (a.k !== l.getAttribute('data-k')) return;
          var far = Infinity;
          a.pts.forEach(function (pt) { var dx = Math.max(r.left - pt[0], 0, pt[0] - r.right), dy = Math.max(r.top - pt[1], 0, pt[1] - r.bottom); far = Math.min(far, Math.sqrt(dx * dx + dy * dy)); });
          if (far > 16 * ds) problems.push('the arrow label ' + what(l) + ' is too far from its arrow (' + Math.round(far / ds) + ' px): shorten the label, or give the diagram fewer things or a larger size');
        });
        if (r.left < box.left - 1 || r.right > box.right + 1 || r.top < box.top - 1 || r.bottom > box.bottom + 1) problems.push('the arrow label ' + what(l) + ' is cut off at the diagram\'s edge: shorten it, or give the diagram fewer things or a larger size');
        [].forEach.call(d.querySelectorAll('.dn'), function (n) {
          var hit = [].some.call(n.querySelectorAll('.dp, .dp .pa i, .dt, small'), function (el) { var o = el.getBoundingClientRect(); return o.width && o.height && overlap(r, o); });
          if (hit) problems.push('the arrow label ' + what(l) + ' covers ' + what(n.querySelector('.dt') || n) + ': shorten the label, or give the diagram fewer things, a page of its own or a larger size');
        });
        ls.slice(i + 1).forEach(function (m) { if (overlap(r, m.getBoundingClientRect())) problems.push('the arrow labels ' + what(l) + ' and ' + what(m) + ' overlap: shorten them, or give the diagram fewer arrows or a larger size'); });
      });
    });
    return problems;
  }
  function overlap(a, b) { return a.left < b.right - 1 && b.left < a.right - 1 && a.top < b.bottom - 1 && b.top < a.bottom - 1; }
  function what(el) { var t = (el.textContent || '').trim().replace(/\s+/g, ' '); return t ? '"' + (t.length > 40 ? t.slice(0, 40) + '…' : t) + '"' : 'the ' + (el.className || el.tagName.toLowerCase()); }

  // notes on the picture: a label beside the device, an arrow to its place on the screen
  function notes(g, v, dev, problems) {
    if (!g.notes.length) return;
    var svg = v.querySelector('svg.notes-w'), vb = v.getBoundingClientRect(), db = dev.getBoundingClientRect(), out = '', used = { l: [], r: [] };
    g.notes.forEach(function (n, i) {
      var m = n.match(/^\s*([a-z-]+)\s*\|\s*(.+)$/i), where = m && sbOwn(ANCHOR, m[1].toLowerCase()) ? m[1].toLowerCase() : null, text = m ? m[2] : n;
      if (!where) { problems.push('note "' + n + '": start it with a place and a bar, e.g. "top-right | Agents report here" (top-left, top, top-right, left, center, right, bottom-left, bottom, bottom-right)'); where = 'center'; }
      var a = ANCHOR[where], px = db.left - vb.left + a[0] * db.width, py = db.top - vb.top + a[1] * db.height;
      var side = a[0] < 0.5 ? 'l' : a[0] > 0.5 ? 'r' : (i % 2 ? 'l' : 'r');
      var el = document.createElement('div');
      el.className = 'note ' + side;
      el.innerHTML = '<b>' + (i + 1) + '</b><span>' + inline(text) + '</span>';
      v.appendChild(el);
      var w = el.offsetWidth, h = el.offsetHeight, gap = 18 * g.u;
      var x = side === 'l' ? Math.max(8, db.left - vb.left - w * 0.55) : Math.min(v.clientWidth - w - 8, db.right - vb.left - w * 0.45), y = py - h / 2;
      used[side].forEach(function (o) { if (y < o + gap && y + h > o - h - gap) y = o + gap; });
      y = Math.max(4, Math.min(v.clientHeight - h - 4, y));
      used[side].push(y + h);
      el.style.left = x + 'px'; el.style.top = y + 'px';
      var ex = side === 'l' ? x + w : x, ey = y + h / 2;
      out += '<path d="M' + ex + ',' + ey + ' C' + (ex + px) / 2 + ',' + ey + ' ' + (ex + px) / 2 + ',' + py + ' ' + px + ',' + py + '"/><circle cx="' + px + '" cy="' + py + '" r="' + 7 * g.u + '"/>';
    });
    svg.setAttribute('width', v.clientWidth); svg.setAttribute('height', v.clientHeight);
    svg.innerHTML = out;
  }

  var src = document.getElementById('sb-src');
  var pages = parse(src ? JSON.parse(src.textContent) : '');
  var n = Math.max(0, (parseInt((location.hash.match(/p=(\d+)/) || [])[1], 10) || 1) - 1);
  window.SB_SIZES = pages.map(function (p) { return sizeOf(p.set.size); });
  if (!pages.length) { window.SB_REPORT = { w: 1080, h: 1920, problems: ['nothing to draw: give a "# Title", a paragraph, an image: or a fenced block'] }; return; }
  var page = pages[Math.min(n, pages.length - 1)], g;
  var done = function () {
    var problems = fit(g);
    if (!page.title && !page.blocks.length) problems.push('the page has no title');
    if (page.unused) problems.push('layout: ' + page.unused + ' has nothing to show beside the text: add an image: line or a block (drawn as centred text for now)');
    window.SB_REPORT = { w: g.W, h: g.H, layout: g.layout, problems: problems.filter(function (p, i, a) { return a.indexOf(p) === i; }) };
  };
  // the page's picture first (its shape picks the device), then the page, its pictures and fonts
  // (sizes are measured, so after both)
  var first = new Image(), src0 = asset(page.set.image);
  (src0 ? (first.src = src0, first.decode().then(function () { return { w: first.naturalWidth, h: first.naturalHeight }; }, function () { return null; })) : Promise.resolve(null)).then(function (pic) {
    g = draw(page, pic);
    return Promise.all([].slice.call(document.images).map(function (i) { return i.decode().catch(function () {}); }).concat([document.fonts ? document.fonts.ready : 0]));
  }).then(done, function (e) { var z = sizeOf(page.set.size); window.SB_REPORT = { w: z[0], h: z[1], problems: ['the graphic didn\'t draw: ' + e] }; });
})();
