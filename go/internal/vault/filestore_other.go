//go:build !unix

package vault

import "os"

// preserveOwner is a no-op where file ownership is not a unix uid/gid.
func preserveOwner(*os.File, os.FileInfo) {}
