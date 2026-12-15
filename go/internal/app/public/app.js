/* Reel Drop dashboard. The shell is served unauthenticated; all data calls
 * go through /api/* with a bearer token stored in localStorage.
 * Loaded as an ES module so it can import the datetime-local → ISO helper
 * from /util.js (kept separate so the conversion is testable). */
import { localToIso } from "/util.js";

const TOKEN_KEY = "reel_drop_token";

const $ = (id) => document.getElementById(id);

let token = localStorage.getItem(TOKEN_KEY) || "";
let timers = [];
let logsPaused = false;
let logCursor = 0;

// ---------- auth ----------

function showGate(message) {
  $("auth-gate").hidden = false;
  $("app").hidden = true;
  $("signout-btn").hidden = true;
  stopTimers();
  if (message) {
    $("token-error").textContent = message;
    $("token-error").hidden = false;
  } else {
    $("token-error").hidden = true;
  }
}

function showApp() {
  $("auth-gate").hidden = true;
  $("app").hidden = false;
  $("signout-btn").hidden = false;
  // Fresh session: read the log ring from its start — the box may hold a
  // stale tail from a previous session (or a pre-restart one).
  logCursor = 0;
  $("logs").textContent = "";
  startTimers();
}

$("token-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const value = $("token-input").value.trim();
  if (!value) return;
  try {
    const res = await fetch("/api/stats", { headers: { Authorization: `Bearer ${value}` } });
    if (res.status === 401 || res.status === 429) {
      showGate(res.status === 401 ? "Token rejected." : "Too many failed attempts — wait a minute.");
      return;
    }
    if (res.status === 403) {
      showGate("This dashboard needs the master token.");
      return;
    }
    if (res.status === 503) {
      showGate("The service is briefly unavailable (auth store) — try again in a moment.");
      return;
    }
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    token = value;
    localStorage.setItem(TOKEN_KEY, token);
    showApp();
    refreshAll();
  } catch (err) {
    showGate(`Could not reach the service: ${err.message}`);
  }
});

$("signout-btn").addEventListener("click", () => {
  localStorage.removeItem(TOKEN_KEY);
  token = "";
  showGate();
});

// ---------- api ----------

async function api(path, opts = {}) {
  const res = await fetch(path, {
    ...opts,
    headers: { Authorization: `Bearer ${token}`, ...(opts.headers || {}) },
  });
  if (res.status === 401) {
    showGate("Session expired — token rejected.");
    throw new Error("unauthorized");
  }
  // A stored agent token from before the master-only dashboard: gate it.
  if (res.status === 403 && (path === "/api/stats" || path.startsWith("/api/logs"))) {
    showGate("This dashboard needs the master token.");
    throw new Error("forbidden");
  }
  return res;
}

// ---------- helpers ----------

function relTime(ts) {
  if (!ts) return "—";
  const s = Math.max(0, Math.round((Date.now() - ts) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

function fmtSize(bytes) {
  if (bytes == null) return "—";
  if (bytes < 1024 * 1024) return `${Math.round(bytes / 1024)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

function fmtSecs(s) {
  if (s == null) return "—";
  return `${s}s`;
}

/** Format a Date as a datetime-local value (YYYY-MM-DDTHH:MM, local time) —
 * the inverse of what localToIso accepts. Used to prefill the reschedule
 * prompt with the reel's current scheduled time. */
function toDatetimeLocal(d) {
  const p = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

/** "in 2h 15m" style countdown for a future instant. */
function fmtIn(ms) {
  const totalMin = Math.floor(ms / 60000);
  if (totalMin < 1) return "in <1m";
  if (totalMin < 60) return `in ${totalMin}m`;
  const h = Math.floor(totalMin / 60);
  if (h < 24) return `in ${h}h ${totalMin % 60}m`;
  return `in ${Math.floor(h / 24)}d ${h % 24}h`;
}

/** "when" cell text for a scheduled reel: local due time + countdown;
 * overdue-but-still-scheduled (tick hasn't claimed it yet) counts up. */
function scheduledWhen(ts) {
  const diff = ts - Date.now();
  if (diff <= 0) return `due ${Math.round(-diff / 1000)}s ago`;
  const local = new Date(ts).toLocaleString(undefined, {
    month: "short", day: "numeric", hour: "numeric", minute: "2-digit",
  });
  return `${local} · ${fmtIn(diff)}`;
}

// ---------- header pills ----------

// True between a failed /healthz poll and the next successful one. Recovery
// usually means the service restarted (redeploy): its in-memory log ring
// renumbered from 0, so the tail cursor must reset or /api/logs would filter
// out every new line with seq ≤ cursor and the panel would stay frozen.
let healthWasDown = false;

async function refreshHealth() {
  try {
    const res = await fetch("/healthz");
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    await res.json();
    $("health").textContent = "healthy";
    $("health").className = "pill pill-ok";
    if (healthWasDown) {
      healthWasDown = false;
      logCursor = 0;
      $("logs").textContent = "";
    }
  } catch {
    healthWasDown = true;
    $("health").textContent = "unreachable";
    $("health").className = "pill pill-err";
  }
}

async function refreshAccount() {
  try {
    const res = await api("/api/account");
    const d = await res.json().catch(() => ({}));
    // Accounts unavailable (manifest missing/invalid, vault unreachable):
    // publishing is paused — one loud banner pill.
    if (d.mode === "unavailable") {
      const wrap = $("account-pills-wrap");
      wrap.textContent = "";
      const pill = document.createElement("span");
      pill.className = "pill pill-err";
      const reason = (d.manifest && d.manifest.reason) || "unavailable";
      pill.textContent = `accounts unavailable (${reason}) — publishing paused`;
      pill.title = (d.manifest && d.manifest.error) || d.error || "";
      wrap.appendChild(pill);
      return;
    }
    // One pill per manifest account, cheap fields only (no secrets, no
    // per-account Meta traffic — the default account's deep status colors
    // the first pill).
    if (Array.isArray(d.accounts) && d.accounts.length) {
      const wrap = $("account-pills-wrap");
      wrap.textContent = "";
      const quotaTxt = d.publishing_limit_24h?.quota_total
        ? ` · ${d.publishing_limit_24h.quota_used}/${d.publishing_limit_24h.quota_total} 24h quota`
        : "";
      for (const a of d.accounts) {
        const pill = document.createElement("span");
        const connected = a.connected !== false && res.ok;
        pill.className = "pill " + (connected ? "pill-ok" : "pill-err");
        pill.title = a.login_route ? `login route: ${a.login_route}` : "";
        const who = a.username ? `@${a.username}` : a.slug;
        pill.textContent = connected
          ? `${who}${a.default ? " · default" : ""}${a.default ? quotaTxt : ""}`
          : `${a.slug}: no token${a.default ? " · default" : ""}`;
        if (a.default && res.ok && d.publish_scope_ok === false) {
          pill.textContent += " · publish scope missing";
        }
        wrap.appendChild(pill);
      }
      if (d.manifest && d.manifest.error) {
        const warn = document.createElement("span");
        warn.className = "pill pill-err";
        warn.textContent = "manifest: invalid";
        warn.title = d.manifest.error;
        $("account-pills-wrap").appendChild(warn);
      }
      return;
    }
    const pill = $("account-pill");
    if (!res.ok) {
      pill.textContent = `disconnected: ${d.error || d.message || "no IG token"}`;
      pill.className = "pill pill-err";
    } else {
      const who = d.account?.username ? `@${d.account.username}` : d.account?.id || "?";
      const quota = d.publishing_limit_24h?.quota_total
        ? ` · ${d.publishing_limit_24h.quota_used}/${d.publishing_limit_24h.quota_total} 24h quota`
        : "";
      pill.textContent = `${who}${quota}`;
      pill.className = "pill pill-ok";
      if (d.publish_scope_ok === false) {
        pill.className = "pill pill-err";
        pill.textContent += " · publish scope missing";
      }
    }
    // A manifest problem is surfaced next to the pill as well.
    if (d.manifest && d.manifest.error) {
      const warn = document.createElement("span");
      warn.className = "pill pill-err";
      warn.textContent = "manifest: invalid";
      warn.title = d.manifest.error;
      $("account-pills-wrap").appendChild(warn);
    }
  } catch (e) {
    if (e.message !== "unauthorized") {
      const pill = $("account-pill");
      pill.textContent = "account: error";
      pill.className = "pill pill-err";
    }
  }
}

// ---------- stats ----------

async function refreshStats() {
  try {
    const res = await api("/api/stats");
    if (!res.ok) return;
    const d = await res.json();
    const b = d.byStatus || {};
    $("stat-published").textContent = b.published ?? 0;
    $("stat-processing").textContent = b.processing ?? 0;
    $("stat-queued").textContent = b.queued ?? 0;
    $("stat-scheduled").textContent = b.scheduled ?? 0;
    $("stat-failed").textContent = b.failed ?? 0;
    $("stat-deleted").textContent = b.deleted ?? 0;
    $("stat-24h").textContent = d.publishedLast24h ?? 0;
    $("stat-avg").textContent = fmtSecs(d.avgPublishSeconds);
    const ups = (d.byUploader || [])
      .map((u) => `${u.uploader || "unknown"}: ${u.count}`)
      .join(" · ");
    $("uploaders").textContent = ups ? `agents — ${ups}` : "agents — no uploads yet";
  } catch (e) { /* transient */ }
}

// ---------- reels table ----------

/** Account filter state — "" = all accounts. Populated from the account
 *  dimension of the loaded rows (works for every caller role; no extra API). */
let accountFilter = "";

function accountLabel(reel) {
  return reel.account || "(default)";
}

function rebuildAccountFilter(reels) {
  const select = $("account-filter");
  const seen = new Map(); // slug → label, insertion-ordered
  for (const reel of reels) seen.set(reel.account || "", reel.account || "");
  const options = [...seen.keys()];
  const current = accountFilter;
  // "(all)" + one entry per account ("" = pre-multi-account/default rows).
  select.textContent = "";
  const all = document.createElement("option");
  all.value = "";
  all.textContent = "all accounts";
  select.appendChild(all);
  const def = document.createElement("option");
  def.value = "__default__";
  def.textContent = "(default)";
  if (seen.has("")) select.appendChild(def);
  for (const slug of options) {
    if (!slug) continue;
    const opt = document.createElement("option");
    opt.value = slug;
    opt.textContent = slug;
    select.appendChild(opt);
  }
  // A stale selection (account removed) silently resets to "all".
  const values = ["", "__default__", ...options.filter((s) => s)];
  if (!values.includes(current)) accountFilter = "";
  select.value = accountFilter;
}

$("account-filter").addEventListener("change", () => {
  accountFilter = $("account-filter").value;
  refreshReels();
});

function reelMatchesFilter(reel) {
  if (accountFilter === "") return true;
  if (accountFilter === "__default__") return !reel.account;
  return reel.account === accountFilter;
}

function actionsCell(reel) {
  const td = document.createElement("td");
  const wrap = document.createElement("div");
  wrap.className = "row-actions";
  if (reel.permalink) {
    const a = document.createElement("a");
    a.href = reel.permalink;
    a.target = "_blank";
    a.rel = "noopener";
    a.textContent = "open ↗";
    wrap.appendChild(a);
  }
  if (reel.status === "failed") {
    const btn = document.createElement("button");
    btn.textContent = "retry";
    btn.addEventListener("click", async () => {
      btn.disabled = true;
      const res = await api(`/api/reels/${reel.id}/retry`, { method: "POST" }).catch(() => null);
      if (!res || !res.ok) {
        // Surface the refusal (e.g. "caption required", "may already be
        // live") instead of silently doing nothing.
        let msg = res ? `HTTP ${res.status}` : "Could not reach the service.";
        if (res) {
          const d = await res.json().catch(() => null);
          if (d && d.error) msg = d.error;
        }
        alert(msg);
        btn.disabled = false;
      }
      refreshReels();
    });
    wrap.appendChild(btn);
  }
  if (reel.status === "scheduled") {
    const btn = document.createElement("button");
    btn.textContent = "reschedule";
    btn.addEventListener("click", async () => {
      const current = reel.publish_at ? toDatetimeLocal(new Date(reel.publish_at)) : "";
      const picked = prompt("New publish time (local time, format YYYY-MM-DDTHH:MM):", current);
      if (picked == null || picked.trim() === "") return; // cancelled
      const iso = localToIso(picked.trim());
      if (!iso) {
        alert("Not a valid future date/time — use YYYY-MM-DDTHH:MM (local time), in the future.");
        return;
      }
      const res = await api(`/api/reels/${reel.id}/schedule`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ publish_at: iso }),
      }).catch(() => null);
      if (!res || !res.ok) {
        let msg = res ? `HTTP ${res.status}` : "Could not reach the service.";
        if (res) {
          const d = await res.json().catch(() => null);
          if (d && d.error) msg = d.error;
        }
        alert(msg);
        return;
      }
      refreshReels();
    });
    wrap.appendChild(btn);
  }
  if (["published", "failed", "processing", "queued", "scheduled"].includes(reel.status)) {
    const btn = document.createElement("button");
    btn.textContent = "delete";
    btn.className = "danger";
    btn.addEventListener("click", async () => {
      const confirmText = {
        published: "Delete this reel on Instagram too?",
        scheduled: "Cancel this scheduled reel? Nothing has been posted.",
        queued: "Cancel this queued reel? It has not been published.",
      };
      if (!confirm(confirmText[reel.status] ?? "Remove this reel's record (and any local file)?")) return;
      btn.disabled = true;
      const res = await api(`/api/reels/${reel.id}`, { method: "DELETE" }).catch(() => null);
      if (res && res.status === 409) {
        alert("Publish is still in flight — wait for a terminal status before deleting.");
        btn.disabled = false;
      }
      refreshReels();
    });
    wrap.appendChild(btn);
  }
  td.appendChild(wrap);
  return td;
}

async function refreshReels() {
  const body = $("reels-body");
  const errBox = $("reels-error");
  try {
    // Trial reels live under their own list; merge both, newest first.
    const [res, trialRes] = await Promise.all([api("/api/reels"), api("/api/trial-reels")]);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    // Any trial-list failure (404 = an older image without trial reels after a rollback; 5xx, 403) must
    // not blank the normal list: show it alone.
    const d = await res.json();
    const trialD = trialRes.ok ? await trialRes.json() : {};
    d.reels = [...(d.reels || []), ...(trialD.reels || [])].sort((a, b) => b.created_at - a.created_at);
    errBox.hidden = true;
    rebuildAccountFilter(d.reels || []);
    const reels = (d.reels || []).filter(reelMatchesFilter);
    body.textContent = "";
    if (!d.reels.length) {
      const tr = document.createElement("tr");
      const td = document.createElement("td");
      td.colSpan = 8;
      td.className = "muted";
      td.textContent = "no reels yet — POST /api/reels to publish the first one";
      tr.appendChild(td);
      body.appendChild(tr);
      return;
    }
    if (!reels.length) {
      const tr = document.createElement("tr");
      const td = document.createElement("td");
      td.colSpan = 8;
      td.className = "muted";
      td.textContent = "no reels for this account filter";
      tr.appendChild(td);
      body.appendChild(tr);
      return;
    }
    for (const reel of reels) {
      const tr = document.createElement("tr");

      const status = document.createElement("td");
      const chip = document.createElement("span");
      chip.className = `chip chip-${reel.status}`;
      chip.textContent = reel.status;
      status.appendChild(chip);
      if (reel.trial) {
        const trialBadge = document.createElement("span");
        trialBadge.className = "badge";
        trialBadge.textContent = "trial";
        trialBadge.title = `trial reel (${reel.graduation_strategy || "MANUAL"})`;
        status.appendChild(trialBadge);
      }
      if (reel.error) {
        const err = document.createElement("div");
        err.className = "muted";
        err.style.maxWidth = "260px";
        err.title = reel.error;
        err.textContent = reel.error;
        status.appendChild(err);
      }
      tr.appendChild(status);

      const up = document.createElement("td");
      const badge = document.createElement("span");
      badge.className = "badge";
      badge.textContent = reel.uploader || "unknown";
      up.appendChild(badge);
      tr.appendChild(up);

      const acct = document.createElement("td");
      const acctBadge = document.createElement("span");
      acctBadge.className = "badge badge-acct";
      acctBadge.textContent = accountLabel(reel);
      acct.appendChild(acctBadge);
      tr.appendChild(acct);

      const cap = document.createElement("td");
      cap.className = "caption";
      cap.textContent = reel.caption || "—";
      cap.title = reel.caption || "";
      tr.appendChild(cap);

      const when = document.createElement("td");
      when.className = "num";
      if (reel.status === "scheduled" && reel.publish_at) {
        when.textContent = scheduledWhen(reel.publish_at);
        when.title = new Date(reel.publish_at).toLocaleString();
      } else {
        when.textContent = relTime(reel.created_at);
        when.title = new Date(reel.created_at).toLocaleString();
      }
      tr.appendChild(when);

      const took = document.createElement("td");
      took.className = "num";
      if (reel.status === "processing") {
        const s = Math.round((Date.now() - reel.created_at) / 1000);
        took.textContent = `${s}s…`;
      } else if (reel.status === "queued") {
        took.textContent = "waiting…";
      } else {
        took.textContent = reel.published_at
          ? `${Math.round((reel.published_at - reel.created_at) / 1000)}s`
          : "—";
      }
      tr.appendChild(took);

      const size = document.createElement("td");
      size.className = "num";
      size.textContent = fmtSize(reel.size_bytes);
      tr.appendChild(size);

      tr.appendChild(actionsCell(reel));
      body.appendChild(tr);
    }
  } catch (e) {
    if (e.message === "unauthorized") return; // auth gate already shown
    errBox.textContent = `reels: ${e.message} — retrying on the next refresh`;
    errBox.hidden = false;
  }
}

// ---------- live logs ----------

async function refreshLogs() {
  if (logsPaused) return;
  const box = $("logs");
  try {
    const res = await api(`/api/logs?cursor=${logCursor}`);
    if (!res.ok) return;
    const d = await res.json();
    if (!d.lines.length) return;
    $("logs-placeholder")?.remove();

    // stick to the bottom unless the user scrolled up
    const nearBottom =
      box.scrollTop + box.clientHeight >= box.scrollHeight - 48;

    for (const line of d.lines) {
      const div = document.createElement("div");
      div.className = "log-line";
      const ts = document.createElement("span");
      ts.className = "log-ts";
      ts.textContent = new Date(line.ts).toLocaleTimeString() + " ";
      const body = document.createElement("span");
      body.className = `log-${line.level}`;
      body.textContent = line.text;
      div.appendChild(ts);
      div.appendChild(body);
      box.appendChild(div);
    }
    logCursor = d.next;

    // keep the DOM bounded
    while (box.children.length > 1500) box.removeChild(box.firstChild);

    if (nearBottom) box.scrollTop = box.scrollHeight;
    $("log-count").textContent = `${box.children.length} lines`;
  } catch (e) { /* transient */ }
}

$("pause-btn").addEventListener("click", () => {
  logsPaused = !logsPaused;
  $("pause-btn").textContent = logsPaused ? "Resume" : "Pause";
});

// ---------- lifecycle ----------

function startTimers() {
  stopTimers();
  timers = [
    setInterval(refreshHealth, 10_000),
    setInterval(refreshAccount, 30_000),
    setInterval(refreshStats, 10_000),
    setInterval(refreshReels, 5_000),
    setInterval(refreshLogs, 2_000),
  ];
}

function stopTimers() {
  timers.forEach(clearInterval);
  timers = [];
}

function refreshAll() {
  refreshHealth();
  refreshAccount();
  refreshStats();
  refreshReels();
  refreshLogs();
}

if (token) {
  showApp();
  refreshAll();
} else {
  showGate();
}
