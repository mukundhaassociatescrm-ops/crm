/* Tax Desk Capture – on portal pages: spot GSTIN / PAN / TAN, note ARNs and acknowledgements, fill the login ID, hand over blob downloads */
(() => {
  const RX = { gstin: /\b\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]\b/g, pan: /\b[A-Z]{3}[ABCFGHLJPTE][A-Z]\d{4}[A-Z]\b/g, tan: /\b[A-Z]{4}\d{5}[A-Z]\b/g };
  const ACK = [/\bARN\s*(?:is|No\.?|Number)?\s*[:\-]?\s*([A-Z]{2}\d{12,13}[A-Z0-9]?)/i, /Acknowledg(?:e)?ment\s*(?:Number|No\.?)\s*(?:is)?\s*[:\-]?\s*(\d{15})/i, /Transaction\s*ID\s*[:\-]?\s*([A-Z0-9-]{10,30})/i, /Token\s*(?:Number|No\.?)\s*[:\-]?\s*(\d{10,20})/i];
  const sent = new Set(); let last = "";
  function scan() {
    let t = ""; try { t = (document.body && document.body.innerText || "").slice(0, 250000); } catch (e) { return; }
    const ids = new Set(); ["gstin", "pan", "tan"].forEach(k => (t.match(RX[k]) || []).slice(0, 20).forEach(v => ids.add(v)));
    const key = [...ids].sort().join(","); if (key !== last) { last = key; chrome.runtime.sendMessage({ type: "ids", ids: [...ids] }).catch(() => {}); }
    // 1.18: a filing acknowledgement page – the desk marks the return Filed with its ARN / acknowledgement number
    const ak = ackInfo(t);
    if (ak && !sent.has(ak.ack)) { sent.add(ak.ack); chrome.runtime.sendMessage({ type: "ack", data: { ...ak, ids: [...ids], title: document.title.slice(0, 120) } }).catch(() => {}); }
    ACK.forEach((rx, i) => { const m = t.match(rx); if (m && !sent.has(m[1])) { sent.add(m[1]); const what = ["ARN", "Acknowledgement no.", "Transaction ID", "Token no."][i]; chrome.runtime.sendMessage({ type: "log", text: `${what} ${m[1]} – ${document.title.slice(0, 80)}` }).catch(() => {}); } });
  }
  function ackInfo(t) {
    if (!/(success|filed|submitted|acknowledg)/i.test(t)) return null;
    const host = location.hostname, g = (rx, i) => { const m = t.match(rx); return m ? (m[i == null ? 1 : i] || "").trim() : ""; };
    const kind = /incometax/.test(host) ? "it" : /tdscpc|protean|tin-nsdl|tin\./.test(host) ? "tds" : "gst";
    if (kind === "gst") {
      const ack = g(/\bARN\b[^A-Z0-9]{0,40}([A-Z]{2}\d{12}[A-Z0-9])/); if (!ack) return null;
      return { kind, ack, form: g(/\b(GSTR[\s-]?(?:1|3B|4|5|6|7|8|9C|9|10)|CMP[\s-]?08)\b/i), fy: g(/Financial\s*Year\s*[:\-]?\s*(20\d{2}\s*[-–]\s*\d{2,4})/i),
        period: g(/(?:Tax|Return)\s*Period\s*[:\-]?\s*((?:[A-Za-z]{3,9}(?:\s*(?:-|–|to)\s*[A-Za-z]{3,9})?)|\d{6})/i) };
    }
    if (kind === "it") {
      const ack = g(/Acknowledg(?:e)?ment\s*(?:Number|No\.?)\s*(?:is)?\s*[:\-]?\s*(\d{15})/i); if (!ack) return null;
      return { kind, ack, form: g(/\b(ITR[\s-]?(?:1|2|3|4|5|6|7|U))\b/i) || "ITR", ay: g(/Assessment\s*Year\s*[:\-]?\s*(20\d{2}\s*[-–]\s*\d{2,4})/i) };
    }
    const ack = g(/(?:Token|Provisional\s*Receipt)\s*(?:Number|No\.?)\s*[:\-]?\s*(\d{15})/i); if (!ack) return null;
    return { kind, ack, form: g(/\b(24Q|26Q|27Q|27EQ)\b/i), period: g(/\b(Q\s*[1-4])\b/i), fy: g(/(?:Financial\s*Year|F\.?Y\.?)\s*[:\-]?\s*(20\d{2}\s*[-–]\s*\d{2,4})/i) };
  }
  /* 1.18: a small note on the portal page – "this page is for <client>" and "filing saved" */
  let noteN = 0;
  const dropLater = (ms) => { const n = document.getElementById("dc-note-host"), my = n && n.dataset.n; setTimeout(() => { const h = document.getElementById("dc-note-host"); if (h && h.dataset.n === my) h.remove(); }, ms); };
  function note(html, buttons) {
    let host = document.getElementById("dc-note-host");
    if (!host) { host = document.createElement("div"); host.id = "dc-note-host"; host.style.cssText = "position:fixed;right:16px;top:16px;z-index:2147483647"; document.documentElement.appendChild(host); host.attachShadow({ mode: "open" }); }
    const r = host.shadowRoot; host.dataset.n = String(++noteN);
    r.innerHTML = `<style>.n{font:13px/1.45 system-ui,"Segoe UI",sans-serif;background:#0f3d31;color:#fff;border-radius:12px;padding:12px 14px;box-shadow:0 10px 30px rgba(0,0,0,.3);max-width:340px}.n b{color:#ffe08a}.r{display:flex;gap:8px;margin-top:10px;justify-content:flex-end}button{font:inherit;border:0;border-radius:7px;padding:5px 12px;cursor:pointer}.y{background:#ffe08a;color:#14211d;font-weight:600}.x{background:rgba(255,255,255,.15);color:#fff}.t{font-size:11px;opacity:.75;margin-bottom:4px;letter-spacing:.06em;text-transform:uppercase}</style><div class="n"><div class="t">Tax Desk Capture</div><div>${html}</div>${buttons ? '<div class="r">' + buttons + "</div>" : ""}</div>`;
    return r;
  }
  const esc = s => String(s == null ? "" : s).replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  let tm = null; const later = () => { clearTimeout(tm); tm = setTimeout(scan, 1500); };
  scan(); new MutationObserver(later).observe(document.documentElement, { childList: true, subtree: true, characterData: true });
  function setVal(el, v) { const p = Object.getPrototypeOf(el); const d = Object.getOwnPropertyDescriptor(p, "value"); d && d.set ? d.set.call(el, v) : (el.value = v); ["input", "change", "keyup", "blur"].forEach(e => el.dispatchEvent(new Event(e, { bubbles: true }))); }
  chrome.runtime.onMessage.addListener((m, s, reply) => {
    if (m.type === "fill") {
      const sel = ["#username", "#user_name", "#panAdhaarUserId", "#userId", "#userid", "#loginId", "input[name=username]", "input[name=userId]", "input[formcontrolname=panAdhaarUserId]", "input[type=text][autocomplete=username]"];
      let el = sel.map(q => document.querySelector(q)).find(x => x && x.offsetParent !== null);
      if (!el) { const pw = document.querySelector("input[type=password]"); const f = pw && pw.form; el = f && [...f.querySelectorAll("input[type=text],input:not([type])")].find(x => x.offsetParent !== null); }
      if (!el) return reply({ ok: false });
      setVal(el, m.value); el.focus(); reply({ ok: true }); return;
    }
    if (m.type === "suggest" && m.client) {
      try { if (sessionStorage.getItem("dc-no-" + m.client.id)) return; } catch (e) {}
      const r = note(`This page is for <b>${esc(m.client.name)}</b>${m.client.gstin || m.client.pan ? " (" + esc(m.client.gstin || m.client.pan) + ")" : ""}.<br>Work on this client in the desk?` + (m.current ? `<br><span style="opacity:.75">Now: ${esc(m.current)}</span>` : ""), '<button class="x" id="no">Not now</button><button class="y" id="yes">Yes, switch</button>');
      r.getElementById("no").onclick = () => { try { sessionStorage.setItem("dc-no-" + m.client.id, "1"); } catch (e) {} document.getElementById("dc-note-host").remove(); };
      r.getElementById("yes").onclick = () => chrome.runtime.sendMessage({ type: "setClient", id: m.client.id }).then(x => { const r2 = note(x && x.ok ? `✓ Working on <b>${esc(m.client.name)}</b> – downloads and saved pages go to this client.` : "Couldn't switch: " + esc(x && x.error)); dropLater(4000); }).catch(() => {});
      return;
    }
    if (m.type === "ackDone" && m.res) {
      const x = m.res, r = note(x.ok ? (x.duplicate ? `Already saved for <b>${esc(x.client)}</b>.` : `✓ <b>${esc(x.type)} ${esc(x.period)}</b> filed – saved to <b>${esc(x.client)}</b>.<br>Filing register ${x.filing === "updated" ? "updated" : "entry added"}${x.task ? ", task closed" : ""}${x.saved ? ", acknowledgement kept" : ""}.`) : esc(x.error || "Couldn't save the acknowledgement."), '<button class="x" id="ok">OK</button>');
      r.getElementById("ok").onclick = () => document.getElementById("dc-note-host").remove();
      dropLater(15000);
      return;
    }
    if (m.type === "fetchBlob") {
      fetch(m.url).then(r => r.arrayBuffer()).then(b => { const a = new Uint8Array(b); let s = ""; for (let i = 0; i < a.length; i += 0x8000) s += String.fromCharCode.apply(null, a.subarray(i, i + 0x8000)); reply({ b64: btoa(s) }); }).catch(() => reply({}));
      return true;
    }
  });
})();
