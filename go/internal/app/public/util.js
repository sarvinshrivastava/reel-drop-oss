/**
 * Dashboard helper module (no build step, no deps — served as-is, like the
 * rest of public/). app.js imports this as an ES module.
 *
 * localToIso converts a `datetime-local`-style string (YYYY-MM-DDTHH:MM,
 * interpreted in the browser's local timezone, which is exactly what a
 * datetime-local input produces) into an offset-bearing ISO-8601 timestamp
 * the API accepts — or null when the value is invalid or not STRICTLY in the
 * future, so callers can tell "bad pick" from "good pick".
 */
export function localToIso(value) {
  const d = new Date(value);
  const ms = d.getTime();
  if (Number.isNaN(ms) || ms <= Date.now()) return null;
  return d.toISOString();
}
