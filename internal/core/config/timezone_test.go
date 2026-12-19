package config

// Tests for the calendar-zone setting (D2).

import (
	"strings"
	"testing"
	"time"
)

// TestTimezoneDefaultsToUTC — owner decision 2026-12-14: the code default is
// UTC, so a deployment that sets nothing gets the documented behaviour.
func TestTimezoneDefaultsToUTC(t *testing.T) {
	cfg, err := loadWith(t, requiredEnv())
	if err != nil {
		t.Fatalf("LoadFromEnv bez env = %v, chcem nil", err)
	}
	if DefaultTimezone != "UTC" {
		t.Fatalf("DefaultTimezone = %q, chcem UTC (owner decision 2026-12-14)", DefaultTimezone)
	}
	if cfg.Timezone != DefaultTimezone {
		t.Fatalf("Timezone = %q, chcem %q (UTC default)", cfg.Timezone, DefaultTimezone)
	}
	if got := cfg.Location().String(); got != "UTC" {
		t.Fatalf("Location() = %q, chcem UTC", got)
	}
}

// TestTimezoneOverrideAccepted — the internal deployment keeps its legacy
// zone through configuration; the loaded zone must resolve to that location.
func TestTimezoneOverrideAccepted(t *testing.T) {
	cfg, err := loadWith(t, envWith(map[string]string{EnvTimezone: "Europe/Bratislava"}))
	if err != nil {
		t.Fatalf("LoadFromEnv s %s = %v, chcem nil", EnvTimezone, err)
	}
	if cfg.Timezone != "Europe/Bratislava" {
		t.Fatalf("Timezone = %q, chcem Europe/Bratislava", cfg.Timezone)
	}
	loc := cfg.Location()
	if loc.String() != "Europe/Bratislava" {
		t.Fatalf("Location() = %q, chcem Europe/Bratislava", loc.String())
	}
	// Golden parity anchor: 23:30 UTC je v Bratislave už nasledujúci deň.
	if got := time.Date(2026, 9, 13, 23, 30, 0, 0, time.UTC).In(loc).Format("2006-01-02"); got != "2026-09-14" {
		t.Fatalf("day-key v Bratislave = %q, chcem 2026-09-14", got)
	}
}

// TestTimezoneInvalidIsStartError — a typo must stop the process and name the
// variable; a silent UTC fallback would move the digest window without a trace.
func TestTimezoneInvalidIsStartError(t *testing.T) {
	_, err := loadWith(t, envWith(map[string]string{EnvTimezone: "Not/AZone"}))
	if err == nil {
		t.Fatalf("LoadFromEnv s neplatnou zónou = nil, chcem chybu")
	}
	if !strings.Contains(err.Error(), EnvTimezone) {
		t.Errorf("chyba %q neobsahuje meno premennej %s", err.Error(), EnvTimezone)
	}
}

// TestTimezoneBlankIsStartError — a present-but-empty value is not "unset";
// it is a configuration error (strVar semantics), so the default cannot mask it.
func TestTimezoneBlankIsStartError(t *testing.T) {
	_, err := loadWith(t, envWith(map[string]string{EnvTimezone: "  "}))
	if err == nil {
		t.Fatalf("LoadFromEnv s prázdnou zónou = nil, chcem chybu")
	}
	if !strings.Contains(err.Error(), EnvTimezone) {
		t.Errorf("chyba %q neobsahuje meno premennej %s", err.Error(), EnvTimezone)
	}
}

// Zero Config (seams, older tests) resolves to UTC instead of panicking.
func TestZeroConfigLocationIsUTC(t *testing.T) {
	var cfg Config
	if got := cfg.Location().String(); got != "UTC" {
		t.Fatalf("zero Config Location() = %q, chcem UTC", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
