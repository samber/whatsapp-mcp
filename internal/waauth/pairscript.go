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

// pairScriptSource refreshes the QR code in place, so text typed in the phone
// number field survives. Every period it asks the server for the pairing page,
// decodes the new QR image off-screen (setting src on the visible image
// directly blanks it until the decode ends, which shows as a blink), swaps it
// in once ready, and reloads the whole page
// when the page's state changed (code ready, codes ran out) or the pairing
// ended (204). The first reload stops the polling: the reload claims the
// finished pairing and may take longer than one period, and a second reload
// would cancel its redirect and land on the already-claimed page. Never use a backtick in it: it sits in a Go raw string.
const pairScriptSource = `(function () {
  var section = document.querySelector('[data-state]');
  var img = document.querySelector('img.qr');
  if (!section) { return; }
  var timer = null;
  var reloading = false;
  var reload = function () {
    if (reloading) { return; }
    reloading = true;
    clearInterval(timer);
    location.reload();
  };
  var poll = function () {
    if (reloading) { return; }
    var url = new URL(location.href);
    url.searchParams.set('` + paramPoll + `', '1');
    fetch(url, { credentials: 'same-origin', cache: 'no-store' })
      .then(function (res) {
        if (res.status === 204 || !res.ok) { reload(); return null; }
        return res.text();
      })
      .then(function (body) {
        if (body === null || reloading) { return; }
        var doc = new DOMParser().parseFromString(body, 'text/html');
        var next = doc.querySelector('[data-state]');
        if (!next || next.getAttribute('data-state') !== section.getAttribute('data-state')) {
          reload();
          return;
        }
        var nextImg = doc.querySelector('img.qr');
        if (!img || !nextImg || img.src === nextImg.src) { return; }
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
