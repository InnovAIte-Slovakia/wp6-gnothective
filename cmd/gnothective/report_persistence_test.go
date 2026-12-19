// review finding, S-M2 (AK-2) — testy signálu report_save_failed
// metrika (bounded reason), healthz dep report_persistence (15 min okno,
// /healthz VŽDY 200), audit_log záznam z chybovej vetvy reportSinkAdapter.Save.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// TestReportSaveFailureReason — bounded reason vocabular: SQLSTATE 5-znakový
// kód ak je extrahovateľný (aj z error chainu), inak pevný token "unknown".
// Raw error text sa NIKDY nesmie stať labelom (§2.8 kardinalita).
func TestReportSaveFailureReason(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"SQLSTATE priamo (incident 92e1d556)", &pgconn.PgError{Code: "42703"}, "42703"},
		{"SQLSTATE v error chainu", fmt.Errorf("store: report insert: %w", &pgconn.PgError{Code: "23505"}), "23505"},
		{"bez SQLSTATE", errors.New("boom: raw text sa nesmie stať labelom"), "unknown"},
		{"nil chyba", nil, "unknown"},
		{"nestandardný kód (voľný text)", &pgconn.PgError{Code: "not-a-code"}, "unknown"},
		{"krátky kód", &pgconn.PgError{Code: "42"}, "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := reportSaveFailureReason(tc.err); got != tc.want {
				t.Fatalf("reason = %q, chcem %q", got, tc.want)
			}
		})
	}
}

// TestReportPersistenceSignalState — healthz dep stav: žiadne zlyhanie → ok,
// zlyhanie v okne → down, zlyhanie staršie ako okno → ok (zotavenie časom).
// Nil receiver = ok (nil-seam: minimal binárka bez signálu).
func TestReportPersistenceSignalState(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	now := base
	sig := newReportPersistenceSignal(nil)
	sig.now = func() time.Time { return now }

	if got := sig.State(); got != "ok" {
		t.Fatalf("bez zlyhania state = %q, chcem ok", got)
	}

	sig.OnReportSaveFailure(t.Context(), &pgconn.PgError{Code: "42703"})
	if got := sig.State(); got != "down" {
		t.Fatalf("po zlyhaní state = %q, chcem down", got)
	}

	// Tesne pred koncom okna ešte down (hranica okna je exkluzívna).
	now = base.Add(reportPersistenceWindow - time.Second)
	if got := sig.State(); got != "down" {
		t.Fatalf("v okne state = %q, chcem down", got)
	}

	// Po okne → ok (žiadny reset flag, zotavenie je časové).
	now = base.Add(reportPersistenceWindow)
	if got := sig.State(); got != "ok" {
		t.Fatalf("po okne state = %q, chcem ok", got)
	}

	var nilSig *reportPersistenceSignal
	if got := nilSig.State(); got != "ok" {
		t.Fatalf("nil receiver state = %q, chcem ok (nil-seam)", got)
	}
	nilSig.OnReportSaveFailure(t.Context(), errors.New("boom")) // nesmie panicnúť
}

// TestReportPersistenceMetricCountsByReason — counter
// gnothective_report_save_failures_total MUSÍ mať bounded label reason:
// dva rôzne SQLSTATE kódy = dve série (nie zliate), chyba bez SQLSTATE =
// "unknown". Sčítanie po labeloch dokazuje kardinalitu podľa vocabulary.
func TestReportPersistenceMetricCountsByReason(t *testing.T) {
	t.Parallel()
	tgt := newBareTarget(t)
	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	sig := newReportPersistenceSignal(m)

	sig.OnReportSaveFailure(t.Context(), &pgconn.PgError{Code: "42703"})
	sig.OnReportSaveFailure(t.Context(), &pgconn.PgError{Code: "42703"})
	sig.OnReportSaveFailure(t.Context(), errors.New("boom"))

	ex := parseExposition(t, tgt.scrape(t))
	if typ, ok := ex.familyType(telemetry.MetricReportSaveFailuresTotal); !ok {
		t.Fatalf("chýba counter %s, scrape obsahuje %v", telemetry.MetricReportSaveFailuresTotal, ex.familyNames())
	} else if typ != "counter" {
		t.Errorf("druh family = %q, chcem counter", typ)
	}

	byReason := map[string]float64{}
	for _, s := range ex.samplesNamed(telemetry.MetricReportSaveFailuresTotal) {
		if s.labels["reason"] == "" {
			t.Errorf("vzorka bez labelu reason: %+v", s.labels)
		}
		byReason[s.labels["reason"]] += s.value
	}
	if byReason["42703"] != 2 {
		t.Errorf("reason=42703 = %v, chcem 2 (SQLSTATE z error chainu)", byReason["42703"])
	}
	if byReason["unknown"] != 1 {
		t.Errorf("reason=unknown = %v, chcem 1 (chyba bez SQLSTATE)", byReason["unknown"])
	}
}

// TestHealthStatusAdapterReportPersistenceRow — healthz agregát nesie riadok
// report_persistence za deps registry: zlyhanie v okne → down, po okne → ok.
func TestHealthStatusAdapterReportPersistenceRow(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	now := base
	sig := newReportPersistenceSignal(nil)
	sig.now = func() time.Time { return now }
	adapter := healthStatusAdapter{report: sig}

	if got := depState(adapter.HealthStatus(), reportPersistenceDepName); got != "ok" {
		t.Fatalf("bez zlyhania dep = %q, chcem ok", got)
	}

	sig.OnReportSaveFailure(t.Context(), &pgconn.PgError{Code: "42703"})
	if got := depState(adapter.HealthStatus(), reportPersistenceDepName); got != "down" {
		t.Fatalf("po zlyhaní dep = %q, chcem down", got)
	}

	now = base.Add(reportPersistenceWindow + time.Second)
	if got := depState(adapter.HealthStatus(), reportPersistenceDepName); got != "ok" {
		t.Fatalf("po okne dep = %q, chcem ok", got)
	}

	// Nil signál = riadok sa nepridáva (starý tvar agregátu).
	if got := depState(healthStatusAdapter{}.HealthStatus(), reportPersistenceDepName); got != "" {
		t.Fatalf("nil signál dep = %q, chcem žiadny riadok", got)
	}
}

// TestHealthzReportPersistenceDownStill200 — LIVENESS INVARIANT (§2.10
// api/health.go: /healthz NIKDY nepadá na závislostiach): dep report_persistence
// v stave down musí byť VIDITEĽNÝ v tele, ale HTTP kód ostáva 200 (kube
// liveness nesmie reštartovať pod kvôli stratenej perzistencii reportov).
func TestHealthzReportPersistenceDownStill200(t *testing.T) {
	tgt := newBareTarget(t)
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	cfg := ct7AppCfg()

	sig := newReportPersistenceSignal(nil)
	sig.OnReportSaveFailure(t.Context(), &pgconn.PgError{Code: "42703"})

	s := serveStage{
		ctx: t.Context(), logger: discardLogger(), appCfg: cfg, pool: nil, tel: tgt.tel,
		stop: func() {}, report: sig,
	}
	srv, code, ok := newReadAPIServer(readServerArgs{
		s: s, cfg: serveDomainConfig(cfg, cfg.Runtime()), metricsHandler: nil,
		rt: cfg.Runtime(), flows: newFlowInventory(cfg), flowAck: nil, depsReg: reg,
	})
	if !ok || code != 0 || srv == nil {
		t.Fatalf("newReadAPIServer = srv %v code %d ok %v, chcem montáž úspech", srv, code, ok)
	}

	front := httptest.NewServer(srv.Handler)
	t.Cleanup(front.Close)

	resp, err := front.Client().Get(front.URL + "/healthz")
	if err != nil {
		t.Fatalf("/healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz = %d, chcem 200 (liveness invariant — dep down sa reportuje v tele)",
			resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /healthz body: %v", err)
	}
	var body struct {
		Status string            `json:"status"`
		Deps   map[string]string `json:"deps"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal /healthz: %v (teleso: %s)", err, raw)
	}
	if body.Status != "ok" {
		t.Errorf("status = %q, chcem ok (liveness)", body.Status)
	}
	if got := body.Deps[reportPersistenceDepName]; got != "down" {
		t.Errorf("deps[%s] = %q, chcem down (signál tichej straty reportov chýba); deps=%v",
			reportPersistenceDepName, got, body.Deps)
	}
}

// TestReportSinkSaveFailureWritesAudit — E-14: chybová vetva Save zapíše
// audit_log riadok (investigation kontext), úspešný Save NIE. Reason v
// mutation je bounded (rovnaká vocabulary ako metrický label).
func TestReportSinkSaveFailureWritesAudit(t *testing.T) {
	t.Parallel()
	invID := store.NewID().String()

	failing := &fakeReportRepo{getErr: fmt.Errorf("store: report get: %w", &pgconn.PgError{Code: "42703"})}
	audit := &fakeAuditRepository{}
	sink := newReportSink(failing, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	sink.audit = audit

	if err := sink.Save(context.Background(), invID, agentloop.FinalReport{}); err == nil {
		t.Fatal("Save s chybou repo: očakávam chybu")
	}
	if audit.createCalls != 1 {
		t.Fatalf("audit Create volaný %d×, chcem 1 (každé zlyhanie Save)", audit.createCalls)
	}
	entry := audit.createArg
	if entry.Subject != invID {
		t.Errorf("audit subject = %q, chcem investigation id %q", entry.Subject, invID)
	}
	if entry.Mutation != reportSaveFailureMutationPrefix+"42703" {
		t.Errorf("audit mutation = %q, chcem %q (bounded reason carrier)",
			entry.Mutation, reportSaveFailureMutationPrefix+"42703")
	}
	if entry.Role != reportSaveAuditRole || entry.Endpoint != reportSaveAuditEndpoint {
		t.Errorf("audit role/endpoint = %q/%q, chcem %q/%q",
			entry.Role, entry.Endpoint, reportSaveAuditRole, reportSaveAuditEndpoint)
	}
	if entry.Email != "" || entry.PayloadHash != "" {
		t.Errorf("audit email/payload_hash = %q/%q, chcem prázdne (background, žiadne telo)",
			entry.Email, entry.PayloadHash)
	}
	if entry.Ts.IsZero() {
		t.Error("audit ts je nulový, chcem timestamp zlyhania")
	}

	// Úspešný Save → žiadny audit záznam.
	okAudit := &fakeAuditRepository{}
	okSink := newReportSink(&fakeReportRepo{}, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	okSink.audit = okAudit
	if err := okSink.Save(context.Background(), store.NewID().String(), agentloop.FinalReport{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if okAudit.createCalls != 0 {
		t.Fatalf("úspešný Save zapísal %d audit záznamov, chcem 0", okAudit.createCalls)
	}
}

// depState — stav riadku agregátu podľa mena; "" = riadok chýba.
func depState(st api.HealthStatus, name string) string {
	for _, d := range st.Deps {
		if d.Name == name {
			return d.State
		}
	}
	return ""
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
