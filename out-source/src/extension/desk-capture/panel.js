/* Tax Desk Capture – side panel */
const $ = id => document.getElementById(id);
const esc = s => String(s ?? "").replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
let ME = null, CUR = null;
async function conf() { const c = await chrome.storage.local.get(["desk", "key", "autoSave", "allSites"]); return { desk: (c.desk || "").replace(/\/+$/, ""), key: c.key || "", autoSave: c.autoSave !== false, allSites: !!c.allSites }; }
async function desk(path, opt = {}) {
  const c = await conf();
  const r = await fetch(c.desk + "/api/capture/x/" + path, { ...opt, headers: { "X-Desk-Key": c.key, ...(opt.headers || {}) } });
  let j = null; try { j = await r.json(); } catch (e) {}
  if (!r.ok) throw new Error((j && j.error) || "Desk answered " + r.status);
  return j;
}
const msg = (t, bad) => { const m = $("aMsg"); m.textContent = t || ""; m.className = "msg" + (bad ? " bad" : ""); };
async function activeTab() {
  const [t] = await chrome.tabs.query({ active: true, lastFocusedWindow: true });
  if (t && /^https?:/.test(t.url || "")) return t;
  const all = (await chrome.tabs.query({ active: true })).filter(x => /^https?:/.test(x.url || ""));   // panel opened in its own window
  return all[0] || t;
}
function portalOf(url) {
  let h = ""; try { h = new URL(url).hostname; } catch (e) { return ""; }
  return h.includes("gst.gov.in") ? "GST" : /incometax(india)?\.gov\.in/.test(h) ? "Income tax" : h.includes("tdscpc") ? "TRACES" : h.includes("mca.gov.in") ? "MCA" : /protean|utiitsl/.test(h) ? "PAN / TIN" : h.includes("epfindia") ? "EPFO" : h.includes("esic") ? "ESIC" : h;
}

/* ---------- connect ---------- */
async function start() {
  const c = await conf();
  $("cDesk").value = c.desk || "https://desk.bill2file.in";
  paintBill();
  const bo = (await chrome.storage.local.get("billOnly")).billOnly;
  if (!c.key && bo) { $("connect").hidden = true; $("main").hidden = false; $("who").textContent = "Mukundha Billing only"; ["cur", "det", "q", "res", "bPage", "bFill", "bDesk"].forEach(i => $(i).hidden = true); $("billBox").open = true; $("tAuto").checked = c.autoSave; $("tAll").checked = c.allSites; paintLog(); return; }
  if (!c.key) { $("connect").hidden = false; $("main").hidden = true; $("who").textContent = "Not connected"; return; }
  try { ME = await desk("me"); } catch (e) { $("connect").hidden = false; $("main").hidden = true; $("cMsg").textContent = e.message; return; }
  $("connect").hidden = true; $("main").hidden = false;
  $("who").textContent = ME.user + (ME.firm ? " · " + ME.firm : "") + " · desk " + ME.version;
  $("tAuto").checked = c.autoSave; $("tAll").checked = c.allSites;
  CUR = ME.current; paintCur(); detect(); paintLog();
}
$("cOpen").onclick = e => { e.preventDefault(); const d = $("cDesk").value.trim().replace(/\/+$/, ""); chrome.tabs.create({ url: d + "/?capture=pair" }); };
$("cGo").onclick = async () => {
  const d = $("cDesk").value.trim().replace(/\/+$/, ""), k = $("cKey").value.trim().toLowerCase();
  if (!/^https?:\/\//.test(d)) { $("cMsg").textContent = "Type the full desk address, e.g. https://desk.bill2file.in"; return; }
  if (!/^[0-9a-f]{36}$/.test(k)) { $("cMsg").textContent = "The key is 36 letters/numbers – copy it from the desk."; return; }
  await chrome.storage.local.set({ desk: d, key: k }); $("cMsg").textContent = "Checking…"; start();
};
$("bOff").onclick = async e => { e.preventDefault(); await chrome.storage.local.remove(["key"]); start(); };
$("bDesk").onclick = async e => { e.preventDefault(); chrome.tabs.create({ url: (await conf()).desk + "/" }); };
$("tAuto").onchange = e => chrome.storage.local.set({ autoSave: e.target.checked });
$("tAll").onchange = e => chrome.storage.local.set({ allSites: e.target.checked });

/* ---------- current client ---------- */
function paintCur() {
  $("cur").innerHTML = CUR ? `<div class="k">Working on</div><b>${esc(CUR.name)}</b><div class="mono">${[CUR.pan, CUR.gstin, CUR.tan].filter(Boolean).map(esc).join(" · ")}</div><a href="#" id="clr" style="font-size:12px">No client</a>`
    : `<div class="k">Working on</div><b class="none">No client chosen</b><div class="sub">Files go to the desk inbox until you pick a client.</div>`;
  const c = $("clr"); if (c) c.onclick = e => { e.preventDefault(); choose(""); };
}
async function choose(id) {
  try { await desk("current", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ clientId: id }) }); ME = await desk("me"); CUR = ME.current; paintCur(); $("q").value = ""; $("res").innerHTML = ""; detect(); msg(CUR ? "Now working on " + CUR.name : "No client – files go to the desk inbox."); }
  catch (e) { msg(e.message, true); }
}
let qt = null;
$("q").oninput = () => { clearTimeout(qt); qt = setTimeout(search, 250); };
async function search() {
  const q = $("q").value.trim(); if (!q) { $("res").innerHTML = ""; return; }
  try { const list = await desk("clients?q=" + encodeURIComponent(q)); $("res").innerHTML = list.map(c => `<div class="it" data-id="${esc(c.id)}"><span><b>${esc(c.name)}</b><br><span class="mono">${[c.pan, c.gstin].filter(Boolean).map(esc).join(" · ")}</span></span><span>›</span></div>`).join("") || `<p class="msg">No client found.</p>`; }
  catch (e) { msg(e.message, true); }
}
$("res").onclick = e => { const it = e.target.closest("[data-id]"); if (it) choose(it.dataset.id); };
/* the GSTIN / PAN / TAN on the open portal page suggests the client */
async function detect() {
  const t = await activeTab(); if (!t) return;
  const f = await chrome.runtime.sendMessage({ type: "found", tabId: t.id }).catch(() => null);
  const ids = (f && f.ids) || []; if (!ids.length) { $("det").innerHTML = ""; return; }
  try {
    const list = (await desk("clients?ids=" + encodeURIComponent(ids.slice(0, 20).join(",")))).filter(c => !CUR || c.id !== CUR.id);
    $("det").innerHTML = list.slice(0, 3).map(c => `<div class="it" data-id="${esc(c.id)}" title="Shown on this page"><span>On this page: <b>${esc(c.name)}</b><br><span class="mono">${esc(c.gstin || c.pan || "")}</span></span><span>Use ›</span></div>`).join("");
  } catch (e) {}
}
$("det").onclick = e => { const it = e.target.closest("[data-id]"); if (it) choose(it.dataset.id); };
chrome.tabs.onActivated.addListener(() => detect());
chrome.tabs.onUpdated.addListener((id, ch) => { if (ch.status === "complete") setTimeout(detect, 1800); });
chrome.runtime.onMessage.addListener(m => { if (m.type === "changed") { paintLog(); detect(); } });
setInterval(async () => { if (!ME) return; try { const m = await desk("me"); if ((m.current && m.current.id) !== (CUR && CUR.id)) { CUR = m.current; paintCur(); detect(); } } catch (e) {} }, 15000);

/* ---------- fill the login ID ---------- */
$("bFill").onclick = async () => {
  const t = await activeTab(); if (!t) return; const p = portalOf(t.url);
  if (!CUR) { msg("Choose the client first.", true); return; }
  const v = p === "GST" ? CUR.gstUser : p === "Income tax" ? CUR.pan : p === "TRACES" ? CUR.tan : (CUR.pan || "");
  if (!v) { msg(p === "GST" ? "No GST user name saved for " + CUR.name + " (Client Master › GST user name)." : "No login ID saved for this client.", true); return; }
  try { const r = await chrome.tabs.sendMessage(t.id, { type: "fill", value: v }); msg(r && r.ok ? "Login ID filled – type the password / OTP yourself." : "Couldn't find the user ID box on this page.", !(r && r.ok)); }
  catch (e) { msg("Open the portal's login page first.", true); }
};

/* ---------- save this page as PDF (scrolls and captures the whole page) ---------- */
const sleep = ms => new Promise(r => setTimeout(r, ms));
$("bPage").onclick = async () => {
  const b = $("bPage"); b.disabled = true; msg("Capturing the page…");
  const t = await activeTab();
  try {
    if (!t || !/^https?:/.test(t.url)) throw new Error("Open a web page first.");
    const run = (func, args) => chrome.scripting.executeScript({ target: { tabId: t.id }, func, args: args || [] }).then(r => r[0] && r[0].result);
    const info = await run(() => { const se = document.scrollingElement || document.documentElement; return { h: Math.max(se.scrollHeight, document.body ? document.body.scrollHeight : 0), vh: innerHeight, w: innerWidth, y: scrollY, title: document.title }; });
    const shots = [], maxShots = 15;
    for (let i = 0, y = 0; i < maxShots && y < info.h; i++, y += info.vh) {
      const realY = await run((yy, hide) => { scrollTo(0, yy); if (hide) document.querySelectorAll("body *").forEach(el => { const p = getComputedStyle(el).position; if ((p === "fixed" || p === "sticky") && !el.dataset.dcHid) { el.dataset.dcHid = el.style.visibility || "-"; el.style.visibility = "hidden"; } }); return scrollY; }, [y, i > 0]);
      await sleep(i ? 600 : 350);
      const url = await chrome.tabs.captureVisibleTab(t.windowId, { format: "jpeg", quality: 82 });
      shots.push({ y: realY, url }); msg(`Capturing the page… ${i + 1}`);
      if (realY + info.vh >= info.h) break;
    }
    await run(y => { document.querySelectorAll("[data-dc-hid]").forEach(el => { el.style.visibility = el.dataset.dcHid === "-" ? "" : el.dataset.dcHid; delete el.dataset.dcHid; }); scrollTo(0, y); }, [info.y]);
    const imgs = await Promise.all(shots.map(s => new Promise(r => { const i = new Image(); i.onload = () => r(i); i.src = s.url; })));
    const k = imgs[0].width / info.w, last = shots[shots.length - 1];
    const H = Math.round(Math.min(info.h, last.y + info.vh) * k), W = imgs[0].width;
    const cv = document.createElement("canvas"); cv.width = W; cv.height = H; const x = cv.getContext("2d"); x.fillStyle = "#fff"; x.fillRect(0, 0, W, H);
    shots.forEach((s, i) => x.drawImage(imgs[i], 0, Math.round(s.y * k)));
    // A4 pages
    const { PDFDocument } = window.PDFLib, pdf = await PDFDocument.create(); pdf.setTitle(info.title || "Portal page"); pdf.setProducer("Tax Desk Capture");
    const ph = Math.round(W * 1.414);
    for (let y = 0; y < H; y += ph) {
      const h = Math.min(ph, H - y), pc = document.createElement("canvas"); pc.width = W; pc.height = h; pc.getContext("2d").drawImage(cv, 0, y, W, h, 0, 0, W, h);
      const jb = await new Promise(r => pc.toBlob(r, "image/jpeg", 0.82)), img = await pdf.embedJpg(new Uint8Array(await jb.arrayBuffer()));
      const pw = 595.28, page = pdf.addPage([pw, pw * h / W]); page.drawImage(img, { x: 0, y: 0, width: pw, height: pw * h / W });
    }
    const bytes = await pdf.save();
    const d = new Date(), stamp = `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}_${String(d.getHours()).padStart(2, "0")}${String(d.getMinutes()).padStart(2, "0")}`;
    const pre = (portalOf(t.url) || "Page").replace(/[^\w]+/g, "_"), ttl = (info.title || "page").replace(/[^\w]+/g, "_").replace(new RegExp("^" + pre + "_?", "i"), "").slice(0, 50);
    const name = `${pre}_${ttl || "page"}_${stamp}.pdf`.replace(/_+/g, "_");
    const q = new URLSearchParams({ name, url: t.url, portal: portalOf(t.url) || "Other", src: "extension" });
    const r = await desk("file?" + q, { method: "POST", body: bytes, headers: { "Content-Type": "application/pdf" } });
    msg(r.inbox ? "Saved to the desk inbox – choose the client there." : `Saved to ${r.client}${r.nas ? " (also in the client folder)" : ""}.`);
    const { recentLog = [] } = await chrome.storage.local.get("recentLog"); recentLog.unshift({ at: Date.now(), kind: "file", name, portal: portalOf(t.url), client: r.client || "desk inbox" }); await chrome.storage.local.set({ recentLog: recentLog.slice(0, 30) }); paintLog();
  } catch (e) { msg("Couldn't save the page: " + e.message, true); }
  b.disabled = false;
};

/* ---------- recent ---------- */
async function paintLog() {
  const { recentLog = [] } = await chrome.storage.local.get("recentLog");
  $("log").innerHTML = recentLog.map(l => `<div>${l.kind === "error" ? "⚠ " : l.kind === "file" ? "📄 " : "📝 "}${esc(l.name)}${l.client ? ` → <b>${esc(l.client)}</b>` : ""}${l.dup ? " (already saved)" : ""}${l.note ? ` <span class="t">${esc(l.note)}</span>` : ""}<div class="t">${new Date(l.at).toLocaleString("en-IN", { day: "2-digit", month: "short", hour: "2-digit", minute: "2-digit" })}${l.portal ? " · " + esc(l.portal) : ""}</div></div>`).join("") || `<p class="msg">Nothing yet.</p>`;
}
/* ---------- 1.3.0: Mukundha Billing link ---------- */
async function paintBill() {
  const b = await chrome.storage.local.get(["billUrl", "billKey"]);
  $("bUrl").value = b.billUrl || "https://billing.bill2file.in"; $("bKey").value = "";
  $("bKey").placeholder = b.billKey ? "saved – leave blank to keep" : "mbc_…";
  $("billSt").textContent = b.billKey ? "linked – " + (b.billUrl || "") : "not linked";
}
$("bSave").onclick = async () => {
  const u = $("bUrl").value.trim().replace(/\/+$/, ""), k0 = $("bKey").value.trim(), old = await chrome.storage.local.get("billKey"), k = k0 || old.billKey || "";
  const bm = $("bMsg");
  if (!/^https?:\/\//.test(u)) { bm.textContent = "Type the full Billing address, e.g. https://billing.bill2file.in"; return; }
  if (!/^mbc_[0-9a-f]{48}$/.test(k)) { bm.textContent = "The key starts with mbc_ – copy it from Billing › Settings › GST filing › Desk Capture link."; return; }
  bm.textContent = "Checking…";
  try { const r = await fetch(u + "/api/capture/ping", { headers: { "X-Capture-Key": k } }); const j = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(j.error || "Billing answered " + r.status);
    await chrome.storage.local.set({ billUrl: u, billKey: k }); bm.textContent = "✓ Linked to " + (j.app || "Billing") + " " + (j.version || ""); paintBill(); }
  catch (e) { bm.textContent = "Not linked: " + e.message; }
};
$("bClear").onclick = async () => { await chrome.storage.local.remove(["billUrl", "billKey"]); $("bMsg").textContent = "Removed."; paintBill(); };
$("cBillOnly").onclick = async e => { e.preventDefault(); await chrome.storage.local.set({ billOnly: true }); start(); };
start();
