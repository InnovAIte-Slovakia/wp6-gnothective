package citation

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// TestPayloadRoleOfSyntheticPins — review finding: syntetické piny
// payload klasifikácie. Korpusy nemajú ani jeden tool_error riadok (0 vo
// všetkých troch), takže ERROR rolu nemožno pinovať korpusovým snapshotom —
// pin je tu, v unit teste. META/ABSENCE_*/POSITIVE majú navyše korpusové piny
// v qualityreplay (testdata/runtime_roles/).
func TestPayloadRoleOfSyntheticPins(t *testing.T) {
	toolErrorRaw := []byte(`{"type":"tool_error","tool":"prom_query","error":"boom"}`)
	cases := []struct {
		name     string
		raw      []byte
		tool     string
		query    string
		hypText  string
		wantRole agentloop.Role
		wantKind AbsenceKind
	}{
		{
			name:     "meta seed",
			raw:      []byte(`{"text":"cluster context: pod payments up"}`),
			tool:     agentloop.ClusterContextSeedTool,
			wantRole: agentloop.RoleMeta,
			wantKind: AbsenceNone,
		},
		{
			name:     "tool error envelope",
			raw:      toolErrorRaw,
			tool:     "prom_query",
			wantRole: agentloop.RoleError,
			wantKind: AbsenceNone,
		},
		{
			name:     "absence strong (closed world enumeration)",
			raw:      []byte(`{"text":"0 series for count by (pod) (up)","empty":true}`),
			tool:     "prom_query",
			query:    "count by (pod) (up)",
			hypText:  "prometheus metrics do not expose the payments deployment",
			wantRole: agentloop.RoleAbsenceStrong,
			wantKind: AbsenceClosedWorld,
		},
		{
			name:     "absence weak (unknown tool -> partial)",
			raw:      []byte(`{"text":"0 spans for x","empty":true}`),
			tool:     "mystery_tool",
			wantRole: agentloop.RoleAbsenceWeak,
		},
		{
			name:     "positive real content",
			raw:      []byte(`{"text":"pod payments-billing is Running"}`),
			tool:     "prom_query",
			wantRole: agentloop.RolePositive,
			wantKind: AbsenceNone,
		},
		{
			name:     "unflagged canonical absence is absence, not positive",
			raw:      []byte("0 entries for pod=payments"),
			tool:     "loki_query",
			query:    `{pod="payments"}`,
			wantRole: agentloop.RoleAbsenceWeak,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
				{Tool: "prom_query", Query: "up", Raw: []byte(`{"text":"up 1"}`)},
			})
			role, kind, _ := PayloadRoleOf(tc.raw, tc.tool, tc.query, &ix, tc.hypText)
			if role != tc.wantRole {
				t.Fatalf("role=%q, chcem %q", role, tc.wantRole)
			}
			if tc.wantKind != "" && kind != tc.wantKind {
				t.Fatalf("kind=%q, chcem %q", kind, tc.wantKind)
			}
			if role != agentloop.RoleAbsenceStrong && role != agentloop.RoleAbsenceWeak && kind != AbsenceNone {
				t.Fatalf("non-absence rola %q nesie kind=%q", role, kind)
			}
		})
	}
}

// TestResolveRoleComposition — review finding: resolver kompozícia.
// RolePositive sa nikdy nevráti; ABSENCE_* bez verifikácie padá na
// UNVERIFIED; SUPPORT/COUNTER rozhoduje pozícia v eliminated_by.
func TestResolveRoleComposition(t *testing.T) {
	cases := []struct {
		name     string
		payload  agentloop.Role
		counter  bool
		verified bool
		want     agentloop.Role
	}{
		{"meta self", agentloop.RoleMeta, true, true, agentloop.RoleMeta},
		{"error self", agentloop.RoleError, false, false, agentloop.RoleError},
		{"strong verified", agentloop.RoleAbsenceStrong, false, true, agentloop.RoleAbsenceStrong},
		{"strong unverified", agentloop.RoleAbsenceStrong, false, false, agentloop.RoleUnverified},
		{"weak verified", agentloop.RoleAbsenceWeak, false, true, agentloop.RoleAbsenceWeak},
		{"weak unverified", agentloop.RoleAbsenceWeak, false, false, agentloop.RoleUnverified},
		{"positive verified support", agentloop.RolePositive, false, true, agentloop.RoleSupport},
		{"positive verified counter", agentloop.RolePositive, true, true, agentloop.RoleCounter},
		{"positive unverified", agentloop.RolePositive, false, false, agentloop.RoleUnverified},
		{"positive unverified counter", agentloop.RolePositive, true, false, agentloop.RoleUnverified},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveRole(tc.payload, tc.counter, tc.verified)
			if got != tc.want {
				t.Fatalf("ResolveRole(%q, counter=%v, verified=%v)=%q, chcem %q",
					tc.payload, tc.counter, tc.verified, got, tc.want)
			}
			if got == agentloop.RolePositive {
				t.Fatalf("interná POSITIVE rola unikla do resolver výstupu")
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
