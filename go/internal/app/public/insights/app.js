/* Insights dashboard (served by reel-drop at /insights/). Master token only;
 * shares the reels dashboard's localStorage key. No framework, no build. */
(() => {
  "use strict";

  const TOKEN_KEY = "reel_drop_token";
  let token = localStorage.getItem(TOKEN_KEY) || "";
  let refreshTimer = null;

  const $ = (id) => document.getElementById(id);

  // ------------------------------------------------------------------ api
  async function api(path, options = {}) {
    const res = await fetch(path, {
      ...options,
      headers: {
        ...(options.body ? { "content-type": "application/json" } : {}),
        Authorization: `Bearer ${token}`,
        ...(options.headers || {}),
      },
    });
    if (res.status === 401) {
      signOut("That token was rejected.");
      throw new Error("Unauthorized");
    }
    if (res.status === 403) {
      signOut("This dashboard needs the master token.");
      throw new Error("Forbidden");
    }
    const text = await res.text();
    const body = text && res.headers.get("content-type")?.includes("json")
      ? JSON.parse(text)
      : text;
    if (!res.ok) throw new Error((body && (body.error || body.message)) || `HTTP ${res.status}`);
    return body;
  }

  // -------------------------------------------------------------- helpers
  const esc = (s) =>
    String(s ?? "").replace(/[&<>"']/g, (c) =>
      ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

  function relative(ts) {
    if (!ts) return "—";
    const diff = ts - Date.now();
    const abs = Math.abs(diff);
    const unit =
      abs < 60_000 ? [Math.round(abs / 1000), "s"]
      : abs < 3_600_000 ? [Math.round(abs / 60_000), "m"]
      : abs < 86_400_000 ? [Math.round(abs / 3_600_000), "h"]
      : [Math.round(abs / 86_400_000), "d"];
    return diff >= 0 ? `in ${unit[0]}${unit[1]}` : `${unit[0]}${unit[1]} ago`;
  }

  const stamp = (ts) => (ts ? new Date(ts).toLocaleString() : "—");
  const num = (v) => (v === null || v === undefined ? "—" : Number(v).toLocaleString());

  const SWEEP_CLASS = {
    ok: "pill-ok",
    degraded: "pill-warn",
    backoff: "pill-warn",
    skipped_no_token: "pill-bad",
    error: "pill-bad",
  };

  /** SVG sparkline over stored snapshot points (nulls are skipped as gaps). */
  function sparkline(points, width = 120, height = 28) {
    const vals = (points || []).filter((p) => p.value !== null && p.value !== undefined);
    if (vals.length < 2) return `<span class="muted">—</span>`;
    const min = Math.min(...vals.map((p) => p.value));
    const max = Math.max(...vals.map((p) => p.value));
    const range = max - min || 1;
    const step = width / (vals.length - 1);
    const coords = vals.map((p, i) => {
      const x = (i * step).toFixed(1);
      const y = (height - 3 - ((p.value - min) / range) * (height - 6)).toFixed(1);
      return `${x},${y}`;
    });
    return `<svg class="spark" width="${width}" height="${height}" viewBox="0 0 ${width} ${height}" role="img" aria-label="trend">` +
      `<polyline fill="none" stroke="var(--accent)" stroke-width="1.5" points="${coords.join(" ")}"/></svg>`;
  }

  // --------------------------------------------------------------- render
  function renderAccounts(accounts, vault) {
    const host = $("accounts");
    if (!accounts.length) {
      host.innerHTML = `<div class="card"><div class="empty">No accounts yet — the first sweep creates them from the account manifest.</div></div>`;
      return;
    }
    host.innerHTML = accounts.map((a) => {
      const vaultPill = vault.source === "vault"
        ? `<span class="pill pill-ok">accounts live</span>`
        : vault.source === "cache"
          ? `<span class="pill pill-warn">accounts from cache</span>`
          : `<span class="pill pill-muted">accounts unknown</span>`;
      const pill =
        a.sweep_state === "disconnected" ? `<span class="pill pill-bad">disconnected</span>`
        : a.sweep_state === "backoff" ? `<span class="pill pill-warn">backoff</span>`
        : a.scope_state === "no_insights_scope" ? `<span class="pill pill-warn">degraded: no insights scope</span>`
        : a.scope_state === "ok" ? `<span class="pill pill-ok">connected</span>`
        : `<span class="pill pill-muted">probing…</span>`;
      return `
        <div class="account">
          <div class="account-top">
            <span class="account-name">${esc(a.username || a.label)}</span>
            ${pill}
            ${vaultPill}
            ${a.backoff_until_ms ? `<span class="pill pill-warn">paused until ${esc(relative(a.backoff_until_ms))}</span>` : ""}
          </div>
          <div class="account-meta">
            <span>ig_user_id: <code>${esc(a.ig_user_id)}</code></span>
            ${a.slug ? `<span>slug: <code>${esc(a.slug)}</code></span>` : ""}
            <span>media: ${num(a.media_count)}</span>
            <span>token: <code>${esc(a.token_source)}</code></span>
            ${a.last_sweep ? `<span>last sweep: ${esc(a.last_sweep.status)} ${esc(relative(a.last_sweep.started_at))}</span>` : ""}
          </div>
        </div>`;
    }).join("");
  }

  function renderMedia(media) {
    const host = $("media");
    if (!media.length) {
      host.innerHTML = `<div class="empty">No media recorded yet.</div>`;
      return;
    }
    host.innerHTML = `
      <div class="table-wrap"><table>
        <thead><tr>
          <th>Reel</th><th>Published</th><th>Views</th><th>Reach</th><th>Likes</th>
          <th>Comments</th><th>Saved</th><th>Shares</th><th>Total int.</th><th>Trend</th>
        </tr></thead>
        <tbody>${media.map((m) => {
          const l = m.latest || {};
          // Only Instagram permalinks become links (esc() does not stop a
          // javascript: URL in an href).
          const link = m.permalink && /^https:\/\/www\.instagram\.com\//.test(m.permalink)
            ? `<a href="${esc(m.permalink)}" target="_blank" rel="noopener">${esc(m.permalink.replace(/^https?:\/\/www\.instagram\.com\//, "…/"))}</a>`
            : `<code>${esc(m.edge_media_id)}</code>`;
          return `<tr>
            <td>${link}</td>
            <td>${esc(stamp(m.timestamp))}</td>
            <td>${esc(num(l.views))}</td>
            <td>${esc(num(l.reach))}</td>
            <td>${esc(num(l.likes))}</td>
            <td>${esc(num(l.comments))}</td>
            <td>${esc(num(l.saved))}</td>
            <td>${esc(num(l.shares))}</td>
            <td>${esc(num(l.total_interactions))}</td>
            <td>${sparkline(m.recent_views)}</td>
          </tr>`;
        }).join("")}</tbody>
      </table></div>`;
  }

  function renderAccountSeries(perAccount) {
    const host = $("account-series");
    if (!perAccount.length) {
      host.innerHTML = `<div class="empty">No account series yet.</div>`;
      return;
    }
    host.innerHTML = perAccount.map((p) => {
      const s = p.latest_series;
      return `
        <div class="series-row">
          <strong>${esc(p.label)}</strong>
          <div class="account-meta">
            <span>followers: ${esc(num(s && s.followers_count))}</span>
            <span>follows: ${esc(num(s && s.follows_count))}</span>
            <span>media: ${esc(num(s && s.media_count))}</span>
            <span>views (day): ${esc(num(s && s.views_day))}</span>
            <span>reach (day): ${esc(num(s && s.reach_day))}</span>
            <span>captured: ${esc(stamp(s && s.captured_at))}</span>
          </div>
        </div>`;
    }).join("");
  }

  function renderSweepStatus(stats, health) {
    const nextEta = stats.sweep_last_attempt_ms
      ? stats.sweep_last_attempt_ms + stats.poll_interval_ms
      : null;
    $("sweep-status").innerHTML = `
      <div class="account-meta">
        <span>last ok: ${esc(stamp(stats.sweep_last_ok_ms))} (${esc(relative(stats.sweep_last_ok_ms))})</span>
        <span>next sweep ≈ ${esc(relative(nextEta))} (±10% jitter)</span>
        <span>scheduler: ${esc(health.state)}${health.backoff_until_ms ? ` until ${esc(relative(health.backoff_until_ms))}` : ""}</span>
        <span>sweeps (24h): ${num(stats.sweeps_24h)}</span>
        <span>snapshots: ${num(stats.snapshots_total)}</span>
        <span>media: ${num(stats.media_total)}</span>
      </div>`;
  }

  function renderSweeps(sweeps, accounts) {
    const host = $("sweeps");
    if (!sweeps.length) {
      host.innerHTML = `<div class="empty">No sweeps recorded yet.</div>`;
      return;
    }
    const labelFor = (id) => {
      const a = (accounts || []).find((x) => x.id === id);
      return a ? (a.username || a.label) : (id ?? "—");
    };
    host.innerHTML = `
      <div class="table-wrap"><table>
        <thead><tr>
          <th>Started</th><th>Account</th><th>Status</th><th>HTTP</th>
          <th>Media</th><th>Snapshots</th><th>Note</th>
        </tr></thead>
        <tbody>${sweeps.map((s) => `<tr>
          <td>${esc(stamp(s.started_at))}</td>
          <td>${esc(labelFor(s.account_id))}</td>
          <td><span class="pill ${SWEEP_CLASS[s.status] || "pill-muted"}">${esc(s.status)}</span></td>
          <td>${esc(num(s.http_calls))}</td>
          <td>${esc(num(s.media_seen))}</td>
          <td>${esc(num(s.snapshots_appended))}</td>
          <td class="note-cell">${esc(s.note || "")}</td>
        </tr>`).join("")}</tbody>
      </table></div>`;
  }

  // --------------------------------------------------------------- loading
  async function refresh() {
    try {
      const [accountsRes, mediaRes, statsRes, sweepsRes, health] = await Promise.all([
        api("/api/insights/accounts"),
        api("/api/insights/media?limit=50"),
        api("/api/insights/stats"),
        api("/api/insights/sweeps?limit=20"),
        fetch("/healthz/insights").then((r) => r.json()).catch(() => null),
      ]);

      // Accounts + tokens come from reel-drop's registry: "cache" = the vault
      // is unreachable and the last-good manifest is serving.
      const vault = accountsRes.vault || { source: "absent" };
      $("vault-banner").hidden = vault.source !== "cache";
      $("vault-error").textContent = "";

      // Accounts unavailable (manifest missing/invalid, vault down without a
      // cache): sweeps — and publishing — are paused, loudly.
      const manifest = accountsRes.manifest || { mode: "unknown" };
      $("manifest-banner").hidden = manifest.mode !== "unavailable";
      $("manifest-error").textContent = manifest.reason || manifest.error || "";

      renderAccounts(accountsRes.accounts, vault);
      renderMedia(mediaRes.media);
      renderAccountSeries(statsRes.per_account || []);
      renderSweepStatus(statsRes, health || { state: "unknown" });
      renderSweeps(sweepsRes.sweeps, accountsRes.accounts);

      const badge = $("health");
      if (!health) {
        badge.className = "pill pill-bad";
        badge.textContent = "unreachable";
      } else if (health.state === "stalled") {
        badge.className = "pill pill-bad";
        badge.textContent = "scheduler stalled";
      } else {
        badge.className = `pill ${health.state === "ok" ? "pill-ok" : "pill-warn"}`;
        badge.textContent = health.state === "ok" ? "sweeper ok" : "backoff";
      }
    } catch (e) {
      if (e.message !== "Unauthorized") console.error(e);
    }
  }

  // ---------------------------------------------------------------- events
  $("sweep-btn").addEventListener("click", async () => {
    const btn = $("sweep-btn");
    btn.disabled = true;
    try {
      await api("/api/insights/sweeps/now", { method: "POST" });
      setTimeout(refresh, 1000);
    } catch (e) {
      alert(e.message);
    } finally {
      btn.disabled = false;
    }
  });

  $("signout-btn").addEventListener("click", () => signOut());

  $("token-form").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    $("token-error").hidden = true;
    token = $("token-input").value.trim();
    try {
      // stats is master-only: an agent token is refused here, not later.
      await api("/api/insights/stats");
      localStorage.setItem(TOKEN_KEY, token);
      showApp();
    } catch (e) {
      const err = $("token-error");
      if (err.hidden) {
        err.textContent = `Could not sign in: ${e.message}`;
        err.hidden = false;
      }
    }
  });

  function signOut(message) {
    token = "";
    localStorage.removeItem(TOKEN_KEY);
    clearInterval(refreshTimer);
    $("app").hidden = true;
    $("sweep-btn").hidden = true;
    $("signout-btn").hidden = true;
    $("auth-gate").hidden = false;
    if (message) {
      const err = $("token-error");
      err.textContent = message;
      err.hidden = false;
    }
  }

  function showApp() {
    $("auth-gate").hidden = true;
    $("app").hidden = false;
    $("sweep-btn").hidden = false;
    $("signout-btn").hidden = false;
    refresh();
    clearInterval(refreshTimer);
    refreshTimer = setInterval(refresh, 15_000);
  }

  // ------------------------------------------------------------------ boot
  if (token) {
    api("/api/insights/stats").then(showApp).catch((e) => {
      // 401/403 already signed out with a message; anything else (insights
      // off, network) keeps the token and explains on the gate.
      if (!$("auth-gate").hidden) return;
      $("auth-gate").hidden = false;
      const err = $("token-error");
      err.textContent = `Could not load insights: ${e.message}`;
      err.hidden = false;
    });
  } else {
    $("auth-gate").hidden = false;
  }
})();
