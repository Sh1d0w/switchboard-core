// A plan's answer buttons: a click names the question and the answer by number to the app, which
// asks the server to send it (POST /artifacts/{id}/answer) and calls back: sbPlan.update(page)
// puts the new version's page into this one, sbPlan.retry() gives the buttons back.
(function () {
  var asked = null, before = '';
  function done() {
    asked = null;
    document.querySelectorAll('main.pp').forEach(function (m) { m.removeAttribute('aria-busy'); });
  }
  document.addEventListener('click', function (e) {
    var b = e.target.closest && e.target.closest('button.pp-opt');
    if (!b || asked) return;
    asked = b.closest('.pp-ask');
    before = asked.outerHTML;
    asked.querySelectorAll('button').forEach(function (o) { o.disabled = true; if (o !== b) o.classList.add('off'); });
    var tag = b.querySelector('.pp-rec') || b.querySelector('b').appendChild(document.createElement('span'));
    tag.className = 'pp-rec';
    tag.textContent = 'Sending…';
    b.classList.add('sending');
    asked.closest('main.pp').setAttribute('aria-busy', 'true');
    console.info('sb-plan ' + JSON.stringify({ t: 'answer', q: +b.dataset.q, a: +b.dataset.a }));
  });
  // (an answered question keeps its height until the page gets another width)
  var width = innerWidth;
  addEventListener('resize', function () {
    if (innerWidth === width) return;
    width = innerWidth;
    document.querySelectorAll('.pp-ask').forEach(function (o) { o.style.minHeight = ''; });
  });
  window.sbPlan = {
    update: function (page) {
      var next = new DOMParser().parseFromString(page, 'text/html').querySelector('main.pp'), main = document.querySelector('main.pp');
      if (!next || !main) return false;
      var was = Array.from(main.children), now = Array.from(next.children);
      if (was.length !== now.length) main.replaceChildren.apply(main, now);
      else was.forEach(function (el, i) {
        var html = now[i].outerHTML;
        if ((el.sbHtml || el.outerHTML) === html) return;
        if (el === asked && now[i].querySelector('.picked')) { // (as high as it was: nothing below it moves)
          now[i].sbHtml = html;
          now[i].classList.add('now');
          now[i].style.minHeight = el.getBoundingClientRect().height + 'px';
        }
        el.replaceWith(now[i]);
      });
      done();
      return true;
    },
    retry: function () {
      if (asked) asked.outerHTML = before;
      done();
    }
  };
})();
