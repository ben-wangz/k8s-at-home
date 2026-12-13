package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

const (
	profilingEnabledEnv      = "REGISTRY_HUB_DIAGNOSTIC_PROFILING_ENABLED"
	profilingDurationEnv     = "REGISTRY_HUB_DIAGNOSTIC_PROFILING_DURATION_SECONDS"
	minProfilingSeconds      = 1
	maxProfilingSeconds      = 30
	defaultProfilingDuration = 10 * time.Second
)

type Profiling struct {
	Enabled  bool
	Duration time.Duration
}

func (p Profiling) Validate() error {
	if p.Duration != 0 && (p.Duration%time.Second != 0 || !validProfilingSeconds(int64(p.Duration/time.Second))) {
		return invalidProfilingDuration()
	}
	return nil
}

func validProfilingSeconds(seconds int64) bool {
	return seconds >= minProfilingSeconds && seconds <= maxProfilingSeconds
}

func invalidProfilingDuration() error {
	return fmt.Errorf("%s must be an integer between %d and %d", profilingDurationEnv, minProfilingSeconds, maxProfilingSeconds)
}

func loadProfiling() (Profiling, error) {
	cfg := Profiling{Duration: defaultProfilingDuration}
	if raw, ok := os.LookupEnv(profilingEnabledEnv); ok {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return Profiling{}, fmt.Errorf("%s must be a boolean", profilingEnabledEnv)
		}
		cfg.Enabled = enabled
	}
	if raw, ok := os.LookupEnv(profilingDurationEnv); ok {
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || !validProfilingSeconds(seconds) {
			return Profiling{}, invalidProfilingDuration()
		}
		cfg.Duration = time.Duration(seconds) * time.Second
	}
	return cfg, nil
}
