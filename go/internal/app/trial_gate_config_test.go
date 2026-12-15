package app

import (
	"strings"
	"testing"
)

// TRIAL_MIN_FOLLOWERS is parsed strictly: unlike envIntTS, a set-but-invalid value
// refuses to start instead of silently falling back to the default.
func TestTrialMinFollowersEnv(t *testing.T) {
	cases := []struct {
		raw     string
		want    int64
		refuses bool
	}{
		{"", 200, false},
		{"1", 1, false},
		{"0200", 200, false},
		{"1000000", 1_000_000, false},
		{"abc", 0, true},
		{"2.5", 0, true},
		{"1e3", 0, true},
		{"+200", 0, true},
		{"-5", 0, true},
		{"0", 0, true},
		{"1000001", 1_000_001, true},
	}
	for _, tc := range cases {
		t.Run("value "+tc.raw, func(t *testing.T) {
			saved := config
			t.Cleanup(func() { config = saved })
			t.Setenv("TRIAL_MIN_FOLLOWERS", tc.raw)
			loadConfig()
			if config.TRIAL_MIN_FOLLOWERS != tc.want {
				t.Fatalf("TRIAL_MIN_FOLLOWERS = %d, want %d", config.TRIAL_MIN_FOLLOWERS, tc.want)
			}
			tDataValidConfig(&config)
			err := assertConfig()
			if tc.refuses {
				if err == nil || !strings.Contains(err.Error(), "TRIAL_MIN_FOLLOWERS must be an integer 1-1000000") {
					t.Fatalf("assertConfig = %v, want the TRIAL_MIN_FOLLOWERS refusal", err)
				}
			} else if err != nil {
				t.Fatalf("assertConfig: %v", err)
			}
		})
	}
}
