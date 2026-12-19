// review finding (#218 nález 4/AK-4) — investigation.fallback_used JSON tvar.
// Stĺpec nesie POLE {agent_role,from,to,reason,ts}[]; prázdna hodnota MUSÍ byť
// `[]`, nikdy `{}` (jsonbParam default pre nil by vyrobil objekt a zmazal
// rozdiel "merané, nula fallbackov" vs "nemerané"). Testy sú bez DB: overujú
// pure mapping helper + coreToStore/toCoreRow round-trip.
package store

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

func TestFallbackUsedJSONNormalizes(t *testing.T) {
	valid := `[{"agent_role":"lead","from":"a","to":"b","reason":"timeout","ts":"2026-10-27T12:00:00Z"}]`
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{name: "nil → []", in: nil, want: "[]"},
		{name: "prázdne → []", in: []byte{}, want: "[]"},
		{name: "whitespace → []", in: []byte("  \n\t"), want: "[]"},
		{name: "legacy {} → []", in: []byte("{}"), want: "[]"},
		{name: "legacy {} s medzerami → []", in: []byte(" { } "), want: "[]"},
		{name: "nevalidný JSON → []", in: []byte("{not-json"), want: "[]"},
		{name: "prázdny array ostáva []", in: []byte("[]"), want: "[]"},
		{name: "validný array verbatim", in: []byte(valid), want: valid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(fallbackUsedJSON(tc.in)); got != tc.want {
				t.Fatalf("fallbackUsedJSON(%q) = %q, čakám %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCoreToStoreFallbackUsedRoundTrip(t *testing.T) {
	inv := &investigate.Investigation{
		ID:        NewID().String(),
		ClusterID: NewID().String(),
		State:     investigate.StateQueued,
		Attempt:   1,
	}
	row, err := coreToStore(inv)
	if err != nil {
		t.Fatalf("coreToStore: %v", err)
	}
	if got := string(row.FallbackUsed); got != "[]" {
		t.Fatalf("prázdny FallbackUsed → %q, čakám [] (nikdy {})", got)
	}

	const array = `[{"agent_role":"verify","from":"m1","to":"m2","reason":"garbage output","ts":"2026-10-27T12:00:00Z"}]`
	inv.FallbackUsed = []byte(array)
	row, err = coreToStore(inv)
	if err != nil {
		t.Fatalf("coreToStore (array): %v", err)
	}
	if got := string(row.FallbackUsed); got != array {
		t.Fatalf("FallbackUsed = %q, čakám verbatim array", got)
	}

	// Read-back: claim/Update nesmie vymazať perzistovanú stopu (#154 precedens).
	back := toCoreRow(row)
	if got := string(back.FallbackUsed); got != array {
		t.Fatalf("toCoreRow FallbackUsed = %q, čakám %q", got, array)
	}

	// Legacy objekt sa pri ďalšom zápise normalizuje na pole.
	row.FallbackUsed = []byte(`{}`)
	if _, err := coreToStore(toCoreRow(row)); err != nil {
		t.Fatalf("coreToStore (legacy {}): %v", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
