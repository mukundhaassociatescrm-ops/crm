// Runs on the Mukundha Billing pages: tells the page the helper is installed and passes an
// auto-fill request (from the page itself only) to the background worker.
(function () {
  // 1.3.3: on plain http only office (private) LAN addresses – e.g. Billing on the NAS at http://192.168.0.103:8770
  if (location.protocol === "http:" && !/^(localhost|127\.0\.0\.1|192\.168\.\d{1,3}\.\d{1,3}|10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})$/.test(location.hostname)) return;
  try { document.documentElement.dataset.mbExt = "1"; } catch (e) {}
  // 1.3.1: the result of the fill in the portal tab, passed on to the page
  chrome.runtime.onMessage.addListener(function (m) {
    if (m && m.type === "mb-autofill-result") window.postMessage({ type: "mb-portal-autofill-result", ok: !!m.ok, msg: m.msg || "", kind: m.kind || "" }, location.origin);
  });
  window.addEventListener("message", function (ev) {
    if (ev.source !== window || !ev.data || ev.data.type !== "mb-portal-autofill") return;
    var d = ev.data;
    if (typeof d.url !== "string" || typeof d.user !== "string" || typeof d.pass !== "string") return;
    // 1.4.1: after the extension is updated or reloaded, this old copy of the script is cut off from it
    // ("Extension context invalidated") – tell the page to reload instead of failing silently.
    var stale = function () {
      try { delete document.documentElement.dataset.mbExt; } catch (e) {}
      window.postMessage({ type: "mb-portal-autofill-ok", ok: false, error: "Desk Capture was updated – press Ctrl+F5 to reload this Billing page, then try again." }, location.origin);
    };
    if (!chrome.runtime || !chrome.runtime.id) return stale();
    try {
      chrome.runtime.sendMessage({ op: "open", kind: d.kind, url: d.url, user: d.user, pass: d.pass, collect: typeof d.collect === "string" ? d.collect : "", gstin: typeof d.gstin === "string" ? d.gstin : "", tan: typeof d.tan === "string" ? d.tan : "" }, function (r) {
        if (chrome.runtime.lastError && !r) return window.postMessage({ type: "mb-portal-autofill-ok", ok: false, error: chrome.runtime.lastError.message }, location.origin);
        window.postMessage({ type: "mb-portal-autofill-ok", ok: !!(r && r.ok), error: r && r.error }, location.origin);
      });
    } catch (e) { stale(); }
  });
})();
