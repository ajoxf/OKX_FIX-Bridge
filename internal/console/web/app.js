// Nexus FIX Bridge operations console. Plain JavaScript, no dependencies.
// Every value from the server is put on the page as text (never as HTML).
"use strict";

const S = { me: null, csrf: "", tab: "monitor", timers: [], pending: 0, ha: null, env: null, clock: null };

// ---------- helpers ----------

function el(tag, props, ...kids) {
  const e = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === "class") e.className = v;
      else if (k === "text") e.textContent = v;
      else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
      else if (k === "value") e.value = v;
      else if (k === "checked") e.checked = !!v;
      else e.setAttribute(k, v === true ? "" : v);
    }
  }
  for (const k of kids.flat()) {
    if (k === null || k === undefined || k === false) continue;
    e.append(k instanceof Node ? k : document.createTextNode(String(k)));
  }
  return e;
}
const $ = (sel) => document.querySelector(sel);
const can = (p) => !!(S.me && S.me.perms.includes(p));

async function api(method, path, body) {
  const opt = { method, credentials: "same-origin", headers: {} };
  if (body !== undefined) {
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  if (method !== "GET" && S.csrf) opt.headers["X-CSRF-Token"] = S.csrf;
  const r = await fetch(path, opt);
  let data = null;
  try { data = await r.json(); } catch (_) { data = null; }
  if (r.status === 401 && path !== "/api/login" && path !== "/api/me") {
    stopTimers();
    S.me = null;
    loginView("Your session has ended. Please sign in again.");
    throw new Error("logged out");
  }
  if (!r.ok) throw new Error((data && data.error) || r.statusText);
  return data;
}

function toast(msg, bad) {
  let box = $("#toasts");
  if (!box) { box = el("div", { id: "toasts", class: "toasts", "aria-live": "polite" }); document.body.append(box); }
  msg = String(msg || "");
  if (msg) msg = msg.charAt(0).toUpperCase() + msg.slice(1);
  if (msg && !/[.!?…)]$/.test(msg)) msg += ".";
  const t = el("div", { class: "toast" + (bad ? " bad" : ""), text: msg });
  box.append(t);
  setTimeout(() => t.remove(), bad ? 7000 : 3500);
}

// sessLabel shortens "FIX.4.4:OKXBridge_T->API-Mento_T" to the counterparty
// CompID; the full ID stays in the tooltip.
function sessLabel(id) {
  const i = id.indexOf("->");
  return el("span", { class: "mono", title: id, text: i >= 0 ? id.slice(i + 2) : id });
}

function stopTimers() { S.timers.forEach(clearInterval); S.timers = []; }
function every(ms, f) { f(); S.timers.push(setInterval(f, ms)); }

function fmtTime(s) {
  if (!s || s.startsWith("0001")) return "—";
  const d = new Date(s);
  return d.toISOString().replace("T", " ").slice(0, 19) + " UTC";
}
function fmtClock(s) {
  const d = new Date(s);
  return d.toISOString().slice(11, 23);
}
function ago(s) {
  if (!s || s.startsWith("0001")) return "—";
  const sec = Math.round((Date.now() - new Date(s).getTime()) / 1000);
  if (sec < 60) return sec + " s ago";
  if (sec < 3600) return Math.round(sec / 60) + " min ago";
  return Math.round(sec / 3600) + " h ago";
}
const pill = (cls, text) => el("span", { class: "pill " + cls, text });
const n = (v) => (v === undefined || v === null || v === "" ? "—" : String(v));

function table(cols, rows, opts = {}) {
  const head = el("tr", null, cols.map((c) => el("th", { class: ((c.num ? "num " : "") + (c.w ? "w-" + c.w : "")).trim(), text: c.label, title: c.title || null })));
  const cellClass = (c) => (c.num ? "num " : "") + (c.cls || "");
  const body = rows.length
    ? rows.map((r) => {
        const tr = el("tr", { class: opts.click ? "click" : "" },
          cols.map((c) => {
            const v = c.get(r);
            return el("td", { class: cellClass(c) }, v instanceof Node ? v : n(v));
          }));
        if (opts.click) tr.addEventListener("click", () => opts.click(r));
        if (opts.rowClass) { const c = opts.rowClass(r); if (c) tr.classList.add(c); }
        return tr;
      })
    : [el("tr", null, el("td", { class: "empty", colspan: cols.length, text: opts.empty || "Nothing to show." }))];
  return el("div", { class: "scroll" }, el("table", opts.fixed ? { class: "fixed" } : null, el("thead", null, head), el("tbody", null, body)));
}

function panel(title, body, opts = {}) {
  const flush = body instanceof Element && body.classList.contains("scroll");
  return el("section", { class: "panel" + (opts.wide ? " wide" : "") + (opts.w2 ? " w2" : "") },
    el("h2", null, title, el("span", { class: "spacer" }), opts.actions || null),
    el("div", { class: "body" + (flush ? " flush" : "") }, body));
}

// The Nexus mark: two piers and a span.
function mark() {
  const s = el("span", { class: "mark", "aria-hidden": "true" });
  s.innerHTML = '<svg viewBox="0 0 32 32"><rect x="1" y="1" width="30" height="30" rx="3" fill="none" stroke-width="2"/>' +
    '<path d="M8 24V9M24 24V9M8 13h16" stroke-width="3" stroke-linecap="square" fill="none"/></svg>';
  return s;
}
function wordmark() { return el("div", { class: "wordmark" }, mark(), el("b", { text: "Nexus" }), el("span", { text: "FIX Bridge" })); }

// Day and night themes. The computer's own setting decides until the user
// picks one; the pick is remembered in this browser.
function savedTheme() { try { return localStorage.getItem("nexus-theme"); } catch (_) { return null; } }
function currentTheme() {
  return savedTheme() || (window.matchMedia && matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark");
}
function applyTheme(t) { document.documentElement.dataset.theme = t; }
function themeButton() {
  const b = el("button", { class: "small theme", type: "button" });
  const label = () => { b.textContent = document.documentElement.dataset.theme === "light" ? "Night theme" : "Day theme"; };
  b.addEventListener("click", () => {
    const t = document.documentElement.dataset.theme === "light" ? "dark" : "light";
    try { localStorage.setItem("nexus-theme", t); } catch (_) { /* this browser keeps no settings: theme lasts for the page */ }
    applyTheme(t);
    label();
  });
  label();
  return b;
}
applyTheme(currentTheme());

function band() {
  const e = (S.me && S.me.env) || S.env || { kind: "demo", label: "Environment unknown" };
  return el("div", { class: "band " + e.kind, role: "status" }, e.label, S.me ? el("span", { class: "node", text: "node " + S.me.node }) : null);
}

function modal(title, body, actions, opts = {}) {
  const back = el("div", { class: "modal-back" });
  const close = () => back.remove();
  const box = el("div", { class: "modal" + (opts.wide ? " wide" : ""), role: "dialog", "aria-modal": "true" },
    el("h3", { text: title }), el("div", { class: "mbody" }, body),
    el("div", { class: "actions" }, (() => { const a = actions(close); return [el("button", { text: opts.closeText || (a.length ? "Cancel" : "Close"), onclick: close }), ...a]; })()));
  back.append(box);
  back.addEventListener("click", (e) => { if (e.target === back) close(); });
  document.body.append(back);
  const f = box.querySelector("input, select, textarea");
  if (f) f.focus();
  return close;
}

function field(label, input) { return el("div", { class: "field" }, el("label", { text: label }), input); }

// ---------- sign-in and first-time setup ----------

function signinShell(form) {
  const brand = el("div", { class: "brand" }, wordmark(),
    el("h1", { text: "OKX liquidity on your FIX sessions." }),
    el("p", { text: "Prices, orders and fills between FXCubic, oneZero and OKX, with pre-trade limits, kill switches and a full audit trail." }),
    el("p", { class: "notice", text: "Authorised users only. Every sign-in and action is recorded with your name, the time and your network address." }));
  $("#app").replaceChildren(band(), el("div", { class: "signin" }, brand, el("div", { class: "form" }, themeButton(), form)));
}

function loginView(msg) {
  stopTimers();
  const u = el("input", { autocomplete: "username", required: true });
  const p = el("input", { type: "password", autocomplete: "current-password", required: true });
  const c = el("input", { inputmode: "numeric", autocomplete: "one-time-code", maxlength: "6", placeholder: "6-digit code" });
  const err = el("p", { class: "banner bad", hidden: true });
  const form = el("form", null,
    el("h2", { text: "Sign in" }),
    el("p", { class: "sub", text: "Your Nexus username and password, and the 6-digit code from your authenticator app." }),
    msg ? el("p", { class: "banner warn", text: msg }) : null,
    err,
    field("Username", u), field("Password", p),
    field("Authenticator code (leave empty at your first sign-in)", c),
    el("button", { class: "primary", type: "submit", text: "Sign in" }));
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    err.hidden = true;
    try {
      const me = await api("POST", "/api/login", { username: u.value, password: p.value, code: c.value });
      setMe(me);
    } catch (x) { err.textContent = x.message; err.hidden = false; p.value = ""; c.value = ""; }
  });
  signinShell(form);
  u.focus();
}

function setMe(me) {
  S.me = me;
  if (me.csrf) S.csrf = me.csrf;
  if (me.setup_only) setupView(); else appView();
}

function setupView() {
  const me = S.me;
  if (me.user.must_change) {
    const cur = el("input", { type: "password", autocomplete: "current-password" });
    const nw = el("input", { type: "password", autocomplete: "new-password", minlength: "12" });
    const nw2 = el("input", { type: "password", autocomplete: "new-password" });
    const err = el("p", { class: "banner bad", hidden: true });
    const form = el("form", null,
      el("h2", { text: "Choose your password" }),
      el("p", { class: "sub", text: "Step 1 of 2. At least 12 characters; a short sentence is easy to remember." }),
      err, field("Current (one-time) password", cur), field("New password", nw), field("New password again", nw2),
      el("button", { class: "primary", type: "submit", text: "Save password" }));
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      err.hidden = true;
      if (nw.value !== nw2.value) { err.textContent = "The two new passwords differ."; err.hidden = false; return; }
      try { setMe(await api("POST", "/api/setup/password", { current: cur.value, new: nw.value })); }
      catch (x) { err.textContent = x.message; err.hidden = false; }
    });
    signinShell(form);
    cur.focus();
    return;
  }
  totpView();
}

async function totpView() {
  let b;
  try { b = await api("POST", "/api/setup/totp/begin", {}); }
  catch (x) { signinShell(el("form", null, el("p", { class: "banner bad", text: x.message }))); return; }
  const grouped = b.secret.match(/.{1,4}/g).join(" ");
  const code = el("input", { inputmode: "numeric", autocomplete: "one-time-code", maxlength: "6", placeholder: "6-digit code" });
  const err = el("p", { class: "banner bad", hidden: true });
  const form = el("form", null,
    el("h2", { text: "Set up your authenticator" }),
    el("p", { class: "sub", text: "Step 2 of 2. Every sign-in needs a code from an authenticator app (Google Authenticator, Microsoft Authenticator, 1Password…)." }),
    el("ol", { class: "steps" },
      el("li", null, "In the app, choose ", el("b", { text: "Add account" }), " → ", el("b", { text: "Enter a setup key" }), "."),
      el("li", { text: "Name the account Nexus and type this key:" })),
    el("p", { class: "key", text: grouped }),
    el("p", null, "On this phone? ", el("a", { href: b.uri, text: "Open in the authenticator app" })),
    el("ol", { class: "steps", start: "3" }, el("li", { text: "Enter the 6-digit code shown in the app:" })),
    err, field("Code", code),
    el("button", { class: "primary", type: "submit", text: "Finish" }));
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    err.hidden = true;
    try { setMe(await api("POST", "/api/setup/totp/confirm", { secret: b.secret, code: code.value })); }
    catch (x) { err.textContent = x.message; err.hidden = false; code.value = ""; }
  });
  signinShell(form);
  code.focus();
}

// ---------- shell ----------

const TABS = [
  { id: "monitor", label: "Monitor", perm: "view", view: monitorView, desc: "Live status of this node: FIX sessions, OKX connections, prices and orders. Prices refresh every 0.3 seconds, everything else every 2 seconds." },
  { id: "messages", label: "Message Log", perm: "view", view: messagesView, desc: "Every order message between the counterparties, Nexus and OKX." },
  { id: "exchanges", label: "Exchanges", perm: "view", view: exchangesView, desc: "OKX accounts, their connection and their status." },
  { id: "symbols", label: "Symbols", perm: "view", view: symbolsView, desc: "Every OKX market, listed under the name counterparties map to. Prices for all markets; trading where enabled." },
  { id: "orders", label: "Orders", perm: "view", view: ordersView, desc: "Every order received from counterparties, with its final state and, where not filled, the reason." },
  { id: "fills", label: "Fills", perm: "view", view: fillsView, desc: "Every fill Nexus received from OKX, with maker or taker and the OKX fee." },
  { id: "counterparties", label: "FIX Connections", perm: "view", view: counterpartiesView, desc: "FIX session details for counterparties, connection document and session passwords." },
  // Approvals tab shown only while a change from before is still waiting.
  { id: "changes", label: "Approvals", perm: "view", view: changesView, desc: "Changes requested in an earlier version, waiting for a decision.", hidden: () => !S.pending },
  { id: "audit", label: "Audit Log", perm: "audit", view: auditView, desc: "Every sign-in and action, newest first." },
  { id: "settings", label: "Settings", perm: "view", view: settingsView, desc: "Risk limits, kill switches and console users. Changes apply immediately and are recorded in the audit log." },
];

function appView() {
  stopTimers();
  const clock = el("span", { class: "clock" });
  const tick = () => { clock.textContent = new Date().toISOString().slice(11, 19) + " UTC"; };
  tick();
  if (S.clock) clearInterval(S.clock);
  S.clock = setInterval(tick, 1000);
  const top = el("div", { class: "topbar" }, wordmark(),
    el("span", { class: "sep" }), el("span", { id: "ha-badge" }),
    el("span", { class: "spacer" }), clock, el("span", { class: "sep" }),
    themeButton(), el("span", { class: "sep" }),
    el("span", { class: "who" }, el("b", { text: S.me.user.username }), " ", S.me.user.role),
    el("button", { class: "small", text: "Sign out", onclick: async () => { try { await api("POST", "/api/logout", {}); } catch (_) {} clearInterval(S.clock); loginView(); } }));
  const nav = el("nav", { id: "nav", class: "rail", "aria-label": "Sections" });
  const main = el("main", { id: "main" });
  $("#app").replaceChildren(band(), el("div", { class: "shell" }, top, nav, main));
  renderNav();
  loadNode().then(() => { pollShell(); showTab(S.tab); });
}

function renderNav() {
  const nav = $("#nav");
  if (!nav) return;
  nav.replaceChildren(...TABS.filter((t) => can(t.perm) && !(t.hidden && t.hidden())).map((t) =>
    el("button", { class: t.id === S.tab ? "on" : "", "aria-current": t.id === S.tab ? "page" : null, onclick: () => showTab(t.id) }, t.label,
      t.id === "changes" && S.pending > 0 ? el("span", { class: "count", text: String(S.pending) }) : null)));
}

function showTab(id) {
  if (id === "risk" || id === "users") { S.settingsSub = id; id = "settings"; }
  const t = TABS.find((x) => x.id === id && can(x.perm)) || TABS[0];
  S.tab = t.id;
  stopTimers();
  every(5000, pollShell);
  renderNav();
  const main = $("#main");
  main.replaceChildren(el("div", { id: "notrading" }), el("div", { class: "pagehead" }, el("h1", { text: t.label }), el("p", { text: t.desc })));
  renderNoTrading();
  t.view(main);
}

// In setup mode every page says that Nexus is not trading, and why.
function renderNoTrading() {
  const box = $("#notrading");
  if (!box) return;
  const nd = S.node;
  if (!nd || !nd.setup) { box.replaceChildren(); return; }
  box.replaceChildren(el("div", { class: "banner bad setupbar" },
    el("b", { text: "Nexus is not trading. " }), nd.hint || nd.problem,
    S.tab !== "monitor" ? el("button", { class: "small", text: "Details", onclick: () => showTab("monitor") }) : null));
}

async function loadNode() {
  try { S.node = await api("GET", "/api/node"); } catch (_) { /* next poll */ }
}

async function pollShell() {
  try {
    const [ha, pend, nd, up] = await Promise.all([api("GET", "/api/ha"), api("GET", "/api/changes?status=pending"), api("GET", "/api/node"),
      api("GET", "/api/update").catch(() => null)]);
    S.update = up;
    S.ha = ha;
    const was = S.node && S.node.setup;
    S.node = nd;
    if (was !== nd.setup) renderNoTrading();
    const b = $("#ha-badge");
    if (b) b.replaceChildren(nd.setup ? pill("bad", "Not trading") : ha.role === "active" ? pill("ok", "Active node") : pill("warn", "Standby node"));
    if (pend.length !== S.pending) { S.pending = pend.length; renderNav(); }
  } catch (_) { /* shown by the next call */ }
}

// ---------- setup mode ----------

function setupPanels(nd) {
  const retry = can("ha") && nd.can_restart ? el("button", { class: "primary", text: "Retry now", onclick: () => restartModal(true) }) : null;
  return [
    panel("Why Nexus is not trading", el("div", null,
      nd.hint ? el("p", { class: "lead", text: nd.hint }) : null,
      el("p", { class: "muted", text: "Technical details (for support):" }),
      el("pre", { class: "errtext", text: nd.problem })), { wide: true }),
    panel("What to do", el("div", null,
      el("ol", { class: "steps" },
        el("li", { text: "Resolve the issue described above. For an OKX API key, update it in AWS Secrets Manager (the Exchanges page shows the exact secret name)." }),
        el("li", null, "On ", el("b", { text: "Exchanges" }), ", press ", el("b", { text: "Test" }), " until every check passes."),
        el("li", null, "Press ", el("b", { text: "Retry now" }), ". Nexus also retries by itself every 5 minutes.")),
      el("p", { class: "muted", text: "Nothing trades and no FIX port is open until Nexus starts properly. Your sign-in and settings are kept." })),
      { wide: true, actions: el("span", { class: "row" }, el("button", { class: "small", text: "Exchanges", onclick: () => showTab("exchanges") }), retry) }),
  ];
}

// ---------- update (host-side updater) ----------

function versionRows() {
  const u = S.update;
  if (!u || !u.enabled) return [];
  if (!u.installed) return [el("dt", { text: "Version" }), el("dd", { class: "muted", text: "updater not installed on the server" })];
  const n = (u.available || []).length;
  const cur = u.current || {};
  return [
    el("dt", { text: "Version" }), el("dd", { text: (cur.commit || "?").slice(0, 7) + (cur.date ? " (" + cur.date.slice(0, 10) + ")" : "") }),
    el("dt", { text: "Updates" }), el("dd", null, n ? pill("warn", n + " waiting") : pill("ok", "up to date"),
      u.check_error ? el("span", { class: "muted", text: " (last check failed)" }) : null,
      u.checked_at ? el("span", { class: "muted", text: " checked " + ago(u.checked_at) + " " }) : null,
      can("ha") ? el("button", { class: "small", text: "Check now", onclick: async (e) => {
        e.target.disabled = true; e.target.textContent = "Checking…";
        try { await api("POST", "/api/update/check", {}); setTimeout(() => showTab("monitor"), 6000); } catch (x) { toast(x.message, true); }
      } }) : null),
  ];
}

function updateModal() {
  const u = S.update;
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  modal("Install update",
    el("div", null,
      el("p", { text: "The following changes will be installed:" }),
      el("ul", { class: "steps" }, (u.available || []).slice(0, 30).map((c) => el("li", null, el("span", { class: "mono muted", text: c.commit.slice(0, 7) + " " }), c.subject))),
      el("p", { class: "muted", text: "Nexus continues to run while the new version is built (a few minutes), then restarts (approximately 30 seconds). FIX sessions and price feeds reconnect automatically. Updates cannot be installed while orders are working." }),
      field("Reason", reason)),
    (close) => [el("button", { class: "primary", text: "Install update", onclick: async () => {
      try {
        const r = await api("POST", "/api/update", { reason: reason.value });
        close();
        waitForUpdate(r.id);
      } catch (x) { toast(x.message, true); }
    } })]);
}

function waitForUpdate(id) {
  const title = el("h3", { text: "Installing update" });
  const msg = el("p", { class: "muted", text: "Requesting the update from the server." });
  const log = el("pre", { class: "errtext", text: "" });
  const done = el("div", { class: "actions" });
  const back = el("div", { class: "modal-back" }, el("div", { class: "modal" }, title, el("div", { class: "mbody" }, msg, log), done));
  document.body.append(back);
  let down = false, started = Date.now();
  const t = setInterval(async () => {
    let r;
    try {
      const resp = await fetch("/api/update", { credentials: "same-origin", cache: "no-store" });
      if (!resp.ok) throw new Error("down");
      r = await resp.json();
    } catch (_) { down = true; msg.textContent = "Nexus is restarting with the new version."; return; }
    if (down) { clearInterval(t); location.reload(); return; }
    const st = r.status;
    if (st && st.id === id) {
      msg.textContent = st.message;
      log.textContent = (st.log || []).slice(-12).join("\n");
      if (st.state === "failed") {
        clearInterval(t);
        title.textContent = "Update failed";
        done.append(el("button", { text: "Close", onclick: () => back.remove() }));
      } else if (st.state === "done") {
        clearInterval(t); location.reload();
      }
    } else if (!r.pending && Date.now() - started > 60000) {
      clearInterval(t);
      title.textContent = "Update not started";
      msg.textContent = "The server's update service did not respond. Please contact technical support (service: nexus-updater).";
      done.append(el("button", { text: "Close", onclick: () => back.remove() }));
    }
  }, 2000);
  setTimeout(() => clearInterval(t), 30 * 60000);
}

function restartModal(retry) {
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)", value: retry ? "Retry after resolving the start-up issue" : "" });
  modal(retry ? "Retry start-up" : "Restart Nexus",
    el("div", null,
      el("p", { text: retry ? "Nexus will start again with the current settings and keys. This page reconnects automatically within about a minute."
        : "Nexus will shut down cleanly and start again. FIX sessions and price feeds reconnect automatically. A restart is not possible while orders are working." }),
      field("Reason", reason)),
    (close) => [el("button", { class: "primary", text: retry ? "Retry" : "Restart", onclick: async () => {
      try {
        await api("POST", "/api/node/restart", { reason: reason.value });
        close();
        waitForRestart();
      } catch (x) { toast(x.message, true); }
    } })]);
}

// After a restart the console is down for a moment: wait, then reload.
function waitForRestart() {
  const back = el("div", { class: "modal-back" }, el("div", { class: "modal" }, el("h3", { text: "Restarting" }),
    el("div", { class: "mbody" }, el("p", { class: "muted", text: "Waiting for Nexus to come back online. This page reloads automatically." }))));
  document.body.append(back);
  let down = false;
  const t = setInterval(async () => {
    try {
      const r = await fetch("/api/info", { credentials: "same-origin", cache: "no-store" });
      if (r.ok && down) { clearInterval(t); location.reload(); }
      if (!r.ok) down = true;
    } catch (_) { down = true; }
  }, 2000);
  setTimeout(() => { clearInterval(t); location.reload(); }, 180000);
}

// ---------- monitor ----------

const SIDE = { "1": "Buy", "2": "Sell" };
const ORDSTATUS = { "0": "New", "1": "Partially filled", "2": "Filled", "4": "Cancelled", "5": "Replaced", "6": "Pending cancel", "8": "Rejected", "A": "Pending new", "C": "Expired", "E": "Pending replace" };

const PRICES = { box: null, busy: false };

function monitorView(main) {
  const box = el("div", { class: "grid" });
  main.append(box);
  if (S.node && S.node.setup) { box.append(...setupPanels(S.node)); return; }
  // Prices refresh every 300 ms; the rest of the page every 2 seconds.
  every(300, async () => {
    if (!PRICES.box || PRICES.busy || document.hidden) return;
    PRICES.busy = true;
    try {
      const q = await api("GET", "/api/quotes");
      if (q && PRICES.box && PRICES.box.isConnected) PRICES.box.replaceChildren(pricesTable(q));
    } catch (x) { /* the 2-second refresh reports errors */ } finally { PRICES.busy = false; }
  });
  every(2000, async () => {
    let m, msgs;
    try {
      [m, msgs] = await Promise.all([api("GET", "/api/monitor"), api("GET", "/api/messages?before=9007199254740991&limit=400&source=FIX")]);
    } catch (x) { if (x.message !== "logged out") box.replaceChildren(el("p", { class: "banner bad", text: x.message })); return; }
    box.replaceChildren(...monitorPanels(m, msgs.entries || []));
  });
}

// pricesTable renders the Monitor's price rows; refreshed every 300 ms.
function pricesTable(m) {
  // Fixed layout: every column keeps the width set on its header, whatever the cells hold.
  return table([
    { label: "Symbol", w: "sym", get: (q) => q.symbol },
    (m.quotes || []).some((q) => q.inst_id !== q.symbol) ? { label: "OKX", w: "sym", get: (q) => el("span", { class: "mono muted", text: q.inst_id }) } : null,
    { label: "Bid", num: true, w: "px", cls: "bid", get: (q) => fmtPx(q.bid) },
    { label: "Ask", num: true, w: "px", cls: "ask", get: (q) => fmtPx(q.ask) },
    { label: "State", w: "state", get: (q) => (q.state === "live" ? pill("ok", "live") : q.state === "stale" ? pill("bad", "stale") : pill("dim", "waiting")),
      title: "live: streaming. stale: no OKX update for the stale limit, price withdrawn from counterparties until OKX updates it. waiting: no price yet." },
    { label: "OKX → Nexus (ms)", num: true, w: "ms", title: "Milliseconds from OKX timestamping the price to Nexus receiving it (network). Latest update / average.", get: (q) => msPair(q.okx_to_nexus_ms, q.okx_to_nexus_avg_ms) },
    { label: "Nexus → FIX (ms)", num: true, w: "ms", title: "Nexus receiving the price to sending it to the counterparty. Includes the wait of up to " + (m.throttle_ms || 100) + " ms that groups fast updates.", get: (q) => msPair(q.nexus_to_fix_ms, q.nexus_to_fix_avg_ms) },
    { label: "From OKX / s", num: true, w: "rate", title: "Price updates received from OKX per second.", get: (q) => (q.okx_updates_per_sec ? q.okx_updates_per_sec.toFixed(1) : "0") },
    { label: "To FIX / s", num: true, w: "rate", title: "Price updates sent to counterparties per second.", get: (q) => (q.updates_per_sec ? q.updates_per_sec.toFixed(1) : "0") },
    { label: "Last sent", w: "time", get: (q) => (q.last_sent && !q.last_sent.startsWith("0001") ? fmtClock(q.last_sent) : "—") },
    { label: "Subscribers", num: true, w: "rate", get: (q) => q.subscribers },
  ].filter(Boolean), m.quotes || [], { fixed: true, empty: "No prices yet. Markets with trading enabled appear here as soon as OKX sends prices." });
}

// pnl shows a profit or loss with its sign and colour.
function pnl(v) {
  const neg = String(v).startsWith("-");
  return el("span", { class: neg ? "neg" : "pos", text: (neg ? "" : "+") + Number(v).toFixed(2) });
}

// stat is one figure in a summary strip.
function stat(label, value, tone, note) {
  return el("div", { class: "stat" + (tone ? " " + tone : "") },
    el("div", { class: "k", text: label }), el("div", { class: "v", text: value }), note ? el("div", { class: "note", text: note }) : null);
}

function monitorPanels(m, msgs) {
  const out = [];
  const ha = m.ha;
  const kills = m.kill_switches || [];
  if (kills.length) out.push(el("div", { class: "banner bad panel wide", text: "Kill switch on: " + kills.map(killName).join(", ") }));
  if (ha.role !== "active") out.push(el("div", { class: "banner warn panel wide", text: "This node is the " + ha.role + ". Orders and kill switches are handled by the active node; open its console to act." }));

  const top0 = out.length;
  out.push(panel("Node", el("dl", { class: "kv" },
    el("dt", { text: "Role" }), el("dd", null, ha.role === "active" ? pill("ok", "Active") : pill("warn", "Standby")),
    el("dt", { text: "Since" }), el("dd", { text: fmtTime(ha.since) }),
    el("dt", { text: "Failover mode" }), el("dd", { text: ha.mode }),
    el("dt", { text: "FIX logons" }), el("dd", null, ha.accepting_logons ? pill("ok", "accepted") : pill("warn", "refused")),
    el("dt", { text: "OKX clock offset" }), el("dd", { text: m.clock.offset_ms + " ms (synced " + ago(m.clock.last_sync) + ")" }),
    ...versionRows()),
    { actions: el("span", { class: "row" },
      can("ha") && S.update && S.update.installed && (S.update.available || []).length ? el("button", { class: "small primary", text: "Install update…", onclick: updateModal }) : null,
      can("ha") && S.node && S.node.can_restart ? el("button", { class: "small", text: "Restart…", onclick: () => restartModal(false) }) : null,
      can("ha") && ha.role === "active" ? el("button", { class: "small", text: "Switch over…", onclick: demoteModal }) : null) }));

  out.push(panel("FIX sessions", table([
    { label: "Session", get: (s) => sessLabel(s.session_id) },
    { label: "Type", get: (s) => ROLE_NAME[s.role] || s.role },
    { label: "Status", get: (s) => (s.logged_on ? pill("ok", "logged on") : pill("bad", "down")) },
    { label: "Since", get: (s) => ago(s.last_change) },
    { label: "Failed logons", num: true, title: "Logons refused since this node started (wrong password or unknown CompID).", get: (s) => s.logon_rejects },
  ], (m.sessions || []).sort((a, b) => a.role.localeCompare(b.role)))));

  const feeds = Object.entries(m.feeds || {});
  const links = Object.entries(m.order_links || {});
  out.push(panel("OKX connections", el("div", null,
    table([{ label: "Price feed", get: (f) => f[0] }, { label: "Status", get: (f) => (f[1] ? pill("ok", "up") : pill("bad", "down")) }], feeds),
    table([{ label: "Account", get: (l) => l[0] }, { label: "Order connections", num: true, get: (l) => l[1][0] + " / " + l[1][1] },
      { label: "", get: (l) => (l[1][0] > 0 ? pill("ok", "up") : pill("bad", "down")) }], links))));
  out.push(el("div", { class: "row3" }, ...out.splice(top0)));

  PRICES.box = el("div", null, pricesTable(m));
  out.push(panel("Prices from OKX", el("div", null, PRICES.box,
  el("p", { class: "muted", text: "Markets with trading enabled are always streamed from OKX, so prices and OKX latency are visible before any FIX session connects. Other markets appear when a counterparty subscribes." })), { wide: true }));

  // Trading today: one strip of figures, then exceptions that need attention.
  const st = m.orders || {};
  const ft = m.fill_totals || { fills: 0, maker: 0, taker: 0, unknown: 0, fees: {} };
  const fees = Object.entries(ft.fees || {});
  const exceptions = [
    ["Rejected by OKX rate limit", st.RateLimited, "Orders refused because the OKX request limit was reached."],
    ["OKX fills not from Nexus", st.Unexplained, "Fills on the OKX account that no Nexus order explains (manual trade, liquidation). Check the OKX account."],
    ["Journal write errors", st.JournalErrors, "Order events that could not be stored. Contact technical support."],
  ];
  const bad = exceptions.filter(([, v]) => v > 0);
  out.push(panel("Trading today (UTC, this node)", el("div", null,
    el("div", { class: "stats" },
      stat("Orders received", n(st.Received)), stat("Sent to OKX", n(st.Sent)), stat("Filled", n(st.Filled)),
      stat("Cancelled", n(st.Canceled)), stat("Rejected", n(st.Rejected), st.Rejected > 0 ? "warn" : ""),
      stat("Working now", n(st.Open)), stat("Fills", n(ft.fills)),
      stat("Maker / taker", ft.maker + " / " + ft.taker, "", ft.unknown ? ft.unknown + " not stated by OKX" : ""),
      stat("Fees paid to OKX", fees.length ? fees.map(([c, v]) => feeText(v) + " " + c).join("\n") : "0", fees.length ? "small" : "")),
    bad.length
      ? el("div", { class: "banner bad" }, "Exceptions: ", ...bad.map(([k, v, why]) => el("span", { title: why }, el("b", { text: k + ": " + v }), " ")))
      : el("p", { class: "muted small" }, pill("ok", "no exceptions"), " No rate-limit rejects, no OKX fills outside Nexus, no journal errors.")),
  { wide: true }));

  const pos = (m.positions && m.positions.by_account) || [];
  const bal = [];
  for (const [acct, snap] of Object.entries(m.accounts || {})) {
    for (const [ccy, v] of Object.entries(snap.Cash || {})) {
      if (v && v !== "0") bal.push({ acct, ccy, v, at: snap.Time });
    }
  }
  bal.sort((a, b) => (a.acct + a.ccy).localeCompare(b.acct + b.ccy));
  out.push(panel("Open positions at OKX", el("div", null, table([
      { label: "Account", get: (p) => p.Account },
      { label: "Symbol", get: (p) => p.Symbol },
      { label: "Type", get: (p) => p.Type },
      { label: "Position", num: true, title: "Net position in the coin (e.g. BTC). Spot: the coin held (negative = borrowed, a short).",
        get: (p) => (p.Dust ? el("span", { class: "muted", title: "Smaller than OKX's minimum order size: a leftover after closing", text: "closed (" + p.Position + ")" }) : p.Position) },
      { label: "Avg price", num: true, title: "OKX's average price of the position (spot: average cost in USD).", get: (p) => (p.AvgPx && p.AvgPx !== "0" && !p.Dust ? p.AvgPx : "—") },
      { label: "Unrealized P&L", num: true, title: "OKX's unrealized profit or loss (USD / USDT).", get: (p) => (p.UPL && p.UPL !== "0" && !p.Dust ? pnl(p.UPL) : "—") },
      { label: "Working buy", num: true, get: (p) => p.WorkingBuy },
      { label: "Working sell", num: true, get: (p) => p.WorkingSell },
      { label: "Updated", get: (p) => ago(p.AsOf) },
    ], pos, { empty: "No open positions." }),
    el("p", { class: "muted small", text: "Net of all MT5 clients, per OKX account, read from OKX every 5 seconds. Spot positions are the coin held on OKX (OKX lists them under Assets, with average cost); perps and futures are listed under Positions on OKX." })), { wide: true }));
  out.push(el("div", { class: "split wide" },
    panel("Risk controls", el("div", null,
      killPanel(kills),
      el("p", { class: "muted small", text: "A kill switch rejects new orders in its scope (symbol, client, account or all) and cancels its working orders at OKX. Cancel all orders cancels every working order but still accepts new ones." })),
      { actions: killActions() }),
    panel("OKX balances", el("div", null, table([
      { label: "Account", get: (b) => b.acct },
      { label: "Coin", get: (b) => b.ccy },
      { label: "Balance", num: true, get: (b) => b.v },
      { label: "Updated", get: (b) => ago(b.at) },
    ], bal, { empty: "No balances read yet." }),
    el("p", { class: "muted small", text: "Coins held on each OKX account, read every 5 seconds. A negative balance is a borrowed coin (a spot short in a margin account). Spot buys include OKX's fee, which OKX takes in the coin bought, so small amounts can remain after positions are closed." })))));

  out.push(panel("Working orders at OKX", table([
    { label: "ClOrdID", get: (o) => el("span", { class: "mono", text: o.ClOrdID }) },
    { label: "Symbol", get: (o) => o.Symbol },
    { label: "Side", get: (o) => SIDE[o.Side] || o.Side },
    { label: "Qty", num: true, get: (o) => o.Qty },
    { label: "Filled", num: true, get: (o) => o.CumQty },
    { label: "Price", num: true, get: (o) => o.Price },
    { label: "Status", get: (o) => ORDSTATUS[o.Status] || o.Status },
    { label: "Pending request", get: (o) => o.Pending || "—" },
    { label: "Sent", get: (o) => ago(o.Sent) },
  ], m.open_orders || [], { click: (o) => traceInLog([o.ClOrdID, o.OKXClOrdID]), empty: "No working orders." }), { wide: true }));

  const tm = m.order_timings || [];
  const speed = [["FIX → OKX, inside Nexus", "to_okx_ms"], ["OKX response", "ack_ms"], ["Order to final report", "total_ms"]].map(([k, f]) => {
    const v = tm.map((t) => t[f]).filter((x) => x > 0);
    return stat(k + " (ms)", v.length ? fmtMs(v.reduce((a, b) => a + b, 0) / v.length) : "—", "", v.length ? "average · max " + fmtMs(Math.max(...v)) : "no orders yet");
  });
  out.push(panel("Order speed (latest " + tm.length + " orders)", el("div", null,
    el("div", { class: "stats" }, ...speed),
    table([
      { label: "Time (UTC)", get: (t) => fmtClock(t.at) },
      { label: "ClOrdID", get: (t) => el("span", { class: "mono", text: t.cl_ord_id }) },
      { label: "Symbol", get: (t) => t.symbol },
      { label: "Side", get: (t) => t.side },
      { label: "Status", get: (t) => t.status },
      { label: "FIX → OKX (ms)", num: true, title: "FIX order received to the order written to OKX: time inside Nexus.", get: (t) => fmtMs(t.to_okx_ms) },
      { label: "OKX response (ms)", num: true, title: "Order written to OKX to OKX's first response: network and OKX.", get: (t) => fmtMs(t.ack_ms) },
      { label: "Total (ms)", num: true, title: "FIX order received to its final state (filled, cancelled or rejected).", get: (t) => fmtMs(t.total_ms) },
    ], tm.slice(0, 20), { click: (t) => traceInLog([t.cl_ord_id]), empty: "No orders sent to OKX since this node started." })), { wide: true }));

  out.push(panel("Latest fills", table([
    { label: "Time (UTC)", get: (f) => fmtClock(f.time) },
    { label: "ClOrdID", get: (f) => el("span", { class: "mono", text: f.cl_ord_id }) },
    { label: "Symbol", get: (f) => f.symbol },
    { label: "Side", get: (f) => f.side },
    { label: "Qty", num: true, get: (f) => f.qty },
    { label: "Price", num: true, get: (f) => f.px },
    { label: "Maker / taker", get: (f) => (f.liquidity === "maker" ? pill("ok", "maker") : f.liquidity === "taker" ? pill("dim", "taker") : "—") },
    { label: "Fee", num: true, title: "What OKX charged for this fill (a rebate shows with +).", get: (f) => (f.fee_ccy ? feeText(f.fee) + " " + f.fee_ccy : "—") },
    { label: "OKX trade ID", get: (f) => el("span", { class: "mono muted", text: f.trade_id }) },
  ], (m.fills || []).slice(0, 20), { click: (f) => traceInLog([f.cl_ord_id]), empty: "No fills since this node started. Full history: Fills tab." }), { wide: true }));

  const dc = new Set((m.sessions || []).filter((s) => s.role === "dropcopy").map((s) => s.session_id));
  const execs = msgs.filter((e) => e.kind === "8" && !dc.has(e.channel)).slice(-15).reverse();
  out.push(panel("Latest execution reports sent", table([
    { label: "Time (UTC)", get: (e) => fmtClock(e.time) },
    { label: "Session", get: (e) => sessLabel(e.channel) },
    { label: "Report", get: (e) => summarize(e).text },
  ], execs, { click: (e) => traceInLog([fixTag(e.text, "11")]), rowClass: (e) => (summarize(e).bad ? "reject" : ""), empty: "No execution reports in the Message Log yet." }), { wide: true }));
  return out;
}

// OKX reports fees negative when charged: show the charge as a plain
// amount and a rebate with "+".
const feeText = (v) => { const n = Number(v); if (!isFinite(n)) return v; return n <= 0 ? String(v).replace(/^-/, "") : "+" + v; };
// fmtPx shows a decimal price string with 4 decimals, so digits stay in place
// as prices update. Prices finer than 4 decimals keep all their digits (never
// rounded). Works on the string: no floating point.
const fmtPx = (v) => {
  if (v === undefined || v === null || v === "") return "—";
  const [i, f = ""] = String(v).split(".");
  return i + "." + (f.length >= 4 ? f : f + "0".repeat(4 - f.length));
};
const fmtMs = (v) => (!v ? "—" : v < 1 ? v.toFixed(2) : v < 100 ? v.toFixed(1) : Math.round(v).toLocaleString());
const msPair = (last, avg) => (last || avg ? fmtMs(last) + " / " + fmtMs(avg) : "—");

const killName = (k) => (k.Scope === "global" ? "GLOBAL" : k.Scope + " " + k.Value);

function killPanel(kills) {
  if (!kills.length) return el("p", { class: "muted", text: "No kill switches are active." });
  return table([
    { label: "Scope", get: (k) => pill("bad", killName(k)) },
    { label: "Reason", get: (k) => k.Reason },
    { label: "By", get: (k) => k.By },
    { label: "Since", get: (k) => fmtTime(k.At) },
    { label: "", get: (k) => canKillOff(k) ? el("button", { class: "small", text: "Deactivate", onclick: (e) => { e.stopPropagation(); killOff(k); } }) : null },
  ], kills);
}

function canKillOff(k) {
  if (k.Scope === "global") return can("kill.global");
  if (k.Scope === "account") return can("exchanges");
  return can("kill");
}

function killActions() {
  const b = [];
  if (can("kill")) {
    b.push(el("button", { class: "small", text: "Activate kill switch…", onclick: killModal }));
    b.push(el("button", { class: "small danger", text: "Cancel all orders…", onclick: cancelAllModal }));
  }
  return b.length ? el("span", { class: "row" }, b) : null;
}

function killModal() {
  const scope = el("select", null, ["symbol", "client", "account"].concat(can("kill.global") ? ["global"] : []).map((s) => el("option", { value: s, text: s.charAt(0).toUpperCase() + s.slice(1) })));
  const value = el("input", { placeholder: "e.g. BTC-USDT, a client ID or an account name" });
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  scope.addEventListener("change", () => { value.disabled = scope.value === "global"; });
  modal("Activate kill switch",
    el("div", null,
      el("p", { class: "muted", text: "New orders in the selected scope are rejected and its working orders are cancelled at OKX." }),
      field("Scope", scope), field("Symbol, client or account", value), field("Reason", reason)),
    (close) => [el("button", { class: "danger", text: "Activate", onclick: async () => {
      try {
        const r = await api("POST", "/api/kill", { scope: scope.value, value: value.value.trim(), on: true, reason: reason.value });
        close(); toast("Kill switch activated. " + r.cancels_sent + " cancel request(s) sent." + (r.warning ? " " + r.warning : ""), !!r.warning);
      } catch (x) { toast(x.message, true); }
    } })]);
}

async function killOff(k) {
  modal("Deactivate kill switch: " + killName(k), el("p", { text: "New orders in this scope will be accepted again." }),
    (close) => [el("button", { class: "primary", text: "Deactivate", onclick: async () => {
      try { await api("POST", "/api/kill", { scope: k.Scope, value: k.Value, on: false, reason: "" }); close(); toast("Kill switch deactivated."); }
      catch (x) { toast(x.message, true); }
    } })]);
}

function cancelAllModal() {
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  modal("Cancel all working orders",
    el("div", null, el("p", { text: "All working orders on every OKX account will be cancelled. New orders will still be accepted; activate a kill switch to block them." }), field("Reason", reason)),
    (close) => [el("button", { class: "danger", text: "Cancel all orders", onclick: async () => {
      try { const r = await api("POST", "/api/cancel-all", { reason: reason.value }); close(); toast(r.cancels_sent + " cancel request(s) sent."); }
      catch (x) { toast(x.message, true); }
    } })]);
}

function demoteModal() {
  const force = el("input", { type: "checkbox" });
  modal("Switch over to standby node",
    el("div", null,
      el("p", { text: "This node will step down and the standby node will take over within seconds. FIX counterparties reconnect to it automatically." }),
      el("label", { class: "inline" }, force, " Switch over even with working orders (OKX Cancel All After cancels them if the standby cannot)")),
    (close) => [el("button", { class: "danger", text: "Switch over", onclick: async () => {
      try { await api("POST", "/api/ha/demote", { force: force.checked }); close(); toast("Switch-over started. This node is stepping down."); }
      catch (x) { toast(x.message, true); }
    } })]);
}

// ---------- message log ----------

const FIXTYPE = { A: "Logon", 5: "Logout", 3: "Reject", j: "Business reject", 2: "Resend request", 4: "Sequence reset",
  D: "New order", F: "Cancel request", G: "Replace request", H: "Status request", 8: "Execution report", 9: "Cancel reject",
  V: "Market data request", Y: "Market data reject" };
const EXECTYPE = { 0: "NEW", 4: "CANCELLED", 5: "REPLACED", 6: "PENDING CANCEL", 8: "REJECTED", C: "EXPIRED", E: "PENDING REPLACE", F: "FILL", I: "STATUS", A: "PENDING NEW" };
const ORDTYPE = { 1: "market", 2: "limit" };
const TIF = { 0: "day", 1: "GTC", 3: "IOC", 4: "FOK" };

function fixFields(raw) {
  const f = {};
  for (const p of raw.split("\x01")) { const i = p.indexOf("="); if (i > 0 && !(p.slice(0, i) in f)) f[p.slice(0, i)] = p.slice(i + 1); }
  return f;
}
function fixTag(raw, tag) { return fixFields(raw)[tag] || ""; }

function summarize(e) {
  if (e.source === "FIX") {
    const f = fixFields(e.text);
    const t = f["35"];
    const name = FIXTYPE[t] || "MsgType " + t;
    let s = name, bad = ["3", "j", "9", "Y"].includes(t);
    if (t === "D" || t === "G") {
      s += ": " + (SIDE[f["54"]] || "") + " " + n(f["38"]) + " " + n(f["55"]) + (f["44"] ? " @ " + f["44"] : "") +
        " " + (ORDTYPE[f["40"]] || "") + " " + (TIF[f["59"]] || "") + "  ClOrdID " + n(f["11"]);
    } else if (t === "F" || t === "H") {
      s += ": ClOrdID " + n(f["11"]) + (f["41"] ? " (orig " + f["41"] + ")" : "");
    } else if (t === "8") {
      const x = EXECTYPE[f["150"]] || f["150"];
      bad = f["150"] === "8";
      s = "Exec " + x + ": " + n(f["55"]) + " " + (SIDE[f["54"]] || "") + " filled " + n(f["14"]) + "/" + n(f["38"]) +
        (f["32"] && f["32"] !== "0" ? "  last " + f["32"] + " @ " + f["31"] : "") + (f["6"] && f["6"] !== "0" ? "  avg " + f["6"] : "") +
        "  ClOrdID " + n(f["11"]) + (f["58"] ? "  — " + f["58"] : "");
    } else if (f["58"]) { s += ": " + f["58"]; }
    return { label: name, text: s, bad };
  }
  // OKX
  let j = null;
  const brace = e.text.indexOf("{");
  try { j = JSON.parse(brace > 0 ? e.text.slice(brace) : e.text); } catch (_) { /* not JSON */ }
  if (!j) return { label: e.kind, text: e.text.slice(0, 200), bad: false };
  const d0 = Array.isArray(j.data) ? j.data[0] || {} : {};
  const a0 = Array.isArray(j.args) ? j.args[0] || {} : {};
  let s = e.kind, bad = false;
  if (e.dir === "out" && a0.instId) {
    s += ": " + n(a0.side) + " " + n(a0.sz) + " " + a0.instId + (a0.px ? " @ " + a0.px : "") + " " + n(a0.ordType) + "  clOrdId " + n(a0.clOrdId);
  } else if (e.dir === "out" && a0.clOrdId) {
    s += ": clOrdId " + a0.clOrdId;
  } else if (j.op || (j.code && j.code !== "0")) {
    bad = (j.code && j.code !== "0") || (d0.sCode && d0.sCode !== "0");
    s += " reply: " + (bad ? "REFUSED " + (d0.sCode || j.code) + " " + (d0.sMsg || j.msg || "") : "accepted") + (d0.ordId ? "  ordId " + d0.ordId : "") + (d0.clOrdId ? "  clOrdId " + d0.clOrdId : "");
  } else if (d0.state) {
    s = "OKX order " + d0.state + ": " + n(d0.instId) + " " + n(d0.side) + " " + n(d0.accFillSz) + "/" + n(d0.sz) +
      (d0.fillSz && d0.fillSz !== "0" ? "  fill " + d0.fillSz + " @ " + d0.fillPx : "") + "  clOrdId " + n(d0.clOrdId) +
      (d0.cancelSourceReason ? "  — " + d0.cancelSourceReason : "");
    bad = d0.state === "canceled" && d0.accFillSz === "0";
  } else if (j.event) { s = "event " + j.event + (j.msg ? ": " + j.msg : ""); bad = j.event === "error"; }
  return { label: e.kind, text: s, bad };
}

const LOG = { entries: [], last: 0, live: true, q: "", source: "" };

function messagesView(main) {
  const q = el("input", { class: "grow", placeholder: "Search: ClOrdID, symbol, OKX clOrdId… (commas for several)", value: LOG.q });
  const src = el("select", null, [["", "FIX and OKX"], ["FIX", "FIX only"], ["OKX", "OKX only"]].map(([v, t]) => el("option", { value: v, text: t })));
  src.value = LOG.source;
  const live = el("input", { type: "checkbox", checked: LOG.live });
  const body = el("tbody");
  const status = el("span", { class: "muted" });
  const reload = async () => {
    LOG.q = q.value.trim(); LOG.source = src.value;
    const r = await api("GET", "/api/messages?" + new URLSearchParams({ before: "9007199254740991", limit: "500", q: LOG.q, source: LOG.source }));
    LOG.entries = r.entries || []; LOG.last = r.last || 0;
    draw(); status.textContent = r.disabled ? "The Message Log is off on this node." : "";
  };
  const draw = () => {
    const rows = LOG.entries.slice(-1000).reverse();
    body.replaceChildren(...(rows.length ? rows.flatMap(logRow) : [el("tr", null, el("td", { colspan: 6, class: "empty", text: "No messages match." }))]));
  };
  const trace = async () => {
    const terms = q.value.split(",").map((s) => s.trim()).filter(Boolean);
    if (!terms.length) { toast("Enter a ClOrdID to trace.", true); return; }
    q.value = (await relatedIDs(terms)).join(", ");
    await reload();
  };
  q.addEventListener("keydown", (e) => { if (e.key === "Enter") reload(); });
  src.addEventListener("change", reload);
  live.addEventListener("change", () => { LOG.live = live.checked; });
  main.append(panel("Messages, newest first",
    el("div", null,
      el("div", { class: "row" }, q, src,
        el("button", { text: "Search", onclick: reload }),
        el("button", { text: "Trace order", title: "Follow an order across FIX and OKX by its IDs", onclick: trace }),
        el("label", { class: "inline" }, live, " Live")),
      el("p", { class: "muted", text: "IN = received by Nexus, OUT = sent by Nexus. Click a row for the raw message. Passwords and OKX keys are masked; market data and heartbeats are not recorded." }),
      status,
      el("div", { class: "scroll" }, el("table", { class: "log" },
        el("thead", null, el("tr", null, ["Time (UTC)", "", "Dir", "Channel", "Type", "Summary"].map((h) => el("th", { text: h })))), body))),
    { wide: true }));
  reload().catch((x) => toast(x.message, true));
  every(1000, async () => {
    if (!LOG.live) return;
    const r = await api("GET", "/api/messages?" + new URLSearchParams({ after: String(LOG.last), limit: "500", q: LOG.q, source: LOG.source }));
    if (r.last) LOG.last = r.last;
    if (r.entries && r.entries.length) { LOG.entries = LOG.entries.concat(r.entries).slice(-2000); draw(); }
  });
}

function logRow(e) {
  const s = summarize(e);
  const raw = el("tr", { hidden: true }, el("td", { colspan: 6 }, el("div", { class: "raw", text: e.source === "FIX" ? e.text.split("\x01").join(" | ") : e.text })));
  const tr = el("tr", { class: "click" + (s.bad ? " reject" : "") },
    el("td", { class: "t", text: fmtClock(e.time) }),
    el("td", null, pill(e.source === "FIX" ? "info" : "dim", e.source)),
    el("td", { class: "dir " + e.dir, text: e.dir.toUpperCase() }),
    el("td", { class: "ch" }, e.source === "FIX" ? sessLabel(e.channel) : el("span", { class: "mono", text: e.channel })),
    el("td", { text: s.label }),
    el("td", { class: "sum", text: s.text }));
  tr.addEventListener("click", () => { raw.hidden = !raw.hidden; });
  return [tr, raw];
}

// relatedIDs widens a search to every ID linked to the given ones (FIX 11,
// 41, 37 and OKX clOrdId / ordId), two rounds deep.
async function relatedIDs(terms) {
  const ids = new Set(terms);
  for (let round = 0; round < 2; round++) {
    const r = await api("GET", "/api/messages?" + new URLSearchParams({ before: "9007199254740991", limit: "2000", q: [...ids].join(",") }));
    for (const e of r.entries || []) {
      if (e.source === "FIX") {
        const f = fixFields(e.text);
        ["11", "41", "37"].forEach((t) => { if (f[t]) ids.add(f[t]); });
      } else {
        for (const m of e.text.matchAll(/"(clOrdId|ordId)"\s*:\s*"([^"]+)"/g)) ids.add(m[2]);
      }
    }
  }
  return [...ids].filter((x) => x.length >= 3);
}

async function traceInLog(terms) {
  terms = terms.filter(Boolean);
  LOG.q = (await relatedIDs(terms)).join(", ");
  showTab("messages");
}

// ---------- settings ----------

function settingsView(main) {
  const subs = [{ id: "risk", label: "Risk & Limits", view: riskView }, { id: "users", label: "Users", view: usersView, perm: "users" }]
    .filter((x) => !x.perm || can(x.perm));
  const cur = subs.find((x) => x.id === S.settingsSub) || subs[0];
  S.settingsSub = cur.id;
  const body = el("div");
  main.append(el("div", { class: "subtabs", role: "tablist" }, subs.map((x) =>
    el("button", { role: "tab", class: x.id === cur.id ? "on" : "", "aria-selected": x.id === cur.id ? "true" : "false",
      onclick: () => { S.settingsSub = x.id; showTab("settings"); } }, x.label))), body);
  cur.view(body);
}

// ---------- risk & limits ----------

async function riskView(main) {
  let r;
  try { r = await api("GET", "/api/risk"); } catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const editable = can("approve");
  const L = JSON.parse(JSON.stringify(r.limits));
  const cur = r.limits;
  main.append(el("div", { class: "grid" },
    panel("Kill switches", killPanel(r.kill_switches || []), { actions: killActions() })));

  const inp = (obj, key, ro) => {
    const i = el("input", { class: "num", value: String(obj[key] ?? "0"), disabled: ro || !editable });
    i.addEventListener("input", () => { obj[key] = key === "orders_per_second" ? parseInt(i.value || "0", 10) : i.value.trim(); });
    return i;
  };
  const limitCols = (obj) => [inp(obj, "max_order_notional"), inp(obj, "notional_per_minute"), inp(obj, "orders_per_second")];
  const clientTable = (map, what) => {
    const rows = Object.keys(map).sort();
    const tb = el("tbody", null, rows.map((k) => el("tr", null, el("td", { class: "mono", text: k }), ...limitCols(map[k]).map((x) => el("td", null, x)),
      el("td", null, editable ? el("button", { class: "small", text: "Remove", onclick: (e) => { delete map[k]; e.target.closest("tr").remove(); } }) : null))));
    const name = el("input", { placeholder: "new " + what });
    const add = editable ? el("div", { class: "row" }, name, el("button", { class: "small", text: "Add", onclick: () => {
      const k = name.value.trim(); if (!k || map[k]) return;
      map[k] = { max_order_notional: "0", notional_per_minute: "0", orders_per_second: 0 };
      tb.append(el("tr", null, el("td", { class: "mono", text: k }), ...limitCols(map[k]).map((x) => el("td", null, x)), el("td")));
      name.value = "";
    } })) : null;
    return el("div", null, el("div", { class: "scroll" }, el("table", null,
      el("thead", null, el("tr", null, el("th", { text: what }), el("th", { class: "num", text: "Max order notional" }), el("th", { class: "num", text: "Notional / minute" }), el("th", { class: "num", text: "Orders / second" }), el("th"))), tb)), add);
  };

  const instRows = Object.keys(L.instruments).sort().map((s) => {
    const o = L.instruments[s];
    const tr = el("input", { type: "checkbox", checked: o.trading, disabled: !editable });
    tr.addEventListener("change", () => { o.trading = tr.checked; });
    return el("tr", null, el("td", { text: s }), el("td", null, tr),
      ...["price_collar_pct", "max_order_qty", "max_net_position", "max_order_notional"].map((k) => el("td", null, inp(o, k))));
  });
  const floorRows = Object.keys(L.free_margin_floors).sort().map((a) => {
    const i = el("input", { class: "num", value: String(L.free_margin_floors[a]), disabled: !editable });
    i.addEventListener("input", () => { L.free_margin_floors[a] = i.value.trim(); });
    return el("tr", null, el("td", { text: a }), el("td", null, i));
  });

  const reason = el("input", { class: "grow", placeholder: "Reason (recorded in the audit log)" });
  const submit = async () => {
    const changes = diffRisk(cur, L);
    if (!changes.length) { toast("No changes to save.", true); return; }
    if (!reason.value.trim()) { toast("Enter a reason for the change.", true); reason.focus(); return; }
    modal("Save " + changes.length + " limit change" + (changes.length > 1 ? "s" : ""),
      el("ul", null, changes.map((c) => el("li", { text: c.what + ": " + (c.old ?? "—") + " → " + (c.new ?? "—") }))),
      (close) => [el("button", { class: "primary", text: "Save and apply", onclick: async () => {
        try {
          await api("POST", "/api/risk/changes", { limits: L, reason: reason.value, base_version: r.version });
          close(); toast("Limits saved and applied."); showTab("settings");
        } catch (x) { close(); toast(x.message, true); }
      } })]);
  };
  main.append(el("div", { class: "grid" },
    panel("Default client limits (0 = no limit)", el("div", { class: "scroll" }, el("table", null,
      el("thead", null, el("tr", null, el("th", { class: "num", text: "Max order notional" }), el("th", { class: "num", text: "Notional / minute" }), el("th", { class: "num", text: "Orders / second" }))),
      el("tbody", null, el("tr", null, ...limitCols(L.defaults).map((x) => el("td", null, x))))))),
    panel("Client limits (tag 115, or the 583 account on FXCubic)", clientTable(L.clients, "Client")),
    panel("Group limits (583 group on FXCubic)", clientTable(L.groups, "Group")),
    instRows.length ? panel("Instrument limits", el("div", { class: "scroll" }, el("table", null,
      el("thead", null, el("tr", null, ["Symbol", "Trading", "Price collar %", "Max order qty", "Max net position", "Max order notional"].map((h, i) => el("th", { class: i > 1 ? "num" : "", text: h })))),
      el("tbody", null, instRows))), { wide: true })
      : panel("Market limits", el("p", { class: "muted" }, "Trading on/off, max order and max position for each OKX market are set on ",
        el("a", { href: "#", text: "Symbols", onclick: (e) => { e.preventDefault(); showTab("symbols"); } }), ".")),
    panel("Free-margin floors (USD; orders rejected below)", el("table", null, el("tbody", null, floorRows))),
    editable ? panel("Save the changes", el("div", null,
      el("p", { class: "muted", text: "Changes apply as soon as you save them, and are recorded in the audit log. Version " + r.version + (r.updated_by ? ", last changed by " + r.updated_by + " " + ago(r.updated_at) : "") + "." }),
      el("div", { class: "row" }, reason, el("button", { class: "primary", text: "Save changes", onclick: submit })))) : null));
}

// diffRisk lists "what: old → new" for every changed value.
function diffRisk(a, b) {
  const out = [];
  const cmp = (what, x, y) => { if (String(x ?? "") !== String(y ?? "")) out.push({ what, old: x, new: y }); };
  const lim = (p, x, y) => ["max_order_notional", "notional_per_minute", "orders_per_second"].forEach((k) => cmp(p + " " + k.replaceAll("_", " "), x && x[k], y && y[k]));
  lim("defaults", a.defaults, b.defaults);
  for (const sec of ["clients", "groups"]) {
    const keys = new Set([...Object.keys(a[sec] || {}), ...Object.keys(b[sec] || {})]);
    for (const k of keys) {
      if (!(k in (b[sec] || {}))) out.push({ what: sec.slice(0, -1) + " " + k, old: "set", new: "removed" });
      else if (!(k in (a[sec] || {}))) out.push({ what: sec.slice(0, -1) + " " + k, old: "—", new: "added" }), lim(sec.slice(0, -1) + " " + k, {}, b[sec][k]);
      else lim(sec.slice(0, -1) + " " + k, a[sec][k], b[sec][k]);
    }
  }
  for (const s of Object.keys(b.instruments || {})) {
    for (const k of ["trading", "price_collar_pct", "max_order_qty", "max_net_position", "max_order_notional"]) cmp(s + " " + k.replaceAll("_", " "), (a.instruments[s] || {})[k], b.instruments[s][k]);
  }
  for (const acc of Object.keys(b.free_margin_floors || {})) cmp(acc + " free-margin floor", (a.free_margin_floors || {})[acc], b.free_margin_floors[acc]);
  return out;
}

// ---------- exchanges ----------

async function exchangesView(main) {
  let r;
  try { r = await api("GET", "/api/exchanges"); } catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const status = (a) => a.problem ? pill("bad", "not connected") : a.disabled_by_switch ? pill("bad", "disabled") : !a.enabled ? pill("dim", "not enabled") : a.links_up > 0 ? pill("ok", "trading") : pill("warn", "no order link");
  const acts = (a) => el("span", { class: "row" },
    can("exchanges") ? el("button", { class: "small", text: "Test", onclick: () => testAccount(a.vault_ref) }) : null,
    can("exchanges") ? el("button", { class: "small", text: "Edit", onclick: () => accountModal("edit", a, r.version) }) : null,
    a.disabled_by_switch
      ? (can("exchanges") ? el("button", { class: "small", text: "Enable", onclick: () => accountSwitch(a, false) }) : null)
      : (can("kill") && a.enabled ? el("button", { class: "small danger", text: "Disable", onclick: () => accountSwitch(a, true) }) : null));
  main.append(el("div", { class: "grid" },
    panel("Exchange accounts", table([
      { label: "Name", get: (a) => el("b", { text: a.name }) },
      { label: "Exchange", get: (a) => a.exchange },
      { label: "Environment", get: (a) => (a.environment === "live" ? pill("warn", "Live") : pill("info", "Demo")) },
      { label: "API domain", get: (a) => a.domain },
      { label: "AWS secret", get: (a) => el("span", { class: "mono", text: a.vault_name || a.vault_ref }) },
      { label: "Order links", num: true, get: (a) => a.links_up + " / " + a.order_links },
      { label: "Max orders / 2 s", num: true, get: (a) => a.max_orders_per_2s },
      { label: "Cancel All After", num: true, get: (a) => a.cancel_all_after_s + " s" },
      { label: "Free margin / floor", num: true, get: (a) => (a.free_margin ? Number(a.free_margin).toFixed(2) : "—") + " / " + a.free_margin_floor },
      { label: "Symbols and routes", get: (a) => a.symbols.join(", ") },
      { label: "Status", get: status },
      { label: "", get: acts },
    ], r.accounts), { wide: true, actions: can("exchanges") ? el("button", { class: "small primary", text: "Add exchange account", onclick: () => accountModal("add", null, r.version) }) : null }),
    panel("Saved, waiting for a restart", r.waiting_restart.length ? table([
      { label: "Name", get: (a) => a.name }, { label: "Vault entry", get: (a) => a.vault_ref }, { label: "Links", num: true, get: (a) => a.order_links },
      { label: "Enabled", get: (a) => (a.enabled ? "yes" : "no") }], r.waiting_restart)
      : el("p", { class: "muted", text: "Nothing waiting. Saved account changes take effect when Nexus restarts (Restart on Monitor)." })),
    ...r.accounts.filter((a) => a.problem).map((a) => panel(a.name + " is not connected", el("div", null,
      a.hint ? el("p", { class: "lead", text: a.hint }) : null,
      el("pre", { class: "errtext", text: a.problem })), { wide: true, actions: can("exchanges") ? el("button", { class: "small primary", text: "Test", onclick: () => testAccount(a.vault_ref) }) : null })),
    panel("Keys", keysHelp(r.accounts))));
}

// How to put an OKX key in AWS Secrets Manager, with this account's names.
function keysHelp(accounts) {
  const names = accounts.map((a) => a.vault_name || a.vault_ref);
  return el("div", null,
    el("p", { class: "muted", text: "OKX keys are kept only in AWS Secrets Manager. This console never asks for, stores or shows a key, secret or passphrase. To add or change one:" }),
    el("ol", { class: "steps" },
      el("li", null, "Open the AWS console, search ", el("b", { text: "Secrets Manager" }), " and check the region at the top right is the server's (Singapore: ap-southeast-1)."),
      el("li", null, "Changing a key: open the secret ", names.length ? el("span", { class: "mono", text: names.join(", ") }) : "", ", choose ", el("b", { text: "Retrieve secret value → Edit" }), ". Adding one: ", el("b", { text: "Store a new secret → Other type of secret" }), ", name it exactly as shown."),
      el("li", null, "Three key/value rows: ", el("span", { class: "mono", text: "api_key" }), ", ", el("span", { class: "mono", text: "secret_key" }), ", ", el("span", { class: "mono", text: "passphrase" }), ", each with its value from OKX. Save."),
      el("li", null, "Back here, press ", el("b", { text: "Test" }), ". Nexus reads the new key at once.")));
}

async function testAccount(ref) {
  const close = modal("Testing connection: " + ref, el("p", { class: "muted", text: "Connecting to OKX with the API key stored in this secret." }), () => []);
  try {
    const r = await api("POST", "/api/exchanges/test", { vault_ref: ref });
    close();
    modal((r.ok ? "Connection test passed: " : "Connection test failed: ") + ref, el("ul", { class: "checks" }, r.checks.map((c) =>
      el("li", { class: c.ok ? "ok" : "bad" }, el("span", { text: c.name }), el("span", { class: "detail", text: c.detail })))), () => []);
  } catch (x) { close(); toast(x.message, true); }
}

function accountModal(action, a, version) {
  a = a || { name: "", vault_ref: "", order_links: 2, max_orders_per_2s: 200, cancel_all_after_s: 15, free_margin_floor: "0", enabled: false };
  const name = el("input", { value: a.name, disabled: action === "edit" });
  const vault = el("input", { value: a.vault_ref, placeholder: "e.g. okx/sub-02" });
  const links = el("input", { type: "number", min: "1", max: "8", value: String(a.order_links) });
  const max = el("input", { type: "number", min: "1", value: String(a.max_orders_per_2s) });
  const caa = el("input", { type: "number", min: "10", max: "120", value: String(a.cancel_all_after_s) });
  const floor = el("input", { value: String(a.free_margin_floor) });
  const enabled = el("input", { type: "checkbox", checked: a.enabled, disabled: action === "add" });
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  modal(action === "add" ? "Add exchange account" : "Edit exchange account: " + a.name,
    el("div", null,
      el("p", { class: "muted", text: "First store the OKX API key in AWS Secrets Manager (trade permission only, withdrawals disabled, restricted to the server IP addresses), then enter the secret name here. New accounts are created disabled. Saved changes take effect after a restart." }),
      field("Account name", name), field("AWS secret name", vault),
      el("div", { class: "row" }, field("Order links", links), field("Max orders / 2 s", max), field("Cancel All After (s)", caa)),
      field("Free-margin floor (USD, 0 = none)", floor),
      action === "edit" ? el("label", { class: "inline" }, enabled, " Enabled (requires a successful connection test)") : null,
      field("Reason", reason)),
    (close) => [
      el("button", { text: "Test connection", onclick: () => testAccount(vault.value.trim()) }),
      el("button", { class: "primary", text: "Save", onclick: async () => {
        try {
          await api("POST", "/api/exchanges/changes", { action, reason: reason.value, base_version: version, account: {
            name: name.value.trim(), vault_ref: vault.value.trim(), order_links: parseInt(links.value, 10), max_orders_per_2s: parseInt(max.value, 10),
            cancel_all_after_s: parseInt(caa.value, 10), enabled: enabled.checked, free_margin_floor: floor.value.trim() || "0" } });
          close(); toast("Saved. Changes take effect after a restart (Monitor > Restart)."); showTab("exchanges");
        } catch (x) { toast(x.message, true); }
      } })]);
}

function accountSwitch(a, off) {
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  modal((off ? "Disable exchange account: " : "Enable exchange account: ") + a.name,
    el("div", null, el("p", { text: off ? "New orders on this OKX account will be rejected and its working orders cancelled, effective immediately." : "Orders on this account will be accepted again." }),
      off ? field("Reason", reason) : null),
    (close) => [el("button", { class: off ? "danger" : "primary", text: off ? "Disable" : "Enable", onclick: async () => {
      try { await api("POST", "/api/kill", { scope: "account", value: a.name, on: off, reason: reason.value }); close(); toast(a.name + (off ? " disabled." : " enabled.")); showTab("exchanges"); }
      catch (x) { toast(x.message, true); }
    } })]);
}

// ---------- symbols ----------

const SYM = { q: "", type: "", quote: "", trading: false, state: "", page: 0, size: 100 };
const TYPE_WORD = { SPOT: "Spot", SWAP: "Perpetual swaps", FUTURES: "Dated futures" };

async function symbolsView(main) {
  let r;
  try { r = await api("GET", "/api/symbols"); } catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const admin = can("approve");
  const all = r.symbols;
  const typeOf = (x) => (x.okx ? x.okx.inst_type : "");
  const quoteOf = (x) => x.symbol.split("-")[1] || "";
  const unit = (x) => (x.okx && x.okx.ct_val_ccy) || x.symbol.split("-")[0];
  const on = all.filter((x) => x.limits.trading).length;
  const q = el("input", { class: "grow", type: "search", placeholder: "Search, e.g. BTC, XAU, ETH-USDT-SWAP", value: SYM.q });
  const only = el("input", { type: "checkbox", checked: SYM.trading });
  const liveOnly = el("input", { type: "checkbox", checked: SYM.state === "live" });
  const size = el("select", null, [[100, "100 a page"], [500, "500 a page"], [0, "All on one page"]]
    .map(([v, t]) => el("option", { value: v, text: t, selected: v === SYM.size })));
  const typeBar = el("div", { class: "subtabs", role: "tablist" });
  const quoteBar = el("div", { class: "chips" });
  const body = el("div");
  const count = (f) => all.filter(f).length;
  const pass = (x, skip) => (!SYM.q || x.symbol.includes(SYM.q)) && (skip === "type" || !SYM.type || typeOf(x) === SYM.type) &&
    (skip === "quote" || !SYM.quote || quoteOf(x) === SYM.quote) && (!SYM.trading || x.limits.trading) && (!SYM.state || (x.okx && x.okx.state === SYM.state));
  const draw = () => {
    SYM.q = q.value.trim().toUpperCase(); SYM.trading = only.checked; SYM.state = liveOnly.checked ? "live" : ""; SYM.size = Number(size.value);
    // Type tabs, with counts under the other filters.
    typeBar.replaceChildren(...[["", "All"], ["SPOT", "Spot"], ["SWAP", "Perpetual swaps"], ["FUTURES", "Dated futures"]].map(([v, t]) =>
      el("button", { role: "tab", class: SYM.type === v ? "on" : "", onclick: () => { SYM.type = v; SYM.quote = ""; SYM.page = 0; draw(); } },
        t + " ", el("span", { class: "muted", text: count((x) => pass(x, "type") && (!v || typeOf(x) === v)).toLocaleString() }))));
    // Quote / settle currency chips, most markets first.
    const quotes = {};
    all.forEach((x) => { if (pass(x, "quote")) quotes[quoteOf(x)] = (quotes[quoteOf(x)] || 0) + 1; });
    const qs = Object.entries(quotes).sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]));
    if (SYM.quote && !quotes[SYM.quote]) SYM.quote = "";
    quoteBar.replaceChildren(el("span", { class: "muted", text: SYM.type === "SPOT" || !SYM.type ? "Quoted in: " : "Settled in: " }),
      el("button", { class: "chip" + (SYM.quote ? "" : " on"), text: "All", onclick: () => { SYM.quote = ""; SYM.page = 0; draw(); } }),
      ...qs.map(([c, n]) => el("button", { class: "chip" + (SYM.quote === c ? " on" : ""), onclick: () => { SYM.quote = c; SYM.page = 0; draw(); } },
        c + " ", el("span", { class: "muted", text: String(n) }))));
    const rows = all.filter((x) => pass(x));
    const per = SYM.size || rows.length || 1;
    const pages = Math.max(1, Math.ceil(rows.length / per));
    if (SYM.page >= pages) SYM.page = pages - 1;
    const from = SYM.page * per, shown = rows.slice(from, from + per);
    const nav = (top) => pages > 1 ? el("span", { class: "row" },
      el("button", { class: "small", text: "‹ Previous", disabled: SYM.page === 0, onclick: () => { SYM.page--; draw(); if (!top) window.scrollTo(0, 0); } }),
      el("span", { class: "muted", text: "page " + (SYM.page + 1) + " of " + pages }),
      el("button", { class: "small", text: "Next ›", disabled: SYM.page >= pages - 1, onclick: () => { SYM.page++; draw(); if (!top) window.scrollTo(0, 0); } })) : null;
    body.replaceChildren(
      el("div", { class: "row spread" },
        el("p", { class: "muted", text: rows.length.toLocaleString() + " of " + all.length.toLocaleString() + " markets" + (rows.length ? " (showing " + (from + 1).toLocaleString() + "–" + (from + shown.length).toLocaleString() + ")" : "") }), nav(true)),
      table([
        { label: "FIX symbol", get: (x) => el("b", { class: "mono", text: x.symbol }) },
        { label: "Type", get: (x) => ({ SPOT: "Spot", SWAP: "Perp", FUTURES: "Future" }[typeOf(x)] || "—") },
        { label: "Quote", get: (x) => quoteOf(x) },
        { label: "Quantity in", get: (x) => unit(x) + (x.okx && x.okx.ct_val ? " (1 contract = " + x.okx.ct_val + ")" : "") },
        { label: "Min order", num: true, get: (x) => (x.okx ? x.okx.min_base : "—") },
        { label: "Step", num: true, get: (x) => (x.okx ? x.okx.step_base : "—") },
        { label: "Price tick", num: true, get: (x) => (x.okx ? x.okx.tick_sz : "—") },
        { label: "OKX", get: (x) => (!x.okx ? "—" : x.okx.state === "live" ? pill("ok", "live") : pill("bad", x.okx.state)) },
        { label: "Trading", get: (x) => (x.limits.trading ? pill("ok", "on") : pill("dim", "off")) },
        { label: "Max order", num: true, get: (x) => (x.limits.trading ? x.limits.max_order_qty : "") },
        { label: "Max position", num: true, get: (x) => (x.limits.trading ? x.limits.max_net_position : "") },
        { label: "", get: (x) => admin ? el("button", { class: "small", text: x.limits.trading ? "Change…" : "Turn trading on…", onclick: () => tradingModal(x, r) }) : null },
      ], shown, { empty: "No market matches." }),
      pages > 1 ? el("div", { class: "row end" }, nav(false)) : null);
  };
  q.addEventListener("input", () => { SYM.page = 0; draw(); });
  [only, liveOnly, size].forEach((c) => c.addEventListener("change", () => { SYM.page = 0; draw(); }));
  draw();
  main.append(el("div", { class: "grid" },
    r.live_test.enabled ? el("div", { class: "banner warn panel wide row spread" },
      el("span", null, "Live test: every order is capped at ", el("b", { text: r.live_test.max_order_notional + " USDT" }),
        " of value, on top of each market's limits. Orders above it are rejected."),
      admin ? el("button", { class: "small", text: "Change cap…", onclick: () => liveTestModal(r) }) : null) : null,
    panel("OKX markets over FIX", el("div", null,
      el("p", { class: "muted" }, "Every OKX market is offered to FXCubic under its OKX name. In FXCubic's ONEZERO provider, map each instrument 1:1 to the name in the first column. Prices flow for every market FXCubic asks for. Orders are accepted only where trading is on: ",
        el("b", { text: on + (on === 1 ? " market" : " markets") }), " now."),
      typeBar, quoteBar,
      el("div", { class: "row" }, q, el("label", { class: "inline" }, only, " Trading on only"), el("label", { class: "inline" }, liveOnly, " Live at OKX only"), size,
        el("button", { class: "small", text: "Download CSV", onclick: () => { window.location.href = "/api/symbols.csv"; } })),
      body), { wide: true }),
    panel("Notes", el("ul", { class: "steps" },
      el("li", { text: "Quantities are in coins or ounces, never OKX contracts. FXCubic sets contract size 1." }),
      el("li", { text: "Dated futures carry their expiry date in the name (BTC-USDT-250627): FXCubic remaps when one expires. Perpetual swaps never change name." }),
      el("li", { text: "Trading on, off and the limits apply at once. The list of markets is refreshed from OKX every hour." }),
      r.live_test.enabled ? el("li", { text: "Live test: every order is also capped at " + r.live_test.max_order_notional + " USDT of value (Change cap… above)." }) : null))));
}

// liveTestModal changes the live-test per-order value cap; applied at once.
function liveTestModal(r) {
  const cap = el("input", { class: "num", value: r.live_test.max_order_notional, placeholder: "USDT" });
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  modal("Live-test order cap",
    el("div", null,
      el("p", { class: "muted", text: "The largest value one order may have while Nexus is in live-test mode, in USDT (quantity × price). It applies to every market, on top of each market's own limits, and takes effect at once." }),
      field("Max order value (USDT)", cap),
      field("Reason", reason)),
    (close) => [el("button", { class: "primary", text: "Save", onclick: async () => {
      try {
        const out = await api("POST", "/api/symbols/live-test", { max_order_notional: cap.value.trim() || "0", reason: reason.value, base_version: r.version });
        close(); toast(out.result || "Live-test cap saved."); showTab("symbols");
      } catch (e) { toast(e.message, true); }
    } })]);
}

function tradingModal(x, r) {
  const l = x.limits;
  const unit = (x.okx && x.okx.ct_val_ccy) || x.symbol.split("-")[0];
  const tr = el("input", { type: "checkbox", checked: true });
  const qty = el("input", { class: "num", value: l.trading ? l.max_order_qty : "", placeholder: unit });
  const pos = el("input", { class: "num", value: l.trading ? l.max_net_position : "", placeholder: unit });
  const collar = el("input", { class: "num", value: l.trading && l.price_collar_pct !== "0" ? l.price_collar_pct : "0.5" });
  const value = el("input", { class: "num", value: l.trading && l.max_order_notional !== "0" ? l.max_order_notional : "", placeholder: "optional" });
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  modal((l.trading ? "Trading settings: " : "Enable trading: ") + x.symbol,
    el("div", null,
      el("label", { class: "inline" }, tr, " Accept orders on " + x.symbol),
      el("div", { class: "row" }, field("Max order (" + unit + ")", qty), field("Max net position (" + unit + ")", pos)),
      el("div", { class: "row" }, field("Price collar (% from OKX mid, marketable prices)", collar), field("Max order value (" + (x.symbol.split("-")[1] || "quote") + ")", value)),
      x.okx ? el("p", { class: "muted", text: "OKX minimum order size: " + x.okx.min_base + " " + unit + ", in increments of " + x.okx.step_base + "." }) : null,
      field("Reason", reason)),
    (close) => [el("button", { class: "primary", text: "Save", onclick: async () => {
      const limits = { trading: tr.checked, max_order_qty: qty.value.trim() || "0", max_net_position: pos.value.trim() || "0",
        price_collar_pct: collar.value.trim() || "0", max_order_notional: value.value.trim() || "0" };
      try {
        const out = await api("POST", "/api/symbols/trading", { symbol: x.symbol, limits, reason: reason.value, base_version: r.version });
        close(); toast(out.result || "Trading settings saved."); showTab("symbols");
      } catch (e) { toast(e.message, true); }
    } })]);
}

// ---------- orders ----------

const ORDERS = { day: "", to: "", symbol: "", status: "" };
const STATUS_PILL = { filled: "ok", rejected: "bad", working: "warn", "part filled": "warn" };

async function ordersView(main) {
  const from = el("input", { type: "date", value: ORDERS.day || today() });
  const to = el("input", { type: "date", value: ORDERS.to || ORDERS.day || today() });
  const sym = el("input", { type: "search", placeholder: "Symbol, e.g. BTC", value: ORDERS.symbol });
  const st = el("select", null, [["", "All states"], ["filled", "Filled"], ["part filled", "Part filled"], ["cancelled", "Cancelled"], ["rejected", "Rejected"], ["working", "Working"], ["replaced", "Replaced"]]
    .map(([v, t]) => el("option", { value: v, text: t, selected: v === ORDERS.status })));
  const qs = () => "day=" + from.value + "&to=" + to.value + (sym.value.trim() ? "&symbol=" + encodeURIComponent(sym.value.trim()) : "") + (st.value ? "&status=" + encodeURIComponent(st.value) : "");
  const box = el("div", { class: "grid" });
  const load = async () => {
    ORDERS.day = from.value; ORDERS.to = to.value; ORDERS.symbol = sym.value.trim(); ORDERS.status = st.value;
    let r;
    try { r = await api("GET", "/api/orders?" + qs()); } catch (x) { box.replaceChildren(el("p", { class: "banner bad", text: x.message })); return; }
    const s = r.summary;
    const by = Object.entries(s.by_status || {}).sort((a, b) => b[1] - a[1]);
    box.replaceChildren(
      panel("Summary", el("div", null,
        el("dl", { class: "kv" }, el("dt", { text: "Orders" }), el("dd", { text: s.orders.toLocaleString() }),
          ...by.flatMap(([k, n]) => [el("dt", { text: k[0].toUpperCase() + k.slice(1) }), el("dd", { text: n.toLocaleString() })])),
        el("p", { class: "muted", text: (r.source === "database" ? "Every order, from the Nexus database." : "Orders this node saw since it started (no database is connected).") + " Select an order to see its full message log." }))),
      panel("Why orders did not fill", (s.reasons || []).length ? table([
        { label: "Reason", get: (x) => x.text.replace(/#(\.#)?/g, "…") },
        { label: "Orders", num: true, get: (x) => x.count },
      ], s.reasons) : el("p", { class: "muted", text: "Every order in this period filled." }), { w2: true }),
      slippagePanel(s.slippage || {}),
      panel("Orders" + (r.total_rows > r.rows.length ? " (newest " + r.rows.length.toLocaleString() + " of " + r.total_rows.toLocaleString() + "; the CSV has all)" : ""), table([
        { label: "Received (UTC)", get: (o) => el("span", { class: "nowrap", text: shortTime(o.first) }) },
        { label: "ClOrdID", get: (o) => el("span", { class: "mono nowrap", text: o.cl_ord_id }) },
        { label: "Client", get: (o) => el("span", { class: "nowrap", text: o.client || "—" }) },
        { label: "Symbol", get: (o) => el("span", { class: "mono nowrap", text: o.symbol }) },
        { label: "Side", get: (o) => o.side },
        { label: "Order type", get: (o) => el("span", { class: "nowrap", text: o.type }) },
        { label: "Qty", num: true, get: (o) => o.qty },
        { label: "Price", num: true, get: (o) => o.price || "—" },
        { label: "State", get: (o) => pill(STATUS_PILL[o.status] || "dim", o.status) },
        { label: "Filled", num: true, get: (o) => o.filled },
        { label: "Avg price", num: true, get: (o) => (o.avg_px && o.avg_px !== "0" ? o.avg_px : "—") },
        { label: "Fee", num: true, title: "What OKX charged for this order's fills (a rebate shows with +).",
          get: (o) => (o.fee ? el("span", { class: "nowrap", text: o.fee.split(", ").map((x) => { const [v, c] = x.split(" "); return feeText(v) + " " + c; }).join(", ") }) : "—") },
        { label: "Maker / taker", get: (o) => (o.liquidity === "maker" ? pill("ok", "maker") : o.liquidity === "taker" ? pill("dim", "taker") : o.liquidity === "mixed" ? pill("dim", "mixed") : "—") },
        { label: "Slippage", num: true, title: "OKX average fill price against the order's price: + better for the client, − worse.",
          get: (o) => (o.slip_bps ? slipCell(o.slip_bps, o.slip_amount, o.slip_ccy) : "—") },
        { label: "Reason", get: (o) => (o.status === "filled" ? "" : el("span", { class: "muted", text: o.text })) },
      ], r.rows, { click: (o) => orderLogModal(o.cl_ord_id), empty: "No orders in this period." }), { wide: true }));
  };
  main.append(el("div", { class: "row filters" },
    field("From", from), field("To", to), field("Symbol", sym), field("State", st),
    el("button", { class: "primary", text: "Show", onclick: load }),
    el("button", { text: "Download CSV", onclick: () => { window.location.href = "/api/orders.csv?" + qs(); } })), box);
  load();
}

// orderLogModal shows every message of one order in the plain log format
// counterparties use ([time] IN/OUT raw FIX), ready to copy and send.
// IN = received by Nexus, OUT = sent by Nexus. OKX requests and answers for
// the order follow the FIX lines' times.
async function orderLogModal(clOrdID) {
  const pre = el("pre", { class: "logtext", text: "Loading…" });
  let text = "";
  modal("Order log: " + clOrdID, el("div", null,
    el("p", { class: "muted", text: "Every message for this order, in time order (UTC). IN = received by Nexus, OUT = sent by Nexus. Passwords are masked." }),
    pre),
  (close) => [
    el("button", { text: "Open in Message Log", onclick: () => { close(); traceInLog([clOrdID]); } }),
    el("button", { class: "primary", text: "Copy log", onclick: async () => {
      toast(text && (await copyText(text)) ? "Order log copied." : "Copy failed. Select and copy manually.", !text);
    } }),
  ], { wide: true, closeText: "Close" });
  try {
    const ids = await relatedIDs([clOrdID]);
    const r = await api("GET", "/api/messages?" + new URLSearchParams({ before: "9007199254740991", limit: "2000", q: ids.join(",") }));
    const es = (r.entries || []).slice().sort((a, b) => a.seq - b.seq);
    if (!es.length) {
      pre.textContent = "No messages found. The Message Log keeps the most recent messages since Nexus last started; older orders are in the Orders and Fills history only.";
      return;
    }
    const lines = es.map((e) => {
      const t = "[" + e.time.slice(11, 23) + "]";
      const dir = e.dir === "in" ? "IN" : "OUT";
      if (e.source === "FIX") return [t, dir, ...e.text.split("\x01").filter(Boolean)].join("\t");
      return [t, dir, "OKX " + e.channel + " " + e.kind, e.text].join("\t");
    });
    text = "Nexus order log: " + clOrdID + "\n" + lines.join("\n");
    pre.textContent = text;
  } catch (x) { pre.textContent = x.message; }
}

// slipCell shows an order's slippage: basis points, then the amount.
function slipCell(bps, amt, ccy) {
  const b = Number(bps);
  const cls = b > 0 ? "pos" : b < 0 ? "neg" : "";
  const sign = (v) => (Number(v) > 0 ? "+" : "");
  return el("span", { class: cls + " nowrap", title: sign(amt) + amt + " " + ccy },
    sign(bps) + b.toFixed(2) + " bps · " + sign(amt) + Number(amt).toFixed(4) + " " + ccy);
}

// slippagePanel summarizes slippage over the selected period.
function slippagePanel(sl) {
  if (!sl.measured) {
    return panel("Slippage", el("p", { class: "muted", text: "No filled orders with an order price in this period." }));
  }
  const fmt = (v) => (v === undefined || v === "" ? "—" : (Number(v) > 0 ? "+" : "") + Number(v).toFixed(2) + " bps");
  return panel("Slippage", el("div", null,
    el("div", { class: "stats" },
      stat("Filled orders measured", String(sl.measured)),
      stat("Better / same / worse", sl.better + " / " + sl.same + " / " + sl.worse),
      stat("Average", fmt(sl.avg_bps), Number(sl.avg_bps) < 0 ? "warn" : "", "weighted by order value"),
      stat("Worst order", fmt(sl.worst_bps), Number(sl.worst_bps) < 0 ? "warn" : ""),
      stat("Net amount", (sl.net || []).map((n) => (Number(n.amount) > 0 ? "+" : "") + Number(n.amount).toFixed(4) + " " + n.ccy).join("\n") || "0", "small")),
    el("p", { class: "muted small", text: "OKX's average fill price compared with each order's own price: for an MT5 market order, the price the trader saw; for a limit order, its limit. + means the client got a better price, − a worse one. Fees are not included (see the Fills tab)." })), { wide: true });
}

// ---------- fills ----------

// "12-29 16:42:38.123" (UTC): the date picker shows the year.
const shortTime = (t) => (t ? t.slice(5, 10) + " " + t.slice(11, 23) : "—");
const today = () => new Date().toISOString().slice(0, 10);
const FILLS = { day: "", to: "", symbol: "", liquidity: "" };

async function fillsView(main) {
  const from = el("input", { type: "date", value: FILLS.day || today() });
  const to = el("input", { type: "date", value: FILLS.to || FILLS.day || today() });
  const sym = el("input", { type: "search", placeholder: "Symbol, e.g. BTC", value: FILLS.symbol });
  const liq = el("select", null, [["", "Maker and taker"], ["maker", "Maker only"], ["taker", "Taker only"]]
    .map(([v, t]) => el("option", { value: v, text: t, selected: v === FILLS.liquidity })));
  const qs = () => "day=" + from.value + "&to=" + to.value + (sym.value.trim() ? "&symbol=" + encodeURIComponent(sym.value.trim()) : "") + (liq.value ? "&liquidity=" + liq.value : "");
  const box = el("div", { class: "grid" });
  const load = async () => {
    FILLS.day = from.value; FILLS.to = to.value; FILLS.symbol = sym.value.trim(); FILLS.liquidity = liq.value;
    let r;
    try { r = await api("GET", "/api/fills?" + qs()); } catch (x) { box.replaceChildren(el("p", { class: "banner bad", text: x.message })); return; }
    const s = r.summary;
    const fees = Object.entries(s.fees || {});
    box.replaceChildren(
      panel("Summary", el("div", null,
        el("dl", { class: "kv" },
          el("dt", { text: "Fills" }), el("dd", { text: s.fills.toLocaleString() }),
          el("dt", { text: "Maker / taker" }), el("dd", { text: s.maker + " / " + s.taker + (s.unknown ? " (" + s.unknown + " not stated by OKX)" : "") }),
          el("dt", { text: "Fees paid to OKX" }), el("dd", { text: fees.length ? fees.map(([c, v]) => feeText(v) + " " + c).join(", ") : "none" })),
        el("p", { class: "muted", text: r.source === "database" ? "Every fill, from the Nexus database." : "Fills this node saw since it started (no database is connected)." }))),
      panel("By symbol", table([
        { label: "Symbol", get: (x) => el("b", { class: "mono", text: x.symbol }) },
        { label: "Fills", num: true, get: (x) => x.fills },
        { label: "Bought", num: true, get: (x) => x.bought },
        { label: "Avg buy", num: true, get: (x) => x.buy_avg || "—" },
        { label: "Sold", num: true, get: (x) => x.sold },
        { label: "Avg sell", num: true, get: (x) => x.sell_avg || "—" },
      ], s.symbols || [], { empty: "No fills." }), { w2: true }),
      panel("Fills" + (r.total_rows > r.rows.length ? " (newest " + r.rows.length.toLocaleString() + " of " + r.total_rows.toLocaleString() + "; the CSV has all)" : ""), table([
        { label: "Time (UTC)", get: (f) => el("span", { class: "nowrap", text: shortTime(f.time) }) },
        { label: "Symbol", get: (f) => el("span", { class: "mono nowrap", text: f.symbol }) },
        { label: "Side", get: (f) => f.side },
        { label: "Order type", get: (f) => el("span", { class: "nowrap", text: f.ord_type || "—" }) },
        { label: "Qty", num: true, get: (f) => f.qty },
        { label: "Price", num: true, get: (f) => f.px },
        { label: "Maker / taker", get: (f) => (f.liquidity === "maker" ? pill("ok", "maker") : f.liquidity === "taker" ? pill("dim", "taker") : "—") },
        { label: "Fee", num: true, title: "What OKX charged for this fill (a rebate shows with +).", get: (f) => (f.fee_ccy ? feeText(f.fee) + " " + f.fee_ccy : "—") },
        { label: "ClOrdID", get: (f) => el("span", { class: "mono", text: f.cl_ord_id || "—" }) },
        { label: "Client", get: (f) => f.client || "—" },
        { label: "OKX trade", get: (f) => el("span", { class: "mono muted", text: f.trade_id }) },
      ], r.rows, { click: (f) => f.cl_ord_id && traceInLog([f.cl_ord_id]), rowClass: (f) => (f.unexplained ? "reject" : ""), empty: "No fills in this period." }), { wide: true }));
  };
  const csv = el("button", { text: "Download CSV", onclick: () => { window.location.href = "/api/fills.csv?" + qs(); } });
  main.append(el("div", { class: "row filters" },
    field("From", from), field("To", to), field("Symbol", sym), field("Maker / taker", liq),
    el("button", { class: "primary", text: "Show", onclick: load }), csv), box);
  load();
}

// ---------- counterparties ----------

const ROLE_NAME = { quote: "Price", trade: "Trade", dropcopy: "Drop copy" };

// counterpartyOf groups a counterparty's sessions (same rule as the server):
// the TargetCompID without a trailing _Q, _T, _D or _DC.
function counterpartyOf(t) {
  const m = /^(.+?)[_-](DC|Q|T|D)$/i.exec(t);
  return m ? m[1] : t;
}

async function counterpartiesView(main) {
  let r;
  try { r = await api("GET", "/api/counterparties"); } catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const status = (s) => {
    if (!s.listening) return pill("dim", "not listening");
    if (s.logged_on) return pill("ok", "logged on");
    return s.logon_rejects > 0 ? pill("bad", s.logon_rejects + " refused logons") : pill("warn", "waiting");
  };
  const pick = {};
  const rows = r.sessions.map((s) => {
    pick[s.target_comp_id] = el("input", { type: "checkbox", "aria-label": "New password for " + s.target_comp_id });
    return s;
  });
  const editable = can("counterparties") && r.can_set_passwords;
  const reason = el("input", { placeholder: "Reason (recorded in the audit log)" });
  const request = () => {
    const sessions = Object.entries(pick).filter(([, c]) => c.checked).map(([t]) => t);
    if (!sessions.length) { toast("Select the sessions to generate passwords for.", true); return; }
    if (!reason.value.trim()) { toast("Enter a reason for the change.", true); reason.focus(); return; }
    modal("Generate passwords: " + sessions.join(", "),
      el("p", { text: "The current passwords stop working at the counterparty's next logon. Sessions that are logged on remain connected. The new passwords are shown once, on the next screen." }),
      (close) => [el("button", { class: "primary", text: "Generate passwords", onclick: async () => {
        try {
          const r = await api("POST", "/api/counterparties/passwords", { sessions, reason: reason.value });
          close();
          showTab("counterparties");
          showPasswords(r.passwords);
        } catch (x) { close(); toast(x.message, true); }
      } })]);
  };
  main.append(el("div", { class: "grid" },
    panel("Connection details", el("div", null,
      el("p", { class: "muted", text: "Enter these in the counterparty's LP settings (in FXCubic: the ONEZERO provider). SenderCompID and TargetCompID are from the counterparty's side." }),
      table([
        editable ? { label: "Generate", get: (s) => pick[s.target_comp_id] } : null,
        { label: "Counterparty", get: (s) => counterpartyOf(s.target_comp_id) },
        { label: "Session", get: (s) => el("b", { text: ROLE_NAME[s.role] || s.role }) },
        { label: "Host", get: () => el("span", { class: "mono", text: location.hostname }) },
        { label: "Port", num: true, get: (s) => s.port },
        { label: "Their SenderCompID", get: (s) => el("span", { class: "mono", text: s.target_comp_id }) },
        { label: "Their TargetCompID", get: (s) => el("span", { class: "mono", text: s.sender_comp_id }) },
        { label: "FIX", get: (s) => s.fix_version },
        { label: "Status", get: status },
      ].filter(Boolean), rows),
      el("p", { class: "muted" }, "Enable SSL: ", el("b", { text: r.ssl ? "Yes" : "No" }),
        r.ssl ? " (SSL Validate Certificates: No, unless your certificate is from a public authority)." : ". FIX traffic is not encrypted; access is restricted by the server firewall to the counterparty's IP addresses."),
      el("p", { class: "muted" }, "Logon timeout: 10 s. Instruments map 1:1 to the OKX market names listed on ", el("a", { href: "#", text: "Symbols", onclick: (e) => { e.preventDefault(); showTab("symbols"); } }), ".")),
      { wide: true, actions: el("span", { class: "row" },
        [...new Set(rows.map((s) => counterpartyOf(s.target_comp_id)))].sort().map((cp) =>
          el("button", { class: "small", text: "PDF: " + cp, title: "Download the connection details for " + cp + " only: host, ports, CompIDs, session settings and markets open for trading. Passwords are never included.",
            onclick: () => { window.location.href = "/api/counterparties/details.pdf?counterparty=" + encodeURIComponent(cp); } })),
        editable ? reason : null, editable ? el("button", { class: "small primary", text: "Generate passwords", onclick: request }) : null) }),
    panel("Passwords", el("div", null,
      el("p", { class: "muted", text: r.can_set_passwords
        ? "Nexus generates each password. It is shown once, to the administrator who generates it, to be given to the counterparty by phone. It is then stored only in " + r.vault + ". Every change is recorded in the audit log."
        : "Passwords cannot be changed from this console. Please contact technical support." }),
      el("p", { class: "muted", text: "A new password applies from the counterparty's next logon. Sessions that are logged on remain connected." }))),
    r.pending.length ? panel("Pending password requests (Approvals)", table([{ label: "#", get: (c) => c.id }, { label: "Sessions", get: (c) => c.target.replace("new password: ", "") }, { label: "By", get: (c) => c.requested_by }],
      r.pending, { click: () => showTab("changes") })) : null));
}

// copyText puts text on the clipboard (Clipboard API, else the older
// select-and-copy way) and says whether it worked.
async function copyText(text) {
  try { await navigator.clipboard.writeText(text); return true; } catch (_) { /* fall back */ }
  const t = el("textarea", { readonly: true, class: "offscreen" });
  t.value = text;
  document.body.append(t);
  t.select();
  let ok = false;
  try { ok = document.execCommand("copy"); } catch (_) { ok = false; }
  t.remove();
  return ok;
}

function showPasswords(pws) {
  const copyBtn = (p) => el("button", { class: "small", text: "Copy", onclick: async (e) => {
    const b = e.target;
    b.textContent = (await copyText(p)) ? "Copied" : "Copy failed. Select and copy manually";
    setTimeout(() => { b.textContent = "Copy"; }, 3000);
  } });
  const list = el("table", { class: "pwlist" }, el("tbody", null, Object.entries(pws).sort().map(([t, p]) =>
    el("tr", null, el("td", { class: "mono", text: t }), el("td", null, el("span", { class: "key", text: p.match(/.{1,4}/g).join(" ") })), el("td", null, copyBtn(p))))));
  modal("New passwords (shown once)", el("div", null,
    el("p", { class: "banner warn", text: "Give these to the counterparty by phone now, or copy each one into your password manager. They will not be shown again. Do not send them by email or chat, and do not take screenshots." }),
    list,
    el("p", { class: "muted", text: "Spaces are added for readability only. Copy copies the password without spaces. Clear your clipboard after pasting." })), () => []);
}

// ---------- approvals ----------

async function changesView(main) {
  let all, risk;
  try { [all, risk] = await Promise.all([api("GET", "/api/changes"), api("GET", "/api/risk")]); }
  catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const pending = all.filter((c) => c.status === "pending");
  const details = (c) => {
    if (c.kind === "risk") {
      const d = diffRisk(risk.limits, c.payload);
      if (!d.length) return el("span", { class: "muted", text: "no difference from the current limits" });
      return el("ul", { class: "diff" }, d.slice(0, 40).map((x) => el("li", null, x.what + ": ", el("span", { class: "old", text: n(x.old) }), " → ", el("span", { class: "new", text: n(x.new) }))));
    }
    if (c.kind === "password") {
      return el("span", null, "New password for ", el("span", { class: "mono", text: (c.payload.sessions || []).join(", ") }), ", generated by Nexus on approval");
    }
    const a = c.payload.account || {};
    return el("span", { class: "mono", text: c.payload.action + " " + a.name + ": vault " + a.vault_ref + ", " + a.order_links + " links, " + a.max_orders_per_2s + "/2 s, CAA " + a.cancel_all_after_s + " s, floor " + a.free_margin_floor + ", enabled " + a.enabled });
  };
  const decide = (c, ok) => {
    const note = el("input", { placeholder: "Note (optional)" });
    const self = c.requested_by === S.me.user.username;
    modal((ok ? "Approve" : "Reject") + " change #" + c.id, el("div", null,
      details(c), self && ok ? el("p", { class: "banner warn", text: "You requested this change. The approval will be recorded as a self-approval." }) : null,
      field("Note", note)),
      (close) => [el("button", { class: ok ? "primary" : "danger", text: ok ? "Approve and apply" : "Reject", onclick: async () => {
        try { const r = await api("POST", "/api/changes/" + c.id + "/" + (ok ? "approve" : "reject"), { note: note.value }); close(); toast(ok ? "Change approved and applied: " + r.result : "Change rejected."); showTab("changes"); if (r.passwords) showPasswords(r.passwords); }
        catch (x) { close(); toast(x.message, true); showTab("changes"); }
      } })]);
  };
  main.append(el("div", { class: "grid" },
    panel("Waiting for approval", table([
      { label: "#", get: (c) => c.id },
      { label: "What", get: (c) => c.kind + " · " + c.target },
      { label: "Requested", get: (c) => c.requested_by + ", " + ago(c.requested_at) },
      { label: "Reason", get: (c) => c.reason },
      { label: "Changes", get: details },
      { label: "", get: (c) => can("approve") ? el("span", { class: "row" },
        el("button", { class: "small primary", text: "Approve", onclick: () => decide(c, true) }),
        el("button", { class: "small", text: "Reject", onclick: () => decide(c, false) })) : el("span", { class: "muted", text: "admin approves" }) },
    ], pending, { empty: "Nothing waiting." }), { wide: true }),
    panel("History", table([
      { label: "#", get: (c) => c.id },
      { label: "What", get: (c) => c.kind + " · " + c.target },
      { label: "Status", get: (c) => pill(c.status === "applied" ? "ok" : c.status === "pending" ? "info" : c.status === "failed" ? "bad" : "dim", c.status) },
      { label: "Requested", get: (c) => c.requested_by + " " + fmtTime(c.requested_at) },
      { label: "Decided", get: (c) => (c.decided_by ? c.decided_by + " " + fmtTime(c.decided_at) : "—") },
      { label: "Result / note", get: (c) => c.note },
    ], all.filter((c) => c.status !== "pending")), { wide: true })));
}

// ---------- audit ----------

function auditView(main) {
  const rows = [];
  const holder = el("div");
  const more = el("button", { text: "Older entries" });
  const load = async () => {
    const before = rows.length ? rows[rows.length - 1].id : 0;
    const r = await api("GET", "/api/audit?before=" + before);
    rows.push(...r);
    more.disabled = r.length < 200;
    holder.replaceChildren(table([
      { label: "Time (UTC)", get: (a) => fmtTime(a.at) },
      { label: "User", get: (a) => a.username + (a.role ? " (" + a.role + ")" : "") },
      { label: "Action", get: (a) => a.action },
      { label: "Target", get: (a) => a.target },
      { label: "Outcome", get: (a) => pill(a.outcome.startsWith("ok") ? "ok" : a.outcome === "denied" ? "warn" : "bad", a.outcome) },
      { label: "From", get: (a) => el("span", { class: "mono", text: a.ip }) },
      { label: "Node", get: (a) => a.node },
      { label: "Details", get: (a) => el("span", { class: "mono", text: a.details ? JSON.stringify(a.details).slice(0, 300) : "" }) },
    ], rows));
  };
  more.addEventListener("click", () => load().catch((x) => toast(x.message, true)));
  main.append(panel("Audit log", el("div", null, holder, more), { wide: true }));
  load().catch((x) => toast(x.message, true));
}

// ---------- users ----------

async function usersView(main) {
  let us;
  try { us = await api("GET", "/api/users"); } catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const showTemp = (who, pw) => modal("Temporary password: " + who, el("div", null,
    el("p", { class: "key", text: pw }),
    el("p", { class: "muted", text: "Share this password with the user through a secure channel. It will not be shown again. At first sign-in, the user sets a new password and an authenticator app." })),
    () => []);
  const roleSel = (u) => {
    const s = el("select", null, ["viewer", "dealer", "risk", "admin"].map((r) => el("option", { value: r, text: r.charAt(0).toUpperCase() + r.slice(1) })));
    s.value = u.role;
    s.addEventListener("change", async () => {
      try { await api("POST", "/api/users/" + u.id, { role: s.value }); toast("Role of " + u.username + " changed to " + s.value + "."); }
      catch (x) { s.value = u.role; toast(x.message, true); }
    });
    return s;
  };
  const act = (u) => el("span", { class: "row" },
    el("button", { class: "small", text: u.disabled ? "Enable" : "Disable", onclick: async () => {
      try { await api("POST", "/api/users/" + u.id, { disabled: !u.disabled }); showTab("settings"); } catch (x) { toast(x.message, true); } } }),
    el("button", { class: "small", text: "Reset password", onclick: async () => {
      try { const r = await api("POST", "/api/users/" + u.id + "/reset-password", {}); showTemp(u.username, r.temporary_password); } catch (x) { toast(x.message, true); } } }),
    el("button", { class: "small", text: "Reset authenticator", onclick: async () => {
      try { await api("POST", "/api/users/" + u.id + "/reset-2fa", {}); toast("Authenticator reset. " + u.username + " will set up a new one at the next sign-in."); showTab("settings"); } catch (x) { toast(x.message, true); } } }));
  const name = el("input", { placeholder: "Username, e.g. a.sharma" });
  const role = el("select", null, ["viewer", "dealer", "risk", "admin"].map((r) => el("option", { value: r, text: r.charAt(0).toUpperCase() + r.slice(1) })));
  main.append(el("div", { class: "grid" },
    panel("Users", table([
      { label: "User", get: (u) => el("b", { text: u.username }) },
      { label: "Role", get: roleSel },
      { label: "Status", get: (u) => u.disabled ? pill("dim", "disabled") : u.locked_until && new Date(u.locked_until) > new Date() ? pill("bad", "locked") : u.must_change || !u.authenticator_set ? pill("warn", "setup pending") : pill("ok", "active") },
      { label: "Authenticator", get: (u) => (u.authenticator_set ? "set" : "not set") },
      { label: "Last sign-in", get: (u) => fmtTime(u.last_login) },
      { label: "Created", get: (u) => u.created_by + ", " + fmtTime(u.created_at) },
      { label: "", get: act },
    ], us), { wide: true }),
    panel("Add a user", el("div", null,
      el("div", { class: "row" }, field("Username", name), field("Role", role),
        el("button", { class: "primary", text: "Add user", onclick: async () => {
          try { const r = await api("POST", "/api/users", { username: name.value, role: role.value }); showTemp(r.user.username, r.temporary_password); name.value = ""; }
          catch (x) { toast(x.message, true); } } })),
      el("p", { class: "muted", text: "Viewer: read-only access. Dealer: viewer, plus symbol, client and account kill switches and cancel all. Risk: dealer, plus the global kill switch and the audit log. Admin: full access, including limits, symbols, exchange accounts, FIX passwords, users and switch-over." })))));
}

// ---------- start ----------

(async () => {
  try { S.env = (await (await fetch("/api/info", { credentials: "same-origin" })).json()).env; } catch (_) { /* band says unknown */ }
  try {
    const me = await api("GET", "/api/me");
    setMe(me);
  } catch (_) { loginView(); }
})();
