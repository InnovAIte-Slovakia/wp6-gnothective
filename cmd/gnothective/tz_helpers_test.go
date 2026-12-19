package main

// Test helpers for the calendar-zone refactor (D2).
//
// Production code no longer carries a baked-in zone: GNOT_TIMEZONE (default
// UTC) feeds the digest day-key and the GUI "today" window through wiring.
// The legacy internal-deployment zone is still the golden zone for parity
// tests, so it lives here — used by tests only.

import "time"

// bratislavaLoc — legacy internal-deployment zone (Europe/Bratislava) used as
// the parity golden zone by the digest/tier tests. Falls back to UTC when the
// tz database is unavailable, mirroring the pre-refactor production fallback.
func bratislavaLoc() *time.Location {
	loc, err := time.LoadLocation("Europe/Bratislava")
	if err != nil {
		return time.UTC
	}
	return loc
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
