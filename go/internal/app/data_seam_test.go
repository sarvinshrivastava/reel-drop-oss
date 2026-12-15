package app

import "testing"

// tDataWithConfig runs fn with config mutated by set, restoring it afterwards.
func tDataWithConfig(t *testing.T, set func(c *Config)) {
	t.Helper()
	saved := config
	t.Cleanup(func() { config = saved })
	set(&config)
}

// tDataValidConfig fills the fields assertConfig requires so a test can focus
// on one rule.
func tDataValidConfig(c *Config) {
	c.MASTER_TOKEN = "master-token-for-tests-0123456789"
	c.VAULT_TOKEN = "vault-token-for-tests"
	c.SECRETS_BACKEND = "vault"
}

// The TestMode gate in graph.HostFor/refreshEndpoint: overrides apply only when
// TEST_MODE is set (tests set it directly; the environment never does).
func TestGraphOverrideRequiresTestMode(t *testing.T) {
	t.Run("allowed in test mode", func(t *testing.T) {
		tDataWithConfig(t, func(c *Config) {
			tDataValidConfig(c)
			c.TEST_MODE = true
			c.GRAPH_BASE_URL_FACEBOOK = "http://fake:1"
			c.GRAPH_BASE_URL_INSTAGRAM = "http://fake:2"
			c.IG_REFRESH_URL = "http://fake:2/refresh_access_token"
		})
		if err := assertConfig(); err != nil {
			t.Fatalf("assertConfig in test mode: %v", err)
		}
		if got := hostFor(LoginFacebook); got != "http://fake:1" {
			t.Fatalf("hostFor(facebook) = %q", got)
		}
		if got := hostFor(LoginInstagram); got != "http://fake:2" {
			t.Fatalf("hostFor(instagram) = %q", got)
		}
		if got := refreshEndpoint(); got != "http://fake:2/refresh_access_token" {
			t.Fatalf("refreshEndpoint = %q", got)
		}
	})

	t.Run("ignored without test mode", func(t *testing.T) {
		tDataWithConfig(t, func(c *Config) {
			c.TEST_MODE = false
			c.GRAPH_BASE_URL_FACEBOOK = "http://fake:1"
			c.IG_REFRESH_URL = "http://fake:1/x"
		})
		if got := hostFor(LoginFacebook); got != "https://graph.facebook.com" {
			t.Fatalf("hostFor without test mode = %q", got)
		}
		if got := refreshEndpoint(); got != "https://graph.instagram.com/refresh_access_token" {
			t.Fatalf("refreshEndpoint without test mode = %q", got)
		}
	})
}

// R4: the seam env vars are never read. Setting them (TEST_MODE plus overrides)
// must neither redirect Graph/refresh traffic nor refuse boot.
func TestSeamEnvIgnored(t *testing.T) {
	saved := config
	t.Cleanup(func() { config = saved })
	t.Setenv("REEL_DROP_TEST_MODE", "1")
	t.Setenv("GRAPH_BASE_URL_FACEBOOK", "http://fake:1")
	t.Setenv("GRAPH_BASE_URL_INSTAGRAM", "http://fake:2")
	t.Setenv("IG_REFRESH_URL", "http://fake:2/refresh_access_token")
	loadConfig()
	if config.TEST_MODE {
		t.Fatalf("TEST_MODE = true, want false: REEL_DROP_TEST_MODE must not be read")
	}
	if config.GRAPH_BASE_URL_FACEBOOK != "" || config.GRAPH_BASE_URL_INSTAGRAM != "" || config.IG_REFRESH_URL != "" {
		t.Fatalf("overrides populated from env: %q %q %q", config.GRAPH_BASE_URL_FACEBOOK, config.GRAPH_BASE_URL_INSTAGRAM, config.IG_REFRESH_URL)
	}
	if got := hostFor(LoginFacebook); got != "https://graph.facebook.com" {
		t.Fatalf("hostFor(facebook) = %q", got)
	}
	if got := hostFor(LoginInstagram); got != "https://graph.instagram.com" {
		t.Fatalf("hostFor(instagram) = %q", got)
	}
	if got := refreshEndpoint(); got != refreshURL {
		t.Fatalf("refreshEndpoint = %q, want %q", got, refreshURL)
	}
	tDataValidConfig(&config)
	if err := assertConfig(); err != nil {
		t.Fatalf("assertConfig = %v, want nil (ignored, not refused)", err)
	}
	// An override set directly with TEST_MODE off must not be refused either
	// (the removed refusal would have fired here).
	config.GRAPH_BASE_URL_FACEBOOK = "http://fake:1"
	if err := assertConfig(); err != nil {
		t.Fatalf("assertConfig with override and TEST_MODE off = %v, want nil", err)
	}
}
