#!/bin/sh
# Fails when a package-level var in internal/platform/** is not on the allow-list (.globals-allow).
# Platform packages hold no app state (plan Phase E): only immutable values (compiled regexes,
# lookup tables) may be package-level, and each is listed by path:name with a reason.
set -eu
cd "$(dirname "$0")/.."
found=$(for f in $(find internal/platform -name '*.go' ! -name '*_test.go' | sort); do
  awk -v f="$f" '
    /^var \(/ { inblk = 1; next }
    inblk && /^\)/ { inblk = 0; next }
    inblk && /^\t[A-Za-z_][A-Za-z0-9_]*/ { split($1, a, /[ ,=]/); print f ":" a[1]; next }
    /^var [A-Za-z_]/ { split($2, a, /[ ,=]/); print f ":" a[1] }
  ' "$f"
done)
bad=0
for entry in $found; do
  if ! grep -qx "$entry[[:space:]]*#.*" .globals-allow && ! grep -qx "$entry" .globals-allow; then
    echo "package-level var not on go/.globals-allow: $entry" >&2
    bad=1
  fi
done
exit $bad
