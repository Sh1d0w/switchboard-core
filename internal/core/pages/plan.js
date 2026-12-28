// A plan's answer buttons: a click names the question and the answer by number to the app, which
// asks the server to send it (POST /artifacts/{id}/answer) and loads the page again.
(function () {
  document.addEventListener('click', function (e) {
    var b = e.target.closest && e.target.closest('button.pp-opt');
    if (!b || b.disabled) return;
    b.closest('.pp-opts').querySelectorAll('button').forEach(function (o) { o.disabled = true; if (o !== b) o.classList.add('off'); });
    b.classList.add('sending');
    b.setAttribute('aria-busy', 'true');
    console.info('sb-plan ' + JSON.stringify({ t: 'answer', q: +b.dataset.q, a: +b.dataset.a }));
  });
})();
