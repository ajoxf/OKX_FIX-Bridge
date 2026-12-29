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
    loginView("Your session ended. Log in again.");
    throw new Error("logged out");
  }
  if (!r.ok) throw new Error((data && data.error) || r.statusText);
  return data;
}

function toast(msg, bad) {
  let box = $("#toasts");
  if (!box) { box = el("div", { id: "toasts", class: "toasts", "aria-live": "polite" }); document.body.append(box); }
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
  const head = el("tr", null, cols.map((c) => el("th", { class: c.num ? "num" : "", text: c.label, title: c.title || null })));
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
  return el("div", { class: "scroll" }, el("table", null, el("thead", null, head), el("tbody", null, body)));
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

function modal(title, body, actions) {
  const back = el("div", { class: "modal-back" });
  const close = () => back.remove();
  const box = el("div", { class: "modal", role: "dialog", "aria-modal": "true" },
    el("h3", { text: title }), el("div", { class: "mbody" }, body),
    el("div", { class: "actions" }, (() => { const a = actions(close); return [el("button", { text: a.length ? "Cancel" : "Close", onclick: close }), ...a]; })()));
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
    el("p", { class: "sub", text: "Step 2 of 2. Every login needs a code from an authenticator app (Google Authenticator, Microsoft Authenticator, 1Password…)." }),
    el("ol", { class: "steps" },
      el("li", null, "In the app, choose ", el("b", { text: "Add account" }), " → ", el("b", { text: "Enter a setup key" }), "."),
      el("li", { text: "Name the account Nexus and type this key:" })),
    el("p", { class: "key", text: grouped }),
    el("p", null, "On this phone? ", el("a", { href: b.uri, text: "Open in the authenticator app" })),
    el("ol", { class: "steps", start: "3" }, el("li", { text: "Type the 6-digit code the app shows:" })),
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
  { id: "monitor", label: "Monitor", perm: "view", view: monitorView, desc: "Live state of this node: sessions, OKX links, prices, orders. Refreshes every 2 seconds." },
  { id: "messages", label: "Message Log", perm: "view", view: messagesView, desc: "Every order message between the counterparties, Nexus and OKX." },
  { id: "risk", label: "Risk & Limits", perm: "view", view: riskView, desc: "Kill switches and pre-trade limits. An admin's limit changes apply at once." },
  { id: "exchanges", label: "Exchanges", perm: "view", view: exchangesView, desc: "OKX accounts, their connection and their status." },
  { id: "symbols", label: "Symbols", perm: "view", view: symbolsView, desc: "Which OKX market each Nexus symbol uses. FXCubic maps its instruments to these Nexus symbols." },
  { id: "counterparties", label: "FIX Connections", perm: "view", view: counterpartiesView, desc: "The FIX details FXCubic (or another platform) types in to connect to Nexus, and the session passwords." },
  // Approvals tab shown only while a change from before is still waiting.
  { id: "changes", label: "Approvals", perm: "view", view: changesView, desc: "Changes requested before changes were applied at once.", hidden: () => !S.pending },
  { id: "audit", label: "Audit Log", perm: "audit", view: auditView, desc: "Every sign-in and action, newest first." },
  { id: "users", label: "Users", perm: "users", view: usersView, desc: "Who can use the console, and with which role." },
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
    const [ha, pend, nd] = await Promise.all([api("GET", "/api/ha"), api("GET", "/api/changes?status=pending"), api("GET", "/api/node")]);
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
      el("p", { class: "muted", text: "The error, word for word (for the developers):" }),
      el("pre", { class: "errtext", text: nd.problem })), { wide: true }),
    panel("What to do", el("div", null,
      el("ol", { class: "steps" },
        el("li", { text: "Fix what is described above. For an OKX key: change it in AWS Secrets Manager (the Exchanges page shows the secret's exact name)." }),
        el("li", null, "On ", el("b", { text: "Exchanges" }), ", press ", el("b", { text: "Test" }), " until every line is ticked."),
        el("li", null, "Press ", el("b", { text: "Retry now" }), ". Nexus also retries by itself every 5 minutes.")),
      el("p", { class: "muted", text: "Nothing trades and no FIX port is open until Nexus starts properly. Your sign-in and settings are kept." })),
      { wide: true, actions: el("span", { class: "row" }, el("button", { class: "small", text: "Exchanges", onclick: () => showTab("exchanges") }), retry) }),
  ];
}

function restartModal(retry) {
  const reason = el("input", { placeholder: "why (recorded in the audit log)", value: retry ? "retry after fixing the start-up problem" : "" });
  modal(retry ? "Retry starting Nexus?" : "Restart Nexus?",
    el("div", null,
      el("p", { text: retry ? "Nexus starts again with the current settings and keys. This page reconnects by itself in about a minute."
        : "Nexus stops cleanly and starts again; FXCubic and the price feeds reconnect by themselves. Not possible while orders are working." }),
      field("Reason", reason)),
    (close) => [el("button", { class: "primary", text: retry ? "Retry now" : "Restart", onclick: async () => {
      try {
        await api("POST", "/api/node/restart", { reason: reason.value });
        close();
        waitForRestart();
      } catch (x) { toast(x.message, true); }
    } })]);
}

// After a restart the console is down for a moment: wait, then reload.
function waitForRestart() {
  const back = el("div", { class: "modal-back" }, el("div", { class: "modal" }, el("h3", { text: "Restarting…" }),
    el("div", { class: "mbody" }, el("p", { class: "muted", text: "Waiting for Nexus to come back. This page reloads by itself." }))));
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
const ORDSTATUS = { "0": "New", "1": "Partially filled", "2": "Filled", "4": "Canceled", "5": "Replaced", "6": "Pending cancel", "8": "Rejected", "A": "Pending new", "C": "Expired", "E": "Pending replace" };

function monitorView(main) {
  const box = el("div", { class: "grid" });
  main.append(box);
  if (S.node && S.node.setup) { box.append(...setupPanels(S.node)); return; }
  every(2000, async () => {
    let m, msgs;
    try {
      [m, msgs] = await Promise.all([api("GET", "/api/monitor"), api("GET", "/api/messages?before=9007199254740991&limit=400&source=FIX")]);
    } catch (x) { if (x.message !== "logged out") box.replaceChildren(el("p", { class: "banner bad", text: x.message })); return; }
    box.replaceChildren(...monitorPanels(m, msgs.entries || []));
  });
}

function monitorPanels(m, msgs) {
  const out = [];
  const ha = m.ha;
  const kills = m.kill_switches || [];
  if (kills.length) out.push(el("div", { class: "banner bad panel wide", text: "Kill switch on: " + kills.map(killName).join(", ") }));
  if (ha.role !== "active") out.push(el("div", { class: "banner warn panel wide", text: "This node is the " + ha.role + ". Orders and kill switches are handled by the active node; open its console to act." }));

  out.push(panel("Node", el("dl", { class: "kv" },
    el("dt", { text: "Role" }), el("dd", null, ha.role === "active" ? pill("ok", "Active") : pill("warn", "Standby")),
    el("dt", { text: "Since" }), el("dd", { text: fmtTime(ha.since) }),
    el("dt", { text: "Failover mode" }), el("dd", { text: ha.mode }),
    el("dt", { text: "FIX logons" }), el("dd", null, ha.accepting_logons ? pill("ok", "accepted") : pill("warn", "refused")),
    el("dt", { text: "OKX clock offset" }), el("dd", { text: m.clock.offset_ms + " ms (synced " + ago(m.clock.last_sync) + ")" })),
    { actions: el("span", { class: "row" },
      can("ha") && S.node && S.node.can_restart ? el("button", { class: "small", text: "Restart…", onclick: () => restartModal(false) }) : null,
      can("ha") && ha.role === "active" ? el("button", { class: "small", text: "Switch over…", onclick: demoteModal }) : null) }));

  out.push(panel("FIX sessions", table([
    { label: "Role", get: (s) => s.role },
    { label: "Counterparty", get: (s) => sessLabel(s.session_id) },
    { label: "Status", get: (s) => (s.logged_on ? pill("ok", "logged on") : pill("bad", "down")) },
    { label: "Since", get: (s) => ago(s.last_change) },
    { label: "Bad logons", num: true, get: (s) => s.logon_rejects },
  ], (m.sessions || []).sort((a, b) => a.role.localeCompare(b.role))), { w2: true }));

  const feeds = Object.entries(m.feeds || {});
  const links = Object.entries(m.order_links || {});
  out.push(panel("OKX connections", el("div", null,
    table([{ label: "Price feed", get: (f) => f[0] }, { label: "Status", get: (f) => (f[1] ? pill("ok", "up") : pill("bad", "down")) }], feeds),
    table([{ label: "Account", get: (l) => l[0] }, { label: "Order links up", num: true, get: (l) => l[1][0] + " / " + l[1][1] },
      { label: "", get: (l) => (l[1][0] > 0 ? pill("ok", "ok") : pill("bad", "no link")) }], links))));

  out.push(panel("Prices from OKX", table([
    { label: "Symbol", get: (q) => q.symbol },
    { label: "OKX", get: (q) => el("span", { class: "mono muted", text: q.inst_id }) },
    { label: "Bid", num: true, cls: "bid", get: (q) => q.bid },
    { label: "Ask", num: true, cls: "ask", get: (q) => q.ask },
    { label: "State", get: (q) => (q.state === "live" ? pill("ok", "live") : q.state === "stale" ? pill("bad", "stale: pulled") : pill("dim", "waiting")) },
    { label: "OKX → Nexus", num: true, title: "OKX's book time to Nexus receiving it (network). Last update, then the average.", get: (q) => msPair(q.okx_to_nexus_ms, q.okx_to_nexus_avg_ms) },
    { label: "Nexus → FIX", num: true, title: "Nexus receiving the price to sending it to the counterparty. Includes the wait of up to " + (m.throttle_ms || 100) + " ms that groups fast updates.", get: (q) => msPair(q.nexus_to_fix_ms, q.nexus_to_fix_avg_ms) },
    { label: "Updates / s", num: true, get: (q) => (q.updates_per_sec ? q.updates_per_sec.toFixed(1) : "0") },
    { label: "Last sent", get: (q) => (q.last_sent && !q.last_sent.startsWith("0001") ? fmtClock(q.last_sent) : "—") },
    { label: "Subs", num: true, get: (q) => q.subscribers },
  ], m.quotes || [], { empty: "No symbol is subscribed by a counterparty." }), { wide: true }));

  out.push(panel("Kill switches", killPanel(kills), { actions: killActions() }));

  const st = m.orders || {};
  out.push(panel("Orders today (this node)", el("dl", { class: "kv" },
    ...[["Received", st.Received], ["Sent to OKX", st.Sent], ["Filled", st.Filled], ["Canceled", st.Canceled],
      ["Rejected", st.Rejected], ["Working now", st.Open], ["Rate-limited", st.RateLimited], ["Unexplained OKX fills", st.Unexplained],
      ["Journal errors", st.JournalErrors]].flatMap(([k, v]) => [el("dt", { text: k }), el("dd", { text: n(v) })]))));

  const tm = m.order_timings || [];
  out.push(panel("Order speed (latest " + tm.length + " orders, ms)", el("div", null,
    tm.length ? el("dl", { class: "kv" }, ...[["FIX → OKX (inside Nexus)", "to_okx_ms"], ["OKX answer", "ack_ms"], ["Order to final report", "total_ms"]]
      .flatMap(([k, f]) => { const v = tm.map((t) => t[f]).filter((x) => x > 0); return [el("dt", { text: k }), el("dd", { text: v.length ? "avg " + fmtMs(v.reduce((a, b) => a + b, 0) / v.length) + " · max " + fmtMs(Math.max(...v)) : "—" })]; })) : null,
    table([
      { label: "Time (UTC)", get: (t) => fmtClock(t.at) },
      { label: "ClOrdID", get: (t) => el("span", { class: "mono", text: t.cl_ord_id }) },
      { label: "Symbol", get: (t) => t.symbol },
      { label: "Side", get: (t) => t.side },
      { label: "Status", get: (t) => t.status },
      { label: "FIX → OKX", num: true, title: "FIX order received to the order written to OKX: time inside Nexus.", get: (t) => fmtMs(t.to_okx_ms) },
      { label: "OKX answer", num: true, title: "Order written to OKX to OKX's first answer: network and OKX.", get: (t) => fmtMs(t.ack_ms) },
      { label: "Total", num: true, title: "FIX order received to its final state (filled, cancelled or rejected).", get: (t) => fmtMs(t.total_ms) },
    ], tm.slice(0, 20), { click: (t) => traceInLog([t.cl_ord_id]), empty: "No orders sent to OKX since this node started." })), { wide: true }));

  out.push(panel("Working orders", table([
    { label: "ClOrdID", get: (o) => el("span", { class: "mono", text: o.ClOrdID }) },
    { label: "Symbol", get: (o) => o.Symbol },
    { label: "Side", get: (o) => SIDE[o.Side] || o.Side },
    { label: "Qty", num: true, get: (o) => o.Qty },
    { label: "Filled", num: true, get: (o) => o.CumQty },
    { label: "Price", num: true, get: (o) => o.Price },
    { label: "Status", get: (o) => ORDSTATUS[o.Status] || o.Status },
    { label: "Pending", get: (o) => o.Pending },
    { label: "Sent", get: (o) => ago(o.Sent) },
  ], m.open_orders || [], { click: (o) => traceInLog([o.ClOrdID, o.OKXClOrdID]), empty: "No working orders." }), { wide: true }));

  const pos = (m.positions && m.positions.by_account) || [];
  out.push(panel("Positions (base units)", table([
    { label: "Account", get: (p) => p.Account },
    { label: "Symbol", get: (p) => p.Symbol },
    { label: "Position", num: true, get: (p) => p.Position },
    { label: "Working buy", num: true, get: (p) => p.WorkingBuy },
    { label: "Working sell", num: true, get: (p) => p.WorkingSell },
    { label: "As of", get: (p) => ago(p.AsOf) },
  ], pos), { w2: true }));

  const dc = new Set((m.sessions || []).filter((s) => s.role === "dropcopy").map((s) => s.session_id));
  const execs = msgs.filter((e) => e.kind === "8" && !dc.has(e.channel)).slice(-15).reverse();
  out.push(panel("Latest execution reports", table([
    { label: "Time (UTC)", get: (e) => fmtClock(e.time) },
    { label: "To", get: (e) => sessLabel(e.channel) },
    { label: "Report", get: (e) => summarize(e).text },
  ], execs, { click: (e) => traceInLog([fixTag(e.text, "11")]), rowClass: (e) => (summarize(e).bad ? "reject" : ""), empty: "No execution reports in the Message Log yet." }), { wide: true }));
  return out;
}

const fmtMs = (v) => (!v ? "—" : v < 1 ? v.toFixed(2) : v < 100 ? v.toFixed(1) : Math.round(v).toLocaleString());
const msPair = (last, avg) => (last || avg ? fmtMs(last) + " / " + fmtMs(avg) : "—");

const killName = (k) => (k.Scope === "global" ? "GLOBAL" : k.Scope + " " + k.Value);

function killPanel(kills) {
  if (!kills.length) return el("p", { class: "muted", text: "All kill switches are off." });
  return table([
    { label: "Scope", get: (k) => pill("bad", killName(k)) },
    { label: "Reason", get: (k) => k.Reason },
    { label: "By", get: (k) => k.By },
    { label: "Since", get: (k) => fmtTime(k.At) },
    { label: "", get: (k) => canKillOff(k) ? el("button", { class: "small", text: "Turn off", onclick: (e) => { e.stopPropagation(); killOff(k); } }) : null },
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
    b.push(el("button", { class: "small", text: "Kill switch…", onclick: killModal }));
    b.push(el("button", { class: "small danger", text: "Cancel all orders…", onclick: cancelAllModal }));
  }
  return b.length ? el("span", { class: "row" }, b) : null;
}

function killModal() {
  const scope = el("select", null, ["symbol", "client", "account"].concat(can("kill.global") ? ["global"] : []).map((s) => el("option", { value: s, text: s })));
  const value = el("input", { placeholder: "e.g. XAUUSD.pp, a client id, or OKX-UAT" });
  const reason = el("input", { placeholder: "why (recorded in the audit log)" });
  scope.addEventListener("change", () => { value.disabled = scope.value === "global"; });
  modal("Turn a kill switch on",
    el("div", null,
      el("p", { class: "muted", text: "Blocks new orders in this scope and cancels its working orders at OKX." }),
      field("Scope", scope), field("Symbol / client / account", value), field("Reason", reason)),
    (close) => [el("button", { class: "danger", text: "Turn on", onclick: async () => {
      try {
        const r = await api("POST", "/api/kill", { scope: scope.value, value: value.value.trim(), on: true, reason: reason.value });
        close(); toast("Kill switch on; " + r.cancels_sent + " cancels sent." + (r.warning ? " " + r.warning : ""), !!r.warning);
      } catch (x) { toast(x.message, true); }
    } })]);
}

async function killOff(k) {
  modal("Turn off kill switch " + killName(k) + "?", el("p", { text: "New orders in this scope will be accepted again." }),
    (close) => [el("button", { class: "primary", text: "Turn off", onclick: async () => {
      try { await api("POST", "/api/kill", { scope: k.Scope, value: k.Value, on: false, reason: "" }); close(); toast("Kill switch off."); }
      catch (x) { toast(x.message, true); }
    } })]);
}

function cancelAllModal() {
  const reason = el("input", { placeholder: "why (recorded in the audit log)" });
  modal("Cancel every working order at OKX?",
    el("div", null, el("p", { text: "Cancels all working orders on every account. New orders are still accepted; use a kill switch to stop them." }), field("Reason", reason)),
    (close) => [el("button", { class: "danger", text: "Cancel all", onclick: async () => {
      try { const r = await api("POST", "/api/cancel-all", { reason: reason.value }); close(); toast(r.cancels_sent + " cancels sent."); }
      catch (x) { toast(x.message, true); }
    } })]);
}

function demoteModal() {
  const force = el("input", { type: "checkbox" });
  modal("Switch trading to the standby node?",
    el("div", null,
      el("p", { text: "This node steps down; the standby takes over within seconds and FXCubic / oneZero reconnect to it." }),
      el("label", { class: "inline" }, force, " Switch even with working orders (OKX's Cancel All After cancels them if the standby cannot)")),
    (close) => [el("button", { class: "danger", text: "Switch over", onclick: async () => {
      try { await api("POST", "/api/ha/demote", { force: force.checked }); close(); toast("This node is stepping down."); }
      catch (x) { toast(x.message, true); }
    } })]);
}

// ---------- message log ----------

const FIXTYPE = { A: "Logon", 5: "Logout", 3: "Reject", j: "Business reject", 2: "Resend request", 4: "Sequence reset",
  D: "New order", F: "Cancel request", G: "Replace request", H: "Status request", 8: "Execution report", 9: "Cancel reject",
  V: "Market data request", Y: "Market data reject" };
const EXECTYPE = { 0: "NEW", 4: "CANCELED", 5: "REPLACED", 6: "PENDING CANCEL", 8: "REJECTED", C: "EXPIRED", E: "PENDING REPLACE", F: "FILL", I: "STATUS", A: "PENDING NEW" };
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
    if (!terms.length) { toast("Type a ClOrdID first.", true); return; }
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

  const reason = el("input", { class: "grow", placeholder: "Reason for the change (required; recorded)" });
  const submit = async () => {
    const changes = diffRisk(cur, L);
    if (!changes.length) { toast("Nothing changed.", true); return; }
    if (!reason.value.trim()) { toast("Type a reason first.", true); reason.focus(); return; }
    modal("Save " + changes.length + " limit change" + (changes.length > 1 ? "s" : "") + "?",
      el("ul", null, changes.map((c) => el("li", { text: c.what + ": " + (c.old ?? "—") + " → " + (c.new ?? "—") }))),
      (close) => [el("button", { class: "primary", text: "Save and apply", onclick: async () => {
        try {
          await api("POST", "/api/risk/changes", { limits: L, reason: reason.value, base_version: r.version });
          close(); toast("Saved. The new limits apply now."); showTab("risk");
        } catch (x) { close(); toast(x.message, true); }
      } })]);
  };
  main.append(el("div", { class: "grid" },
    panel("Default client limits (0 = no limit)", el("div", { class: "scroll" }, el("table", null,
      el("thead", null, el("tr", null, el("th", { class: "num", text: "Max order notional" }), el("th", { class: "num", text: "Notional / minute" }), el("th", { class: "num", text: "Orders / second" }))),
      el("tbody", null, el("tr", null, ...limitCols(L.defaults).map((x) => el("td", null, x))))))),
    panel("Client limits (tag 115, or the 583 account on FXCubic)", clientTable(L.clients, "Client")),
    panel("Group limits (583 group on FXCubic)", clientTable(L.groups, "Group")),
    panel("Instrument limits", el("div", { class: "scroll" }, el("table", null,
      el("thead", null, el("tr", null, ["Symbol", "Trading", "Price collar %", "Max order qty", "Max net position", "Max order notional"].map((h, i) => el("th", { class: i > 1 ? "num" : "", text: h })))),
      el("tbody", null, instRows))), { wide: true }),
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
      { label: "Secret in the vault", get: (a) => el("span", { class: "mono", text: a.vault_name || a.vault_ref }) },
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
  const close = modal("Testing " + ref + "…", el("p", { class: "muted", text: "Connecting to OKX with the key in this vault entry." }), () => []);
  try {
    const r = await api("POST", "/api/exchanges/test", { vault_ref: ref });
    close();
    modal((r.ok ? "All checks passed: " : "Checks failed: ") + ref, el("ul", { class: "checks" }, r.checks.map((c) =>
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
  const reason = el("input", { placeholder: "why (required; recorded)" });
  modal(action === "add" ? "Add exchange account" : "Edit " + a.name,
    el("div", null,
      el("p", { class: "muted", text: "Store the OKX key first in AWS Secrets Manager (trade only, withdraw off, bound to the servers' IPs), then name that vault entry here. New accounts start disabled; saved changes take effect after a restart." }),
      field("Account name", name), field("Vault entry name", vault),
      el("div", { class: "row" }, field("Order links", links), field("Max orders / 2 s", max), field("Cancel All After (s)", caa)),
      field("Free-margin floor (USD, 0 = none)", floor),
      action === "edit" ? el("label", { class: "inline" }, enabled, " Enabled (needs a passing connection test)") : null,
      field("Reason", reason)),
    (close) => [
      el("button", { text: "Test connection", onclick: () => testAccount(vault.value.trim()) }),
      el("button", { class: "primary", text: "Save", onclick: async () => {
        try {
          await api("POST", "/api/exchanges/changes", { action, reason: reason.value, base_version: version, account: {
            name: name.value.trim(), vault_ref: vault.value.trim(), order_links: parseInt(links.value, 10), max_orders_per_2s: parseInt(max.value, 10),
            cancel_all_after_s: parseInt(caa.value, 10), enabled: enabled.checked, free_margin_floor: floor.value.trim() || "0" } });
          close(); toast("Saved. It takes effect when Nexus restarts (Restart on Monitor)."); showTab("exchanges");
        } catch (x) { toast(x.message, true); }
      } })]);
}

function accountSwitch(a, off) {
  const reason = el("input", { placeholder: "why (recorded)" });
  modal((off ? "Disable " : "Enable ") + a.name + "?",
    el("div", null, el("p", { text: off ? "Blocks new orders on this OKX account and cancels its working orders. Takes effect now." : "Orders on this account are accepted again." }),
      off ? field("Reason", reason) : null),
    (close) => [el("button", { class: off ? "danger" : "primary", text: off ? "Disable" : "Enable", onclick: async () => {
      try { await api("POST", "/api/kill", { scope: "account", value: a.name, on: off, reason: reason.value }); close(); toast(a.name + (off ? " disabled." : " enabled.")); showTab("exchanges"); }
      catch (x) { toast(x.message, true); }
    } })]);
}

// ---------- symbols ----------

async function symbolsView(main) {
  let r;
  try { r = await api("GET", "/api/symbols"); } catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const admin = can("approve");
  const unit = (c, o) => {
    const base = o && o.ct_val_ccy ? o.ct_val_ccy : (c.inst_id.split("-")[0] || "");
    return "1 = " + c.lot_multiplier + " " + base;
  };
  const acts = (x) => admin ? el("span", { class: "row" },
    el("button", { class: "small", text: "Edit", onclick: () => symbolModal("edit", x.config, r) }),
    el("button", { class: "small", text: "Remove", onclick: () => removeSymbol(x.config.hub_symbol, r) })) : null;
  main.append(el("div", { class: "grid" },
    panel("Symbol map", el("div", null,
      el("p", { class: "muted" }, "Give FXCubic the ", el("b", { text: "Nexus symbol" }), " for each instrument, exactly as written. In FXCubic's ONEZERO provider they map their instrument to it. Quantities are in the unit shown (coins or ounces), never OKX contracts."),
      table([
        { label: "Nexus symbol", get: (x) => el("b", { class: "mono", text: x.config.hub_symbol }) },
        { label: "OKX market", get: (x) => el("span", { class: "mono", text: x.config.inst_id }) },
        { label: "Type", get: (x) => x.config.inst_type + (x.config.inst_type === "SPOT" ? "" : " · " + x.config.td_mode) },
        { label: "FIX quantity", get: (x) => unit(x.config, x.okx) },
        { label: "Min order", num: true, get: (x) => (x.okx ? x.okx.min_base : "—") },
        { label: "Step", num: true, get: (x) => (x.okx ? x.okx.step_base : "—") },
        { label: "Price tick", num: true, get: (x) => (x.okx ? x.okx.tick_sz : "—") },
        { label: "Prices", get: (x) => (x.config.market_data ? pill("ok", "on") : pill("dim", "off")) },
        { label: "Trading", get: (x) => (x.config.trading ? pill("ok", "on") : pill("dim", "off")) },
        { label: "Account", get: (x) => x.config.account },
        { label: "OKX state", get: (x) => (!x.okx ? "—" : x.okx.state === "live" ? pill("ok", "live") : pill("bad", x.okx.state)) },
        { label: "", get: acts },
      ], r.symbols, { empty: "No symbols yet." })),
      { wide: true, actions: admin ? el("button", { class: "small primary", text: "Add symbol", onclick: () => symbolModal("add", null, r) }) : null }),
    panel("Saved, waiting for a restart", r.waiting_restart.length ? table([
      { label: "Nexus symbol", get: (w) => el("span", { class: "mono", text: w.symbol }) },
      { label: "Change", get: (w) => (w.removed ? "remove" : w.config.inst_id + " · " + unit(w.config) + (w.config.market_data ? " · prices on" : " · prices off")) },
    ], r.waiting_restart) : el("p", { class: "muted", text: "Nothing waiting." }),
      { actions: r.waiting_restart.length && can("ha") ? el("button", { class: "small", text: "Restart on Monitor", onclick: () => showTab("monitor") }) : null }),
    panel("How it works", el("ul", { class: "steps" },
      el("li", { text: "Trading on/off and limits (max order, max position, price collar) are set on Risk & Limits and apply at once." }),
      el("li", { text: "Adding, changing or removing a symbol is saved here and takes effect when Nexus restarts. A new symbol starts with trading off." }),
      r.live_test.enabled ? el("li", { text: "Live test: every order is capped at " + r.live_test.max_order_notional + " USD of value." }) : null))));
}

function symbolModal(action, c, r) {
  c = c || { hub_symbol: "", inst_id: "", account: r.accounts[0] || "", lot_multiplier: "1", market_data: true, td_mode: "cross" };
  const sym = el("input", { value: c.hub_symbol, placeholder: "e.g. ETHUSD", disabled: action === "edit" });
  const inst = el("input", { value: c.inst_id, placeholder: "e.g. ETH-USDT or ETH-USDT-SWAP" });
  const acct = el("select", null, r.accounts.map((a) => el("option", { value: a, text: a, selected: a === c.account })));
  const mult = el("input", { value: String(c.lot_multiplier || "1") });
  const prices = el("input", { type: "checkbox", checked: c.market_data });
  const margin = el("select", null, ["cross", "isolated"].map((m) => el("option", { value: m, text: m, selected: m === c.td_mode })));
  const maxQty = el("input", { placeholder: "in coins / ounces" });
  const maxPos = el("input", { placeholder: "in coins / ounces" });
  const reason = el("input", { placeholder: "why (required; recorded)" });
  const info = el("div", { class: "muted" });
  const check = async () => {
    info.replaceChildren(el("span", { text: "Asking OKX…" }));
    try {
      const o = await api("POST", "/api/symbols/lookup", { inst_id: inst.value });
      info.replaceChildren(o.problem ? el("p", { class: "banner bad", text: "Not usable: " + o.problem }) : el("ul", { class: "checks" },
        el("li", { class: o.state === "live" ? "ok" : "bad" }, el("span", { text: o.inst_id + " (" + o.inst_type + ")" }), el("span", { class: "detail", text: o.state })),
        el("li", { class: "ok" }, el("span", { text: "Smallest order" }), el("span", { class: "detail", text: o.min_base + (o.ct_val ? " (1 contract = " + o.ct_val + " " + o.ct_val_ccy + ")" : "") })),
        el("li", { class: "ok" }, el("span", { text: "Order step / price tick" }), el("span", { class: "detail", text: o.step_base + " / " + o.tick_sz }))));
    } catch (x) { info.replaceChildren(el("p", { class: "banner bad", text: x.message })); }
  };
  modal(action === "add" ? "Add symbol" : "Edit " + c.hub_symbol,
    el("div", null,
      field("Nexus symbol (what FXCubic maps to)", sym),
      el("div", { class: "row" }, field("OKX market", inst), el("button", { class: "small", text: "Check at OKX", onclick: check })),
      info,
      el("div", { class: "row" }, field("Account", acct), field("Margin (SWAP only)", margin)),
      field("1 FIX unit = how many coins / ounces (normally 1)", mult),
      el("label", { class: "inline" }, prices, " Send prices to FXCubic"),
      action === "add" ? el("div", { class: "row" }, field("Max order qty", maxQty), field("Max net position", maxPos)) : null,
      action === "add" ? el("p", { class: "muted", text: "Trading starts off. After the restart, turn it on in Risk & Limits." })
        : el("p", { class: "muted", text: "Changing the OKX market of a symbol with an open position leaves that position on the old market: close it first." }),
      field("Reason", reason)),
    (close) => [el("button", { class: "primary", text: "Save", onclick: async () => {
      const symbol = { hub_symbol: sym.value.trim(), inst_id: inst.value.trim(), account: acct.value, lot_multiplier: mult.value.trim() || "1",
        market_data: prices.checked, td_mode: margin.value };
      if (action === "add") { symbol.max_order_qty = maxQty.value.trim() || "0"; symbol.max_net_position = maxPos.value.trim() || "0"; }
      try {
        await api("POST", "/api/symbols/changes", { action, symbol, reason: reason.value, base_version: r.version });
        close(); toast("Saved. It takes effect when Nexus restarts (Restart on Monitor)."); showTab("symbols");
      } catch (x) { toast(x.message, true); }
    } })]);
}

function removeSymbol(name, r) {
  const reason = el("input", { placeholder: "why (required; recorded)" });
  modal("Remove " + name + "?", el("div", null,
    el("p", { text: "FXCubic will no longer get prices for " + name + " or be able to trade it, from the next restart. Close any open position first." }),
    field("Reason", reason)),
    (close) => [el("button", { class: "primary", text: "Remove", onclick: async () => {
      try {
        await api("POST", "/api/symbols/changes", { action: "remove", symbol: { hub_symbol: name }, reason: reason.value, base_version: r.version });
        close(); toast("Saved. " + name + " goes when Nexus restarts."); showTab("symbols");
      } catch (x) { toast(x.message, true); }
    } })]);
}

// ---------- counterparties ----------

const ROLE_NAME = { quote: "Price", trade: "Trade", dropcopy: "Drop copy" };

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
  const reason = el("input", { placeholder: "why (required; recorded)" });
  const request = () => {
    const sessions = Object.entries(pick).filter(([, c]) => c.checked).map(([t]) => t);
    if (!sessions.length) { toast("Tick the sessions that need a new password.", true); return; }
    if (!reason.value.trim()) { toast("Type a reason first.", true); reason.focus(); return; }
    modal("Make new passwords for " + sessions.join(", ") + "?",
      el("p", { text: "The old passwords stop working at the counterparty's next logon. Sessions logged on now stay connected. You will see the new passwords once, on the next screen." }),
      (close) => [el("button", { class: "primary", text: "Make new passwords", onclick: async () => {
        try {
          const r = await api("POST", "/api/counterparties/passwords", { sessions, reason: reason.value });
          close();
          showTab("counterparties");
          showPasswords(r.passwords);
        } catch (x) { close(); toast(x.message, true); }
      } })]);
  };
  main.append(el("div", { class: "grid" },
    panel("Details to give the counterparty", el("div", null,
      el("p", { class: "muted", text: "Type these into the counterparty's LP settings (in FXCubic: the ONEZERO provider). Sender and target are from their side." }),
      table([
        editable ? { label: "New password", get: (s) => pick[s.target_comp_id] } : null,
        { label: "Session", get: (s) => el("b", { text: ROLE_NAME[s.role] || s.role }) },
        { label: "Host", get: () => el("span", { class: "muted", text: "this server's public IP" }) },
        { label: "Port", num: true, get: (s) => s.port },
        { label: "Their Sender Comp ID", get: (s) => el("span", { class: "mono", text: s.target_comp_id }) },
        { label: "Their Target Comp ID", get: (s) => el("span", { class: "mono", text: s.sender_comp_id }) },
        { label: "FIX", get: (s) => s.fix_version },
        { label: "Status", get: status },
      ].filter(Boolean), rows),
      el("p", { class: "muted" }, "Enable SSL: ", el("b", { text: r.ssl ? "Yes" : "No" }),
        r.ssl ? " (SSL Validate Certificates: No, unless your certificate is from a public authority)." : ". Nexus does not encrypt FIX yet, so FXCubic must set Enable SSL to No; the server firewall allows only FXCubic's addresses."),
      el("p", { class: "muted" }, "Logon timeout 10 s. FXCubic maps its instruments to the Nexus symbols listed on ", el("a", { href: "#", text: "Symbols", onclick: (e) => { e.preventDefault(); showTab("symbols"); } }), ".")),
      { wide: true, actions: editable ? el("span", { class: "row" }, reason, el("button", { class: "small primary", text: "Make new passwords", onclick: request })) : null }),
    panel("Passwords", el("div", null,
      el("p", { class: "muted", text: r.can_set_passwords
        ? "Nexus makes each new password. It is shown once, to the admin who makes it, to read out to the counterparty by phone. Then it is kept only in " + r.vault + ". Recorded in the audit log."
        : "Passwords cannot be changed from this console; your technical person sets them." }),
      el("p", { class: "muted", text: "A new password is used from the counterparty's next logon. A session logged on now stays connected." }))),
    r.pending.length ? panel("Older password requests waiting in Approvals", table([{ label: "#", get: (c) => c.id }, { label: "Sessions", get: (c) => c.target.replace("new password: ", "") }, { label: "By", get: (c) => c.requested_by }],
      r.pending, { click: () => showTab("changes") })) : null));
}

function showPasswords(pws) {
  const list = el("table", { class: "pwlist" }, el("tbody", null, Object.entries(pws).sort().map(([t, p]) =>
    el("tr", null, el("td", { class: "mono", text: t }), el("td", null, el("span", { class: "key", text: p.match(/.{1,4}/g).join(" ") }))))));
  modal("New passwords: shown once", el("div", null,
    el("p", { class: "banner warn", text: "Read these to the counterparty by phone now. They are not shown again, here or anywhere else. Do not email or screenshot them." }),
    list,
    el("p", { class: "muted", text: "Spaces are for reading only; the password has none." })), () => []);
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
      return el("span", null, "New password for ", el("span", { class: "mono", text: (c.payload.sessions || []).join(", ") }), ", made by Nexus on approval");
    }
    const a = c.payload.account || {};
    return el("span", { class: "mono", text: c.payload.action + " " + a.name + ": vault " + a.vault_ref + ", " + a.order_links + " links, " + a.max_orders_per_2s + "/2 s, CAA " + a.cancel_all_after_s + " s, floor " + a.free_margin_floor + ", enabled " + a.enabled });
  };
  const decide = (c, ok) => {
    const note = el("input", { placeholder: "note (optional)" });
    const self = c.requested_by === S.me.user.username;
    modal((ok ? "Approve" : "Reject") + " change #" + c.id + "?", el("div", null,
      details(c), self && ok ? el("p", { class: "banner warn", text: "You requested this change yourself; the approval is recorded as a self-approval." }) : null,
      field("Note", note)),
      (close) => [el("button", { class: ok ? "primary" : "danger", text: ok ? "Approve and apply" : "Reject", onclick: async () => {
        try { const r = await api("POST", "/api/changes/" + c.id + "/" + (ok ? "approve" : "reject"), { note: note.value }); close(); toast(ok ? "Applied: " + r.result : "Rejected."); showTab("changes"); if (r.passwords) showPasswords(r.passwords); }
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
  main.append(panel("Audit log: every login and action, newest first", el("div", null, holder, more), { wide: true }));
  load().catch((x) => toast(x.message, true));
}

// ---------- users ----------

async function usersView(main) {
  let us;
  try { us = await api("GET", "/api/users"); } catch (x) { main.append(el("p", { class: "banner bad", text: x.message })); return; }
  const showTemp = (who, pw) => modal("One-time password for " + who, el("div", null,
    el("p", { class: "key", text: pw }),
    el("p", { class: "muted", text: "Give it to the user through a secure channel. It is shown only now. At first login they choose their own password and set up an authenticator app." })),
    () => []);
  const roleSel = (u) => {
    const s = el("select", null, ["viewer", "dealer", "risk", "admin"].map((r) => el("option", { value: r, text: r })));
    s.value = u.role;
    s.addEventListener("change", async () => {
      try { await api("POST", "/api/users/" + u.id, { role: s.value }); toast(u.username + " is now " + s.value + "."); }
      catch (x) { s.value = u.role; toast(x.message, true); }
    });
    return s;
  };
  const act = (u) => el("span", { class: "row" },
    el("button", { class: "small", text: u.disabled ? "Enable" : "Disable", onclick: async () => {
      try { await api("POST", "/api/users/" + u.id, { disabled: !u.disabled }); showTab("users"); } catch (x) { toast(x.message, true); } } }),
    el("button", { class: "small", text: "Reset password", onclick: async () => {
      try { const r = await api("POST", "/api/users/" + u.id + "/reset-password", {}); showTemp(u.username, r.temporary_password); } catch (x) { toast(x.message, true); } } }),
    el("button", { class: "small", text: "Reset authenticator", onclick: async () => {
      try { await api("POST", "/api/users/" + u.id + "/reset-2fa", {}); toast("They set up a new authenticator at next login."); showTab("users"); } catch (x) { toast(x.message, true); } } }));
  const name = el("input", { placeholder: "username, e.g. a.sharma" });
  const role = el("select", null, ["viewer", "dealer", "risk", "admin"].map((r) => el("option", { value: r, text: r })));
  main.append(el("div", { class: "grid" },
    panel("Users", table([
      { label: "User", get: (u) => el("b", { text: u.username }) },
      { label: "Role", get: roleSel },
      { label: "Status", get: (u) => u.disabled ? pill("dim", "disabled") : u.locked_until && new Date(u.locked_until) > new Date() ? pill("bad", "locked") : u.must_change || !u.authenticator_set ? pill("warn", "setup pending") : pill("ok", "active") },
      { label: "Authenticator", get: (u) => (u.authenticator_set ? "set" : "not set") },
      { label: "Last login", get: (u) => fmtTime(u.last_login) },
      { label: "Created", get: (u) => u.created_by + ", " + fmtTime(u.created_at) },
      { label: "", get: act },
    ], us), { wide: true }),
    panel("Add a user", el("div", null,
      el("div", { class: "row" }, field("Username", name), field("Role", role),
        el("button", { class: "primary", text: "Add", onclick: async () => {
          try { const r = await api("POST", "/api/users", { username: name.value, role: role.value }); showTemp(r.user.username, r.temporary_password); name.value = ""; }
          catch (x) { toast(x.message, true); } } })),
      el("p", { class: "muted", text: "viewer: sees everything · dealer: + kill switches for a symbol, client or account, cancel all · risk: + global kill switch, audit log · admin: + changes limits, symbols, exchange accounts, FIX passwords, users, switch-over." })))));
}

// ---------- start ----------

(async () => {
  try { S.env = (await (await fetch("/api/info", { credentials: "same-origin" })).json()).env; } catch (_) { /* band says unknown */ }
  try {
    const me = await api("GET", "/api/me");
    setMe(me);
  } catch (_) { loginView(); }
})();
