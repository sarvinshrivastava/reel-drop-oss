package app

import (
	"os"
	"testing"
)

// TestMain loads config from the environment once, as Main does at boot.
func TestMain(m *testing.M) {
	// A shell that exports the file backend must not change what the suite tests.
	_ = os.Unsetenv("SECRETS_BACKEND")
	_ = os.Unsetenv("SECRETS_FILE")
	loadConfig()
	os.Exit(m.Run())
}
