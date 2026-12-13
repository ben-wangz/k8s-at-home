package config

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoadProfilingDefaultsAndBoundaries(t *testing.T) {
	setupProfilingConfig(t)
	loaded, err := Load()
	if err != nil || loaded.Diagnostics.Profiling != (Profiling{Duration: 10 * time.Second}) {
		t.Fatalf("default profiling = %+v, error = %v", loaded.Diagnostics.Profiling, err)
	}
	t.Setenv(profilingEnabledEnv, "true")
	for _, seconds := range []int{1, 30} {
		t.Setenv(profilingDurationEnv, strconv.Itoa(seconds))
		loaded, err := Load()
		if want := (Profiling{Enabled: true, Duration: time.Duration(seconds) * time.Second}); err != nil || loaded.Diagnostics.Profiling != want {
			t.Fatalf("profiling = %+v, error = %v, want %+v", loaded.Diagnostics.Profiling, err, want)
		}
	}
}

func TestLoadRejectsInvalidProfilingEvenWhenDisabled(t *testing.T) {
	for _, tc := range []struct{ name, key, value string }{
		{"empty enable", profilingEnabledEnv, ""},
		{"invalid enable", profilingEnabledEnv, "yes"},
		{"empty duration", profilingDurationEnv, ""},
		{"zero duration", profilingDurationEnv, "0"},
		{"negative duration", profilingDurationEnv, "-1"},
		{"out of range duration", profilingDurationEnv, "31"},
		{"fractional duration", profilingDurationEnv, "1.5"},
		{"overflow duration", profilingDurationEnv, "9223372036854775809"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupProfilingConfig(t)
			t.Setenv(profilingEnabledEnv, "false")
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("Load returned %v, want an error for %s", err, tc.key)
			}
		})
	}
}

func TestTypedProfilingDefaultsAndValidation(t *testing.T) {
	setupProfilingConfig(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, duration := range []time.Duration{0, time.Second, 30 * time.Second, -time.Second, time.Second + time.Millisecond, 31 * time.Second} {
		cfg.Diagnostics.Profiling = Profiling{Enabled: true, Duration: duration}
		got := cfg.Diagnostics.WithDefaults().Profiling
		want := cfg.Diagnostics.Profiling
		if duration == 0 {
			want.Duration = 10 * time.Second
		}
		if got != want {
			t.Errorf("WithDefaults(%s) = %+v, want %+v", duration, got, want)
		}
		err := cfg.Validate()
		switch duration {
		case 0, time.Second, 30 * time.Second:
			if err != nil {
				t.Errorf("Validate(%s) returned %v", duration, err)
			}
		default:
			if err == nil || !strings.Contains(err.Error(), profilingDurationEnv) {
				t.Errorf("Validate(%s) returned %v, want a profiling duration error", duration, err)
			}
		}
	}
}

func setupProfilingConfig(t *testing.T) {
	t.Helper()
	clearRegistryHubEnvironment(t)
	t.Setenv("REGISTRY_HUB_ADMIN_AUTH_CONFIG", `{"basic":[{"username":"admin","password":"test","permissions":["task-admin"]}]}`)
	t.Setenv("REGISTRY_HUB_DISTRIBUTION_AUTH_CONFIG", `{"username":"registry","password":"test"}`)
}
