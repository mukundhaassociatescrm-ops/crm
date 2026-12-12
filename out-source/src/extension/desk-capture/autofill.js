// Runs on the portal login pages. If Mukundha Billing opened this tab with Auto-fill, put the user name and
// password in their boxes and move the cursor to the captcha. Nothing is submitted – you type the captcha and log in.
// 1.3.1: waits for the login (no race with the new tab), types like a person (input / key events), refills if the
// portal redraws the form, reports the result back to Billing, and says so on the page when the boxes are not found.
(function () {
  const SEL = {
    user: ["#username", "#txt_username", "#txtUserName", "#txtUserId", "#UserLogin_UserName", "#UserName", "#userid",
      "input[name=username]", "input[name=user_name]", "input[name=UserName]", "input[name='UserLogin.UserName']", "input[ng-model*=username i]", "input[formcontrolname*=user i]"],
    pass: ["#user_pass", "#txt_password", "#txtPassword", "#UserLogin_Password", "#Password", "#password",
      "input[name=user_pass]", "input[name=password]", "input[name=Password]", "input[name='UserLogin.Password']", "input[ng-model*=password i]", "input[formcontrolname*=pass i]"],
    cap: ["#captcha", "#txtCaptcha", "#txtcaptcha", "#CaptchaCode", "#captchaText", "input[name=captcha]", "input[name=CaptchaCode]", "input[id*=aptcha]", "input[name*=aptcha]"]
  };
  const visible = el => !!el && el.isConnected && !el.disabled && !el.readOnly && (el.offsetParent !== null || el.getClientRects().length > 0);
  const pick = list => { for (const s of list) { let els = []; try { els = document.querySelectorAll(s); } catch (e) {} for (const el of els) if (visible(el)) return el; } return null; };
  const guess = () => {
    const p = [...document.querySelectorAll("input[type=password]")].find(visible);
    if (!p) return {};
    const all = [...document.querySelectorAll("input")].filter(visible);
    const i = all.indexOf(p);
    const u = all.slice(0, i).reverse().find(x => /^(text|email|tel|)$/i.test(x.type || ""));
    return { u, p };
  };
  const nativeSet = (el, v) => {
    const d = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
    if (d && d.set) d.set.call(el, v); else el.value = v;
  };
  // type the value the way a person would, so AngularJS / Angular / ASP.NET pages all see it
  const setVal = (el, v) => {
    el.focus();
    el.dispatchEvent(new FocusEvent("focus", { bubbles: false }));
    nativeSet(el, "");
    el.dispatchEvent(new Event("input", { bubbles: true }));
    nativeSet(el, v);
    try { el.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: v })); } catch (e) { el.dispatchEvent(new Event("input", { bubbles: true })); }
    const last = v.slice(-1);
    el.dispatchEvent(new KeyboardEvent("keydown", { bubbles: true, key: last }));
    el.dispatchEvent(new KeyboardEvent("keyup", { bubbles: true, key: last }));
    el.dispatchEvent(new Event("change", { bubbles: true }));
    el.dispatchEvent(new Event("blur", { bubbles: true }));
    el.dispatchEvent(new FocusEvent("focusout", { bubbles: true }));
  };
  const note = (text, bad) => {
    const n = document.createElement("div");
    n.textContent = text;
    n.style.cssText = "position:fixed;z-index:2147483647;left:50%;top:14px;transform:translateX(-50%);max-width:640px;background:" + (bad ? "#9b2c1f" : "#1d6b45") + ";color:#fff;font:600 14px/1.4 system-ui,sans-serif;padding:10px 16px;border-radius:10px;box-shadow:0 8px 24px #0004";
    document.documentElement.appendChild(n);
    setTimeout(() => n.remove(), bad ? 15000 : 7000);
  };
  const ask = (msg) => new Promise(res => { try { chrome.runtime.sendMessage(msg, r => { void chrome.runtime.lastError; res(r); }); } catch (e) { res(null); } });

  (async () => {
    let cred = null;
    for (let i = 0; i < 12 && !cred; i++) { // the login is stored a moment after the tab opens
      cred = await ask({ op: "take" });
      if (!cred) await new Promise(r => setTimeout(r, 400));
    }
    if (!cred) return; // this tab was not opened by Auto-fill
    let done = false, refills = 0;
    // 1.5.0 Income Tax portal: two steps – the user ID (PAN) on the first page, the password after "Continue".
    // Desk Capture fills each box when it appears; the person clicks Continue, ticks the secure-access message and logs in.
    if (cred.kind === "it") {
      let userDone = false, t1 = Date.now();
      const itDone = (ok, msg) => { if (done) return; done = true; ask({ op: "take", done: true, result: { ok, msg, url: location.href } }); note(msg, !ok); };
      const step = () => {
        if (done) return;
        const u = pick(["#panAdhaarUserId", "input[formcontrolname=panAdhaarUserId]", "input[name=panAdhaarUserId]", "input[id*=UserId i]"]);
        const p = pick(["#loginPasswordField", "input[formcontrolname=loginPasswordField]", "input[type=password]"]);
        if (p) {
          setVal(p, cred.pass);
          return itDone(true, "Desk Capture filled the password – tick the secure access message and press Continue / Login.");
        }
        if (u && !userDone && u.value !== cred.user) { setVal(u, cred.user); userDone = true; note("Desk Capture filled the PAN / user ID – press Continue. The password is filled on the next page.", false); }
        if (Date.now() - t1 > 180000) return itDone(false, "Desk Capture did not see the Income Tax password page within 3 minutes.");
        setTimeout(step, 500);
      };
      return step();
    }
    const fill = () => {
      let u = pick(SEL.user), p = pick(SEL.pass);
      if (!u || !p) { const g = guess(); u = u || g.u; p = p || g.p; }
      if (!u || !p) return false;
      setVal(u, cred.user);
      setVal(p, cred.pass);
      if (cred.tan) { // 1.5.0 TRACES: the TAN box next to user ID and password
        const t = pick(["#tanpan", "#tan", "input[name=tanpan]", "input[name=tan]", "input[id*=tan i]:not([type=password])", "input[name*=tan i]:not([type=password])"]);
        if (t && t !== u) setVal(t, cred.tan);
      }
      const c = pick(SEL.cap);
      if (c) { c.focus(); try { c.scrollIntoView({ block: "center" }); } catch (e) {} }
      return { u, p };
    };
    const finish = (ok, msg) => {
      if (done) return; done = true;
      ask({ op: "take", done: true, result: { ok, msg, url: location.href } });
      note(msg, !ok);
    };
    const t0 = Date.now();
    const tick = () => {
      if (done) return;
      const f = fill();
      if (f) {
        // the portal may redraw the form a moment later and clear it: check twice and fill again if needed
        const check = (n) => setTimeout(() => {
          const u = pick(SEL.user) || guess().u, p = pick(SEL.pass) || guess().p;
          if (u && p && (u.value !== cred.user || p.value !== cred.pass) && refills < 3) { refills++; fill(); }
          if (n > 1) check(n - 1);
          else finish(true, "Desk Capture filled the user name and password – type the captcha and press Login.");
        }, 1200);
        check(2);
        return;
      }
      if (/\/(auth|dashboard|home)\b/i.test(location.pathname) && !document.querySelector("input[type=password]") && Date.now() - t0 > 8000)
        return finish(false, "No login form here – you may already be logged in to this portal.");
      if (Date.now() - t0 > 60000)
        return finish(false, "Desk Capture could not find the user name / password boxes on this page. Use Copy user and Copy password in Billing, and tell the office which portal page this was.");
      setTimeout(tick, 500);
    };
    tick();
  })();
})();
