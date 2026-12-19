// Test cmd adaptra degradácie ingestu (requirement): odber degradácií je
// zapojený a počuteľný — WARN so structuredmi nízkokardinálnymi údajmi, nikdy
// ticho (F-101 DS-04, §2.10 riadok Loki).
//
// Žiadne DB, žiadny Loki, žiadny telemetry.Init: buffer logger stačí —
// adaptér je len prevod ingest.Degradation → záznam slog.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// compile-proof: adaptér plní seam, inak by main.go s wiringom nekompiloval.
var _ ingest.DegradationListener = lokiDegradationLog{}

func TestLokiDegradationLogWarnsNeverSilent(t *testing.T) {
	buf := &bytes.Buffer{}
	lokiDegradationLog{log: slog.New(slog.NewJSONHandler(buf, nil))}.Degraded(
		context.Background(),
		ingest.Degradation{
			Source:  "orbit-dev",
			Window:  ingest.Window{From: time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC), To: time.Date(2026, 9, 6, 10, 20, 0, 0, time.UTC)},
			Skipped: 4000,
			At:      time.Date(2026, 9, 6, 10, 20, 5, 0, time.UTC),
			Reason:  "loki_limit_exhausted_subchunk_ladder",
		})

	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &rec); err != nil {
		t.Fatalf("zaznam nie je citatelny JSON: %v — %q", err, buf.String())
	}
	if rec["level"] != "WARN" {
		t.Errorf("level = %v, chcelo sa WARN (degradácia nie je INFO)", rec["level"])
	}
	for field, want := range map[string]any{
		"source":           "orbit-dev",
		"skipped_estimate": float64(4000),
		"reason":           "loki_limit_exhausted_subchunk_ladder",
	} {
		if rec[field] != want {
			t.Errorf("%s = %v, chcelo sa %v", field, rec[field], want)
		}
	}
	for _, field := range []string{"window", "at", "msg"} {
		if v, ok := rec[field].(string); !ok || v == "" {
			t.Errorf("pole %s chýba alebo je prázdne: %q", field, buf.String())
		}
	}
}

func TestLokiDegradationLogNilLoggerFallsBackToDefault(t *testing.T) {
	// nil logger = slog.Default(), nie panika: montáž s vynechaným Loggerom
	// nesmie shodiť worker uprostred degradácie (worker musí prežiť).
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil logger panikoal: %v", r)
		}
	}()
	lokiDegradationLog{}.Degraded(context.Background(), ingest.Degradation{Source: "orbit-dev"})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
