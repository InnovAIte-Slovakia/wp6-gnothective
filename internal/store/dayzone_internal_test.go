package store

// Tests for the configurable calendar day zone (D2).

import (
	"strings"
	"testing"
)

// TestNormalizeDayZone — empty and invalid names fall back to UTC; valid IANA
// names pass through unchanged.
func TestNormalizeDayZone(t *testing.T) {
	cases := map[string]string{
		"":                  DefaultDayZone,
		"Europe/Bratislava": "Europe/Bratislava",
		"UTC":               "UTC",
		"Not/AZone":         DefaultDayZone,
		"Europe/Nowhere":    DefaultDayZone,
	}
	for in, want := range cases {
		if got := normalizeDayZone(in); got != want {
			t.Errorf("normalizeDayZone(%q) = %q, chcem %q", in, got, want)
		}
	}
}

// TestPTimeWindowSQLUsesZoneParameter — the day window must take the zone as a
// bind parameter: no zone literal is baked into the SQL anymore.
func TestPTimeWindowSQLUsesZoneParameter(t *testing.T) {
	sql := pTimeWindowSQL("$13", "$14", "$16")
	if strings.Contains(sql, "Europe/") {
		t.Fatalf("pTimeWindowSQL stále obsahuje zapečenú zónu: %s", sql)
	}
	if got := strings.Count(sql, "AT TIME ZONE $16::text"); got != 2 {
		t.Fatalf("AT TIME ZONE $16::text = %d× v %s, chcem 2× (date_trunc + spätný prevod)", got, sql)
	}
	// 24h/7d vetvy zónu nepoužívajú — rolling okná sú na zóne nezávislé.
	if !strings.Contains(sql, "WHEN '24h' THEN $14::timestamptz - interval '24 hours'") {
		t.Fatalf("24h vetva sa zmenila: %s", sql)
	}
}

// TestReposDayZoneOption — NewRepos forwards the configured zone to the problem
// repository (both the default and the configured case).
func TestReposDayZoneOption(t *testing.T) {
	defRepo, ok := NewRepos(nil).Problems.(*PgxProblemRepository)
	if !ok {
		t.Fatalf("Problems = %T, chcem *PgxProblemRepository", NewRepos(nil).Problems)
	}
	if defRepo.dayZone != DefaultDayZone {
		t.Fatalf("default dayZone = %q, chcem %q", defRepo.dayZone, DefaultDayZone)
	}
	pinned, ok := NewRepos(nil, WithDayZone("Europe/Bratislava")).Problems.(*PgxProblemRepository)
	if !ok {
		t.Fatal("Problems s WithDayZone nie je *PgxProblemRepository")
	}
	if pinned.dayZone != "Europe/Bratislava" {
		t.Fatalf("dayZone = %q, chcem Europe/Bratislava", pinned.dayZone)
	}
	// Neplatná zóna z konfigurácie sa nesmie dostať do dotazu — padá na UTC.
	invalid := NewRepos(nil, WithDayZone("Not/AZone")).Problems.(*PgxProblemRepository)
	if invalid.dayZone != DefaultDayZone {
		t.Fatalf("neplatná zóna dayZone = %q, chcem %q", invalid.dayZone, DefaultDayZone)
	}
}

// TestProblemListArgsCarriesDayZone — the zone argument is the last one in the
// positional chain ($16), so the SQL placeholder and the bind list stay paired.
func TestProblemListArgsCarriesDayZone(t *testing.T) {
	args := problemListArgs(ProblemQuery{TimeWindow: problemWindowToday}, nil, nil, "Europe/Bratislava")
	if len(args) != 16 {
		t.Fatalf("problemListArgs = %d argumentov, chcem 16", len(args))
	}
	if got := args[15]; got != "Europe/Bratislava" {
		t.Fatalf("$16 = %v, chcem Europe/Bratislava", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
