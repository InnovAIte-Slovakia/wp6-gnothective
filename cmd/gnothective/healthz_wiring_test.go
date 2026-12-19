package main

// requirement S3: healthz F-803 montáž v newReadAPIServer pri chýbajúcom
// DB poole (bootStore zlyhal → s.pool == nil). store.NewRepos(nil) vracia ne-nil
// Outbox wrapper nad nil db (repos.go:90), takže bez guardu by adapterov
// HealthStatus scrape panicol na nil poole (OutboxDepth/OldestPendingSeconds
// volajú r.db.QueryRow nad nil *pgxpool.Pool). Guard kľúčený na s.pool == nil
// montuje nil outbox rozhranie — adapterov vlastný guard `a.outbox == nil`
// vynechá outbox polia a /healthz ostáva 200 (kube liveness, §2.10).

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestNewReadAPIServerNilPoolHealthz — DEFECT PATH: nil DB pool. Montáž musí
// uspieť (healthz namontovaný), scrape /healthz nesmie panicnúť, musí vrátiť 200
// a vynechať outbox polia (outbox_depth / oldest_pending_seconds / pending_count).
//
// Regresná hodnota: na ne-guardovanej verzii je repos.Outbox ne-nil wrapper nad
// nil db, adapterov `a.outbox == nil` guard nespustí, HealthStatus zavolá
// r.db.QueryRow nad nil pool → panic. net/http panic v handleri spojenie
// roztrhne — klient vidí EOF, prípadne HTTP 500; /healthz teda nevráti 200 a
// asercia status==200 padne. Guard
// (s.pool == nil → nil outbox rozhranie) vynechá outbox polia a drží 200.
func TestNewReadAPIServerNilPoolHealthz(t *testing.T) {
	tgt := newBareTarget(t)
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	cfg := ct7AppCfg()
	cfg.TriageAvgInvestigationHours = 0.33

	// rest-of-wiring je reálny (telemetry, deps registry, domain config,
	// runtime, flow inventory); jediný defektný vstup je pool == nil.
	s := serveStage{
		ctx: t.Context(), logger: discardLogger(), appCfg: cfg, pool: nil, tel: tgt.tel,
		stop: func() {},
	}
	srv, code, ok := newReadAPIServer(readServerArgs{
		s: s, cfg: serveDomainConfig(cfg, cfg.Runtime()), metricsHandler: nil,
		rt: cfg.Runtime(), flows: newFlowInventory(cfg), flowAck: nil, depsReg: reg,
	})
	if !ok || code != 0 || srv == nil {
		t.Fatalf("newReadAPIServer(nil pool) = srv %v code %d ok %v, chcem montáž úspech", srv, code, ok)
	}

	front := httptest.NewServer(srv.Handler)
	t.Cleanup(front.Close)

	resp, err := front.Client().Get(front.URL + "/healthz")
	if err != nil {
		t.Fatalf("/healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz = %d, chcem 200 (kube liveness nesmie klesnúť na nil poole)", resp.StatusCode)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /healthz body: %v", err)
	}

	// Guard vyvolal adapterov `a.outbox == nil` return-early: outbox polia
	// aggregátora HealthStatus ostávajú neprečítané (bezpečné nuly, žiadny dotaz
	// do neexistujúcej DB). healthResponseFrom (internal, mimo scope) ich síce
	// serializuje ako pointery-na-nulu, ale hodnota 0 (nie panic/500) dokazuje,
	// že guard spustil a liveness ostala 200.
	var body struct {
		Status               string  `json:"status"`
		Service              string  `json:"service"`
		OutboxDepth          int     `json:"outbox_depth"`
		OldestPendingSeconds float64 `json:"oldest_pending_seconds"`
		PendingCount         int     `json:"pending_count"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal /healthz: %v (teleso: %s)", err, raw)
	}
	if body.Status != "ok" {
		t.Errorf("status = %q, chcem ok", body.Status)
	}
	if body.Service != domain.ServiceName {
		t.Errorf("service = %q, chcem %q", body.Service, domain.ServiceName)
	}
	if body.OutboxDepth != 0 || body.OldestPendingSeconds != 0 || body.PendingCount != 0 {
		t.Errorf("outbox polia nie sú bezpečné nuly (adapterov guard nespustil?): depth=%d secs=%g count=%d",
			body.OutboxDepth, body.OldestPendingSeconds, body.PendingCount)
	}
}

// TestReposOutboxNilTrap — dokumentačná kotva guard dôvodu: store.NewRepos(nil)
// vracia NE-nil Outbox wrapper nad nil db (repos.go:90), zatiaľ čo store.Repos{}
// (nulová hodnota) má Outbox priamo nil. Guard preto kľúčuje na s.pool == nil,
// nie na repos.Outbox — inak by sa ne-nil wrapper nad nil db považoval za platný
// a scrape by panicol na r.db.QueryRow.
func TestReposOutboxNilTrap(t *testing.T) {
	if store.NewRepos(nil).Outbox == nil {
		t.Fatal("store.NewRepos(nil).Outbox je nil — guard predpokladá ne-nil wrapper (repos.go:90)")
	}
	if (store.Repos{}).Outbox != nil {
		t.Fatal("store.Repos{}.Outbox nie je nil — očakávam priamo nil (bezpečná cesta)")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
