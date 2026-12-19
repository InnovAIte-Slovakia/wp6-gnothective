package agentloop

// closure_repair_max_env_test.go — unit testy env prepisu GNOT_CLOSURE_REPAIR_MAX
// (closing checklist pred final_report; UNSET = defaultClosureRepairMax
// = 3; valid >0 env cap zvýši/zmení; garbage/prázdny/0/negatívny → default +
// WARN, nikdy nepadá štart). Seam closureRepairMaxEnvLookup (os.LookupEnv v
// produkcii). Symetria s claim_repair_max_env_test.go.
//

import (
	"testing"
)

// TestClosureRepairMaxEnvConstPin — env meno a default cap sú verejný kontrakt
// (unset = 3; zmena konštanty bez testu by zmenila počet didaktických kôl).
func TestClosureRepairMaxEnvConstPin(t *testing.T) {
	if EnvClosureRepairMax != "GNOT_CLOSURE_REPAIR_MAX" {
		t.Fatalf("EnvClosureRepairMax = %q, chcem GNOT_CLOSURE_REPAIR_MAX", EnvClosureRepairMax)
	}
	if defaultClosureRepairMax != 3 {
		t.Fatalf("defaultClosureRepairMax = %d, chcem 3", defaultClosureRepairMax)
	}
}

// closureEnvCase — jeden riadok behavior tabuľky env prepisu.
type closureEnvCase struct {
	name     string
	env      string
	set      bool
	want     int
	wantWarn bool
}

// closureEnvCases — behavior tabuľka (unset/valid/garbage/prázdny/0/negatívny).
func closureEnvCases() []closureEnvCase {
	return []closureEnvCase{
		{"unset → default 3", "", false, defaultClosureRepairMax, false},
		{"2", "2", true, 2, false},
		{"5 (navrhovaný strop z #334)", "5", true, 5, false},
		{"prázdny → default + WARN", "", true, defaultClosureRepairMax, true},
		{"garbage → default + WARN", "abc", true, defaultClosureRepairMax, true},
		{"nula → default + WARN", "0", true, defaultClosureRepairMax, true},
		{"negatívny → default + WARN", "-1", true, defaultClosureRepairMax, true},
	}
}

// TestClosureRepairMaxEnvOverride — env → resolved max + WARN prítomnosť.
// Každý prípad beží v extractovanom runClosureEnvCase (gocognit: branching
// nesedí v t.Run closure).
func TestClosureRepairMaxEnvOverride(t *testing.T) {
	for _, tc := range closureEnvCases() {
		t.Run(tc.name, func(t *testing.T) {
			runClosureEnvCase(t, tc)
		})
	}
}

// runClosureEnvCase — jeden env prípad: swap lookup seamu, resolve, assert max
// + WARN (vrátane poľa default, ktoré warn musí niesť).
func runClosureEnvCase(t *testing.T, tc closureEnvCase) {
	t.Helper()
	orig := closureRepairMaxEnvLookup
	t.Cleanup(func() { closureRepairMaxEnvLookup = orig })
	if tc.set {
		closureRepairMaxEnvLookup = func(k string) (string, bool) {
			if k == EnvClosureRepairMax {
				return tc.env, true
			}
			return "", false
		}
	} else {
		closureRepairMaxEnvLookup = func(string) (string, bool) { return "", false }
	}
	logger := &captureLogger{}
	if got := resolveClosureRepairMax(logger); got != tc.want {
		t.Fatalf("resolveClosureRepairMax = %d, chcem %d", got, tc.want)
	}
	warn := logger.findWarn("closure_repair_max_invalid")
	if (warn != nil) != tc.wantWarn {
		t.Fatalf("WARN closure_repair_max_invalid = %v, chcem %v", warn != nil, tc.wantWarn)
	}
	if warn != nil && warn.fields["default"] != defaultClosureRepairMax {
		t.Fatalf("WARN default pole = %v, chcem %d", warn.fields["default"], defaultClosureRepairMax)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
