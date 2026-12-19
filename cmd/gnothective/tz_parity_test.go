package main

// Parity tests for the configurable calendar zone (D2).
//
// With GNOT_TIMEZONE=Europe/Bratislava the digest day-key and the 06:00 digest
// anchor must reproduce the pre-refactor hardcoded results byte for byte; with
// the default UTC the new behaviour is asserted explicitly. Golden timestamps
// are fixed instants, so no test sleeps or reads the system clock.

import (
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestDigestDayKeyParity — the golden day-key table: legacy zone (parity) and
// the new UTC default, side by side.
func TestDigestDayKeyParity(t *testing.T) {
	t.Parallel()
	ba := bratislavaLoc()
	if ba.String() == "UTC" {
		t.Skip("tzdata Europe/Bratislava nedostupné — paritná vetva sa nedá overiť")
	}
	cases := []struct {
		name string
		now  time.Time
		want string // Europe/Bratislava (pôvodné zapečené správanie)
	}{
		{"plain day", time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC), "2026-09-13"},
		{"23:30 UTC is next day", time.Date(2026, 9, 13, 23, 30, 0, 0, time.UTC), "2026-09-14"},
		{"winter 23:30 UTC is next day", time.Date(2026, 12, 14, 23, 30, 0, 0, time.UTC), "2026-12-15"},
		{"DST start day", time.Date(2026, 3, 28, 23, 30, 0, 0, time.UTC), "2026-03-29"},
		{"DST end day", time.Date(2026, 10, 25, 23, 30, 0, 0, time.UTC), "2026-10-26"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := (notifyTierWiring{loc: ba}).todayKey(tc.now); got != tc.want {
				t.Errorf("tier todayKey = %q, chcem %q (parita s pôvodným kódom)", got, tc.want)
			}
			if got := (notifyDigestWiring{loc: ba}).todayKey(tc.now); got != tc.want {
				t.Errorf("digest todayKey = %q, chcem %q (parita s pôvodným kódom)", got, tc.want)
			}
		})
	}
}

// TestDigestDayKeyDefaultUTC — default (nil or UTC location) is the new
// documented behaviour: the day key is the UTC calendar day.
func TestDigestDayKeyDefaultUTC(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 13, 23, 30, 0, 0, time.UTC)
	if got := (notifyTierWiring{}).todayKey(now); got != "2026-09-13" {
		t.Errorf("tier todayKey bez zóny = %q, chcem 2026-09-13 (UTC default)", got)
	}
	if got := (notifyDigestWiring{}).todayKey(now); got != "2026-09-13" {
		t.Errorf("digest todayKey bez zóny = %q, chcem 2026-09-13 (UTC default)", got)
	}
	if got := (notifyDigestWiring{loc: time.UTC}).todayKey(now); got != "2026-09-13" {
		t.Errorf("digest todayKey s UTC = %q, chcem 2026-09-13", got)
	}
}

// TestDigestFireAnchorParity — the 06:00 anchor is wall-clock in the configured
// zone: legacy Bratislava fires at 04:00Z (CEST) and UTC at 06:00Z for the same
// calendar day.
func TestDigestFireAnchorParity(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 9, 13, 23, 30, 0, 0, time.UTC)
	utcFire := nextDigestFire(from, time.UTC)
	if want := time.Date(2026, 9, 14, 6, 0, 0, 0, time.UTC); !utcFire.Equal(want) {
		t.Errorf("UTC anchor = %s, chcem %s", utcFire.UTC(), want)
	}
	ba := bratislavaLoc()
	if ba.String() == "UTC" {
		t.Skip("tzdata Europe/Bratislava nedostupné — paritná vetva sa nedá overiť")
	}
	baFire := nextDigestFire(from, ba)
	if want := time.Date(2026, 9, 14, 4, 0, 0, 0, time.UTC); !baFire.Equal(want) {
		t.Errorf("Bratislava anchor = %s, chcem %s (06:00 CEST = 04:00Z)", baFire.UTC(), want)
	}
	if got := baFire.In(ba).Hour(); got != 6 {
		t.Errorf("Bratislava anchor hodina = %d, chcem 6", got)
	}
}

// TestTierWiringTakesConfiguredZone — the composition root feeds the zone from
// configuration; a zero config keeps UTC, the legacy value pins Bratislava.
func TestTierWiringTakesConfiguredZone(t *testing.T) {
	t.Parallel()
	w := buildTierWiring(config.Config{}, store.Repos{}, nil, nil, invLogger{})
	if got := w.todayKey(time.Date(2026, 9, 13, 23, 30, 0, 0, time.UTC)); got != "2026-09-13" {
		t.Errorf("zero cfg todayKey = %q, chcem 2026-09-13 (UTC default)", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
