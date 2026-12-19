package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInvariantsRunStageErrors verifies the checker's exit-code-2 contract for
// the failure stages the committed-baseline tests do not reach: a malformed
// -today flag, an unmeasurable root, and a structurally invalid baseline.
func TestInvariantsRunStageErrors(t *testing.T) {
	t.Run("malformed today flag", func(t *testing.T) {
		var buf bytes.Buffer
		if code := run(&buf, repoRoot(t), filepath.Join("ci", "invariants", "baseline.json"), false, "07-12-2026"); code != 2 {
			t.Fatalf("exit = %d, want 2; output: %s", code, buf.String())
		}
		if !strings.Contains(buf.String(), "-today musí byť YYYY-MM-DD") {
			t.Fatalf("bad -today not explained: %s", buf.String())
		}
	})

	t.Run("unmeasurable root", func(t *testing.T) {
		var buf bytes.Buffer
		missing := filepath.Join(t.TempDir(), "no-such-root")
		if code := run(&buf, missing, "baseline.json", false, ""); code != 2 {
			t.Fatalf("exit = %d, want 2; output: %s", code, buf.String())
		}
		if !strings.Contains(buf.String(), "meranie zlyhalo") {
			t.Fatalf("measurement failure not reported: %s", buf.String())
		}
	})

	t.Run("invalid baseline schema", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "baseline.json")
		if err := os.WriteFile(bad, []byte(`{"schema":2,"metrics":{}}`), 0o600); err != nil {
			t.Fatalf("write bad baseline: %v", err)
		}
		var buf bytes.Buffer
		if code := run(&buf, repoRoot(t), bad, false, ""); code != 2 {
			t.Fatalf("exit = %d, want 2; output: %s", code, buf.String())
		}
		if !strings.Contains(buf.String(), "schema=2") {
			t.Fatalf("schema violation not reported: %s", buf.String())
		}
	})
}

// TestInvariantsValidateNegativeMetric verifies the negative-value guard that
// the table-driven baseline test does not exercise.
func TestInvariantsValidateNegativeMetric(t *testing.T) {
	base := testBaseline()
	base.Metrics[metricReasonMarkers] = metricBaseline{Value: -1}
	if err := validateBaseline(base); err == nil || !strings.Contains(err.Error(), "negatívnu hodnotu") {
		t.Fatalf("negative metric value accepted: %v", err)
	}
}

// TestInvariantsValidateUnknownWaiverMetric verifies the unknown-metric waiver
// guard (typo in a waiver must not silently disable the ratchet).
func TestInvariantsValidateUnknownWaiverMetric(t *testing.T) {
	base := testBaseline()
	base.Waivers = []waiver{{Metric: "typo_metric", Issue: 349, Expires: "2026-12-31"}}
	if err := validateBaseline(base); err == nil || !strings.Contains(err.Error(), "neznáma metrika") {
		t.Fatalf("waiver with unknown metric accepted: %v", err)
	}
}

// TestInvariantsFindWaiverEdgeCases verifies the two waiver lookup branches
// the existing tests do not reach: an unparseable expiry (treated as expired,
// never as valid) and first-waiver-wins ordering.
func TestInvariantsFindWaiverEdgeCases(t *testing.T) {
	today := testToday()

	malformed := []waiver{{Metric: metricReasonMarkers, Issue: 349, Expires: "soon"}}
	if status, note := findWaiver(malformed, metricReasonMarkers, today); status != waiverExpired || !strings.Contains(note, "neplatný dátum") {
		t.Fatalf("findWaiver(malformed date) = (%v, %q), want expired with invalid-date note", status, note)
	}

	mixed := []waiver{
		{Metric: metricReasonMarkers, Issue: 348, Expires: "2026-01-01"},
		{Metric: metricReasonMarkers, Issue: 349, Expires: "2027-01-01"},
	}
	if status, note := findWaiver(mixed, metricReasonMarkers, today); status != waiverExpired || !strings.Contains(note, "#348") {
		t.Fatalf("findWaiver(mixed) = (%v, %q), want the first (expired #348) waiver to win", status, note)
	}
}

// TestInvariantsWriteTableCapColumn verifies that a baseline carrying a hard
// cap renders it in the table (the -print path has no baseline, so the cap
// column formatting is otherwise untested).
func TestInvariantsWriteTableCapColumn(t *testing.T) {
	base := testBaseline()
	var buf bytes.Buffer
	writeTable(&buf, testMeasurements(), &base, []string{"reason_markers 41 > baseline 40 — waiver #349"})
	out := buf.String()
	if !strings.Contains(out, "2000") || !strings.Contains(out, "600") {
		t.Fatalf("cap column not rendered: %s", out)
	}
	if !strings.Contains(out, "waiver: reason_markers") {
		t.Fatalf("applied waiver line not rendered: %s", out)
	}
}

// TestInvariantsMeasureStageErrors verifies that each measurement stage fails
// loudly when the repository layout is broken, and that measureAll propagates
// the stage error instead of emitting partial numbers.
func TestInvariantsMeasureStageErrors(t *testing.T) {
	t.Run("missing agentloop directory", func(t *testing.T) {
		root := t.TempDir()
		if _, err := reasonMarkers(root); err == nil || !strings.Contains(err.Error(), "agentloop dir") {
			t.Fatalf("reasonMarkers(missing dir) = %v", err)
		}
		if _, err := measureAll(root); err == nil {
			t.Fatal("measureAll accepted a root without internal/core/agentloop")
		}
	})

	t.Run("missing decision file", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "internal", "core", "agentloop"), 0o750); err != nil {
			t.Fatalf("mkdir agentloop: %v", err)
		}
		if _, err := decisionPoints(root); err == nil {
			t.Fatal("decisionPoints accepted a root without the decision files")
		}
		if _, err := measureAll(root); err == nil {
			t.Fatal("measureAll accepted a root without the decision files")
		}
	})

	t.Run("unparseable internal source for status mutators", func(t *testing.T) {
		root := t.TempDir()
		// Valid decision files so decisionPoints succeeds and statusMutators is
		// the stage that fails (AST parse of a broken internal/ source).
		for _, rel := range decisionFiles {
			path := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatalf("mkdir decision file dir: %v", err)
			}
			if err := os.WriteFile(path, []byte("package agentloop\n"), 0o600); err != nil {
				t.Fatalf("write decision file: %v", err)
			}
		}
		broken := filepath.Join(root, "internal", "broken.go")
		if err := os.WriteFile(broken, []byte("package broken\nfunc {"), 0o600); err != nil {
			t.Fatalf("write broken internal source: %v", err)
		}
		if _, err := statusMutators(root); err == nil || !strings.Contains(err.Error(), "walk") {
			t.Fatalf("statusMutators(unparseable source) = %v", err)
		}
		if _, err := measureAll(root); err == nil {
			t.Fatal("measureAll accepted an unparseable internal source")
		}
	})

	t.Run("unreadable agentloop source", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "internal", "core", "agentloop")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir agentloop: %v", err)
		}
		bad := filepath.Join(dir, "broken.go")
		if err := os.WriteFile(bad, []byte("package agentloop\n"), 0o000); err != nil {
			t.Fatalf("write unreadable file: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(bad, 0o600) })
		if os.Geteuid() == 0 {
			t.Skip("running as root - permission bits do not block reads")
		}
		if _, err := reasonMarkers(root); err == nil || !strings.Contains(err.Error(), "read broken.go") {
			t.Fatalf("reasonMarkers(unreadable source) = %v", err)
		}
	})
}

// TestInvariantsCollectReasonLiterals verifies the literal collector ignores
// comment lines and only harvests snake-case literals from testable lines.
func TestInvariantsCollectReasonLiterals(t *testing.T) {
	seen := map[string]struct{}{}
	collectReasonLiterals(strings.Join([]string{
		`// slog.String("reason", "commented_out_marker")`,
		`slog.String("reason", "live_marker")`,
		`const b = "no_marker_keyword_here"`,
	}, "\n"), seen)
	if _, ok := seen["commented_out_marker"]; ok {
		t.Fatal("collector harvested a literal from a comment line")
	}
	if _, ok := seen["live_marker"]; !ok {
		t.Fatalf("collector missed the live literal: %v", seen)
	}
}

// TestInvariantsCountStatusAssignments verifies the AST mutator counter:
// a RootCause.Status assignment counts, other assignments do not, and a parse
// error surfaces (never a silent zero).
func TestInvariantsCountStatusAssignments(t *testing.T) {
	dir := t.TempDir()
	src := fmt.Sprintf("package p\n\nfunc f() {\n\t%s\n\tx := 1\n\t_ = x\n}\n", "r.RootCause.Status = \"PROVEN\"")
	path := filepath.Join(dir, "mut.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}
	if got, err := countStatusAssignments(path); err != nil || got != 1 {
		t.Fatalf("countStatusAssignments = (%d, %v), want (1, nil)", got, err)
	}

	broken := filepath.Join(dir, "broken.go")
	if err := os.WriteFile(broken, []byte("package p\nfunc {"), 0o600); err != nil {
		t.Fatalf("write broken source: %v", err)
	}
	if _, err := countStatusAssignments(broken); err == nil {
		t.Fatal("countStatusAssignments accepted an unparseable file")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
