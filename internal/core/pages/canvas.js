
(function () {
  'use strict';
  var vp = document.getElementById('viewport'), world = document.getElementById('world');
  // The viewport is a native scroller: a pan is the browser's own scrolling. #pan places the world
  // inside the scroll area, #world is scaled inside it, and #sbSpace (empty) gives the area its size.
  var pan = document.createElement('div');
  pan.id = 'pan';
  world.parentNode.insertBefore(pan, world);
  pan.appendChild(world);
  var space = document.createElement('div');
  space.id = 'sbSpace';
  vp.insertBefore(space, pan);
  // The chrome after the artboards is found by its place (an app's markup may use these ids too),
  // else as the last element with its id: an artboard that left a tag open moves it elsewhere.
  function chrome(sel, id) {
    var el = document.querySelector(sel), all;
    if (el) return el;
    all = document.querySelectorAll('[id="' + id + '"]');
    return all.length ? all[all.length - 1] : null;
  }
  var marquee = chrome('#viewport > #marquee', 'marquee'), tabs = document.getElementById('tabs'), bar = document.getElementById('bar');
  var pick = document.getElementById('boardPick'), zoomEl = document.getElementById('zoom');
  var fb = chrome('body > #fb', 'fb'), chips = chrome('#fb > #chips', 'chips'), payload = chrome('#fb > #payload', 'payload');
  var boards = [], regionEls = [], selected = [], notes = {}, hosted = false;
  // The tool (Move pans, Comment picks the part of the design clicked) and what an app that hosts
  // the canvas takes (level: 0 none, 1 an app that keeps its own list of picks, 2 one that opens
  // a comment on the part clicked: see the bridge below).
  var tool = 'pan', level = 0, active = null, hoverT = null;
  // Over the artboards, in the scroll area: the outline under the pointer, the part being
  // commented on, and the pins on the parts commented on (canvas.css).
  var over = document.createElement('div');
  over.id = 'sbOver';
  function overBox(id) {
    var d = document.createElement('div'); d.id = id; d.className = 'sb-box';
    over.appendChild(d);
    return d;
  }
  var hoverBox = overBox('sbHover'), activeBox = overBox('sbActive');
  var hoverChip = document.createElement('div'); hoverChip.className = 'sb-chip';
  hoverBox.appendChild(hoverChip);
  var pinLayer = document.createElement('div');
  over.appendChild(pinLayer);
  vp.appendChild(over);

  // Every artboard's content moves into its own shadow root, so its CSS can't leak, and draws
  // there as the same HTML and CSS draws as a page of its own at the artboard's width: the
  // agent's flat preview, and the website or app it designs (2026-12-11: an agent's screenshots
  // of its design were right, and the canvas the user reviewed wasn't). So the root is laid out
  // as a page is: the frame is the window (vw, vh and breakpoints are its), <sb-icb> the page's
  // initial containing block (as tall as the window: what absolute and fixed boxes and html's
  // height: 100% go by), <sb-html> its <html>, with <sb-head> and <sb-body> (its <body>, with the
  // browser's 8px margin) in it, and in that the artboard's own <section> with its tag, classes,
  // id, style and data- attributes. Inside a shadow root :root, html and body match nothing, and
  // @font-face and @property only work at document level: the design is rewritten for that
  // (shadowCSS) and those rules are hoisted.
  // The stand-ins are elements of their own names with no class or style on them, and so are the
  // canvas's own boxes (the caption, the frame): a design's div {…}, span {…} or [class] reaches
  // none of them, as it reaches no html or body, and html {…} weighs what a type selector does
  // (:root {…} wins over it, wherever it is written). <sb-head> is why body is no :first-child
  // here either (* + * reaches a page's body).
  // An artboard starts where a page of its own does: the browser's defaults (ROOT_CSS), not
  // what the canvas's page has around it. A shadow root keeps rules out, not inheritance: the
  // app's theme (:root{color-scheme:dark}, which the apps write into a page that asks for it, as
  // this one does for its bar) reached every artboard, and a <button> or <select> the design gave
  // a white background and no colour drew its text in the dark scheme's ButtonText, white on
  // white; the page's own text colour and 12px font reached whatever the design left unset. The
  // html stand-in starts from all: initial. A dark artboard (data-theme="dark") starts as a
  // page in the dark scheme. The page's background is html's, else body's, painted over the
  // whole window (the frame) as a browser paints a page's (startPages).
  // (the app's theme, which the apps give the page as --sb-* variables, and which a page of its
  // own doesn't have: a design's var(--sb-font, serif) is its serif)
  var THEME_VARS = ['bg', 'surface', 'surface-2', 'line', 'text', 'strong', 'muted', 'accent', 'on-accent', 'accent-soft', 'ok', 'warn', 'bad',
    'info', 'magenta', 'blue', 'orange', 'radius', 'font', 'mono', 'font-size'];
  // (in a cascade layer of their own, the first: a design's rules, in its own layers too
  // (Tailwind's preflight in @layer base), win over what is plain here, as over the browser's;
  // an unlayered rule would win over every layered one. And what is !important here no rule of
  // the design's can change, its own !important neither: the window is no element of the page's
  // (* {…} and :first-child reach <sb-icb>), nor are the frame's edges.)
  var ROOT_CSS = '@layer sb-ua{:host{color-scheme:light;color:CanvasText;font:initial}' +
    // (contain: fixed boxes are placed in the window, as absolute ones with no positioned box
    // around them; and html's margin stays inside it)
    'sb-icb{all:initial!important;display:block!important;position:relative!important;height:var(--sb-vh)!important;contain:layout!important}' +
    'sb-head{display:none!important}' +
    'sb-html{all:initial;display:flow-root;color-scheme:light;' + THEME_VARS.map(function (v) { return '--sb-' + v + ':initial'; }).join(';') + '}' +
    'sb-body{display:block;margin:8px}' +
    '.sb-frame,.sb-labs,.sb-bg{margin:0!important;border:0!important;outline:0!important}.sb-frame,.sb-labs{padding:0!important}}',
    ROOT_DARK_CSS = '@layer sb-ua{:host{color-scheme:dark}sb-html{color-scheme:dark}}';
  // (the canvas's own: the caption, the frame, the regions' numbers; never the design's boxes)
  var BASE_CSS =
    ':host{display:block}.sb-cap,.sb-cap *,.sb-frame,.sb-labs,.sb-lab,.sb-bg{box-sizing:border-box}' +
    '.sb-cap{display:flex;gap:8px;align-items:baseline;margin:0 0 10px;font:600 13px/1.3 var(--sb-font,system-ui,sans-serif);color:var(--sb-strong,#a9b1d6)}' +
    '.sb-cap .w{font:500 11px var(--sb-mono,ui-monospace,monospace);color:var(--sb-muted,#565f89)}' +
    // (isolation: the page's own stacking context, as a page's root is: the page's background
    // (.sb-bg) is under all of it. --sb-pick: the app's accent for a picked region's outline,
    // which is inside the page, where the app's theme is reset)
    '.sb-frame{display:block;container:sb/inline-size;--sb-dark:0;--sb-pick:var(--sb-accent,#7aa2f7);position:relative;isolation:isolate;overflow:clip;overflow-clip-margin:14px;background:#fff;border-radius:6px;box-shadow:0 0 0 1px rgba(0,0,0,.25),0 10px 30px rgba(0,0,0,.28)}' +
    // The page's background pictures (a gradient too), where a browser paints a page's: over
    // the whole window, placed and sized by html's box (its content box here: fitFrames).
    '.sb-bg{position:absolute;top:0;right:0;bottom:0;left:0;z-index:-1;pointer-events:none;background-origin:content-box;background-clip:border-box}' +
    // The regions' numbers sit in a layer of their own over the design, placed from the regions'
    // boxes (placeLabels): a number drawn inside its region was cut off by any overflow the
    // design clips (a card's rounded corners, the region's own overflow:hidden). (A region is
    // laid out as the design has it: no position of the canvas's.)
    '.sb-labs{position:absolute;top:0;left:0;width:0;height:0;z-index:2147483647;pointer-events:none}' +
    '.sb-lab{position:absolute;white-space:nowrap;' +
    'font:600 11px/1 ui-monospace,monospace;padding:4px 6px;border-radius:min(var(--sb-radius,3px),3px);' +
    'background:var(--sb-accent,#7aa2f7);color:var(--sb-on-accent,#10131f);pointer-events:none}' +
    '.sb-lab.sb-sel{background:var(--sb-bg,#1a1b26);color:var(--sb-accent,#7aa2f7);box-shadow:inset 0 0 0 2px var(--sb-accent,#7aa2f7)}' +
    '.sb-lab.sb-off{display:none}' +
    '[data-region].sb-sel{outline:3px solid var(--sb-pick,#7aa2f7);outline-offset:4px}' +
    '[data-region].sb-flash{outline:3px solid var(--sb-pick,#7aa2f7);outline-offset:10px;transition:outline-offset .4s}';
  var hoisted = '';
  // shadowCSS: a design's CSS for an artboard's shadow root, where it must mean what it means on
  // the page. It is read as CSS is, not as text: comments, strings, url()s, escaped characters
  // (.md\:w-\[50vw\]) and [attribute] selectors are set aside first (maskCSS) and put back as
  // they were, so nothing in them is rewritten (content: "the body is 100vh" stays a text;
  // grid-template-areas: "nav body" its names) and none of them hides where a rule ends (a ; in a
  // data: URL, a } in a string). What is left is cut at ; { and }: what ends at a { is a rule's
  // selector or an at-rule, anything else a declaration, at any depth (nested rules too).
  //   selectors     :root and a bare :host (Tailwind writes it beside :root) -> <sb-html>, at a
  //                 class's weight; html -> sb-html and body -> sb-body, at a type's. :host(…) and
  //                 :host-context(…) match nothing, as on a page (here they would reach the
  //                 artboard itself, in the canvas's page).
  //   declarations  rem -> the page's root font size (--sb-rem: a shadow root's rem is the
  //                 canvas page's); vh, vw, vmin, vmax (and the d, s, l ones; vi, vb) -> the
  //                 artboard's window.
  //   @media        breakpoints and dark mode follow the artboard, not the window it's shown in.
  //   @font-face, @property   hoisted to the document, whole; @import dropped (the server
  //                 refuses a design with one).
  var CSS_STR = '"(?:[^"\\\\\\n]|\\\\[\\s\\S])*"?|\'(?:[^\'\\\\\\n]|\\\\[\\s\\S])*\'?';
  var CSS_TOK = new RegExp('\\/\\*[\\s\\S]*?(?:\\*\\/|$)|' + CSS_STR + '|(?<![-\\w])url\\(\\s*(?!["\'\\s])(?:[^)\\\\]|\\\\[\\s\\S])*\\)?|\\\\[\\s\\S]|' +
    '\\[(?:[^\\]"\'\\\\]|' + CSS_STR + '|\\\\[\\s\\S])*\\]?|[\\uE000-\\uE003]', 'gi');
  // (an escaped character stands for a letter of a name:  n ; the others for a
  // thing of its own:  n ; a comment stays a comment, empty)
  function maskCSS(css, kept) {
    return css.replace(CSS_TOK, function (m) {
      var c = m.charAt(0);
      if (c === '/') return '/**/';
      kept.push(m);
      return c === '\\' ? '' + (kept.length - 1) + '' : '' + (kept.length - 1) + '';
    });
  }
  function unmaskCSS(css, kept) { return css.replace(/[](\d+)[]/g, function (m, i) { return kept[+i]; }); }
  function closeOf(t, open) {
    var re = /[{}]/g, d = 0, m;
    re.lastIndex = open;
    while ((m = re.exec(t))) { d += m[0] === '{' ? 1 : -1; if (!d) return m.index; }
    return -1;
  }
  function shadowCSS(css) {
    var kept = [], t = maskCSS(css, kept), out = '', at = 0, cut = /[;{}]/g, m;
    while (at < t.length) {
      cut.lastIndex = at; m = cut.exec(t);
      var end = m ? m.index : t.length, item = t.slice(at, end), ch = m ? m[0] : '';
      var name = ((/^(?:\s|\/\*\*\/)*@([-\w]+)/.exec(item) || [])[1] || '').toLowerCase();
      at = end + 1;
      if (ch === '{' && (name === 'font-face' || name === 'property')) {
        var close = closeOf(t, end);
        if (close >= 0) hoisted += unmaskCSS(t.slice(end - item.length, close + 1), kept).trim() + '\n';
        at = close < 0 ? t.length : close + 1;
      } else if (ch === '{') out += (name === 'media' ? mediaRule(item) : name ? item : pageSelector(item)) + ch;
      else if (name) out += name === 'import' ? (ch === '}' ? ch : '') : item + ch;
      else out += pageUnits(item) + ch;
    }
    return unmaskCSS(out, kept);
  }
  function mediaRule(item) {
    var c = item.replace(/^[\s\S]*?@media/i, '').replace(/\/\*\*\//g, ' ').replace(/\bonly\s+|\bscreen\s+and\s+|^\s*screen\s*$/gi, '').trim();
    if (/^\(\s*prefers-color-scheme\s*:\s*dark\s*\)$/i.test(c)) return '@container sb style(--sb-dark: 1) ';
    if (/^\(\s*prefers-color-scheme\s*:\s*light\s*\)$/i.test(c)) return '@container sb style(--sb-dark: 0) ';
    // (a breakpoint in rem or em is in the browser's 16px, as a media query's: the canvas
    // page's root and the artboard's own font size are neither)
    if (c && /^(\(\s*(min-width|max-width|width)\b[^()]*\)|\(\s*[\d.]+(px|rem|em)\s*[<>]=?\s*width[^()]*\)|\s+|and)+$/i.test(c)) {
      return '@container sb ' + c.replace(/(\d*\.?\d+)r?em\b/gi, function (m2, n) { return (parseFloat(n) * 16) + 'px'; }) + ' ';
    }
    return item;
  }
  var ROOT_SEL = ':where(sb-html):nth-child(n)'; // (the one <sb-html>, at a pseudo-class's weight: :root's)
  function pageSelector(s) {
    return s.replace(/:host(?:-context)?\(/gi, ':not(*):is(')
      .replace(/:(?:root|host)(?![-\w(])/gi, ROOT_SEL)
      .replace(/(^|[\s,>+~(\/])(html|body)(?![-\w])/gi, function (m, pre, el) { return pre + 'sb-' + el.toLowerCase(); });
  }
  // pageUnits: a declaration (masked: "prop: value") with the page's units. A number with its
  // unit only: not a name that holds one (var(--space-2rem), #1e2rem).
  var UNIT = /(^|[^-\w.#])([-+]?(?:\d+\.?\d*|\.\d+))((?:d|s|l)?v(?:h|w|min|max|i|b)|rem)(?![-\w])/gi;
  function pageUnits(d) {
    var c = d.indexOf(':');
    if (c < 0) return d;
    return d.slice(0, c + 1) + d.slice(c + 1).replace(UNIT, function (m, pre, n, u) {
      u = u.toLowerCase().replace(/^[dsl](?=v)/, '');
      if (u === 'rem') return pre + 'calc(' + n + ' * var(--sb-rem,16px))';
      if (u === 'vmin' || u === 'vmax') return pre + 'calc(' + n + ' * ' + u.slice(1) + '(var(--sb-vw), var(--sb-vh)) / 100)';
      return pre + 'calc(' + n + ' * var(--sb-v' + (u === 'vw' || u === 'vi' ? 'w' : 'h') + ') / 100)';
    });
  }
  // (a style="" attribute: declarations, with no rule around them)
  var unitRe = /\d(?:(?:d|s|l)?v(?:h|w|min|max|i|b)|rem)(?![-\w])/i;
  function styleUnits(st) {
    var kept = [];
    return unmaskCSS(maskCSS(st, kept).split(';').map(pageUnits).join(';'), kept);
  }
  function sheet(css) {
    try { var sh = new CSSStyleSheet(); sh.replaceSync(css); return sh; } catch (e) { return null; }
  }
  var designEl = document.getElementById('sb-design');
  var designSheet = designEl ? sheet(shadowCSS(designEl.textContent)) : null, baseSheet = sheet(BASE_CSS);
  var rootSheet = sheet(ROOT_CSS), rootDarkSheet = sheet(ROOT_DARK_CSS);
  // The server sends the SVG definitions the artboards share once (an inert <template>), and
  // each artboard's hidden copy as the list of those it holds (data-sb-refs): they are put back
  // here, before anything reads them. (Each artboard's copy was half the page.)
  // (each definition in an <svg data-sb-d> of its own, in order)
  // Only the server's own: the first element in the artboards' world, where it writes it. A
  // <template> with that id in an artboard's markup is not it, and with no store of the server's
  // no list is filled (the server sends a page whose artboards have these marks as it is: what
  // a list there names, and how often, would be the artboard's own word).
  var defsStore = world.firstElementChild, storeDefs = null;
  if (defsStore && defsStore.id === 'sb-defs-store' && defsStore.content) {
    storeDefs = Array.prototype.filter.call(defsStore.content.children, function (e) { return e.hasAttribute('data-sb-d'); });
  } else defsStore = null;
  function fillCopy(copy) {
    var refs = copy.getAttribute('data-sb-refs');
    if (refs === null) return;
    copy.removeAttribute('data-sb-refs');
    var into = copy.querySelector('defs');
    if (!into) return;
    refs.split(' ').forEach(function (n) {
      var d = storeDefs[parseInt(n, 10)], from = d && d.querySelector('defs');
      if (from) Array.prototype.forEach.call(from.childNodes, function (c) { into.appendChild(c.cloneNode(true)); });
    });
  }
  function painted(cs) { return cs.backgroundImage !== 'none' || !/^(transparent|rgba\(0, 0, 0, 0\))$/.test(cs.backgroundColor); }
  // startPages starts the artboards' pages as a browser starts a page in its window, once they
  // are all built: rem is the page's root font size (measured with rem at the browser's 16px,
  // as html's own font size has it: --sb-rem must not come round to it again); the
  // page's background (html's, else body's) is the window's, painted under all of it and not on
  // the element it was set on (a browser's "propagation": a design's body background filled the
  // window in its flat preview, and only body's own box in the canvas, the rest white), over
  // the window's own colour in the page's colour scheme; and so is its overflow (html's, else
  // body's: body { overflow-x: hidden } makes the window clip, and body stays a plain box whose
  // margins collapse and whose longer content shows; here body itself scrolled). What it sets
  // on the page's own elements is a sheet's (the canvas's layer), not a style="" of theirs.
  // Every artboard is read, then every one written: one pass of style and layout for the
  // canvas, not one an artboard (so fitFrames too).
  var SVG_LEN = ['width', 'height', 'font-size', 'stroke-width'], SVG_UNIT = ['rem', 'vw', 'vh', 'vmin', 'vmax'];
  var svgLenSel = SVG_LEN.map(function (a) { return SVG_UNIT.map(function (u) { return '[' + a + '$="' + u + '" i]'; }).join(','); }).join(',');
  function startPages(list) {
    var got = list.map(function (b) {
      var hs = getComputedStyle(b.page), bs = getComputedStyle(b.pageBody), from = painted(hs) ? hs : painted(bs) ? bs : null;
      var open = function (cs) { return cs.overflowX === 'visible' && cs.overflowY === 'visible'; };
      return {
        rem: hs.fontSize, dark: /dark/.test(hs.colorScheme), from: !from ? '' : from === hs ? 'sb-html' : 'sb-body',
        over: !open(hs) ? 'sb-html' : !open(bs) ? 'sb-body' : '',
        bg: from && { color: from.backgroundColor, image: from.backgroundImage, repeat: from.backgroundRepeat, position: from.backgroundPosition,
          size: from.backgroundSize, blend: from.backgroundBlendMode, origin: from.backgroundOrigin, fixed: /fixed/.test(from.backgroundAttachment) }
      };
    });
    list.forEach(function (b, i) {
      var g = got[i], f = b.frame.style, sr = b.el.shadowRoot;
      b.rem = parseFloat(g.rem) || 16;
      b.own = sheet('@layer sb-ua{sb-html{--sb-rem:' + b.rem + 'px}' + (g.from ? g.from + '{background:none!important}' : '') +
        (g.over ? g.over + '{overflow:visible!important}' : '') + '}');
      if (b.own) sr.adoptedStyleSheets = sr.adoptedStyleSheets.concat([b.own]);
      // (the window's own colour is under the page's background, as under a page's: one that
      // doesn't cover it, a picture alone or a colour one sees through, shows it, not the canvas)
      f.colorScheme = g.dark ? 'dark' : 'light';
      f.backgroundColor = 'Canvas';
      if (g.bg) {
        if (!/^(transparent|rgba\(0, 0, 0, 0\))$/.test(g.bg.color)) f.backgroundImage = 'linear-gradient(' + g.bg.color + ',' + g.bg.color + ')';
        if (g.bg.image !== 'none') {
          var bg = document.createElement('sb-bg'), s = bg.style;
          bg.className = 'sb-bg';
          s.backgroundImage = g.bg.image; s.backgroundRepeat = g.bg.repeat; s.backgroundPosition = g.bg.position;
          s.backgroundSize = g.bg.size; s.backgroundBlendMode = g.bg.blend;
          // (a fixed background is the window's own: it is drawn in the window, the first of a
          // longer page, as a picture of the whole page has it)
          if (g.bg.fixed) s.backgroundClip = 'content-box';
          b.frame.insertBefore(bg, b.frame.firstChild);
          b.bg = bg; b.bgOrigin = g.bg.fixed ? 'fixed' : g.bg.origin.split(',')[0].trim();
        }
      }
      // (an SVG's width="1.5rem": an attribute takes no calc(), so it is the pixels now)
      Array.prototype.forEach.call(b.body.querySelectorAll(svgLenSel), function (el) {
        if (!(el instanceof SVGElement)) return;
        SVG_LEN.forEach(function (a) {
          var m = /^\s*([-+]?(?:\d+\.?\d*|\.\d+))(rem|vw|vh|vmin|vmax)\s*$/i.exec(el.getAttribute(a) || '');
          if (!m) return;
          var u = m[2].toLowerCase(), one = u === 'rem' ? b.rem : (u === 'vw' ? b.w : u === 'vh' ? b.vh : u === 'vmin' ? Math.min(b.w, b.vh) : Math.max(b.w, b.vh)) / 100;
          el.setAttribute(a, String(Math.round(parseFloat(m[1]) * one * 1000) / 1000));
        });
      });
    });
    // (a colour, for the picture: snapshot. And a root font size that went by rem in a way
    // --sb-rem has now changed, html:not(.x) { font-size: 1.25rem }, is held at what it was:
    // only then, as a held size is no keyword's: a monospace page's "medium" is 13px, and 16px
    // again in what is set in another font)
    var now = list.map(function (b) { return [getComputedStyle(b.frame).backgroundColor, parseFloat(getComputedStyle(b.page).fontSize) || 16]; });
    list.forEach(function (b, i) {
      b.frame.style.backgroundColor = now[i][0];
      if (b.own && Math.abs(now[i][1] - b.rem) > 0.001) { try { b.own.insertRule('@layer sb-ua{sb-html{font-size:' + b.rem + 'px!important}}', b.own.cssRules.length); } catch (e) {} }
    });
    fitFrames(list);
  }
  // fitFrames: an artboard is as tall as its page, a fixed-height screen at least as tall as its
  // window: the whole page, as a full-page screenshot has it, with what reaches out under html's
  // box (a page as tall as its window, height: 100%, whose content is longer; a box placed lower)
  // as far as the page would scroll. In whole pixels, up: its last line of pixels shows. And the
  // page's background pictures are placed by html's box, as a browser places them (a gradient on
  // a page shorter than its window ends with the page and starts again, as there). When an
  // artboard is built, then whenever its page's size changes.
  function fitFrames(list) {
    var got = list.map(function (b) {
      var ps = getComputedStyle(b.page), num = function (k) { return parseFloat(ps[k]) || 0; };
      var inner = ps.boxSizing !== 'border-box';
      var o = { mt: num('marginTop'), ml: num('marginLeft'), mb: num('marginBottom'),
        bt: num('borderTopWidth'), br: num('borderRightWidth'), bb: num('borderBottomWidth'), bl: num('borderLeftWidth'),
        pt: num('paddingTop'), pr: num('paddingRight'), pb: num('paddingBottom'), pl: num('paddingLeft') };
      o.h = num('height') + (inner ? o.pt + o.pb + o.bt + o.bb : 0);
      o.w = num('width') + (inner ? o.pl + o.pr + o.bl + o.br : 0);
      if (!o.h && !o.w) { o.h = b.page.offsetHeight; o.w = b.page.offsetWidth; } // (an inline html: no computed size)
      o.scroll = b.icb.scrollHeight;
      return o;
    });
    list.forEach(function (b, i) {
      var o = got[i], tall = Math.max(o.mt + o.h + o.mb, o.scroll > b.vh ? o.scroll : 0, b.h);
      tall = Math.max(1, Math.ceil(tall - 0.001));
      if (b.frame.style.height !== tall + 'px') b.frame.style.height = tall + 'px';
      if (!b.bg) return;
      // the box the pictures are placed in: html's (its padding box, or what its
      // background-origin says), the window for a fixed background; as the layer's content box
      var k = b.bgOrigin, top = 0, left = 0, right = 0, bottom = Math.max(0, tall - b.vh);
      if (k !== 'fixed') {
        var e = k === 'border-box' ? 0 : 1, c = k === 'content-box' ? 1 : 0;
        top = o.mt + e * o.bt + c * o.pt; left = o.ml + e * o.bl + c * o.pl;
        right = b.w - (o.ml + o.w) + e * o.br + c * o.pr; bottom = tall - (o.mt + o.h) + e * o.bb + c * o.pb;
      }
      var pad = [top, right, bottom, left].map(function (v) { return Math.max(0, Math.round(v * 1000) / 1000) + 'px'; }).join(' ');
      if (b.bgPad !== pad) { b.bgPad = pad; b.bg.style.setProperty('padding', pad, 'important'); }
    });
  }
  Array.prototype.forEach.call(document.querySelectorAll('.artboard'), function (ab) {
    var sr = ab.attachShadow({ mode: 'open' });
    var w = Math.max(240, Math.min(3840, parseInt(ab.getAttribute('data-width'), 10) || 1440));
    var own = [];
    // (its own <style>s are read into its sheet and left where they are, empty: on the page
    // they are elements among the others, and section > * + * counts them)
    Array.prototype.forEach.call(ab.querySelectorAll('style'), function (st) { own.push(st.textContent); st.textContent = ''; });
    var ownSheet = own.length ? sheet(shadowCSS(own.join('\n'))) : null;
    var dark = (ab.getAttribute('data-theme') || '').toLowerCase() === 'dark';
    sr.adoptedStyleSheets = [rootSheet, dark ? rootDarkSheet : null, designSheet, ownSheet, baseSheet].filter(Boolean);
    var entry = { id: ab.getAttribute('data-artboard'), title: ab.getAttribute('data-title') || ab.getAttribute('data-artboard'), el: ab, frame: null };
    // (the canvas's own boxes are no div or span: see ROOT_CSS)
    var cap = document.createElement('sb-cap'); cap.className = 'sb-cap';
    var ct = document.createElement('sb-t'); ct.textContent = entry.title;
    var cw = document.createElement('sb-t'); cw.className = 'w'; cw.textContent = w + ' px';
    cap.appendChild(ct); cap.appendChild(cw);
    var frame = document.createElement('sb-frame'); frame.className = 'sb-frame'; frame.style.width = w + 'px';
    var h = parseInt(ab.getAttribute('data-height'), 10);
    // (a fixed-height screen is a window that tall, any other as tall as its page: fitFrames)
    if (h > 0) frame.style.height = h + 'px';
    frame.style.setProperty('--sb-vw', w + 'px');
    var vh = h > 0 ? h : w <= 480 ? 844 : 900;
    frame.style.setProperty('--sb-vh', vh + 'px');
    if (dark) frame.style.setProperty('--sb-dark', '1');
    // the page: its initial containing block, <html>, <head> and <body>, then the artboard's own
    // <section> (the artboard is its root's host, which the design's rules can't reach from
    // inside: this one stands in for it, so .artboard, section.artboard and
    // .artboard[data-artboard="B"] rules land as on the page; not a region's marks: the artboard
    // is no region of itself)
    var icb = document.createElement('sb-icb'), page = document.createElement('sb-html'), pageBody = document.createElement('sb-body');
    var body = document.createElement('section'); // (the server takes only <section> artboards)
    Array.prototype.forEach.call(ab.attributes, function (a) {
      if (!/^data-(region|label)$|^data-sb-/.test(a.name)) body.setAttribute(a.name, a.value);
    });
    ab.removeAttribute('style'); // (the design's, on its stand-in: the host is the canvas's)
    icb.appendChild(page); page.appendChild(document.createElement('sb-head')); page.appendChild(pageBody); pageBody.appendChild(body);
    // (the hidden copies of the SVG definitions it uses sit in its root after its content, not
    // among it: what the artboard has itself comes first, and a copy is no region)
    // (every list in the artboard is filled, wherever it is: a copy an artboard's own markup
    // holds deeper down is sent as a list too)
    if (storeDefs) Array.prototype.forEach.call(ab.querySelectorAll('svg[data-sb-refs]'), fillCopy);
    var copies = Array.prototype.slice.call(ab.querySelectorAll(':scope > svg[data-sb-defs]'));
    copies.forEach(function (d) { ab.removeChild(d); });
    while (ab.firstChild) body.appendChild(ab.firstChild);
    // (style="" attributes too, the artboard's own among them)
    [body].concat(Array.prototype.slice.call(body.querySelectorAll('[style]'))).forEach(function (el) {
      var st = el.getAttribute('style');
      if (st && unitRe.test(st)) el.setAttribute('style', styleUnits(st));
    });
    frame.appendChild(icb);
    var labs = document.createElement('sb-labs'); labs.className = 'sb-labs';
    frame.appendChild(labs);
    entry.frame = frame; entry.body = body; entry.icb = icb; entry.page = page; entry.pageBody = pageBody;
    entry.h = h > 0 ? h : 0; entry.vh = vh; entry.labs = labs; entry.copies = copies; entry.w = w;
    sr.appendChild(cap); sr.appendChild(frame);
    copies.forEach(function (d) { sr.appendChild(d); });
    boards.push(entry);
    Array.prototype.forEach.call(body.querySelectorAll('[data-region]'), function (r) {
      var lab = document.createElement('sb-lab'); lab.className = 'sb-lab sb-off';
      lab.textContent = r.getAttribute('data-region');
      labs.appendChild(lab);
      regionEls.push({ id: r.getAttribute('data-region'), el: r, board: entry.id, lab: lab, frame: frame, clips: null });
    });
    var t = document.createElement('button');
    t.textContent = entry.id;
    t.title = entry.title;
    t.addEventListener('click', function () { nav(entry.id); });
    tabs.appendChild(t);
  });
  // tabs in letter order (the rows group artboards, so the page's order may differ), and the same
  // list with the titles in the picker that stands in for them when they don't fit
  Array.prototype.slice.call(tabs.children).sort(function (a, b) { return a.textContent < b.textContent ? -1 : 1; })
    .forEach(function (t) { tabs.appendChild(t); });
  if (defsStore) world.removeChild(defsStore);
  // (once every artboard's own <style> is read too: an @font-face or @property in one was kept
  // for its picture only, and never reached the document; before the pages are measured)
  if (hoisted) { var hs = document.createElement('style'); hs.textContent = hoisted; document.head.appendChild(hs); }
  startPages(boards);

  // The regions' numbers where their regions are, in the artboard's own pixels: the layer zooms
  // with the artboard, so a pan or a zoom moves nothing here. Measured again when an artboard's
  // size changes, its fonts or pictures arrive, or a part of a design scrolls inside itself. A
  // region that doesn't show (no box, or outside what clips it) has no number.
  function clipsOf(r) {
    var out = [];
    for (var a = r.el.parentElement; a && a !== r.frame; a = a.parentElement) {
      var cs = getComputedStyle(a);
      if (cs.overflowX !== 'visible' || cs.overflowY !== 'visible') out.push(a);
    }
    out.push(r.frame);
    return out;
  }
  var labT = 0;
  function placeLabels() {
    if (labT) { cancelAnimationFrame(labT); labT = 0; }
    var at = [];
    // (every box read first, then every number written: one layout, not one a region; and each
    // element's box read once a pass: the regions of an artboard share its frame, those of a
    // list its scroller)
    var boxes = new Map();
    function boxOf(el) { var b = boxes.get(el); if (!b) { b = el.getBoundingClientRect(); boxes.set(el, b); } return b; }
    regionEls.forEach(function (r) {
      var fr = boxOf(r.frame), rr = r.el.getBoundingClientRect();
      var s = r.frame.offsetWidth ? fr.width / r.frame.offsetWidth : 0;
      if (!r.clips) r.clips = clipsOf(r);
      var shown = s > 0 && (rr.width > 0 || rr.height > 0), x = rr.left, y = rr.top;
      for (var i = 0; shown && i < r.clips.length; i++) {
        var cr = boxOf(r.clips[i]);
        if (rr.right <= cr.left || rr.left >= cr.right || rr.bottom <= cr.top || rr.top >= cr.bottom) shown = false;
        // (a region partly scrolled out of what clips it: its number stays at the edge, over the
        // part of it that shows, not out over what is beside the list)
        if (i < r.clips.length - 1) { x = Math.max(x, cr.left); y = Math.max(y, cr.top); }
      }
      at.push(shown ? [Math.round(((x - fr.left) / s - 10) * 10) / 10, Math.round(((y - fr.top) / s - 10) * 10) / 10] : null);
    });
    regionEls.forEach(function (r, i) {
      var p = at[i];
      r.lab.classList.toggle('sb-off', !p);
      if (p) { r.lab.style.left = p[0] + 'px'; r.lab.style.top = p[1] + 'px'; }
    });
  }
  function labelsSoon() { if (!labT) labT = requestAnimationFrame(function () { labT = 0; placeLabels(); }); }
  // (a scroll inside a design; and what moves a region without giving its artboard a new size:
  // a picture arriving, a <details> opening, a transition or an animation coming to its end)
  boards.forEach(function (b) {
    ['scroll', 'load', 'toggle', 'transitionend', 'animationend'].forEach(function (ev) { b.el.shadowRoot.addEventListener(ev, labelsSoon, { capture: true, passive: true }); });
  });
  if (window.ResizeObserver) {
    var byPage = new Map();
    boards.forEach(function (b) { byPage.set(b.page, b); });
    var labRO = new ResizeObserver(function (es) {
      var fit = [];
      es.forEach(function (e) { var b = byPage.get(e.target); if (b && fit.indexOf(b) < 0) fit.push(b); });
      if (fit.length) fitFrames(fit);
      labelsSoon();
    });
    boards.forEach(function (b) { labRO.observe(b.page); labRO.observe(b.body); });
  }
  try { document.fonts.ready.then(labelsSoon); document.fonts.addEventListener('loadingdone', labelsSoon); } catch (e) {}
  window.addEventListener('load', labelsSoon);
  function option(value, text) { var o = document.createElement('option'); o.value = value; o.textContent = text; pick.appendChild(o); }
  if (pick) {
    option('', 'All artboards');
    boards.slice().sort(function (a, b) { return a.id < b.id ? -1 : 1; }).forEach(function (b) {
      // (a title usually starts with its letter already: "A · Sign-up")
      var lead = b.title.slice(0, b.id.length + 1);
      option(b.id, lead.toLowerCase() === b.id.toLowerCase() + ' ' || b.title === b.id ? b.title : b.id + ' · ' + b.title);
    });
    // (once the view has moved, choosing the board it was on must go back there: a hidden copy of
    // its option is what's selected when the list opens, so any choice is a change, and the
    // closed picker still reads the board's name)
    var ghost = document.createElement('option');
    ghost.hidden = true; ghost.disabled = true; ghost.value = '\u0001';
    pick.insertBefore(ghost, pick.firstChild);
    pick.addEventListener('pointerdown', function () {
      var o = pick.selectedOptions[0];
      if (!fitted && o && o !== ghost) { ghost.textContent = o.textContent; ghost.selected = true; }
    });
    pick.addEventListener('change', function () { if (pick.selectedOptions[0] !== ghost) { nav(pick.value || 'all'); pick.blur(); } });
  }
  // The bar fits any width: finger-sized on a touch screen, icons only when narrow, and the
  // picker instead of the letters when the letters would overflow.
  function layoutBar() {
    var cl = document.body.classList;
    var touch = false;
    try { touch = window.matchMedia('(pointer: coarse)').matches; } catch (e) {}
    cl.toggle('touch', touch);
    cl.toggle('narrow', bar.clientWidth < 480);
    cl.remove('picker');
    if (pick && boards.length > 1 && tabs.scrollWidth > tabs.clientWidth + 1) cl.add('picker');
  }

  // View transform: view.x/y is where the world's corner is on screen, view.k its scale. A pan is
  // native scrolling, which the compositor runs without the page (a pan the page drew itself, one
  // transform a frame, stalled on a phone as soon as it reached boards not drawn yet): only a zoom,
  // a fit or a jump writes the view (apply), and a scroll is read back into it (sync). The scroll
  // area is the scaled rows with most of a screen of room past them, and past wherever the view
  // is, on every side: the canvas pans on as far as you like (a pan that comes to rest near an
  // edge of the area makes more room there: grow). Hit-testing under the scale uses
  // getBoundingClientRect, never offsetLeft. The world is its own compositor layer, drawn again
  // when a zoom settles (sharpen).
  var view = { x: 20, y: 20, k: 1 }, fitMode = 'all', fitted = true, frame = 0, shownK = 0, rasterK = 1, sharpT = 0, zoomText = '';
  var mx = 16, my = 16, wroteX = 0, wroteY = 0, wroteSize = '', scrolledAt = 0;
  function boxSize() { return vp.clientWidth + 'x' + vp.clientHeight; }
  function readBack() { view.x = mx - vp.scrollLeft; view.y = my - vp.scrollTop; wroteX = vp.scrollLeft; wroteY = vp.scrollTop; }
  // (a scroll still where apply left it keeps the exact view: the browser rounds offsets to its
  // pixels, and reading that back each step made a run of zooms drift off the pointer. One that
  // moved at the same size is the user's: the view no longer follows a new size.)
  function sync() {
    if (vp.scrollLeft === wroteX && vp.scrollTop === wroteY) return;
    if (boxSize() === wroteSize) fitted = false;
    readBack();
  }
  function settle() { if (frame) apply(); else sync(); } // (before reading the view or boxes)
  function apply() {
    if (frame) { cancelAnimationFrame(frame); frame = 0; }
    var vw = vp.clientWidth, vh = vp.clientHeight, w = world.scrollWidth * view.k, h = world.scrollHeight * view.k;
    var px = room(vw), py = room(vh);
    mx = Math.max(px, view.x + px); my = Math.max(py, view.y + py);
    space.style.width = Math.round(mx + w + Math.max(px, vw - view.x - w + px)) + 'px';
    space.style.height = Math.round(my + h + Math.max(py, vh - view.y - h + py)) + 'px';
    pan.style.transform = 'translate(' + mx + 'px,' + my + 'px)';
    if (!pinch) grid();
    if (view.k !== shownK) {
      shownK = view.k;
      world.style.transform = 'scale(' + view.k + ')';
      var z = Math.round(view.k * 100) + '%';
      if (z !== zoomText) { zoomText = z; zoomEl.textContent = z; }
      clearTimeout(sharpT); sharpT = setTimeout(sharpen, 180);
    }
    vp.scrollLeft = mx - view.x; vp.scrollTop = my - view.y;
    wroteSize = vw + 'x' + vh;
    // (kept short of what was asked, which the scroll area should never need: the view is what shows)
    if (Math.abs(vp.scrollLeft - (mx - view.x)) > 1 || Math.abs(vp.scrollTop - (my - view.y)) > 1) readBack();
    else { wroteX = vp.scrollLeft; wroteY = vp.scrollTop; }
    place();
    // (a zoom that leaves the scroll offsets as they were fires no scroll: the app's pop-up
    // still has to follow its part)
    tellAt();
  }
  function applySoon() { if (!frame) frame = requestAnimationFrame(function () { frame = 0; apply(); }); }
  // the room past the view on each side: most of a screen
  function room(n) { return Math.max(160, Math.round(n * 0.9)); }
  // The dots under the artboards (in the scroll area: they move with a pan as the artboards do),
  // spaced with the zoom, never closer than 14 px nor further than 56. Not redrawn mid-pinch (a
  // phone's pinch repaints nothing): they catch up when it ends.
  var gridStep = 0, gridAt = '';
  function grid() {
    var st = 24 * view.k;
    while (st < 14) st *= 2;
    while (st > 56) st /= 2;
    st = Math.round(st * 100) / 100;
    var at = (((mx % st) + st) % st).toFixed(1) + 'px ' + (((my % st) + st) % st).toFixed(1) + 'px';
    if (st !== gridStep) { gridStep = st; space.style.backgroundSize = st + 'px ' + st + 'px'; }
    if (at !== gridAt) { gridAt = at; space.style.backgroundPosition = at; }
  }
  // A pan that came to rest near an edge of the scroll area: the area is laid out again around
  // the view, so there is room to go on (never mid-gesture, nor while a pan or a fling moves:
  // a phone's fling would stop).
  var growT = 0;
  function nearEdge() {
    var px = room(vp.clientWidth) / 2, py = room(vp.clientHeight) / 2;
    return vp.scrollLeft < px || vp.scrollTop < py || vp.scrollWidth - vp.scrollLeft - vp.clientWidth < px || vp.scrollHeight - vp.scrollTop - vp.clientHeight < py;
  }
  function grow() {
    growT = 0;
    if (ptr || pinch || glide || frame || Date.now() - scrolledAt < 150) { growT = setTimeout(grow, 160); return; }
    if (nearEdge()) { sync(); apply(); }
  }
  // (a mouse drag and its glide are scrolled from here, a step at a time: the area is laid out
  // again under them as they near its edge, so neither stops at one)
  function growNow() { if (!frame && !pinch && nearEdge()) { sync(); apply(); } }
  // A scroll that isn't the one written is the user's (sync). (One from a new viewport size is the
  // browser keeping the offsets in range: refit takes the new size.)
  vp.addEventListener('scroll', function () {
    if (vp.scrollLeft !== wroteX || vp.scrollTop !== wroteY) {
      scrolledAt = Date.now();
      if (!growT) growT = setTimeout(grow, 200);
    }
    if (!frame) sync();
    tellAt();
  }, { passive: true });
  function sharpen() {
    // (not mid-gesture, nor while a pan or a fling still moves: the new raster would stall it)
    if (ptr || pinch || Date.now() - scrolledAt < 150) { sharpT = setTimeout(sharpen, 180); return; }
    if (!booted || view.k === rasterK) return; // (no layer before the boot: see boot)
    rasterK = view.k;
    // (the hint off for a frame: while it stays, the old raster scale stays with it)
    world.classList.remove('layer');
    requestAnimationFrame(function () { requestAnimationFrame(function () { world.classList.add('layer'); }); });
  }
  function clampK(k) { return Math.max(0.05, Math.min(4, k)); }
  function zoomAt(px, py, f, soon) {
    stopGlide();
    if (!frame) sync();
    fitted = false;
    var k2 = clampK(view.k * f);
    view.x = px - (px - view.x) * (k2 / view.k);
    view.y = py - (py - view.y) * (k2 / view.k);
    view.k = k2;
    if (soon) applySoon(); else apply();
  }
  // the whole width, from the top: rows read at a size you can read, the rest a scroll away
  // (fitting everything in at once shrank a page of four artboards to a seventh)
  function fitAll() {
    var r = vp.getBoundingClientRect(), w = world.scrollWidth, h = world.scrollHeight;
    if (!w || !h || r.width < 40 || r.height < 40) return; // (no box yet: the size watch fits it later)
    view.k = Math.max(0.1, clampK(Math.min((r.width - 40) / w, 1)));
    // (wider than the screen even at the smallest zoom: from the left, where every row starts)
    view.x = w * view.k <= r.width - 20 ? (r.width - w * view.k) / 2 : 16;
    view.y = h * view.k <= r.height - 20 ? (r.height - h * view.k) / 2 : 16;
    apply();
  }
  function fitBoard(id) {
    var b = boards.filter(function (x) { return x.id.toLowerCase() === String(id).toLowerCase(); })[0];
    if (!b) { nav('all'); return; }
    settle();
    var r = vp.getBoundingClientRect(), br = b.el.getBoundingClientRect(), wr = world.getBoundingClientRect();
    if (r.width < 40 || r.height < 40) return;
    var tall = r.height > r.width * 1.2;
    var wx = (br.left - wr.left) / view.k, wy = (br.top - wr.top) / view.k;
    var ww = br.width / view.k, wh = br.height / view.k;
    // (a tall screen reads the board from the top, by its width; others see all of it)
    view.k = clampK(Math.min((r.width - 40) / ww, tall ? Infinity : (r.height - 40) / wh, 1.5));
    view.x = (r.width - ww * view.k) / 2 - wx * view.k;
    // centred; on a tall screen (a phone) from the top, under the bar, not afloat mid-screen
    view.y = (tall ? 16 : (r.height - wh * view.k) / 2) - wy * view.k;
    apply();
  }
  function nav(id) {
    stopGlide();
    fitMode = !id || id === 'all' ? 'all' : id;
    if (fitMode === 'all') fitAll(); else fitBoard(id);
    fitted = true; // (after the fit: reading the user's scroll back on the way doesn't undo it)
    try { history.replaceState(null, '', fitMode === 'all' ? '#' : '#' + id); } catch (e) {}
    Array.prototype.forEach.call(tabs.children, function (b) { b.setAttribute('aria-pressed', String(b.textContent.toLowerCase() === String(id).toLowerCase())); });
    if (pick) {
      var on = fitMode === 'all' ? null : boards.filter(function (b) { return b.id.toLowerCase() === String(id).toLowerCase(); })[0];
      pick.value = on ? on.id : '';
    }
  }
  function findRegion(rid) {
    for (var i = 0; i < regionEls.length; i++) if (regionEls[i].id === rid) return regionEls[i];
    return null;
  }
  function jumpToRegion(rid) {
    var reg = findRegion(rid);
    if (!reg) return false;
    stopGlide();
    settle();
    fitted = false;
    var r = vp.getBoundingClientRect(), rr = reg.el.getBoundingClientRect();
    view.x += (r.left + r.width / 2) - (rr.left + rr.width / 2);
    view.y += (r.top + r.height / 2) - (rr.top + rr.height / 2);
    apply();
    reg.el.classList.add('sb-flash');
    setTimeout(function () { reg.el.classList.remove('sb-flash'); }, 700);
    return true;
  }

  // The bridge to the app (the review loop). The page tells the app, one console line each,
  // that it is a canvas ("ready", v 2) and what the user points at; the app calls window.sbCanvas
  // back with ids only. The page never sends a message itself: the user writes and sends each
  // comment in the app's own pop-up, which the app places over the page.
  //   An app that calls hosted(2) (level 2): a click in comment mode on a part of the design is
  //   {t:"pick", id, board, label, r, vp} (r: the part's box on screen, vp: the canvas area's, as
  //   [left, top, width, height]); while it stays picked, {t:"at", id, r, vp} at most once a frame
  //   as the view moves; {t:"dismiss"} when the user lets it go on the page (Esc, a click on
  //   nothing); {t:"tool", tool} when the tool changes. A part is a region (A3), or the artboard
  //   (A) for a click on it outside any region. A pin's click picks its part again.
  //   An app that calls hosted() (level 1, an older one): a click in comment mode toggles a
  //   region's pick, and the picks go as {t:"sel", regions} for the app's own list.
  function post(m) { try { console.info('sb-canvas ' + JSON.stringify(m)); } catch (e) {} }
  function boardOf(id) {
    for (var i = 0; i < boards.length; i++) if (boards[i].id === id) return boards[i];
    return null;
  }
  // a part of the design: a region, or an artboard (its frame)
  function regionTarget(r) { return { id: r.id, board: r.board, el: r.el, label: labelOf(r.el), whole: false }; }
  function boardTarget(b) { return { id: b.id, board: b.id, el: b.frame, label: b.title, whole: true }; }
  function targetById(id) {
    var r = findRegion(id), b = r ? null : boardOf(id);
    return r ? regionTarget(r) : b && b.frame ? boardTarget(b) : null;
  }
  // the innermost region on an event's path, else the artboard it is on, else none
  function targetAt(path) {
    for (var i = 0; i < path.length; i++) {
      var n = path[i];
      if (!n || !n.getAttribute) continue;
      if (n.getAttribute('data-region')) { var r = findRegion(n.getAttribute('data-region')); if (r) return regionTarget(r); }
      if (n.classList && n.classList.contains('sb-frame')) {
        for (var j = 0; j < boards.length; j++) if (boards[j].frame === n) return boardTarget(boards[j]);
      }
    }
    return null;
  }
  function pinAt(path) {
    for (var i = 0; i < path.length; i++) if (path[i] && path[i].classList && path[i].classList.contains('sb-pin')) return path[i].getAttribute('data-for');
    return null;
  }
  function rectOf(el) {
    var r = el.getBoundingClientRect();
    return [Math.round(r.left * 10) / 10, Math.round(r.top * 10) / 10, Math.round(r.width * 10) / 10, Math.round(r.height * 10) / 10];
  }
  // an element's box in the scroll area (where the overlay is)
  function areaBox(el, vr) {
    var r = el.getBoundingClientRect();
    return { x: r.left - vr.left + vp.scrollLeft, y: r.top - vr.top + vp.scrollTop, w: r.width, h: r.height, top: r.top - vr.top };
  }
  function putBox(d, b, pad) {
    d.style.left = (b.x - pad) + 'px'; d.style.top = (b.y - pad) + 'px';
    d.style.width = (b.w + 2 * pad) + 'px'; d.style.height = (b.h + 2 * pad) + 'px';
  }
  // The overlay where the artboards are now: after a zoom, a fit, a new size (a pan moves it with them).
  function place() {
    var vr = vp.getBoundingClientRect();
    var showHover = hoverT && !(active && active.id === hoverT.id) && !(ptr && ptr.panning);
    hoverBox.classList.toggle('on', !!showHover);
    if (showHover) {
      var hb = areaBox(hoverT.el, vr);
      putBox(hoverBox, hb, hoverT.whole ? 6 : 3);
      hoverBox.classList.toggle('low', hb.top < 30);
    }
    activeBox.classList.toggle('on', !!active);
    if (active) putBox(activeBox, areaBox(active.el, vr), active.whole ? 6 : 3);
    Array.prototype.forEach.call(pinLayer.children, function (p) {
      var t = targetById(p.getAttribute('data-for'));
      if (!t) { p.style.display = 'none'; return; }
      var b = areaBox(t.el, vr);
      p.style.display = '';
      // (on its top edge, inside its right end: a part as wide as its artboard, at the canvas's
      //  edge, keeps its pin in sight)
      p.style.left = (b.x + Math.max(0, b.w - p.offsetWidth - 6)) + 'px'; p.style.top = (b.y + 6) + 'px';
    });
  }
  function setHover(t) {
    if ((t && t.id) === (hoverT && hoverT.id)) return;
    hoverT = t;
    if (t) {
      hoverChip.textContent = '';
      var b = document.createElement('b'); b.textContent = t.id;
      hoverChip.appendChild(b);
      // (an artboard's title usually starts with its letter already: "A · Sign-up")
      var name = t.whole ? t.label.replace(new RegExp('^' + t.id + '\\s*[·:\\-–—]\\s*'), '') : t.label;
      hoverChip.appendChild(document.createTextNode(t.whole ? (name && name !== t.id ? name + ' · whole artboard' : 'Whole artboard') : name));
      hoverBox.classList.toggle('board', t.whole);
    }
    place();
  }
  function setTool(t) {
    t = t === 'comment' ? 'comment' : 'pan';
    if (t === tool) return;
    tool = t;
    vp.classList.toggle('comment', t === 'comment');
    var bp = document.getElementById('toolPan'), bc = document.getElementById('toolComment');
    if (bp) bp.setAttribute('aria-pressed', String(t === 'pan'));
    if (bc) bc.setAttribute('aria-pressed', String(t === 'comment'));
    setHover(null);
    post({ t: 'tool', tool: t });
  }
  function pickTarget(t) {
    active = t;
    hoverT = null;
    place();
    // (a region's name is its data-label: its text, the hover chip's stand-in, isn't sent)
    var named = t.whole ? t.label : (t.el.getAttribute('data-label') ? t.label : '');
    post({ t: 'pick', id: t.id, board: t.board, label: named, r: rectOf(t.el), vp: rectOf(vp) });
  }
  function unpick() { active = null; place(); }
  // where the part picked is now, for the app's pop-up: once a frame at most
  var atFrame = 0;
  function tellAt() {
    if (!active || level < 2 || atFrame) return;
    atFrame = requestAnimationFrame(function () {
      atFrame = 0;
      if (active) post({ t: 'at', id: active.id, r: rectOf(active.el), vp: rectOf(vp) });
    });
  }
  function setPins(ids) {
    pinLayer.textContent = '';
    ids.forEach(function (id, i) {
      if (!targetById(id)) return; // (a part this version doesn't have: its number stays taken)
      var p = document.createElement('button');
      p.className = 'sb-pin';
      p.setAttribute('data-for', id);
      p.setAttribute('aria-label', 'Comment ' + (i + 1) + ' on ' + id);
      p.textContent = String(i + 1);
      pinLayer.appendChild(p);
    });
    place();
  }
  function labelOf(el) {
    var l = (el.getAttribute('data-label') || el.textContent || '').replace(/\s+/g, ' ').trim();
    return l.length > 60 ? l.slice(0, 59) + '…' : l;
  }
  function setSelected(r, on) {
    var i = selected.indexOf(r.id);
    if (on && i < 0) selected.push(r.id);
    if (!on && i >= 0) selected.splice(i, 1);
    r.el.classList.toggle('sb-sel', on);
    r.lab.classList.toggle('sb-sel', on);
  }
  // Lucide's x, drawn as the bar's icons are (canvas.css: #chips .x svg); fixed markup
  function lucideX() {
    var t = document.createElement('template');
    t.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M18 6 6 18"/><path d="m6 6 12 12"/></svg>';
    return t.content.firstChild;
  }
  function renderFeedback() {
    if (!chips) return;
    chips.textContent = '';
    selected.forEach(function (rid) {
      var row = document.createElement('div'); row.className = 'row';
      var b = document.createElement('span'); b.className = 'id'; b.textContent = rid;
      b.addEventListener('click', function () { jumpToRegion(rid); });
      var inp = document.createElement('input');
      inp.placeholder = 'Note for ' + rid;
      inp.value = notes[rid] || '';
      inp.addEventListener('input', function () { notes[rid] = inp.value; renderPayload(); });
      var x = document.createElement('button'); x.className = 'x'; x.title = 'Deselect'; x.setAttribute('aria-label', 'Deselect');
      x.appendChild(lucideX());
      x.addEventListener('click', function () { setSelected(findRegion(rid), false); renderFeedback(); });
      row.appendChild(b); row.appendChild(inp); row.appendChild(x);
      chips.appendChild(row);
    });
    var count = document.getElementById('count');
    if (count) count.textContent = selected.length || '';
    renderPayload();
    if (level < 2) post({ t: 'sel', regions: selected.map(function (rid) { var r = findRegion(rid); return { id: rid, board: r.board, label: labelOf(r.el) }; }) });
  }
  function renderPayload() {
    if (!payload) return;
    payload.textContent = selected.length
      ? 'Feedback on the design canvas:\n' + selected.map(function (rid) { return rid + (notes[rid] ? ': ' + notes[rid] : ''); }).join('\n')
      : 'No regions selected yet.';
  }
  // ---- an artboard as a picture (the app's "Copy as image") ----
  // The artboard is drawn again on its own, as the design looks without the canvas's marks (no
  // numbers, pins or outlines), at twice its size (less for a very large one), into a PNG: the
  // design's markup and CSS in an SVG picture (a data: image: the page's policy allows nothing
  // else, and needs nothing else), drawn on a <canvas>. With brand, a footer under it carries
  // the Switchboard mark and the artboard's title. The page can't reach the clipboard: the app
  // asks for the picture (snapshot), reads it when it's ready (snapshotResult) and copies or
  // shares it itself.
  // (the namespaces as the parser gives them: the page names no address of any kind)
  function nsOf(markup) { var t = document.createElement('template'); t.innerHTML = markup; return t.content.firstChild.namespaceURI; }
  var LOGO = '<svg xmlns="{svg}" viewBox="0 0 64 64" width="64" height="64"><rect width="64" height="64" rx="14" fill="#7aa2f7"/><path d="M16 24h28l-6-6M48 40H20l6 6" fill="none" stroke="#13141c" stroke-width="5" stroke-linecap="round" stroke-linejoin="round"/></svg>';
  var snaps = {}, snapN = 0, CAN = ['image', 'part'];
  // the artboard the user is on: the one with the part picked, the one fitted, else the one most
  // in sight
  function boardInView() {
    if (active) return active.board;
    if (fitMode !== 'all' && boardOf(fitMode)) return fitMode;
    settle();
    var r = vp.getBoundingClientRect(), best = null, most = 0;
    boards.forEach(function (b) {
      var br = b.frame.getBoundingClientRect();
      var w = Math.min(br.right, r.right) - Math.max(br.left, r.left), h = Math.min(br.bottom, r.bottom) - Math.max(br.top, r.top);
      if (w > 0 && h > 0 && w * h > most) { most = w * h; best = b.id; }
    });
    return best || (boards.length ? boards[0].id : '');
  }
  function xmlText(t) { return t.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;'); }
  function loadImage(url) {
    return new Promise(function (ok, fail) {
      var img = new Image();
      img.onload = function () { (img.decode ? img.decode() : Promise.resolve()).then(function () { ok(img); }, function () { ok(img); }); };
      img.onerror = function () { fail(new Error('the artboard could not be drawn')); };
      img.src = url;
    });
  }
  // What the picture's markup may not carry: it is read as XML, where one attribute named as
  // only HTML allows (@click, x-on:click, a template's own) or one control character makes the
  // whole picture unreadable.
  var XML_NAME = /^[A-Za-z_][A-Za-z0-9_.\-]*$/;
  // (a prefix an element or one above it declares: an editor's own xmlns:inkscape on an <svg>)
  function declares(el, prefix) {
    for (var n = el; n && n.hasAttribute; n = n.parentNode) if (n.hasAttribute('xmlns:' + prefix)) return true;
    return false;
  }
  function xmlSafe(root) {
    var els = [root].concat(Array.prototype.slice.call(root.querySelectorAll('*')));
    els.forEach(function (el) {
      for (var i = el.attributes.length - 1; i >= 0; i--) {
        var a = el.attributes[i], at = a.name.indexOf(':');
        // (one the parser gave a namespace, an <svg>'s xlink:href, is written out well)
        if (a.namespaceURI) continue;
        var prefix = at < 0 ? '' : a.name.slice(0, at), local = a.name.slice(at + 1);
        // a plain name; a declaration (xmlns:x, which the elements and attributes named x:… in
        // an editor's SVG need); or a name with a prefix that is declared
        var ok = XML_NAME.test(local) && (at < 0 || (XML_NAME.test(prefix) && (prefix === 'xmlns' || prefix === 'xml' || declares(el, prefix))));
        if (!ok) el.removeAttribute(a.name);
      }
    });
    return root;
  }
  // Where a region is in its artboard, in the design's own pixels, 16 around it, never past the
  // artboard. The picture's copy of the artboard has everything scrolled to its start, so it is
  // measured so; a list that hides the region there is scrolled to it, and so is the copy's
  // (moves: that list's element, how far, and the boxes it can snap to: snapshotOf).
  function regionBox(b, el) {
    var at = [], moves = [], k = b.frame.getBoundingClientRect().width / b.frame.offsetWidth || 1;
    for (var n = el.parentNode; n && n !== b.frame; n = n.parentNode) {
      if (n.scrollLeft || n.scrollTop || n.scrollWidth > n.clientWidth || n.scrollHeight > n.clientHeight) at.push({ el: n, x: n.scrollLeft, y: n.scrollTop, style: n.getAttribute('style') });
    }
    function to(e, x, y) { e.scrollTo({ left: x, top: y, behavior: 'instant' }); }
    function restyle(e, was) { if (was === null) e.removeAttribute('style'); else e.setAttribute('style', was); }
    function scrolls(e) { return /auto|scroll|hidden/.test(getComputedStyle(e).overflow); }
    // e and all around it upright and at their own size, until the function it answers is called
    function upright(e) {
      var was = [];
      for (; e !== b.frame; e = e.parentNode) {
        var cs = getComputedStyle(e), turned = { transform: 'translate(0)', rotate: '0deg', scale: '1' };
        for (var p in turned) if (cs[p] && cs[p] !== 'none') {
          if (!was.length || was[was.length - 1][0] !== e) { was.push([e, e.getAttribute('style')]); e.style.setProperty('transition', 'none', 'important'); }
          e.style.setProperty(p, turned[p], 'important');
        }
      }
      // (turned back before its transition is: else it would be seen to swing back)
      return function () {
        was.forEach(function (w) { restyle(w[0], w[1]); w[0].style.setProperty('transition', 'none', 'important'); });
        was.forEach(function (w) { getComputedStyle(w[0]).transform; });
        was.forEach(function (w) { restyle(w[0], w[1]); });
      };
    }
    var lists = at.map(function (s) { return s.el; }).filter(scrolls);
    // what the first n lists show of the region
    function seen(n) {
      var q = el.getBoundingClientRect(), v = { left: q.left, top: q.top, right: q.right, bottom: q.bottom };
      lists.slice(0, n).forEach(function (e) {
        q = e.getBoundingClientRect();
        v.left = Math.max(v.left, q.left); v.top = Math.max(v.top, q.top); v.right = Math.min(v.right, q.right); v.bottom = Math.min(v.bottom, q.bottom);
      });
      return v;
    }
    // to the middle of what the list shows; one that is larger, from its start (back from the
    // list's start too: right-to-left, reversed)
    function by(a, z, from, end) {
      if (a >= from && z <= end) return 0;
      return z - a <= end - from ? (a + z - from - end) / 2 : z > end ? Math.min(a - from, z - end) : Math.max(a - from, z - end);
    }
    // want boxes that scroll with e for the picture to snap to (only a box snaps, not inline
    // text): the region's own or the nearest around it, then any other; where each is from the
    // corner of what e shows unscrolled (l, t)
    function boxesIn(e, l, t, kx, ky, want) {
      var x = e.scrollLeft, y = e.scrollTop, found = [], near = [], flat = /^horizontal/;
      var mode = flat.test(getComputedStyle(e).writingMode);
      for (var n = el; n !== e; n = n.parentNode) near.push(n);
      near.concat(Array.prototype.slice.call(e.querySelectorAll('*'))).some(function (n) {
        var cs = getComputedStyle(n), q = n.getBoundingClientRect();
        if (/^(inline|contents|none)$/.test(cs.display) || cs.position === 'sticky' || !q.width || !q.height || found.some(function (f) { return f.el === n; })) return false;
        // (a target for one direction: an older Chromium reads which by the box's own writing)
        if (want > 1 && flat.test(cs.writingMode) !== mode) return false;
        for (var p = n.parentNode; p !== e; p = p.parentNode) if (scrolls(p)) return false;
        to(e, 0, 0);
        var o = n.getBoundingClientRect();
        to(e, x, y);
        if (Math.abs(o.left - q.left - x * kx) > 1 || Math.abs(o.top - q.top - y * ky) > 1) return false;
        found.push({ el: n, left: (o.left - l) / kx, top: (o.top - t) / ky, right: (o.right - l) / kx, bottom: (o.bottom - t) / ky });
        return found.length === want;
      });
      return found;
    }
    // what bars that stick to e's edges (a header, a first column) leave free of was, by the
    // region; not one that leaves too little of port, what e shows, for it (or half of port)
    function clearOf(e, port, was, kx, ky) {
      var free = { left: was.left, top: was.top, right: was.right, bottom: was.bottom }, w = el.getBoundingClientRect(), pad = getComputedStyle(e);
      var wide = Math.min(w.width, (port.right - port.left) / 2), high = Math.min(w.height, (port.bottom - port.top) / 2);
      // (a bar sticks inside the list's padding; NaN, never true, for an edge it doesn't stick to)
      function inset(cs, edge) { return parseFloat(cs[edge]) + (parseFloat(pad['padding-' + edge]) || 0); }
      Array.prototype.forEach.call(e.querySelectorAll('*'), function (n) {
        var cs = getComputedStyle(n);
        if (cs.position !== 'sticky' || n.contains(el) || el.contains(n)) return;
        for (var p = n.parentNode; p !== e; p = p.parentNode) if (scrolls(p)) return;
        var q = n.getBoundingClientRect();
        if (q.right > w.left && q.left < w.right) {
          if (q.top <= port.top + inset(cs, 'top') * ky + 1 && q.bottom <= port.bottom - high) free.top = Math.max(free.top, q.bottom);
          if (q.bottom >= port.bottom - inset(cs, 'bottom') * ky - 1 && q.top >= port.top + high) free.bottom = Math.min(free.bottom, q.top);
        }
        if (q.bottom > w.top && q.top < w.bottom) {
          if (q.left <= port.left + inset(cs, 'left') * kx + 1 && q.right <= port.right - wide) free.left = Math.max(free.left, q.right);
          if (q.right >= port.right - inset(cs, 'right') * kx - 1 && q.left >= port.left + wide) free.right = Math.min(free.right, q.left);
        }
      });
      return free;
    }
    function reach(e, i) {
      var o = e.getBoundingClientRect(), v = seen(i), kx = o.width / e.offsetWidth || k, ky = o.height / e.offsetHeight || k;
      var l = o.left + e.clientLeft * kx, t = o.top + e.clientTop * ky, r = l + e.clientWidth * kx, d = t + e.clientHeight * ky; // (what it shows)
      function into(p) { to(e, Math.round(by(v.left, v.right, p.left, p.right) / kx), Math.round(by(v.top, v.bottom, p.top, p.bottom) / ky)); }
      var port = { left: l, top: t, right: r, bottom: d }, free = port;
      into(port);
      // (v is from the list's start. Twice: a bar can come to stick by the first move)
      for (var turn = 0; turn < 2; turn++) into(free = clearOf(e, port, free, kx, ky));
      if (e.scrollLeft || e.scrollTop) {
        moves.push({ el: e, x: e.scrollLeft, y: e.scrollTop, boxes: boxesIn(e, l, t, kx, ky, e.scrollLeft && e.scrollTop ? 2 : 1) });
      }
    }
    var v, f;
    try {
      // (a list that snaps would stop short of the region)
      at.forEach(function (s) { s.el.style.setProperty('scroll-snap-type', 'none', 'important'); to(s.el, 0, 0); });
      lists.forEach(function (e, i) { var done = upright(e); try { reach(e, i); } finally { done(); } });
      v = seen(lists.length); f = b.frame.getBoundingClientRect();
    } finally {
      at.forEach(function (s) { restyle(s.el, s.style); to(s.el, s.x, s.y); });
    }
    if (v.right <= v.left || v.bottom <= v.top) return { w: 0, h: 0 };
    // (whole pixels, a zoomed canvas's rounding errors apart)
    function low(v) { return Math.floor(v / k + 0.02); }
    function high(v) { return Math.ceil(v / k - 0.02); }
    var x = Math.max(0, low(v.left - f.left) - 16), y = Math.max(0, low(v.top - f.top) - 16);
    return { x: x, y: y, w: Math.min(b.frame.offsetWidth, high(v.right - f.left) + 16) - x, h: Math.min(b.frame.offsetHeight, high(v.bottom - f.top) + 16) - y, moves: moves };
  }
  // Where a view() animation's range starts or ends ("entry 20%", "entry" for its very start or
  // end) on its way through a list, of which an element comes in for the first fifth and leaves
  // for the last.
  function viewPoint(at, end) {
    var w = { entry: [0, 0.2], contain: [0.2, 0.6], exit: [0.8, 0.2] }[(/^(entry|contain|exit)/.exec(at) || [])[0]] || [0, 1], part = /([-\d.]+)%/.exec(at);
    return w[0] + w[1] * (part ? part[1] / 100 : end);
  }
  // A picture is drawn at the first moment of its animations, when what fades in isn't there yet.
  // So in the copy those that end ended long ago, those that loop are at their start, and those
  // that go by where an element is in sight are as in the middle of it. Marks the copies of els
  // (twins), and answers the CSS for the marks. (Not an <svg>'s <animate>. Only what the page
  // animates: a picture doesn't know the user wants less motion.)
  function endedCSS(els, twins) {
    var css = '*,*::before,*::after{transition:none!important;animation-name:none!important}', marks = {}, n = 0, views = null;
    function isView(line) {
      if (line.indexOf('view(') === 0) return true;
      if (line.indexOf('--') !== 0) return false;
      if (!views) views = [].concat.apply([], els.map(function (e) { return (getComputedStyle(e).viewTimelineName || '').split(', '); }));
      return views.indexOf(line) >= 0;
    }
    els.forEach(function (e, i) {
      var rules = '';
      ['', '::before', '::after'].forEach(function (p) {
        var cs = getComputedStyle(e, p || null), name = cs.animationName, set = { timeline: [], duration: [], delay: [], 'play-state': [] };
        if (!name || name === 'none') return;
        name.split(', ').forEach(function (_, j) {
          function of(k) { var l = (cs['animation' + k] || 'auto').split(', '); return l[j % l.length]; }
          var line = of('Timeline'), long = of('Duration'), delay = of('Delay'), state = of('PlayState'), times = parseFloat(of('IterationCount')); // (NaN: infinite)
          if (times > 0 && isView(line)) {
            var from = viewPoint(of('RangeStart'), 0), to = viewPoint(of('RangeEnd'), 1);
            line = 'auto'; long = 1 / times + 's'; delay = (from - 0.5) / Math.max(to - from, 0.001) + 's'; state = 'paused';
          } else if (line === 'auto' && times >= 0 && state !== 'paused') delay = '-1000000000s';
          set.timeline.push(line); set.duration.push(long); set.delay.push(delay); set['play-state'].push(state);
        });
        rules += '[data-sb-ended]' + p + '{animation-name:' + name + '!important';
        for (var k in set) rules += ';animation-' + k + ':' + set[k].join() + '!important';
        rules += '}';
      });
      if (!rules) return;
      if (!marks[rules]) { marks[rules] = ++n; css += rules.replace(/\[data-sb-ended\]/g, '[data-sb-ended="' + n + '"]'); }
      twins[i].setAttribute('data-sb-ended', marks[rules]);
    });
    return '\n@layer sb-ua{' + css + '}';
  }
  // The artboard itself as the picture has it, as tall as it then is, to copy and measure: until
  // the function it answers is called, before the next frame is drawn.
  function holdEnded(b) {
    var scrolled = allIn([b.frame]).filter(function (e) { return e.scrollLeft || e.scrollTop; }).map(function (e) { return { el: e, x: e.scrollLeft, y: e.scrollTop }; });
    var back = b.frame.getAnimations({ subtree: true }).filter(function (a) { return a.playState === 'running' && a.timeline === document.timeline; }).map(function (a) {
      var start = a.startTime, now = a.currentTime, end = a.effect.getComputedTiming().endTime;
      a.currentTime = end < Infinity ? end : 0;
      return function () { if (start === null) a.currentTime = now; else a.startTime = start; };
    });
    if (back.length) fitFrames([b]);
    return function () {
      back.forEach(function (f) { f(); });
      if (!back.length) return;
      fitFrames([b]);
      // (a list that ends shorter was scrolled back)
      scrolled.forEach(function (s) { if (s.el.scrollLeft !== s.x || s.el.scrollTop !== s.y) s.el.scrollTo({ left: s.x, top: s.y, behavior: 'instant' }); });
    };
  }
  function allIn(roots) { return [].concat.apply([], roots.map(function (r) { return [r].concat(Array.prototype.slice.call(r.querySelectorAll('*'))); })); }
  // (reg: the region to draw of it, with its own title; none: all of it)
  function snapshotOf(b, brand, most, reg, title) {
    var sr = b.el.shadowRoot, ser = new XMLSerializer();
    // the design's CSS as the artboard has it, with its root (:host) on the picture's wrapper
    var css = (sr.adoptedStyleSheets || []).map(function (sh) {
      try { return [].map.call(sh.cssRules, function (r) { return r.cssText; }).join('\n'); } catch (e) { return ''; }
    }).join('\n').replace(/:host\(([^()]*)\)/g, 'sb-host$1').replace(/:host\b/g, 'sb-host');
    // the app's theme, which the canvas's own boxes use
    var vars = '', rs = getComputedStyle(document.documentElement);
    for (var i = 0; i < rs.length; i++) if (rs[i].indexOf('--sb-') === 0) vars += rs[i] + ':' + rs.getPropertyValue(rs[i]) + ';';
    // (the wrapper is an element of its own name with no class or style, as the frame is in the
    // canvas: a design's div {…} or [style] {…} isn't for it, and no rule of the design's moves it)
    // (nor the picture's own root: a design's :first-child { margin-top: … } is its <svg>'s too)
    css = hoisted + '\n' + css + '\n@layer sb-ua{sb-host{all:initial!important;display:block!important}' +
      ':root,:root>foreignObject{margin:0!important;padding:0!important;border:0!important}}sb-host{' + vars + '}' +
      'sb-host .sb-frame{box-shadow:none;border-radius:0;overflow:hidden}';
    function twinOf(e) {
      if (e === b.frame) return clone;
      return twinOf(e.parentNode).childNodes[Array.prototype.indexOf.call(e.parentNode.childNodes, e)];
    }
    var clone, copies, w, h, box, release = holdEnded(b);
    try {
      clone = b.frame.cloneNode(true); copies = b.copies.map(function (d) { return d.cloneNode(true); });
      css += endedCSS(allIn([b.frame].concat(b.copies)), allIn([clone].concat(copies)));
      w = b.frame.offsetWidth; h = b.frame.offsetHeight;
      box = reg ? regionBox(b, reg.el) : { x: 0, y: 0, w: w, h: h, moves: [] };
    } finally { release(); }
    if (!(box.w > 0 && box.h > 0)) throw new Error('nothing of ' + (reg || b).id + ' shows');
    // (a picture has no script to scroll with: each list snaps, as it is laid out, to a box in it,
    // the region's own, with margins that make it as large as what the list is to show, and there)
    if (box.moves.length) css += '\n@layer sb-ua{*,*::before,*::after{scroll-snap-align:none!important}}';
    function px(v) { return v.map(function (n) { return n.toFixed(3) + 'px'; }).join(' '); }
    function set(e, o) { for (var p in o) e.style.setProperty(p, o[p], 'important'); }
    box.moves.map(function (m) { return [m, twinOf(m.el), m.boxes.map(function (q) { return twinOf(q.el); })]; }).forEach(function (t, i) {
      var m = t[0], list = t[1], x = m.x, y = m.y, e = m.el, w = e.clientWidth, h = e.clientHeight, cs = getComputedStyle(e), at = '[data-sb-at="' + i + '"]';
      list.setAttribute('data-sb-at', i);
      set(list, { 'scroll-snap-type': 'both mandatory', 'scroll-padding': '0', 'scroll-behavior': 'auto' });
      // (a scrollbar that takes no room, hidden or a phone's over the content: not in the picture)
      if (e.offsetWidth - w <= parseFloat(cs.borderLeftWidth) + parseFloat(cs.borderRightWidth) + 1 &&
        e.offsetHeight - h <= parseFloat(cs.borderTopWidth) + parseFloat(cs.borderBottomWidth) + 1) {
        set(list, { 'scrollbar-width': 'auto', 'scrollbar-color': 'auto' }); // (with either, ::-webkit-scrollbar is not looked at)
        css += '\n@layer sb-ua{' + at + '::-webkit-scrollbar{display:none!important}}';
      }
      // Scrolled both ways it needs a target for each: an older Chromium takes one only if
      // it is in sight, the other way, before the list has moved. So each reaches back to the start.
      var flat = /^horizontal/.test(cs.writingMode);
      var areas = x && y ? [
        { align: flat ? 'none start' : 'start none', left: x, top: Math.min(y, 0), right: x + w, bottom: Math.max(y, 0) + h },
        { align: flat ? 'start none' : 'none start', left: Math.min(x, 0), top: y, right: Math.max(x, 0) + w, bottom: y + h }
      ] : [{ align: 'start', left: x, top: y, right: x + w, bottom: y + h }];
      // (text right in the list: marks instead, pseudo-elements the design leaves free or elements)
      var free = ['::after', '::before'].filter(function (p) { return getComputedStyle(e, p).content === 'none'; });
      areas.forEach(function (a, j) {
        var q = m.boxes[j], mark;
        if (q) { set(t[2][j], { 'scroll-snap-align': a.align, 'scroll-margin': px([q.top - a.top, a.right - q.right, a.bottom - q.bottom, q.left - a.left]) }); return; }
        if (!(mark = free.shift())) { list.appendChild(document.createElement('sb-mark')).className = 'sb-mark' + j; mark = '>.sb-mark' + j; }
        if (cs.position === 'static') set(list, { position: 'relative' });
        css += '\n@layer sb-ua{' + at + mark + '{all:initial!important;writing-mode:inherit!important;content:""!important;display:block!important;position:absolute!important;scroll-snap-align:' + a.align + '!important;' +
          // (no size where that will do: it could call for a scrollbar; a list scrolled back from its start needs one)
          (x >= 0 && y >= 0 ? 'left:0!important;top:0!important;width:0!important;height:0!important;scroll-margin:' + px([-a.top, a.right, a.bottom, -a.left])
            : 'left:' + a.left + 'px!important;top:' + a.top + 'px!important;width:' + (a.right - a.left) + 'px!important;height:' + (a.bottom - a.top) + 'px') + '!important}}';
      });
    });
    xmlSafe(clone);
    var labs = clone.querySelector(':scope > .sb-labs');
    if (labs) clone.removeChild(labs);
    Array.prototype.forEach.call(clone.querySelectorAll('.sb-sel,.sb-flash'), function (n) { n.classList.remove('sb-sel'); n.classList.remove('sb-flash'); });
    var defs = copies.map(function (d) { return ser.serializeToString(xmlSafe(d)); }).join('');
    var svgNS = nsOf('<svg></svg>'), htmlNS = document.documentElement.namespaceURI;
    var svg = '<svg xmlns="' + svgNS + '" width="' + w + '" height="' + h + '"><foreignObject x="0" y="0" width="' + w + '" height="' + h + '">' +
      '<sb-host xmlns="' + htmlNS + '"><style>' + xmlText(css) + '</style>' +
      defs + ser.serializeToString(clone) + '</sb-host></foreignObject></svg>';
    // (characters XML has no place for, and half a surrogate pair, which no URL can carry)
    svg = svg.replace(/[\u0000-\u0008\u000B\u000C\u000E-\u001F\uFFFE\uFFFF]|[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(^|[^\uD800-\uDBFF])[\uDC00-\uDFFF]/g, '$1');
    var foot = brand ? 44 : 0;
    // twice the size, less for a large artboard: at most 8,192 px a side and 40 million pixels
    // (160 MB while it is drawn), or the fewer pixels the app asks for (a phone: opts.maxPixels)
    // (by the part drawn: a section of a very tall artboard is as sharp as any)
    var k = Math.min(2, 8192 / Math.max(box.w, box.h + foot), Math.sqrt(most / (box.w * (box.h + foot))));
    return Promise.all([loadImage('data:image/svg+xml;charset=utf-8,' + encodeURIComponent(svg)), brand ? loadImage('data:image/svg+xml;charset=utf-8,' + encodeURIComponent(LOGO.replace('{svg}', svgNS))) : null])
      .then(function (imgs) {
        var c = document.createElement('canvas');
        c.width = Math.max(1, Math.round(box.w * k)); c.height = Math.max(1, Math.round((box.h + foot) * k));
        var g = c.getContext('2d', { willReadFrequently: true }); // (in memory, not the GPU's: it is only read back)
        g.scale(k, k);
        g.fillStyle = getComputedStyle(b.frame).backgroundColor || '#fff';
        g.fillRect(0, 0, box.w, box.h);
        g.drawImage(imgs[0], -box.x, -box.y, w, h);
        if (brand) {
          g.fillStyle = '#16161e'; g.fillRect(0, box.h, box.w, foot);
          g.drawImage(imgs[1], 14, box.h + 11, 22, 22);
          g.textBaseline = 'middle';
          g.font = '600 13px system-ui, -apple-system, "Segoe UI", sans-serif';
          g.fillStyle = '#c0caf5';
          g.fillText('Switchboard', 46, box.h + foot / 2);
          var t = title;
          g.font = '500 12px system-ui, -apple-system, "Segoe UI", sans-serif';
          g.fillStyle = '#8089b3';
          var room = box.w - 46 - g.measureText('Switchboard').width - 40 - 14;
          // (cut by whole characters: half an emoji draws as a box)
          var chars = Array.from(t);
          while (chars.length > 1 && g.measureText(t).width > room) { chars.pop(); t = chars.join('') + '\u2026'; }
          g.textAlign = 'right';
          if (room > 40) g.fillText(t, box.w - 14, box.h + foot / 2);
        }
        var out = { data: c.toDataURL('image/png'), w: c.width, h: c.height, scale: k };
        c.width = c.height = 0; // (its pixels given back now, not whenever it is collected)
        // (a canvas the browser couldn't make that large answers "data:,")
        if (out.data.indexOf('data:image/png;base64,') !== 0 || out.data.length < 100) throw new Error('the artboard is too large to draw');
        return out;
      });
  }
  window.sbCanvas = {
    version: 2,
    // what this page can do beyond v2 (also in its "ready" line): "image", snapshot below; "part",
    // it draws a region too, and parts lists them
    can: CAN,
    // the artboard the user is on (for the app's "Copy C as an image")
    inView: function () { var id = boardInView(), b = boardOf(id); return b ? { id: b.id, title: b.title } : null; },
    // an artboard's regions, in the order they are in it: {id, label}
    parts: function (id) {
      return regionEls.filter(function (r) { return r.board === String(id); }).map(function (r) { return { id: r.id, label: labelOf(r.el) }; });
    },
    // starts drawing an artboard ("" the one in view) or a region (A3, with a margin) as a PNG;
    // answers a token for snapshotResult, or "" for no such part. opts.brand: the Switchboard
    // footer; opts.maxPixels: the most pixels the app takes (1 to 40 million; 40 without it)
    snapshot: function (id, opts) {
      var reg = findRegion(String(id || '')), b = boardOf(reg ? reg.board : String(id || '') || boardInView());
      if (!b) return '';
      var label = reg ? labelOf(reg.el) : '', title = reg ? reg.id + (label ? ' \u00b7 ' + label : '') : b.title;
      var token = 's' + (++snapN);
      snaps[token] = { done: false };
      // (one at a time is kept: a picture is megabytes)
      Object.keys(snaps).forEach(function (k) { if (k !== token) delete snaps[k]; });
      var most = Math.max(1e6, Math.min(40e6, Number(opts && opts.maxPixels) || 40e6));
      // (whatever goes wrong while it is drawn is the picture's answer, never the call's)
      new Promise(function (ok) { ok(snapshotOf(b, !!(opts && opts.brand), most, reg, title)); }).then(function (r) {
        if (snaps[token]) snaps[token] = { done: true, ok: true, data: r.data, w: r.w, h: r.h, scale: r.scale, board: b.id, title: title };
      }, function (e) {
        if (snaps[token]) snaps[token] = { done: true, ok: false, error: String((e && e.message) || e) };
      });
      return token;
    },
    // null while drawing; then {ok, data: "data:image/png;base64,…",
    // w, h, scale (its pixels to one of the design's), board, title} or {ok: false, error}, given once
    // (a token not known, as after the page was loaded again, is an error too)
    snapshotResult: function (token) {
      var s = snaps[String(token)];
      if (!s) return { done: true, ok: false, error: 'no such picture' };
      if (!s.done) return null;
      delete snaps[String(token)];
      return s;
    },
    // the app hosts the canvas: hosted(2) for a comment pop-up of its own, hosted() for an app
    // that lists the picks (the page's own Feedback panel is hidden either way)
    hosted: function (lv) {
      hosted = true; level = lv >= 2 ? 2 : 1;
      document.body.classList.add('hosted');
      if (fb) fb.classList.remove('open');
      if (level >= 2 && selected.length) { selected.slice().forEach(function (id) { setSelected(findRegion(id), false); }); renderFeedback(); }
      layoutBar();
      return true;
    },
    focus: function (id) { return jumpToRegion(String(id)); },
    // the app's pop-up is open on this part (after the page was loaded again): shown as picked,
    // and where it is told at once
    pick: function (id) { var t = targetById(String(id)); if (!t) return false; active = t; place(); tellAt(); return true; },
    // the app's pop-up closed (sent, or put away)
    unpick: function () { unpick(); return true; },
    // the parts commented on, in order: numbered pins
    mark: function (ids) { setPins((Array.isArray(ids) ? ids : []).slice(0, 200).map(String)); return true; },
    // the tool, from the app (its Esc leaves comment mode)
    tool: function (t) { setTool(String(t)); return tool; },
    deselect: function (id) { var r = findRegion(String(id)); if (r) { setSelected(r, false); renderFeedback(); } },
    select: function (ids) { (ids || []).forEach(function (id) { var r = findRegion(String(id)); if (r) setSelected(r, true); }); renderFeedback(); },
    clear: function () { selected.slice().forEach(function (id) { setSelected(findRegion(id), false); }); notes = {}; renderFeedback(); }
  };

  // Input: a finger, the wheel and a trackpad pan natively (Shift+wheel sideways); a mouse drag
  // scrolls from here, with either tool; two fingers pinch-zoom; Ctrl+wheel and a trackpad pinch
  // (which arrives as Ctrl+wheel) zoom, as in design tools. With the Comment tool a click or a tap
  // picks the part under it (a pin picks its part with either tool); for an app of level 1, or
  // none, it toggles a region, and Shift+drag box-selects.
  var ptr = null, pinch = null;
  // A mouse drag that lets go while moving glides on and slows down, as a finger's fling does
  // (the browser's own for a finger). Anything the user does next stops it.
  var glide = 0;
  function stopGlide() { if (glide) { cancelAnimationFrame(glide); glide = 0; } }
  function startGlide(vx, vy) {
    stopGlide();
    if (Math.hypot(vx, vy) < 0.25) return; // (px a ms: a drag that stopped before letting go)
    var last = performance.now(), fx = 0, fy = 0;
    function step(now) {
      var dt = Math.min(40, now - last); last = now;
      var decay = Math.pow(0.996, dt);
      vx *= decay; vy *= decay;
      // (whole pixels only: the rest is kept for the next frame)
      fx += vx * dt; fy += vy * dt;
      var sx = Math.trunc(fx), sy = Math.trunc(fy);
      fx -= sx; fy -= sy;
      var l = vp.scrollLeft, t = vp.scrollTop;
      vp.scrollLeft -= sx; vp.scrollTop -= sy;
      // (slow enough, or it moved nothing, which the room made below should never let happen: stop)
      if (Math.hypot(vx, vy) < 0.02 || (vp.scrollLeft === l && vp.scrollTop === t && (sx || sy))) { glide = 0; return; }
      growNow();
      glide = requestAnimationFrame(step);
    }
    glide = requestAnimationFrame(step);
  }
  vp.addEventListener('wheel', function (e) {
    if (!(e.ctrlKey || e.metaKey)) return; // (a scroll: the browser's own)
    e.preventDefault();
    var r = vp.getBoundingClientRect();
    var unit = e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? r.height : 1;
    // (a trackpad pinch's steps are small and follow the fingers; a mouse wheel's notch, 100 px
    // or more, would be a jump of almost three times: at most 1.28 times a step)
    var d = Math.max(-25, Math.min(25, e.deltaY * unit));
    zoomAt(e.clientX - r.left, e.clientY - r.top, Math.exp(-d * 0.01), true);
  }, { passive: false });
  // (any wheel stops a mouse pan's glide: the user has taken the canvas again)
  vp.addEventListener('wheel', function () { stopGlide(); }, { passive: true, capture: true });
  // Two fingers zoom about their middle. The first move with both down decides: a pinch keeps the
  // browser from scrolling (it can't once a one-finger scroll is under way: that stays a scroll).
  // The pinch follows the same two fingers; when one lifts with others still down, it goes on
  // from the next two as they are (no jump).
  function fingers(e) {
    return Array.prototype.filter.call(e.touches, function (t) { return vp.contains(t.target); });
  }
  function pairOf(e) {
    var t = fingers(e), a = null, b = null;
    if (t.length < 2) return null;
    if (pinch) t.forEach(function (x) { if (x.identifier === pinch.a) a = x; if (x.identifier === pinch.b) b = x; });
    var same = !!(a && b);
    if (!same) { a = t[0]; b = t[1]; }
    return { a: a, b: b, same: same, x: (a.clientX + b.clientX) / 2, y: (a.clientY + b.clientY) / 2, d: Math.max(1, Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY)) };
  }
  function basePinch(m) {
    var r = vp.getBoundingClientRect();
    pinch = { a: m.a.identifier, b: m.b.identifier, d0: m.d, k0: view.k, wx: (m.x - r.left - view.x) / view.k, wy: (m.y - r.top - view.y) / view.k, left: r.left, top: r.top };
  }
  vp.addEventListener('touchmove', function (e) {
    var m = pairOf(e);
    if (!m) return;
    if (!pinch) {
      if (!e.cancelable) return;
      settle();
      basePinch(m);
      ptr = null; marquee.style.display = 'none'; vp.classList.remove('panning');
    } else if (!m.same) { if (frame) apply(); basePinch(m); }
    if (e.cancelable) e.preventDefault();
    var k2 = clampK(pinch.k0 * m.d / pinch.d0);
    view.k = k2;
    fitted = false;
    view.x = m.x - pinch.left - pinch.wx * k2;
    view.y = m.y - pinch.top - pinch.wy * k2;
    applySoon();
  }, { passive: false });
  function endPinch(e) {
    if (!pinch || fingers(e).length >= 2) return;
    pinch = null;
    if (frame) apply();
    if (missed) refit();
  }
  vp.addEventListener('touchend', endPinch);
  vp.addEventListener('touchcancel', endPinch);
  // (the touch taken from the page, with no finger left: whatever it was, it's over)
  vp.addEventListener('touchcancel', function (e) {
    if (!ptr || ptr.mouse || fingers(e).length) return;
    ptr = null; marquee.style.display = 'none'; vp.classList.remove('panning');
  });
  // The elements under a point, innermost first, through the artboards' shadow roots. A touch is
  // placed by this, not by its event's target: after a touch the system took (Android's Back
  // swipe: a touchcancel, no pointercancel) the WebView gives the next one, with the same id,
  // the old touch's target.
  function pathAt(x, y) {
    var el = document.elementFromPoint(x, y), path = [];
    while (el && el.shadowRoot) {
      var inner = el.shadowRoot.elementFromPoint(x, y);
      if (!inner || inner === el) break;
      el = inner;
    }
    for (var n = el; n; n = n.parentNode || n.host) path.push(n);
    return path;
  }
  vp.addEventListener('pointerdown', function (e) {
    var mouse = e.pointerType === 'mouse';
    stopGlide();
    if (mouse && e.button !== 0) return;
    // (another finger while one is down, or a pinch: no tap. A finger that stops a fling isn't one.
    // A primary pointer is the only one down: one kept from before is stale, its end never came, as
    // when the system took the touch for its Back gesture: Android's WebView then may send a
    // touchcancel without a pointercancel)
    if (pinch || (ptr && ptr.id !== e.pointerId && !e.isPrimary) || (!mouse && (!e.isPrimary || Date.now() - scrolledAt < 150))) { ptr = null; return; }
    // (a drag pans, so it never starts a text selection, even in text a design marks selectable;
    // and, as a click anywhere does, it lets go of a selection made before and of the focus)
    if (mouse) {
      e.preventDefault(); vp.setPointerCapture(e.pointerId);
      try { getSelection().removeAllRanges(); } catch (x) {}
      if (document.activeElement && document.activeElement !== document.body && document.activeElement.blur) document.activeElement.blur();
    }
    var path = mouse ? e.composedPath() : pathAt(e.clientX, e.clientY), region = null;
    for (var i = 0; i < path.length && !region; i++) {
      var n = path[i];
      if (n && n.getAttribute && n.getAttribute('data-region')) region = findRegion(n.getAttribute('data-region'));
    }
    var target = tool === 'comment' ? targetAt(path) : null;
    ptr = { id: e.pointerId, mouse: mouse, x0: e.clientX, y0: e.clientY, lx: e.clientX, ly: e.clientY, region: region, target: target, pin: pinAt(path), box: mouse && e.shiftKey && tool === 'comment' && level < 2, moved: false };
    if (ptr.box) { marquee.style.display = 'block'; sizeMarquee(e.clientX, e.clientY, e.clientX, e.clientY); }
  });
  vp.addEventListener('pointermove', function (e) {
    // (no button down: the part under a mouse, in comment mode)
    if (!ptr) { if (tool === 'comment' && e.pointerType === 'mouse' && !pinAt(e.composedPath())) setHover(targetAt(e.composedPath())); else if (hoverT) setHover(null); return; }
    if (e.pointerId !== ptr.id) return;
    var dx = e.clientX - ptr.x0, dy = e.clientY - ptr.y0;
    if (Math.abs(dx) > (ptr.mouse ? 3 : 8) || Math.abs(dy) > (ptr.mouse ? 3 : 8)) ptr.moved = true;
    if (ptr.box) { if (ptr.moved) sizeMarquee(ptr.x0, ptr.y0, e.clientX, e.clientY); return; }
    // (a finger's pan is the browser's: only a mouse drag scrolls from here)
    // (by the step since the last move: a Ctrl+wheel zoom mid-drag doesn't make it jump)
    // (in comment mode a click on a part picks it, so a drag from one pans once it has moved)
    if (ptr.mouse && (!ptr.target || ptr.moved) && !(ptr.pin && !ptr.moved)) {
      if (!ptr.panning) { ptr.panning = true; vp.classList.add('panning'); if (hoverT) setHover(null); }
      vp.scrollLeft -= e.clientX - ptr.lx; vp.scrollTop -= e.clientY - ptr.ly;
      growNow();
      // (the last moves, for the glide when it lets go)
      var now = performance.now();
      (ptr.trail || (ptr.trail = [])).push([now, e.clientX, e.clientY]);
      while (ptr.trail.length > 2 && now - ptr.trail[0][0] > 90) ptr.trail.shift();
    }
    ptr.lx = e.clientX; ptr.ly = e.clientY;
  });
  vp.addEventListener('pointerup', function (e) {
    if (!ptr || e.pointerId !== ptr.id) return;
    marquee.style.display = 'none';
    settle();
    var tap = !ptr.moved, legacy = tool === 'comment' && level < 2;
    var picked = (ptr.box && ptr.moved) || (tap && legacy && !ptr.pin && ptr.region);
    if (tap && ptr.pin && level >= 2) {
      var pt = targetById(ptr.pin);
      if (pt) pickTarget(pt);
    } else if (tap && tool === 'comment' && level >= 2) {
      if (ptr.target) pickTarget(ptr.target);
      else if (active) { unpick(); post({ t: 'dismiss' }); } // (a click on nothing lets the part go)
    } else if (tap && level >= 2 && active && !ptr.pin) {
      unpick(); post({ t: 'dismiss' }); // (Move: a click anywhere off the pop-up lets the part go)
    } else if (ptr.box && ptr.moved) {
      var x1 = Math.min(ptr.x0, e.clientX), x2 = Math.max(ptr.x0, e.clientX), y1 = Math.min(ptr.y0, e.clientY), y2 = Math.max(ptr.y0, e.clientY);
      regionEls.forEach(function (reg) {
        var rr = reg.el.getBoundingClientRect();
        setSelected(reg, rr.left < x2 && rr.right > x1 && rr.top < y2 && rr.bottom > y1);
      });
    } else if (picked) {
      setSelected(ptr.region, selected.indexOf(ptr.region.id) < 0);
      if (!hosted && fb && selected.length === 1) { fb.classList.add('open'); document.getElementById('fbToggle').setAttribute('aria-pressed', 'true'); }
    }
    vp.classList.remove('panning');
    if (ptr.mouse && ptr.panning && ptr.trail && ptr.trail.length > 1) {
      var tr = ptr.trail, a = tr[0], z = tr[tr.length - 1], dt = z[0] - a[0];
      // (only a drag still moving when it let go: one that paused first stays where it is)
      if (dt > 0 && performance.now() - z[0] < 60) startGlide((z[1] - a[1]) / dt, (z[2] - a[2]) / dt);
    }
    ptr = null;
    if (picked) renderFeedback(); // (a pan picks nothing: nothing to tell the app)
    if (missed) refit();
  });
  // (the browser takes a finger over when it starts scrolling: no tap, and no pick)
  vp.addEventListener('pointerleave', function (e) { if (!ptr && e.pointerType === 'mouse' && hoverT) setHover(null); });
  vp.addEventListener('pointercancel', function (e) {
    if (!ptr || e.pointerId !== ptr.id) return;
    ptr = null; marquee.style.display = 'none'; vp.classList.remove('panning');
    if (missed && !pinch) refit(); // (Android cancels a touch on rotation: the new size still fits)
  });
  function sizeMarquee(x1, y1, x2, y2) {
    var r = vp.getBoundingClientRect(); // (the marquee is in the scroll area: it scrolls with the rows)
    marquee.style.left = (Math.min(x1, x2) - r.left + vp.scrollLeft) + 'px';
    marquee.style.top = (Math.min(y1, y2) - r.top + vp.scrollTop) + 'px';
    marquee.style.width = Math.abs(x2 - x1) + 'px';
    marquee.style.height = Math.abs(y2 - y1) + 'px';
  }

  document.getElementById('zoomIn').addEventListener('click', function () { var r = vp.getBoundingClientRect(); zoomAt(r.width / 2, r.height / 2, 1.25); });
  document.getElementById('zoomOut').addEventListener('click', function () { var r = vp.getBoundingClientRect(); zoomAt(r.width / 2, r.height / 2, 0.8); });
  document.getElementById('fitAll').addEventListener('click', function () { nav('all'); });
  document.getElementById('toolPan').addEventListener('click', function () { setTool('pan'); });
  document.getElementById('toolComment').addEventListener('click', function () { setTool('comment'); });
  // H or V: Move; C: Comment; Esc lets the part picked go, else leaves comment mode. Not while
  // typing (the page's own Feedback panel), nor with a modifier (the app's shortcuts).
  document.addEventListener('keydown', function (e) {
    stopGlide();
    if (e.ctrlKey || e.metaKey || e.altKey || e.defaultPrevented) return;
    // (the element itself, inside an artboard's shadow root too: e.target is retargeted to the
    // artboard there, so a field in a design would lose its C to the tool)
    var t = (e.composedPath && e.composedPath()[0]) || e.target, tag = t && t.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || (t && t.isContentEditable)) return;
    var k = (e.key || '').toLowerCase();
    if (k === 'h' || k === 'v') setTool('pan');
    else if (k === 'c') setTool('comment');
    else if (k === 'escape' && active) { unpick(); post({ t: 'dismiss' }); }
    else if (k === 'escape' && tool === 'comment') setTool('pan');
    else return;
    e.preventDefault();
  });
  document.getElementById('fbToggle').addEventListener('click', function () {
    this.setAttribute('aria-pressed', String(fb.classList.toggle('open')));
  });
  // (no Copy button: the sandbox has no clipboard JS; the payload is copied natively)

  // boot: #a, #b … opens that artboard; a narrow screen opens on the first one. A page without a
  // box yet (an app sizes it later) makes that choice once it has one.
  renderFeedback();
  layoutBar();
  apply();
  var booted = false, sized = '', missed = false;
  function boot() {
    var r = vp.getBoundingClientRect();
    if (r.width < 40 || r.height < 40) return;
    booted = true;
    placeLabels();
    var h = (location.hash || '').replace('#', '');
    if (h) nav(h);
    else if (boards.length && r.width < 640) nav(boards[0].id);
    else nav('all');
    // the layer from here, first drawn at the scale it opens at (not before a late fit)
    rasterK = view.k;
    world.classList.add('layer');
    sized = bodySize();
    document.body.classList.add('sb-ready'); // (fitted: the artboards show, canvas.css)
  }
  boot();
  // A new size fits again, unless the user has moved the view since. The viewport's own size is
  // watched, not only the window's: an app can give the page its height after it booted (the
  // Android WebView lays a page out against a zero-height box first) without any resize event.
  // The page's box decides a new fit (the body: the feedback panel opening under the viewport is no
  // new size); any new size of the viewport keeps the view where it is and sizes the scroll area for
  // it. A size met mid-gesture is taken when the gesture ends.
  function bodySize() { var r = document.body.getBoundingClientRect(); return Math.round(r.width) + 'x' + Math.round(r.height); }
  function refit() {
    layoutBar();
    if (!booted) { boot(); return; }
    var now = bodySize();
    if (now === sized && boxSize() === wroteSize) return;
    if (ptr || pinch) { missed = true; return; }
    missed = false;
    stopGlide(); // (a new size: the view is fitted or kept, not carried on)
    var grew = now !== sized;
    sized = now;
    // (not while a part is picked: the keyboard coming up for the app's pop-up would move it away)
    if (grew && fitted && !active) { if (fitMode === 'all') fitAll(); else fitBoard(fitMode); }
    else { settle(); apply(); keepInView(); }
    tellAt();
  }
  // The part picked stays in sight when the canvas gets shorter (the keyboard coming up under
  // the app's pop-up on a phone): its top about halfway down, with room above it for the pop-up.
  function keepInView() {
    if (!active) return;
    var r = vp.getBoundingClientRect(), rr = active.el.getBoundingClientRect();
    if (rr.top >= r.top + 8 && Math.min(rr.bottom, rr.top + r.height / 2) <= r.bottom - 8) return;
    fitted = false;
    view.y += r.top + Math.round(r.height * 0.45) - rr.top;
    apply();
  }
  window.addEventListener('resize', refit);
  if (window.ResizeObserver) {
    var ro = new ResizeObserver(function () { requestAnimationFrame(refit); });
    ro.observe(document.body); ro.observe(vp);
  }
  post({ t: 'ready', v: 2, can: CAN, boards: boards.map(function (b) { return { id: b.id, title: b.title }; }) });

  // Structural self-check: the user is the visual reviewer, you are the structural one.
  window.__sbCheck = function () {
    var fails = [];
    function ok(c, m) { if (!c) fails.push(m); }
    ok(boards.length >= 1, 'no artboards');
    ok(regionEls.length >= 1, 'no numbered regions');
    ok(typeof window.sbCanvas.hosted === 'function', 'the app bridge (window.sbCanvas) is missing');
    ok(!document.querySelector('iframe'), 'iframe present');
    ok(!document.querySelector('script[src],link[rel=stylesheet],img[src^="http"]'), 'external resource');
    if (payload) {
      var ps = getComputedStyle(payload);
      ok(ps.userSelect === 'text' || ps.webkitUserSelect === 'text', 'payload not selectable');
      ok(!vp.contains(payload), 'payload inside the viewport');
    }
    var seen = {};
    regionEls.forEach(function (r) { ok(!seen[r.id], 'duplicate region ' + r.id); seen[r.id] = 1; ok(/^[A-Z][0-9]{1,3}$/.test(r.id), 'region id ' + r.id + ' is not like A1'); });
    boards.forEach(function (b) {
      ok(!!b.el.shadowRoot, 'shadow root missing on ' + b.id);
      ok(!!b.el.shadowRoot.querySelector('.sb-frame [data-region]'), 'artboard ' + b.id + ' has no region');
      var text = (b.el.shadowRoot.adoptedStyleSheets || []).map(function (x) { try { return [].map.call(x.cssRules, function (r) { return r.cssText; }).join(''); } catch (e) { return ''; } }).join('');
      ok(!/position:\s*fixed/.test(text.replace(/\.sb-[\w-]+\{[^}]*\}/g, '')), 'position:fixed inside artboard ' + b.id);
    });
    var total = document.documentElement.outerHTML.length;
    boards.forEach(function (b) { total += b.el.shadowRoot ? b.el.shadowRoot.innerHTML.length : 0; });
    ok(total < 2 * 1024 * 1024, 'over the 2 MB artifact cap');
    return fails;
  };
  var f = window.__sbCheck();
  chrome('body > #check', 'check').textContent = f.length ? 'FAIL: ' + f.join('; ') : 'PASS';
})();
