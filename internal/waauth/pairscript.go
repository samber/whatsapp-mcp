package waauth

import (
	"strconv"
	"strings"
)

// paramPoll marks a GET of the pairing page made by pairScript. Such a
// request never claims a finished pairing: that claim is one-shot and belongs
// to the browser navigation that follows the redirect to the next step.
const paramPoll = "poll"

// pollPlaceholder stands for the poll period in pairScriptSource.
const pollPlaceholder = "__POLL_MS__"

// pairScriptSource keeps the page current without losing what the user typed
// in the phone number field. Every period it asks the server for the pairing
// page and copies what changed into the visible one: the next QR code (decoded
// off-screen and swapped in once ready, since setting src on the visible image
// directly blanks it until the decode ends, which shows as a blink), the
// preparing spinner turning into the first code, the linking code. It never
// touches the form. It reloads the whole page only when the page can no longer
// stay (the codes ran out, the pairing ended with a 204, the step is gone): the
// form is gone or the next step is a navigation. A failed poll (rate limit,
// server error, network) is ignored and retried next period. The first reload
// stops the polling: the reload claims the finished pairing and may take longer
// than one period, and a second reload would cancel its redirect and land on
// the already-claimed page. A page that starts in the failed state has nothing
// to follow, so the script leaves it alone. Never use a backtick in it: it sits in a Go raw string.
const pairScriptSource = `(function () {
  var section = document.querySelector('[data-state]');
  if (!section || section.getAttribute('data-state') === 'failed') { return; }
  var timer = null;
  var reloading = false;
  var reload = function () {
    if (reloading) { return; }
    reloading = true;
    clearInterval(timer);
    location.reload();
  };
  var sync = function (doc, name) {
    var sel = '[data-slot="' + name + '"]';
    var cur = section.querySelector(sel);
    var nxt = doc.querySelector(sel);
    if (cur && nxt && cur.innerHTML !== nxt.innerHTML) { cur.innerHTML = nxt.innerHTML; }
  };
  var poll = function () {
    if (reloading) { return; }
    var url = new URL(location.href);
    url.searchParams.set('` + paramPoll + `', '1');
    fetch(url, { credentials: 'same-origin', cache: 'no-store' })
      .then(function (res) {
        if (res.status === 204) { reload(); return null; }
        if (res.status === 429 || res.status >= 500) { return null; }
        if (!res.ok) { reload(); return null; }
        return res.text();
      })
      .then(function (body) {
        if (body === null || reloading) { return; }
        var doc = new DOMParser().parseFromString(body, 'text/html');
        var next = doc.querySelector('[data-state]');
        if (!next || next.getAttribute('data-state') === 'failed') {
          reload();
          return;
        }
        section.setAttribute('data-state', next.getAttribute('data-state'));
        sync(doc, 'code');
        var nextImg = doc.querySelector('img.qr');
        var img = section.querySelector('img.qr');
        if (!img || !nextImg) { sync(doc, 'qr'); return; }
        if (img.src === nextImg.src) { return; }
        var src = nextImg.src;
        var swap = function () { img.src = src; };
        var fresh = new Image();
        fresh.src = src;
        if (fresh.decode) { fresh.decode().then(swap, swap); } else { fresh.onload = swap; fresh.onerror = swap; }
      })
      .catch(function () {});
  };
  timer = setInterval(poll, ` + pollPlaceholder + `);
})();`

// pairScript is pairScriptSource with the poll period of qrRefreshSeconds.
var pairScript = strings.ReplaceAll(pairScriptSource, pollPlaceholder, strconv.Itoa(qrRefreshSeconds*1000))
