// Admin page behaviour: clears the add-channel form after a save, and turns
// failed htmx requests into a visible message instead of a silent no-op.
(function () {
  function flash(message) {
    var el = document.getElementById('flash');
    if (!el) return;
    el.className = 'flash error';
    el.setAttribute('role', 'alert');
    el.textContent = message;
  }

  function messageFor(status) {
    if (status === 403) return 'Your session is out of date. Reload the page and try again.';
    if (status === 404) return 'That server or channel was not found, or you no longer have access to it.';
    if (status >= 500) return 'Something went wrong on the server. Try again, and check the bot logs if it keeps happening.';
    return 'The request failed. Reload the page and try again.';
  }

  document.addEventListener('htmx:responseError', function (e) {
    flash(messageFor(e.detail.xhr.status));
  });
  document.addEventListener('htmx:sendError', function () {
    flash('Could not reach the server. Check your connection and try again.');
  });
  document.addEventListener('htmx:timeout', function () {
    flash('The request timed out. Try again.');
  });

  document.addEventListener('htmx:afterRequest', function (e) {
    var form = e.detail.elt;
    if (!form || form.id !== 'add-form' || !e.detail.successful) return;
    if (e.detail.xhr.getResponseHeader('X-Saved') !== '1') return;

    var round = form.querySelector('#round');
    form.reset();
    if (round && round.dataset.initial !== undefined) round.innerHTML = round.dataset.initial;
    form.querySelectorAll('select[data-enhanced]').forEach(function (s) {
      if (s._comboRebuild) s._comboRebuild();
    });
  });
})();
