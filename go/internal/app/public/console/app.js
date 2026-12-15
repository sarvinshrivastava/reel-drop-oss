/* Reel Drop console (master token only): agent tokens + an overview of the
 * reels and insights dashboards. No framework; every value from the API is
 * rendered with textContent (never innerHTML). Shares the dashboards'
 * localStorage key, so one master sign-in opens all three. */

const TOKEN_KEY = "reel_drop_token";
const $ = (id) => document.getElementById(id);
let token = localStorage.getItem(TOKEN_KEY) || "";
let accounts = []; // [{slug, label}] from GET /api/agents
let accountsAvailable = true;
let editing = null; // label whose scopes row is open

// ---------- api ----------

class ApiError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

async function api(path, opts = {}) {
  const res = await fetch(path, {
    ...opts,
    headers: {
      Authorization: `Bearer ${token}`,
      ...(opts.body ? { "content-type": "application/json" } : {}),
      ...(opts.headers || {}),
    },
  });
  const body = await res.json().catch(() => ({}));
  if (!res.ok) {
    if (path === "/api/agents" && (res.status === 401 || res.status === 403)) {
      showGate(res.status === 403 ? "This console needs the master token." : "Token rejected.");
    }
    throw new ApiError(res.status, body.error || `HTTP ${res.status}`);
  }
  return body;
}

function agentPath(label) {
  return `/api/agents/${encodeURIComponent(label)}`;
}

// ---------- gate ----------

function showGate(message) {
  $("auth-gate").hidden = false;
  $("app").hidden = true;
  $("signout-btn").hidden = true;
  const err = $("token-error");
  err.hidden = !message;
  err.textContent = message || "";
}

/** A 401/403 already showed the gate (api); anything else is a network/server error. */
function gateUnlessRejected(err) {
  if (err.status !== 401 && err.status !== 403) showGate(`Could not reach the service: ${err.message}`);
}

function showApp() {
  $("auth-gate").hidden = true;
  $("app").hidden = false;
  $("signout-btn").hidden = false;
  refresh();
}

$("token-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  token = $("token-input").value.trim();
  try {
    await api("/api/agents");
    localStorage.setItem(TOKEN_KEY, token);
    showApp();
  } catch (err) {
    gateUnlessRejected(err);
  }
});

$("signout-btn").addEventListener("click", () => {
  localStorage.removeItem(TOKEN_KEY);
  token = "";
  showGate();
});

// ---------- helpers ----------

function el(tag, text, className) {
  const n = document.createElement(tag);
  if (text != null) n.textContent = text;
  if (className) n.className = className;
  return n;
}

function relTime(ts) {
  if (!ts) return "never";
  const s = Math.max(0, Math.round((Date.now() - ts) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

function stat(num, label) {
  const d = el("div", null, "stat");
  d.append(el("div", String(num ?? "–"), "stat-num"), el("div", label, "stat-label"));
  return d;
}

/** One checkbox per manifest account PLUS every already-stored slug the
 *  manifest no longer has (or all of them while accounts are unavailable):
 *  a scope is only ever dropped by unticking it, never by not being drawn. */
function scopeCheckboxes(container, selected) {
  container.replaceChildren();
  if (!accountsAvailable) {
    container.append(el("span", "accounts unavailable — you can only remove accounts right now", "muted"));
  }
  const known = new Set(accounts.map((a) => a.slug));
  const rows = [
    ...accounts.map((a) => ({ slug: a.slug, text: `${a.label} (${a.slug})` })),
    ...[...selected].filter((s) => !known.has(s)).map((s) => ({ slug: s, text: `${s} (not in the account list)` })),
  ];
  for (const r of rows) {
    const label = el("label");
    const box = document.createElement("input");
    box.type = "checkbox";
    box.value = r.slug;
    box.checked = selected.has(r.slug);
    label.append(box, document.createTextNode(r.text));
    container.append(label);
  }
  return () => [...container.querySelectorAll("input[type=checkbox]")].filter((b) => b.checked).map((b) => b.value);
}

let secretFor = null; // label whose freshly shown secret is in the box

function showSecret(title, secret, label) {
  $("secret-title").textContent = title;
  $("secret-value").textContent = secret;
  $("secret-box").hidden = false;
  secretFor = label;
}

// ---------- agent prompt ----------

/** Fetch the briefing for `label`; fill in `secret` when we have it (only
 *  right after create/rotate — the server never sees it again). */
async function showPrompt(label, secret) {
  try {
    const r = await api(`${agentPath(label)}/prompt`);
    const text = secret ? r.prompt.split(r.token_placeholder).join(secret) : r.prompt;
    $("prompt-title").textContent = `Agent prompt — ${label}`;
    $("prompt-note").textContent = secret
      ? "Includes the token. Paste it into the agent's instructions, then close this box."
      : `Replace ${r.token_placeholder} with the agent's token (it is only shown at create/rotate).`;
    $("prompt-text").value = text;
    $("prompt-copy").textContent = "Copy";
    $("prompt-box").hidden = false;
    $("prompt-text").scrollIntoView({ block: "nearest" });
  } catch (e) {
    alert(`Could not build the prompt: ${e.message}`);
  }
}

$("prompt-copy").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText($("prompt-text").value);
    $("prompt-copy").textContent = "Copied";
  } catch {
    $("prompt-text").select();
    $("prompt-copy").textContent = "Press Ctrl/Cmd+C";
  }
});
$("prompt-close").addEventListener("click", () => {
  $("prompt-box").hidden = true;
  $("prompt-text").value = "";
});
$("secret-prompt").addEventListener("click", () => {
  if (secretFor) showPrompt(secretFor, $("secret-value").textContent);
});

$("secret-copy").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText($("secret-value").textContent);
    $("secret-copy").textContent = "Copied";
  } catch {
    $("secret-copy").textContent = "Copy failed — select it";
  }
});
$("secret-dismiss").addEventListener("click", () => {
  $("secret-box").hidden = true;
  $("secret-value").textContent = "";
  secretFor = null;
  $("secret-copy").textContent = "Copy";
});

// ---------- overview (secondary) ----------

async function loadOverview() {
  const reels = $("reels-stats");
  try {
    const s = await api("/api/stats");
    reels.replaceChildren(
      stat(s.byStatus?.published ?? 0, "published"),
      stat(s.byStatus?.scheduled ?? 0, "scheduled"),
      stat(s.byStatus?.queued ?? 0, "queued"),
      stat(s.byStatus?.failed ?? 0, "failed"),
      stat(s.publishedLast24h, "published 24h"),
    );
  } catch (e) {
    reels.replaceChildren(el("span", `unavailable: ${e.message}`, "muted"));
  }
  const ins = $("insights-stats");
  try {
    const s = await api("/api/insights/stats");
    ins.replaceChildren(
      stat(s.accounts_total, "accounts"),
      stat(s.media_total, "media"),
      stat(s.sweeps_24h, "sweeps 24h"),
      stat(s.sweep_last_ok_ms ? relTime(s.sweep_last_ok_ms) : "never", "last good sweep"),
    );
  } catch (e) {
    ins.replaceChildren(el("span", e.status === 503 ? "insights off" : `unavailable: ${e.message}`, "muted"));
  }
  const store = $("storage-stats");
  try {
    const s = await api("/api/storage");
    const v = s.observed.videos;
    const d = s.observed.dbs;
    const dbBytes = (d.reel_drop?.file_bytes ?? 0) + (d.insights?.file_bytes ?? 0);
    store.replaceChildren(
      meter("Videos", v.bytes, v.budget, `${v.files} file${v.files === 1 ? "" : "s"}`),
      meter("Databases", dbBytes, d.budget, d.insights ? "" : "insights off"),
    );
    store.append(el("div", `App logs · ${fmtBytes(s.observed.app_logs?.bytes ?? 0)}`, "muted meter-note"));
    $("storage-shed").textContent = s.last_shed_at ? `shed ${relTime(s.last_shed_at)}` : "not shed yet";
  } catch (e) {
    store.replaceChildren(el("span", `unavailable: ${e.message}`, "muted"));
  }
}

/** Decimal units, matching the budgets (5.5 GB = 5,500,000,000 bytes). */
function fmtBytes(n) {
  if (n >= 1e9) return `${(n / 1e9).toFixed(2)} GB`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(1)} MB`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(0)} KB`;
  return `${n} B`;
}

function meter(label, used, budget, note) {
  const pct = budget > 0 ? used / budget : 0;
  const wrap = el("div");
  const head = el("div", null, "meter-head");
  head.append(
    el("span", note ? `${label} · ${note}` : label),
    el("span", `${fmtBytes(used)} / ${fmtBytes(budget)} (${Math.round(pct * 100)}%)`, "muted"),
  );
  let level = "";
  if (pct >= 1) level = "full";
  else if (pct >= 0.8) level = "high";
  const bar = el("progress", null, level ? `meter ${level}` : "meter");
  bar.max = budget;
  bar.value = Math.min(used, budget);
  bar.setAttribute("aria-label", `${label}: ${Math.round(pct * 100)}% of budget used`);
  wrap.append(head, bar);
  return wrap;
}

// ---------- agents (main) ----------

/** Scheduled reels by `label` on `slugs` (every page); null = couldn't count. */
async function scheduledOn(label, slugs) {
  if (slugs.length === 0) return 0;
  let n = 0;
  let cursor = null;
  try {
    do {
      const q = `uploader=${encodeURIComponent(label)}&limit=200${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`;
      const r = await api(`/api/reels/scheduled?${q}`);
      n += r.reels.filter((x) => slugs.includes(x.account)).length;
      cursor = r.next_cursor;
    } while (cursor);
    return n;
  } catch {
    return null;
  }
}

function renderAgents(list) {
  const body = $("agents-body");
  body.replaceChildren();
  for (const a of list) {
    const tr = document.createElement("tr");
    const scopes = el("td");
    if (a.scopes.length === 0) scopes.append(el("span", "none", "muted"));
    for (const s of a.scopes) {
      const missing = a.scopes_missing.includes(s);
      const badge = el("span", missing ? `${s} (removed)` : s, `badge badge-acct${missing ? " missing" : ""}`);
      if (missing) badge.title = "No longer in the Instagram account list — grants nothing while absent";
      scopes.append(badge, document.createTextNode(" "));
    }
    const status = a.revoked_at ? el("span", "revoked", "status-revoked") : el("span", "active", "status-active");
    const actions = el("td");
    const actionsWrap = el("div", null, "row-actions");
    actions.append(actionsWrap);
    if (!a.revoked_at) {
      const edit = el("button", "Edit accounts");
      edit.addEventListener("click", () => {
        editing = editing === a.label ? null : a.label;
        renderAgents(list);
      });
      const prompt = el("button", "Agent prompt");
      prompt.addEventListener("click", () => showPrompt(a.label, null));
      const rotate = el("button", "Rotate");
      rotate.addEventListener("click", () => rotateToken(a.label));
      const revoke = el("button", "Revoke", "danger");
      revoke.addEventListener("click", () => revokeToken(a.label));
      actionsWrap.append(edit, prompt, rotate, revoke);
    }
    const statusCell = el("td");
    statusCell.append(status);
    tr.append(el("td", a.label), scopes, el("td", relTime(a.last_used_at)), el("td", relTime(a.created_at)), statusCell, actions);
    body.append(tr);
    if (editing === a.label) body.append(editRow(a));
  }
}

function editRow(a) {
  const tr = el("tr", null, "edit-row");
  const td = el("td");
  td.colSpan = 6;
  const boxes = el("div", null, "scope-list");
  const selected = scopeCheckboxes(boxes, new Set(a.scopes));
  const warn = el("p", "", "scope-warn");
  const save = el("button", "Save", "btn btn-primary");
  const cancel = el("button", "Cancel", "btn btn-ghost");
  const err = el("p", "", "error");
  err.hidden = true;
  let warnSeq = 0;
  boxes.addEventListener("change", async () => {
    const seq = ++warnSeq;
    const removed = a.scopes.filter((s) => !selected().includes(s));
    const n = await scheduledOn(a.label, removed);
    if (seq !== warnSeq) return; // a newer selection is being counted
    if (n === null) warn.textContent = "Couldn't count this agent's scheduled reels — any on removed accounts will fail at their slot.";
    else warn.textContent = n > 0 ? `${n} scheduled reel(s) by ${a.label} on ${removed.join(", ")} will fail at their slot.` : "";
  });
  save.addEventListener("click", async () => {
    try {
      await api(`${agentPath(a.label)}/scopes`, { method: "PUT", body: JSON.stringify({ scopes: selected() }) });
      editing = null;
      refresh();
    } catch (e) {
      err.textContent = e.message;
      err.hidden = false;
    }
  });
  cancel.addEventListener("click", () => {
    editing = null;
    refresh();
  });
  const buttons = el("div", null, "edit-actions");
  buttons.append(save, cancel);
  td.append(boxes, warn, buttons, err);
  tr.append(td);
  return tr;
}

async function rotateToken(label) {
  if (!confirm(`Rotate ${label}? Its current token stops working immediately.`)) return;
  try {
    const r = await api(`${agentPath(label)}/rotate`, { method: "POST" });
    showSecret(`New token for ${label}`, r.token, label);
    refresh();
  } catch (e) {
    alert(`Rotate failed: ${e.message}`);
  }
}

async function revokeToken(label) {
  if (!confirm(`Revoke ${label}? It stops working immediately, and its scheduled reels fail at their slot.`)) return;
  try {
    await api(agentPath(label), { method: "DELETE" });
    refresh();
  } catch (e) {
    alert(`Revoke failed: ${e.message}`);
  }
}

let readCreateScopes = () => [];

$("create-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const err = $("create-error");
  err.hidden = true;
  const label = $("create-label").value.trim();
  try {
    const r = await api("/api/agents", { method: "POST", body: JSON.stringify({ label, scopes: readCreateScopes() }) });
    showSecret(`Token for ${r.label}`, r.token, r.label);
    $("create-label").value = "";
    refresh();
  } catch (ex) {
    err.textContent = ex.message;
    err.hidden = false;
  }
});

async function loadAgents() {
  const r = await api("/api/agents");
  accounts = r.accounts;
  accountsAvailable = r.accounts_available;
  const notes = [accountsAvailable ? `${accounts.length} Instagram account(s)` : "accounts unavailable"];
  if (!r.store_available) notes.push("token store unreadable — the list may be stale");
  if (r.pending_import.length > 0) notes.push(`awaiting import: ${r.pending_import.join(", ")}`);
  $("accounts-note").textContent = notes.join(" · ");
  readCreateScopes = scopeCheckboxes($("create-scopes"), new Set());
  renderAgents(r.agents);
}

function refresh() {
  loadAgents().catch((e) => {
    if (e.status !== 401 && e.status !== 403) $("accounts-note").textContent = `couldn't refresh the token list: ${e.message}`;
  });
  loadOverview();
}

// ---------- boot ----------

if (token) {
  api("/api/agents").then(showApp).catch(gateUnlessRejected);
} else {
  showGate();
}
