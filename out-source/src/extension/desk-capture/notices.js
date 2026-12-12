// Desk Capture 1.4.6 – GST notice collector (no API), including portal PDFs.
// Runs on services.gst.gov.in. Reads the notice / order tables of "View Notices and Orders" and
// "View Additional Notices and Orders" and sends the rows to Mukundha Billing's notice register.
//  * Read only: it clicks only the row's View action; it never clicks Reply or Submit.
//  * The captcha is always typed by the person; this script starts only after sign-in.
//  * When Billing started a "Collect notices" run for this tab, it also goes to the notices page by itself and
//    sends what it finds without a click. Otherwise it shows a "Send to Billing" button on the notices page.
(function () {
  if (window.__mbNotices) return;
  window.__mbNotices = true;
  const NOTICES_URL = "https://services.gst.gov.in/services/auth/notices"; // Services › User Services › View Notices and Orders
  const reG = /\b\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]\b/;
  const ask = m => new Promise(res => { try { chrome.runtime.sendMessage(m, r => { void chrome.runtime.lastError; res(r); }); } catch (e) { res(null); } });
  const txt = el => (el ? (el.innerText || el.textContent || "") : "").replace(/\s+/g, " ").trim();
  const visible = el => !!el && (el.offsetParent !== null || el.getClientRects().length > 0);

  // which column holds what – by the header wording the portal uses
  const COLS = [
    ["ref", /(notice|order|reference|ref\.?)\s*(id|no|number)|^ref|^id$/i],
    ["issued", /(date of issu|issue date|issued on|^date$|notice date|order date)/i],
    ["due", /(due date|reply by|last date|date of (reply|response)|respond by|personal hearing)/i],
    ["desc", /(description|subject|particulars)/i],
    ["title", /(type|notice\/order|notice or order|^notice$|^order$|form)/i],
    ["amount", /(amount|demand)/i],
    ["section", /section/i],
    ["period", /(period|financial year|tax period|^fy)/i],
    ["by", /(issued by|officer|authority|designation)/i],
    ["status", /(status|replied|action taken)/i],
    ["arn", /^arn|application reference/i],
  ];

  function readTables() {
    const out = [];
    document.querySelectorAll("table").forEach(t => {
      if (!visible(t)) return;
      let headerRows = [...t.querySelectorAll("thead tr")];
      if (!headerRows.length) headerRows = [...t.querySelectorAll("tr")].slice(0, 1);
      // GST adds a filter-input row under the actual labels. Pick the header row
      // that best matches known notice fields instead of flattening both rows.
      let head = [], bestScore = -1;
      headerRows.forEach(hr => {
        const cells = [...hr.children].filter(c => /^(TH|TD)$/.test(c.tagName));
        const labels = cells.map(txt);
        const score = labels.reduce((n, label) => n + (COLS.some(([, re]) => re.test(label)) ? 1 : 0), 0);
        if (score > bestScore) { bestScore = score; head = cells; }
      });
      const names = head.map(txt);
      const joined = names.join(" | ").toLowerCase();
      if (!/notice|order/.test(joined) || !/date/.test(joined)) return; // not a notice table
      const map = {};
      names.forEach((n, i) => { for (const [k, re] of COLS) { if (map[k] === undefined && re.test(n)) { map[k] = i; break; } } });
      if (map.ref === undefined && map.title === undefined) return;
      const body = t.tBodies.length ? [...t.tBodies].flatMap(b => [...b.rows]) : [...t.rows].slice(1);
      body.forEach(tr => {
        const c = [...tr.cells];
        if (c.length < 2) return; // "no records" row etc.
        const g = k => (map[k] !== undefined && c[map[k]] ? txt(c[map[k]]) : "");
        const row = { ref: g("ref"), title: g("desc") || g("title"), type: g("title"), issued: g("issued"), due: g("due"), section: g("section"), period: g("period"), by: g("by"), status: g("status"), arn: g("arn"), amount: g("amount") };
        if (!row.ref) row.ref = (txt(tr).match(/\b[A-Z]{2}\d{2}[0-9A-Z]{8,}\b/) || [""])[0]; // portal reference numbers look like ZA330...
        if (!row.ref || /no record|no data/i.test(txt(tr))) return;
        row.hasDoc = !!tr.querySelector("a[href*='.pdf'], a[href*='download' i], button[title*='download' i], a[title*='download' i], i[class*='download' i]");
        row._tr = tr;
        out.push(row);
      });
    });
    const seen = new Set();
    return out.filter(r => !seen.has(r.ref) && seen.add(r.ref)).slice(0, 500);
  }

  const tabName = () => {
    const on = document.querySelector(".nav-tabs .active, [role=tab][aria-selected=true], .tabs .active, li.active > a");
    const s = txt(on);
    return /additional/i.test(s) || /additional/i.test(location.href) ? "Additional notices and orders" : "Notices and orders";
  };
  const pageGstin = () => {
    let text = document.body && document.body.innerText || "";
    try { if (window.top !== window && window.top.document.body) text += " " + window.top.document.body.innerText; } catch (e) {}
    const m = text.match(reG); return m ? m[0] : "";
  };
  const noticeTableInFrame = () => [...document.querySelectorAll("iframe")].some(f => { try { return !!f.contentDocument && !!f.contentDocument.querySelector("table"); } catch (e) { return false; } });

  let bar = null;
  function showBar(text, button, onClick, bad) {
    if (!bar) {
      bar = document.createElement("div");
      bar.style.cssText = "position:fixed;z-index:2147483647;right:16px;bottom:16px;max-width:460px;background:#1d2433;color:#fff;font:600 13.5px/1.45 system-ui,sans-serif;padding:12px 14px;border-radius:12px;box-shadow:0 10px 30px #0005;display:flex;gap:10px;align-items:center";
      document.documentElement.appendChild(bar);
    }
    bar.style.background = bad ? "#9b2c1f" : "#1d2433";
    bar.innerHTML = "";
    const s = document.createElement("span"); s.textContent = text; s.style.flex = "1"; bar.appendChild(s);
    if (button) { const b = document.createElement("button"); b.textContent = button; b.style.cssText = "background:#6d4aff;color:#fff;border:0;border-radius:8px;padding:7px 12px;font:600 13px system-ui;cursor:pointer;white-space:nowrap"; b.onclick = onClick; bar.appendChild(b); }
    const x = document.createElement("button"); x.textContent = "✕"; x.title = "Hide"; x.style.cssText = "background:none;border:0;color:#fff;font-size:15px;cursor:pointer;opacity:.7"; x.onclick = () => { bar.remove(); bar = null; }; bar.appendChild(x);
  }

  const sent = new Set(); // what this page already sent (tab + refs)
  let busy = false;
  const plainRows = rows => rows.map(({ _tr, ...r }) => r);
  const linkUrl = a => {
    const raw = a.getAttribute("href") || a.getAttribute("ng-href") || a.getAttribute("data-href") || a.getAttribute("data-url") || "";
    if (/^javascript:/i.test(raw)) return "";
    try { return new URL(raw, location.href).href; } catch (e) { return ""; }
  };
  const visibleLinks = root => [...root.querySelectorAll("a[href],a[ng-href],a[data-href],a[data-url]")]
    .filter(a => visible(a) && /pdf|download|document/i.test([txt(a), a.title, a.getAttribute("aria-label"), a.href].join(" ")))
    .map(a => ({ url: linkUrl(a), name: txt(a) || a.title || a.getAttribute("aria-label") || "" }))
    .filter(x => x.url && (/^https?:/i.test(x.url) || /^blob:/i.test(x.url) || /^data:application\/pdf/i.test(x.url)));
  function detailRoot() {
    const roots = [...document.querySelectorAll('[role="dialog"],.modal.show,.modal.in,.modal,.offcanvas.show,.ui-dialog,[class*="detail-panel" i],[class*="notice-detail" i]')].filter(visible);
    return roots[roots.length - 1] || document.body;
  }
  const viewAction = tr => [...tr.querySelectorAll("a,button,[role=button]")].find(el => visible(el) && /^view(?:\s+(?:details?|document))?$/i.test(txt(el)));
  const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
  async function waitForPdfLinks(tr, before) {
    const until = Date.now() + 9000;
    let last = [];
    while (Date.now() < until) {
      const root = detailRoot();
      last = visibleLinks(root);
      if (root === document.body) last = last.filter(x => !before.has(x.url));
      // If the portal expands the row rather than opening a modal, inspect its siblings too.
      if (!last.length && tr && tr.parentElement) {
        const next = tr.nextElementSibling;
        if (next && visible(next)) last = visibleLinks(next);
      }
      if (last.length) return last;
      await pause(300);
    }
    return last;
  }
  function closeDetail() {
    const root = detailRoot();
    const close = [...root.querySelectorAll("button,a,[role=button]")].find(el => visible(el) && (
      /^(close|cancel|×|✕)$/i.test(txt(el)) || /^(close|dismiss)$/i.test(el.getAttribute("aria-label") || el.title || "")
    ));
    if (close && root !== document.body) { close.click(); return; }
    if (root !== document.body) {
      root.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
      document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    }
  }
  function toB64(bytes) {
    let s = "";
    for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
    return btoa(s);
  }
  function pdfFileName(row, label) {
    const safe = String(label || "notice").replace(/[^\w.-]+/g, "_").replace(/^_+|_+$/g, "").slice(0, 80);
    return `${row.ref}_${safe || "notice"}.pdf`;
  }
  function downloadPdf(bytes, row, label) {
    const name = pdfFileName(row, label);
    const url = URL.createObjectURL(new Blob([bytes], { type: "application/pdf" }));
    const a = document.createElement("a"); a.href = url; a.download = name; a.style.display = "none";
    document.documentElement.appendChild(a); a.click(); a.remove(); setTimeout(() => URL.revokeObjectURL(url), 60000);
    return name;
  }
  async function capturePdf(link, row, col) {
    const msg = { op: "noticePdf", pdfUrl: link.url, name: pdfFileName(row, link.name), ref: row.ref, gstin: (col && col.gstin) || pageGstin(), pageUrl: location.href };
    let localName = "";
    if (link.url.startsWith("blob:") || link.url.startsWith("data:")) {
      try {
      const r = await fetch(link.url, { credentials: "include" });
      if (!r.ok) throw new Error("The GST portal answered " + r.status + ".");
      const bytes = new Uint8Array(await r.arrayBuffer());
      if (!(bytes.length > 4 && bytes[0] === 0x25 && bytes[1] === 0x50 && bytes[2] === 0x44 && bytes[3] === 0x46)) throw new Error("The portal link did not return a PDF.");
      localName = downloadPdf(bytes, row, link.name);
      msg.b64 = toB64(bytes);
      msg.pdfUrl = "";
      } catch (e) { throw e; }
    }
    const res = await ask(msg);
    if (!res || !res.ok) { const e = new Error((res && res.error) || "Billing did not save this PDF."); e.downloaded = !!localName || !!(res && res.downloaded); throw e; }
    return { ...res, downloaded: !!localName || !!res.downloaded };
  }
  async function collectPdfs(rows, col) {
    let saved = 0, downloaded = 0, skipped = 0, failed = 0;
    const eligible = rows.filter(r => r._tr && viewAction(r._tr));
    for (let i = 0; i < eligible.length; i++) {
      const row = eligible[i], button = viewAction(row._tr);
      if (!button) { skipped++; continue; }
      showBar(`Opening notice ${i + 1} of ${eligible.length} to check for PDFs…`);
      try {
        const before = new Set([...document.querySelectorAll("a[href],a[ng-href],a[data-href],a[data-url]")].map(linkUrl).filter(Boolean));
        button.click();
        await pause(500);
        const links = await waitForPdfLinks(row._tr, before);
        const seen = new Set();
        const files = links.filter(x => !seen.has(x.url) && seen.add(x.url));
        if (!files.length) skipped++;
        for (const file of files) {
          try { const r = await capturePdf(file, row, col); saved++; if (r.downloaded) downloaded++; }
          catch (e) { failed++; if (e.downloaded) downloaded++; }
        }
      } catch (e) { failed++; }
      finally { closeDetail(); await pause(250); }
    }
    return { saved, downloaded, skipped, failed, total: eligible.length };
  }
  const pageSignature = rows => rows.map(r => r.ref).join("|");
  function nextPageAction(rows) {
    const table = rows[0] && rows[0]._tr && rows[0]._tr.closest("table");
    let node = table;
    for (let depth = 0; node && depth < 8; depth++, node = node.parentElement) {
      const pages = [...node.querySelectorAll(".pagination a,.pagination button,[class*=pagination] a,[class*=pagination] button")].filter(visible);
      const next = pages.find(el => /\bnext\b/i.test(txt(el)) || /^(?:[»›→]+|>)$/i.test(txt(el)) || /^(?:next|go to next)/i.test(el.getAttribute("aria-label") || el.title || ""));
      if (next && !next.disabled && next.getAttribute("aria-disabled") !== "true" && !next.closest("li.disabled,.disabled,[aria-disabled=true]")) return next;
    }
    return null;
  }
  async function advancePage(rows) {
    const next = nextPageAction(rows);
    if (!next) return null;
    const old = pageSignature(rows);
    next.click();
    const until = Date.now() + 10000;
    while (Date.now() < until) {
      await pause(300);
      const current = readTables();
      if (current.length && pageSignature(current) !== old) return current;
    }
    return null;
  }
  async function send(rows, col) {
    if (busy) return;
    busy = true;
    const gstin = (col && col.gstin) || pageGstin();
    let current = rows, added = 0, updated = 0, pages = 0, saved = 0, downloaded = 0, skipped = 0, failed = 0;
    for (; current && pages < 30; pages++) {
      // A portal row can keep its reference while its status or due date changes.
      const data = plainRows(current), key = tabName() + "|" + JSON.stringify(data);
      if (!sent.has(key)) {
        showBar(`Sending page ${pages + 1} (${current.length} notice/order row(s)) to Billing…`);
        const r = await ask({ op: "notices", gstin, url: location.href, tab: tabName(), rows: data });
        if (!r || !r.ok) { sent.delete(key); busy = false; return showBar("Billing did not take the notices: " + ((r && r.error) || "no answer – check Desk Capture › Billing link"), "Try again", () => send(current, col), true); }
        sent.add(key); added += r.added || 0; updated += r.updated || 0;
      }
      const docs = await collectPdfs(current, col);
      saved += docs.saved; downloaded += docs.downloaded; skipped += docs.skipped; failed += docs.failed;
      const next = await advancePage(current);
      if (!next) { pages++; break; }
      current = next;
    }
    busy = false;
    showBar(`Billing: ${added} new, ${updated} already known across ${pages} page(s). ${downloaded} PDF(s) downloaded, ${saved} attached in Billing${failed ? `, ${failed} could not be attached` : ""}${skipped ? `, ${skipped} rows without visible PDF links` : ""} (${tabName()}).` + (col ? " Open the other tab (Additional notices) to read it too, then sign out." : ""), null, null, !!failed);
  }

  let col = null, waitTimer = 0, t0 = Date.now(), wentToPage = false;
  function scan() {
    if (busy) return;
    const rows = readTables();
    if (rows.length) {
      clearTimeout(waitTimer);
      if (col) return send(rows, col);
      const key = tabName() + "|" + JSON.stringify(plainRows(rows));
      if (!sent.has(key)) showBar(`${rows.length} notice / order row(s) on this page.`, "Send notices + PDFs", () => send(rows, null));
      return;
    }
    if (!col) return;
    // collecting: after sign-in, go to the notices page once
    const signedIn = /\/services\/auth\//i.test(location.pathname) && !document.querySelector("input[type=password]");
    if (signedIn && !/notice/i.test(location.pathname) && !wentToPage && !sessionStorage.getItem("mbNtGo")) {
      wentToPage = true;
      sessionStorage.setItem("mbNtGo", "1");
      showBar("Signed in – opening View Notices and Orders…");
      setTimeout(() => { location.href = NOTICES_URL; }, 1500);
      return;
    }
    if (/notice/i.test(location.pathname) && Date.now() - t0 > 20000 && !waitTimer && !noticeTableInFrame()) {
      waitTimer = setTimeout(() => showBar("No notice table found on this page yet. If the portal shows \"no records\", there is nothing to collect. Otherwise open Services › User Services › View Notices and Orders.", null, null), 1);
    }
  }

  (async () => {
    col = await ask({ op: "collect" }); // {gstin} when Billing started a collect run for this tab
    if (col && !col.gstin) col = null;
    let deb = 0;
    new MutationObserver(() => { clearTimeout(deb); deb = setTimeout(scan, 900); }).observe(document.documentElement, { childList: true, subtree: true });
    setTimeout(scan, 1500);
  })();
})();
