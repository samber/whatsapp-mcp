package waauth

// permissionScript shows a loader from the click on "Continue" until the
// browser leaves the page. The submit finishes the pairing on the server (user
// and device rows, other clients, the redirect back to the assistant), which
// can take several seconds, and the page used to look frozen meanwhile. The
// script swaps the button label for a spinner, locks the choices through CSS
// only (a disabled radio would drop out of the form data), refuses a second
// submit of the same form, and undoes it all when the browser restores the
// page from its back-forward cache. Never use a backtick in it: it sits in a
// Go raw string.
const permissionScript = `(function () {
  var form = document.querySelector('form[data-busy]');
  if (!form) { return; }
  var button = form.querySelector('button[type="submit"]');
  var note = document.querySelector('[data-busy-note]');
  if (!button) { return; }
  var label = button.textContent;
  var busy = false;
  var show = function (on) {
    busy = on;
    button.disabled = on;
    if (on) { form.setAttribute('aria-busy', 'true'); } else { form.removeAttribute('aria-busy'); }
    if (note) { note.hidden = !on; }
    button.textContent = '';
    if (on) {
      var spin = document.createElement('span');
      spin.className = 'spinner small';
      spin.setAttribute('aria-hidden', 'true');
      button.appendChild(spin);
      button.appendChild(document.createTextNode(button.getAttribute('data-busy-label') || label));
    } else {
      button.textContent = label;
    }
  };
  form.addEventListener('submit', function (event) {
    if (busy) { event.preventDefault(); return; }
    show(true);
  });
  window.addEventListener('pageshow', function (event) {
    if (event.persisted && busy) { show(false); }
  });
})();`
