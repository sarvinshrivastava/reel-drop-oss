# Security policy

Please report security problems privately through GitHub's
[private vulnerability reporting](../../security/advisories/new) for this repository
("Security" tab → "Report a vulnerability"). Do not open a public issue for a vulnerability.

This is a personal project maintained on a best-effort basis: expect an acknowledgement
within a few days, not an SLA.

Scope notes that are by design and not vulnerabilities:

- The container runs as root and protects `secrets.json` only with file permissions and a
  private bind-mounted directory. Anyone with write access to that directory can read the tokens.
- `GET /v/<file>` is public on purpose (Meta fetches uploaded videos from it); file names are
  unguessable and files are deleted after `FILE_RETENTION_HOURS`.
- ntfy topics on a public ntfy server are credentials: use unguessable names.
