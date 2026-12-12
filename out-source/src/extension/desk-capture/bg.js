/* Tax Desk Capture – background: desk connection, current client, download capture, activity log */
const ST = { get: k => chrome.storage.local.get(k), set: o => chrome.storage.local.set(o) };
async function conf() { const c = await ST.get(["desk", "key", "autoSave"]); return { desk: (c.desk || "").replace(/\/+$/, ""), key: c.key || "", autoSave: c.autoSave !== false }; }
async function desk(path, opt = {}) {
  const c = await conf(); if (!c.desk || !c.key) throw new Error("Not connected to the desk yet.");
  const r = await fetch(c.desk + "/api/capture/x/" + path, { ...opt, headers: { "X-Desk-Key": c.key, ...(opt.headers || {}) } });
  let j = null; try { j = await r.json(); } catch (e) {}
  if (!r.ok) throw new Error((j && j.error) || "Desk answered " + r.status);
  return j;
}
function portalOf(url) {
  let h = ""; try { h = new URL(url).hostname.toLowerCase(); } catch (e) { return ""; }
  const m = [["ewaybillgst.gov.in", "E-way bill"], ["einvoice", "E-invoice"], ["gst.gov.in", "GST"], ["incometax.gov.in", "Income tax"], ["incometaxindia.gov.in", "Income tax"], ["tdscpc.gov.in", "TRACES"],
    ["proteantech.in", "PAN / TIN"], ["utiitsl.com", "PAN / TIN"], ["mca.gov.in", "MCA"], ["epfindia", "EPFO"], ["esic.gov.in", "ESIC"], ["udyamregistration", "Udyam"]];
  const f = m.find(([k]) => h.includes(k)); return f ? f[1] : "";
}
async function recent(entry) {
  const { recentLog = [] } = await chrome.storage.local.get("recentLog");
  recentLog.unshift({ at: Date.now(), ...entry }); await ST.set({ recentLog: recentLog.slice(0, 30) });
  chrome.runtime.sendMessage({ type: "changed" }).catch(() => {});
}
async function upload(bytes, name, url, type) {
  const portal = portalOf(url) || "Downloads";
  const q = new URLSearchParams({ name, url: url || "", portal, src: "extension" });
  const r = await desk("file?" + q, { method: "POST", body: bytes, headers: { "Content-Type": type || "application/octet-stream" } });
  await recent({ kind: "file", name, portal, client: r.client || (r.inbox ? "desk inbox" : ""), dup: !!r.duplicate });
  return r;
}
function b64ToBytes(b64) { const s = atob(b64), a = new Uint8Array(s.length); for (let i = 0; i < s.length; i++) a[i] = s.charCodeAt(i); return a; }

/* ---------- downloads ---------- */
const done = new Set();
chrome.downloads.onChanged.addListener(async d => {
  if (!d.state || d.state.current !== "complete" || done.has(d.id)) return;
  done.add(d.id);
  const c = await conf(), bl = await billingConf(); if (!c.autoSave || (!c.key && !bl.url)) return;
  const [it] = await chrome.downloads.search({ id: d.id }); if (!it) return;
  let name = (it.filename || "").split(/[\\/]/).pop() || "download";
  if (/^[A-Z]{2}\d{2}[A-Z0-9]{8,}_.+\.pdf$/i.test(name)) { await recent({ kind: "file", name, portal: "GST notice" }); return; } // notice PDFs are already posted with their reference
  const hasExt = n => /\.[a-z0-9]{2,5}$/i.test(n);
  const src = it.finalUrl || it.url || "", ref = it.referrer || (src.startsWith("blob:") ? src.slice(5) : "");   // 1.3.0: a blob: download has no referrer – its origin is the portal page
  if (c.desk && src.startsWith(c.desk)) return;          // files downloaded from the desk itself
  if (!portalOf(ref || src) && !(await ST.get("allSites")).allSites) return; // only portal downloads unless "all sites" is on
  let bytes = null;
  try {
    if (src.startsWith("data:")) bytes = b64ToBytes(src.split(",")[1] || "");
    else if (src.startsWith("blob:")) {
      const origin = src.slice(5).replace(/\/[^/]*$/, "");
      const tabs = await chrome.tabs.query({ url: origin + "/*" });
      for (const t of tabs) { try { const r = await chrome.tabs.sendMessage(t.id, { type: "fetchBlob", url: src }); if (r && r.b64) { bytes = b64ToBytes(r.b64); break; } } catch (e) {} }
    } else if (/^https?:/.test(src)) {
      const r = await fetch(src, { credentials: "include" });
      if (r.ok && !/text\/html/.test(r.headers.get("content-type") || "")) bytes = new Uint8Array(await r.arrayBuffer());
      if (!hasExt(name)) { const cd = r.headers.get("content-disposition") || "", m = /filename\*?=(?:UTF-8'')?"?([^";]+)/i.exec(cd); if (m) name = decodeURIComponent(m[1]); else { const last = decodeURIComponent(new URL(src).pathname.split("/").pop() || ""); if (hasExt(last)) name = last; } }
      if (bytes && it.fileSize > 0 && Math.abs(bytes.length - it.fileSize) > 16) bytes = null;   // the portal gave a different file the second time
    }
  } catch (e) { bytes = null; }
  if (!hasExt(name)) { const ext = { "application/pdf": ".pdf", "application/zip": ".zip", "application/json": ".json", "text/csv": ".csv", "application/vnd.ms-excel": ".xls", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": ".xlsx", "image/jpeg": ".jpg", "image/png": ".png" }[it.mime] || "";
    if (ext || bytes) name = (portalOf(ref || src) || "download").replace(/[^\w]+/g, "_") + "_" + (d => d.getFullYear() + String(d.getMonth() + 1).padStart(2, "0") + String(d.getDate()).padStart(2, "0") + "_" + String(d.getHours()).padStart(2, "0") + String(d.getMinutes()).padStart(2, "0"))(new Date()) + (ext || (bytes && bytes[0] === 0x25 && bytes[1] === 0x50 ? ".pdf" : "")); }
  if (bytes && bytes.length && bl.url && isPdf(bytes) && /gst\.gov\.in|ewaybillgst\.gov\.in/.test(hostOf(ref || src))) await toBilling(bytes, name, ref || src);  // 1.3.0
  if (!c.key) return;
  try {
    if (bytes && bytes.length) await upload(bytes, name, ref || src, it.mime);
    else { await desk("log", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: ref || src, text: "Downloaded " + name + " (file saved by the Downloads watcher if it is running)" }) }); await recent({ kind: "note", name, portal: portalOf(ref || src), client: "", note: "logged – watcher saves the file" }); }
  } catch (e) { await recent({ kind: "error", name, note: e.message }); }
});

/* ---------- messages from the panel and the portal pages ---------- */
const found = {};   // tabId -> {ids:[], url}
chrome.runtime.onMessage.addListener((m, sender, reply) => {
  (async () => {
    try {
      if (m.op === "open" || m.op === "take") return reply(await billingLogin(m, sender)); // 1.2.0: Mukundha Billing auto-fill
      if (m.op === "collect") return reply(await collectState(sender));   // 1.4.0: notice collector
      if (m.op === "notices") return reply(await noticesToBilling(m, sender));
      if (m.op === "noticePdf") return reply(await noticePdfToBilling(m, sender)); // 1.4.6: portal notice PDF → its Billing notice
      if (m.type === "ids" && sender.tab) { found[sender.tab.id] = { ids: m.ids, url: sender.tab.url }; suggest(sender.tab.id, m.ids); chrome.runtime.sendMessage({ type: "changed" }).catch(() => {}); return reply({}); }
      if (m.type === "found") return reply(found[m.tabId] || { ids: [] });
      if (m.type === "setClient") { await desk("current", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ clientId: m.id || "" }) }); chrome.runtime.sendMessage({ type: "changed" }).catch(() => {}); return reply({ ok: true }); }
      if (m.type === "ack" && sender.tab) {
        let shot = ""; try { shot = await chrome.tabs.captureVisibleTab(sender.tab.windowId, { format: "jpeg", quality: 80 }); } catch (e) {}
        let res; try { res = await desk("ack", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ ...m.data, url: sender.tab.url, shot }) }); } catch (e) { res = { ok: false, error: e.message }; }
        await recent(res.ok ? { kind: "note", name: res.duplicate ? "Acknowledgement already saved" : `${res.type} ${res.period} filed – ${m.data.ack}`, client: res.client } : { kind: "error", name: "Acknowledgement " + m.data.ack, note: res.error });
        chrome.tabs.sendMessage(sender.tab.id, { type: "ackDone", res }).catch(() => {});
        return reply(res);
      }
      if (m.type === "log") { const r = await desk("log", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ url: sender.tab ? sender.tab.url : m.url, text: m.text }) }); if (r.ok) await recent({ kind: "note", name: m.text, portal: portalOf(sender.tab ? sender.tab.url : m.url) }); return reply(r); }
      if (m.type === "desk") return reply({ ok: true, data: await desk(m.path, m.opt || {}) });
      if (m.type === "upload") return reply({ ok: true, data: await upload(b64ToBytes(m.b64), m.name, m.url, m.mime) });
      reply({});
    } catch (e) { reply({ ok: false, error: e.message }); }
  })();
  return true;
});
chrome.tabs.onRemoved.addListener(id => { delete found[id]; delete offered[id]; });
/* 1.18: the GSTIN / PAN / TAN on the page belongs to one client who isn't the one being worked on → offer to switch */
const offered = {};
async function suggest(tabId, ids) {
  try {
    if (!ids || !ids.length) return; const c = await conf(); if (!c.key) return;
    const list = await desk("clients?ids=" + encodeURIComponent(ids.slice(0, 20).join(",")));
    const byG = list.filter(x => x.gstin && ids.includes(x.gstin)), pick = byG.length === 1 ? byG[0] : list.length === 1 ? list[0] : null;
    if (!pick || offered[tabId] === pick.id) return;
    const me = await desk("me"); if (me.current && me.current.id === pick.id) return;
    offered[tabId] = pick.id;
    chrome.tabs.sendMessage(tabId, { type: "suggest", client: pick, current: me.current ? me.current.name : "" }).catch(() => {});
  } catch (e) {}
}
chrome.runtime.onInstalled.addListener(() => { chrome.sidePanel.setPanelBehavior({ openPanelOnActionClick: true }).catch(() => {}); });
chrome.runtime.onStartup.addListener(() => { chrome.sidePanel.setPanelBehavior({ openPanelOnActionClick: true }).catch(() => {}); });

/* ---------- 1.2.0: auto-fill portal logins from Mukundha Billing (merged from the Billing portal login helper) ----------
   Billing posts the client's saved login (billing.js) → a new portal tab is opened → autofill.js takes the login once,
   fills user name + password and moves to the captcha. Kept only in chrome.storage.session for 2 minutes. */
const BL_PORTALS = [/^https:\/\/services\.gst\.gov\.in\//, /^https:\/\/([a-z0-9-]+\.)?ewaybillgst\.gov\.in\//, /^https:\/\/einvoice[12]\.gst\.gov\.in\//,
  /^https:\/\/eportal\.incometax\.gov\.in\//, /^https:\/\/www\.tdscpc\.gov\.in\//]; // 1.5.0: Income Tax and TRACES
const BL_APP = [/^https:\/\/([a-z0-9-]+\.)?bill2file\.in\//, /^https:\/\/[a-z0-9-]+(\.[a-z0-9-]+)*\.run\.app\//, /^http:\/\/(localhost|127\.0\.0\.1)(:\d+)?\//,
  /^http:\/\/(192\.168\.\d{1,3}\.\d{1,3}|10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})(:\d+)?\//]; // 1.3.3: Billing on the office NAS – any office (private) LAN address
async function billingLogin(m, sender) {
  if (m.op === "open") {
    if (!sender.url || !BL_APP.some(r => r.test(sender.url))) return { ok: false, error: "Not from Mukundha Billing." };
    if (!BL_PORTALS.some(r => r.test(m.url || ""))) return { ok: false, error: "Only the GST, e-way bill, e-invoice, Income Tax and TRACES portals are allowed." };
    // 1.3.1: the login is stored BEFORE the portal starts loading (no race with the page), and Billing's tab is
    // remembered so the result can be reported back to it
    const tab = await chrome.tabs.create({ url: "about:blank", index: sender.tab ? sender.tab.index + 1 : undefined });
    await chrome.storage.session.set({ ["bl" + tab.id]: { user: m.user, pass: m.pass, tan: String(m.tan || "").slice(0, 10), kind: m.kind, exp: Date.now() + 180000, from: sender.tab ? sender.tab.id : 0 } });
    if (m.collect === "notices" && /^\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]$/.test(m.gstin || "")) // 1.4.0: this tab collects notices for 40 minutes
      await chrome.storage.session.set({ ["col" + tab.id]: { gstin: m.gstin, exp: Date.now() + 40 * 60000 } });
    await chrome.tabs.update(tab.id, { url: m.url });
    return { ok: true };
  }
  if (!sender.tab || !BL_PORTALS.some(r => r.test(sender.url || ""))) return null;
  const k = "bl" + sender.tab.id, o = (await chrome.storage.session.get(k))[k];
  if (!o) return null;
  if (m.done || o.exp < Date.now()) await chrome.storage.session.remove(k);
  if (m.done && m.result && o.from) { // tell the Billing tab how it went
    chrome.tabs.sendMessage(o.from, { type: "mb-autofill-result", ok: !!m.result.ok, msg: String(m.result.msg || "").slice(0, 300), kind: o.kind }).catch(() => {});
    return { ok: true };
  }
  return o.exp < Date.now() ? null : { user: o.user, pass: o.pass, tan: o.tan || "", kind: o.kind };
}
chrome.tabs.onRemoved.addListener(id => { chrome.storage.session.remove(["bl" + id, "col" + id]).catch(() => {}); });

/* ---------- 1.4.0: GST notice collector – rows read from the portal's notice pages → Billing ---------- */
async function collectState(sender) {
  if (!sender.tab || !/^https:\/\/services\.gst\.gov\.in\//.test(sender.url || "")) return null;
  const k = "col" + sender.tab.id, o = (await chrome.storage.session.get(k))[k];
  if (!o || o.exp < Date.now()) return null;
  return { gstin: o.gstin };
}
async function noticesToBilling(m, sender) {
  if (!sender.tab || !/^https:\/\/services\.gst\.gov\.in\//.test(sender.url || "")) return { ok: false, error: "Only from the GST portal." };
  const b = await billingConf(); if (!b.url || !b.key) return { ok: false, error: "Desk Capture is not linked to Billing (Desk Capture › Billing link)." };
  const st = await collectState(sender);
  const body = { gstin: (st && st.gstin) || m.gstin || "", url: sender.url, tab: String(m.tab || "").slice(0, 60), rows: (m.rows || []).slice(0, 500) };
  try {
    const r = await fetch(b.url + "/api/capture/notices", { method: "POST", body: JSON.stringify(body), headers: { "X-Capture-Key": b.key, "Content-Type": "application/json" } });
    let j = {}; try { j = await r.json(); } catch (e) {}
    if (!r.ok) throw new Error(j.error || "Billing answered " + r.status);
    await recent({ kind: "note", name: `Notices: ${j.added} new, ${j.updated} known – ${body.tab}`, portal: "GST", client: j.client || "" });
    return { ok: true, ...j };
  } catch (e) { await recent({ kind: "error", name: "Notices to Billing", note: e.message }); return { ok: false, error: e.message }; }
}

/* ---------- 1.4.6: GST notice PDFs → the matching notice in Billing ---------- */
async function noticePdfToBilling(m, sender) {
  if (!sender.tab || !/^https:\/\/services\.gst\.gov\.in\//i.test(sender.url || "")) return { ok: false, error: "Only from the GST services portal." };
  const ref = String(m.ref || "").trim().slice(0, 60), gstin = String(m.gstin || "").trim().toUpperCase();
  if (!/^[A-Z0-9]{6,60}$/i.test(ref)) return { ok: false, error: "The notice reference is missing." };
  if (!/^\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]$/.test(gstin)) return { ok: false, error: "The client GSTIN was not found on the portal page." };
  let bytes, locallyDownloaded = false;
  try {
    if (m.b64) bytes = b64ToBytes(m.b64);
    else {
      const u = new URL(String(m.pdfUrl || ""));
      if (u.protocol !== "https:" || !(u.hostname === "gst.gov.in" || u.hostname.endsWith(".gst.gov.in"))) return { ok: false, error: "The PDF link is outside the GST portal." };
      const r = await fetch(u.href, { credentials: "include", redirect: "follow" });
      if (!r.ok) throw new Error("The GST portal answered " + r.status + " for the PDF.");
      const end = new URL(r.url || u.href);
      if (end.protocol !== "https:" || !(end.hostname === "gst.gov.in" || end.hostname.endsWith(".gst.gov.in"))) throw new Error("The PDF redirected outside the GST portal.");
      bytes = new Uint8Array(await r.arrayBuffer());
    }
  } catch (e) { return { ok: false, error: e.message || "The PDF could not be read from the GST portal." }; }
  if (!isPdf(bytes)) return { ok: false, error: "The portal link did not return a PDF." };
  if (bytes.length > 25 * 1024 * 1024) return { ok: false, error: "The notice PDF is over Billing's 25 MB limit." };
  let name = String(m.name || (ref + ".pdf")).replace(/[\\/:*?"<>|]/g, "_").slice(0, 150) || (ref + ".pdf");
  if (!/\.pdf$/i.test(name)) name += ".pdf";
  if (!m.b64 && m.pdfUrl) {
    try { await chrome.downloads.download({ url: m.pdfUrl, filename: "GST Notices/" + name, conflictAction: "uniquify", saveAs: false }); locallyDownloaded = true; } catch (e) {}
  }
  const b = await billingConf(); if (!b.url || !b.key) return { ok: false, error: "Desk Capture is not linked to Billing (Desk Capture › Billing link).", downloaded: locallyDownloaded || !!m.downloaded };
  const q = new URLSearchParams({ name, url: sender.url, gstin, ids: gstin, noticeRef: ref });
  try {
    const r = await fetch(b.url + "/api/capture/pdf?" + q, { method: "POST", body: bytes, headers: { "X-Capture-Key": b.key, "Content-Type": "application/pdf" } });
    let j = {}; try { j = await r.json(); } catch (e) {}
    if (!r.ok || !j.ok) throw new Error(j.error || j.msg || "Billing answered " + r.status);
    await recent({ kind: "file", name: j.name || name, portal: "GST notice", client: j.client || "" });
    return { ok: true, ...j, downloaded: locallyDownloaded || !!m.downloaded };
  } catch (e) { await recent({ kind: "error", name, note: "Notice PDF: " + e.message }); return { ok: false, error: e.message, downloaded: locallyDownloaded || !!m.downloaded }; }
}

/* ---------- 1.3.0: GST portal / e-way bill portal PDFs → Mukundha Billing (no GSP API gives these PDFs) ---------- */
async function billingConf() { const c = await chrome.storage.local.get(["billUrl", "billKey"]); return { url: (c.billUrl || "").replace(/\/+$/, ""), key: c.billKey || "" }; }
const isPdf = b => b && b.length > 4 && b[0] === 0x25 && b[1] === 0x50 && b[2] === 0x44 && b[3] === 0x46;
function hostOf(u) { try { return new URL(u).hostname.toLowerCase(); } catch (e) { return ""; } }
function idsFor(url) {   // GSTINs seen on the portal tab the PDF came from
  const h = hostOf(url); const out = new Set();
  for (const k in found) { if (hostOf(found[k].url) === h) (found[k].ids || []).filter(x => /^\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]$/.test(x)).forEach(x => out.add(x)); }
  return [...out].slice(0, 10);
}
async function toBilling(bytes, name, url) {
  const b = await billingConf(); if (!b.url || !b.key) return;
  try {
    const q = new URLSearchParams({ name, url, ids: idsFor(url).join(",") });
    const r = await fetch(b.url + "/api/capture/pdf?" + q, { method: "POST", body: bytes, headers: { "X-Capture-Key": b.key, "Content-Type": "application/pdf" } });
    let j = {}; try { j = await r.json(); } catch (e) {}
    if (!r.ok) throw new Error(j.error || "Billing answered " + r.status);
    if (j.skip) return;
    await recent(j.ok ? { kind: "file", name: j.msg || name, portal: "Billing", client: j.client || "" } : { kind: "error", name, note: "Billing: " + (j.msg || "not kept") });
  } catch (e) { await recent({ kind: "error", name, note: "Billing: " + e.message }); }
}
