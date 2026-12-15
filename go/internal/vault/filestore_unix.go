//go:build unix

package vault

import (
	"os"
	"syscall"
)

// preserveOwner gives the new file the old file's owner (best effort: EPERM is ignored).
func preserveOwner(w *os.File, old os.FileInfo) {
	st, ok := old.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	_ = w.Chown(int(st.Uid), int(st.Gid)) //nolint:gosec // G115: uid/gid fit in int
}
