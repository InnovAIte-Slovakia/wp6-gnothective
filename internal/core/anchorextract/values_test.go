package anchorextract

import (
	"reflect"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// TestValuesReturnsDeduplicatedAnchorValues verifies the key-line geometry
// contract (requirement): Values returns only anchor values (no types)
// deduplicated by value, in the canonical Anchors order. The dedup matters
// because Anchors can yield the same value from different anchor types (a host
// name that is also a known service name) and the key-line matcher must not see
// it twice.
func TestValuesReturnsDeduplicatedAnchorValues(t *testing.T) {
	// "postgres" is matched by both hostRe (no dot) and svcRe; with the dotted
	// host below the anchor set contains two distinct values, each present once.
	text := "connection refused to postgres and db.example.com (ECONNREFUSED)"
	got := Values(text)
	// Canonical Anchors order is type ascending (err < host < svc), then value.
	want := []string{"ECONNREFUSED", "db.example.com", "postgres"}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Values(%q) = %v, want %v", text, got, want)
	}

	// Every returned value must also appear as an anchor value - Values is a
	// projection, never a second extraction source.
	anchors := Anchors(text)
	anchorValues := make(map[string]bool, len(anchors))
	for _, a := range anchors {
		anchorValues[a.Value] = true
	}
	for _, v := range got {
		if !anchorValues[v] {
			t.Fatalf("Values returned %q which is not an Anchors value (%v)", v, anchors)
		}
	}
}

// TestValuesDeduplicatesRepeatedMentions pins the dedup behaviour: the same
// entity mentioned twice (including via different casing, which Anchors
// normalises) must surface exactly once so key-line views stay compact.
func TestValuesDeduplicatesRepeatedMentions(t *testing.T) {
	text := "DB.EXAMPLE.COM unreachable; retried db.example.com twice"
	got := Values(text)

	if len(got) != 1 || got[0] != "db.example.com" {
		t.Fatalf(`Values(%q) = %v, want exactly ["db.example.com"]`, text, got)
	}
}

// TestValuesEmptyText verifies the empty-input contract: no anchors, no panics,
// empty (or nil) result.
func TestValuesEmptyText(t *testing.T) {
	if got := Values(""); len(got) != 0 {
		t.Fatalf("Values(\"\") = %v, want empty", got)
	}
	if got := Values("plain prose without any entity"); len(got) != 0 {
		t.Fatalf("Values(prose) = %v, want empty", got)
	}
}

// TestProcAnchorNormalisation verifies the deterministic proc identity
// (F-105): lowercase, underscores become dashes, and blank flows
// yield no anchor instead of an empty proc: value.
func TestProcAnchorNormalisation(t *testing.T) {
	cases := []struct {
		name     string
		flow     string
		wantOK   bool
		wantType string
		wantVal  string
	}{
		{"normalises case and underscores", "demo_pp_Injection", true, ProcAnchorType, "demo-pp-injection"},
		{"trims surrounding space", "  loki_app_logs  ", true, ProcAnchorType, "loki-app-logs"},
		{"empty flow", "", false, "", ""},
		{"whitespace-only flow", "   ", false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			anchor, ok := ProcAnchor(tc.flow)
			if ok != tc.wantOK {
				t.Fatalf("ProcAnchor(%q) ok = %v, want %v", tc.flow, ok, tc.wantOK)
			}
			if !ok {
				if anchor != (domain.Anchor{}) {
					t.Fatalf("ProcAnchor(%q) returned non-zero anchor on !ok: %+v", tc.flow, anchor)
				}
				return
			}
			if anchor.Type != tc.wantType || anchor.Value != tc.wantVal {
				t.Fatalf("ProcAnchor(%q) = %+v, want {%s %s}", tc.flow, anchor, tc.wantType, tc.wantVal)
			}
		})
	}
}

// TestWithProcAnchorModelOnlyRule verifies the D2 exception (requirement)
// a proc anchor is added only when the existing anchors are model-only (or
// absent); physical entities (host/ip/k8s) and err/svc anchors must keep their
// exact key so no cluster churn happens on re-key.
func TestWithProcAnchorModelOnlyRule(t *testing.T) {
	modelOnly := []domain.Anchor{{Type: "model", Value: "gpt-oss-120b"}}
	got := WithProcAnchor(modelOnly, "demo_pp_injection")
	if len(got) != 2 || got[1].Type != ProcAnchorType || got[1].Value != "demo-pp-injection" {
		t.Fatalf("WithProcAnchor(model-only) = %+v, want appended proc anchor", got)
	}
	if len(modelOnly) != 1 {
		t.Fatalf("WithProcAnchor mutated its input slice: %+v", modelOnly)
	}

	// Empty list is vacuously model-only -> proc is appended (ghost path).
	if got := WithProcAnchor(nil, "loki_app_logs"); len(got) != 1 || got[0].Type != ProcAnchorType {
		t.Fatalf("WithProcAnchor(nil) = %+v, want single proc anchor", got)
	}

	// Physical entity present -> anchors returned untouched (same backing slice).
	physical := []domain.Anchor{{Type: "host", Value: "db.example.com"}, {Type: "model", Value: "m"}}
	if got := WithProcAnchor(physical, "loki_app_logs"); !reflect.DeepEqual(got, physical) {
		t.Fatalf("WithProcAnchor(physical) = %+v, want unchanged %+v", got, physical)
	}

	// Empty flow -> nothing to add, even for model-only anchors.
	if got := WithProcAnchor(modelOnly, ""); !reflect.DeepEqual(got, modelOnly) {
		t.Fatalf("WithProcAnchor(model-only, no flow) = %+v, want unchanged %+v", got, modelOnly)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
