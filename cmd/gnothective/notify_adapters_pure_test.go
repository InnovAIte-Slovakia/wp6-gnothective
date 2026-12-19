// CT-1 SESSION B DELIVERABLE 10 — čisté a polčisté väzby notify
// adaptera, ktoré D1/D2 nechali nedosiahnuté. Sú to posledné miesta, kde
// notifikácia rozhoduje O OBSAHU a PRÍJEMCOVI bez I/O hranice: medián závažnosti
// kopy, triage kategória z anchorov, príznak fals-positive, kroky riekania z
// reportu, dedup kategórii a zaradenie do fronty doručenia. Chyba tu nie je
// pád — chyba je ticho zlý obsah alebo zlý príjemca (posielame človekovi).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestSystemSeverityMedianWiring — medián závažnosti kopy (E-03b členovia →
// E-02 inštancie). Dva omyly sú tu fatálne: medián z prázdnej kopy by dal
// zámernú nulu, ktorú tier klasifikátor vyhodnotí ako „nízká závažnosť";
// a viacnapočítaný člen by dvihol prioritu.
func TestSystemSeverityMedianWiring(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clusterID := store.NewID()
	low, high, crit := store.NewID(), store.NewID(), store.NewID()

	problems := &wiringSeverityProblemRepo{byID: map[string]store.ProblemInstance{
		low.String():  {ID: low, SeverityMedian: store.Text("low")},
		high.String(): {ID: high, SeverityMedian: store.Text("high")},
		crit.String(): {ID: crit, SeverityMedian: store.Text("critical")},
	}}
	clusters := &ct10Clusters{
		members: map[string][]pgtype.UUID{clusterID.String(): {low, high, crit}},
	}
	sup := systemSeverityMedian(clusters, problems)

	t.Run("chybujúce vstupy musia byť prázdny medián bez chyby", func(t *testing.T) {
		for name, sup := range map[string]severityMedianSupplier{
			"nil kopy":      systemSeverityMedian(nil, problems),
			"nil inštancie": systemSeverityMedian(clusters, nil),
		} {
			got, err := sup(ctx, clusterID.String())
			if got != "" || err != nil {
				t.Errorf("%s: %q/%v, chcem \"\"/nil (inertný supplier, nie chyba)", name, got, err)
			}
		}
		got, err := sup(ctx, "")
		if got != "" || err != nil {
			t.Errorf("prázdne ID kopy: %q/%v, chcem \"\"/nil", got, err)
		}
	})

	t.Run("nekorektné UUID a zlyhanie čítania musia vrátiť chybu", func(t *testing.T) {
		if _, err := sup(ctx, "nie-uuid"); err == nil {
			t.Error("nekorektné UUID musí byť chyba (nie prázdny medián — ten je platná hodnota)")
		}
		failing := &ct10Clusters{listErr: errors.New("downtime")}
		if _, err := systemSeverityMedian(failing, problems)(ctx, clusterID.String()); err == nil {
			t.Error("zlyhanie ListMembers musí prejsť nahor (inak by tier padol na nulový medián)")
		}
	})

	t.Run("medián troch členov je prostredná závažnosť", func(t *testing.T) {
		got, err := sup(ctx, clusterID.String())
		if err != nil {
			t.Fatalf("medián: %v", err)
		}
		if got != "high" {
			t.Errorf("medián z {low,high,critical} = %q, chcem high", got)
		}
	})

	t.Run("chýbajúca inštancia nesmie dvihnúť medián", func(t *testing.T) {
		missing := store.NewID()
		sparse := &ct10Clusters{members: map[string][]pgtype.UUID{
			clusterID.String(): {low, high, missing},
		}}
		got, err := systemSeverityMedian(sparse, problems)(ctx, clusterID.String())
		if err != nil {
			t.Fatalf("sparse medián: %v", err)
		}
		if got != "low" && got != "high" {
			t.Errorf("medián z {low,high,neznáma} = %q, chcem low alebo high (nie critical)", got)
		}
	})
}

// TestTriageCategoryFromAnchors — kategória problému z anchorov (E-02 kotvy).
// Deterministická klasifikácia je vstup pre routing (infra vs AI vlastník) aj
// pre obsah — preto musí byť tabuľkovo overená, nie len „niečo vráti".
func TestTriageCategoryFromAnchors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		anchors []domain.Anchor
		want    string
	}{
		{"dns", []domain.Anchor{{Type: "err", Value: "dial tcp: ENOTFOUND api"}}, "dns"},
		{"dns resolve", []domain.Anchor{{Type: "err", Value: "EAI_AGAIN x"}}, "dns"},
		{"conn refused", []domain.Anchor{{Type: "err", Value: "connect ECONNREFUSED 10.0.0.1"}}, "conn"},
		{"conn reset", []domain.Anchor{{Type: "err", Value: "read ECONNRESET"}}, "conn"},
		{"pipe", []domain.Anchor{{Type: "err", Value: "write EPIPE"}}, "conn"},
		{"auth", []domain.Anchor{{Type: "err", Value: "HTTP 401 unauthorized"}}, "auth"},
		{"forbidden", []domain.Anchor{{Type: "err", Value: "403 FORBIDDEN"}}, "auth"},
		{"certs", []domain.Anchor{{Type: "err", Value: "x509 certificate signed by unknown authority"}}, "certs"},
		{"http5xx", []domain.Anchor{{Type: "err", Value: "upstream 502 bad gateway"}}, "http5xx"},
		{"rate limit", []domain.Anchor{{Type: "err", Value: "429 too many requests"}}, "http5xx"},
		{"k8s", []domain.Anchor{{Type: "k8s", Value: "pod/nginx-7 CrashLoopBackOff"}}, "k8s"},
		{"host", []domain.Anchor{{Type: "host", Value: "node-3"}}, "net"},
		{"ip", []domain.Anchor{{Type: "ip", Value: "10.1.2.3"}}, "net"},
		{"svc len generic", []domain.Anchor{{Type: "svc", Value: "api"}}, "generic"},
		{"prázdne ankery", nil, "generic"},
		{"err anchor mimo vzoru", []domain.Anchor{{Type: "err", Value: "custom failure"}}, "generic"},
		// Priorita: err kotvy rozhoduje pred k8s/host (dns chyba na kope je dns,
		// nie k8s — inak by routing hádzal sieťové chyby na infra tím).
		{"err má prednosť pred k8s", []domain.Anchor{{Type: "k8s", Value: "pod/x"}, {Type: "err", Value: "ECONNREFUSED"}}, "conn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := triageCategoryOf(tc.anchors); got != tc.want {
				t.Errorf("kategória = %q, chcem %q", got, tc.want)
			}
		})
	}
}

// TestDigestFalsePositiveFlagFromIncorrectFeedback — fpFor: kopa je fals-positive
// práve vtedy, keď niekto ohodnotil investigáciu ratingom „incorrect". Nil feedback,
// neplatné ID a zlyhanie čítania MUSIA byť false — fals-positive mylná
// pravda by vyraďovala kopy z digestu (tichá strata signálu).
func TestDigestFalsePositiveFlagFromIncorrectFeedback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clusterID, invID := store.NewID(), store.NewID()
	invs := &fakeDigestInvestigations{byCluster: map[string][]store.Investigation{
		clusterID.String(): {{ID: invID, ProblemClusterID: clusterID}},
	}}

	t.Run("bez spätnej väzby je žiadna kopa fals-positive", func(t *testing.T) {
		src := notifyDigestSource{investigations: invs}
		if src.fpFor(ctx, clusterID, nil) {
			t.Error("nil feedback musí byť false (inak by digest s práznou DB vyprázdnil)")
		}
		if (notifyDigestSource{}).fpFor(ctx, pgtype.UUID{}, nil) {
			t.Error("nil repo + neplatnée UUID musí byť false")
		}
		if src.fpFor(ctx, pgtype.UUID{}, nil) {
			t.Error("neplatnée (nil) UUID kopy musí byť false")
		}
		noInv := notifyDigestSource{feedback: feedbackFunc(
			func(context.Context, string) ([]domain.InvestigationFeedbackView, error) {
				return []domain.InvestigationFeedbackView{{Rating: notify.RatingIncorrect}}, nil
			})}
		if noInv.fpFor(ctx, clusterID, nil) {
			t.Error("bez investigation repository musí byť false (nie panika)")
		}
	})

	t.Run("incorrect rating označí kopu", func(t *testing.T) {
		var gotID string
		fb := feedbackFunc(func(_ context.Context, investigationID string) ([]domain.InvestigationFeedbackView, error) {
			gotID = investigationID
			return []domain.InvestigationFeedbackView{{Rating: notify.RatingIncorrect}}, nil
		})
		if !(notifyDigestSource{investigations: invs, feedback: fb}).fpFor(ctx, clusterID, nil) {
			t.Fatal("incorrect rating MUSÍ označiť kopu ako fals-positive")
		}
		if gotID != invID.String() {
			t.Errorf("feedback čítaný pre %q, chcem %q (investigácia patrí kope)", gotID, invID.String())
		}
	})

	t.Run("confirmed a partial nie sú fals-positive", func(t *testing.T) {
		fb := feedbackFunc(func(context.Context, string) ([]domain.InvestigationFeedbackView, error) {
			return []domain.InvestigationFeedbackView{
				{Rating: notify.RatingConfirmed}, {Rating: notify.RatingPartial},
			}, nil
		})
		if (notifyDigestSource{investigations: invs, feedback: fb}).fpFor(ctx, clusterID, nil) {
			t.Error("len incorrect je fals-positive (inak by hodnotenie umlčalo digest)")
		}
	})

	t.Run("zlyhanie čítania nesmie mylne označiť kopu", func(t *testing.T) {
		fb := feedbackFunc(func(context.Context, string) ([]domain.InvestigationFeedbackView, error) {
			return nil, errors.New("downtime")
		})
		if (notifyDigestSource{investigations: invs, feedback: fb}).fpFor(ctx, clusterID, nil) {
			t.Error("chyba repository musí byť false (best-effort), nie fals-positive")
		}
	})
}

// TestTierReportStepsFromJSON — kroky riekania idú do obsahu správy z
// materializovaného reportu („1–3 jasné kroky"). Poškodene JSON
// NESMIE pripraviť notifikaciu o kroky natvrdo ani zhodiť hook.
func TestTierReportStepsFromJSON(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	invID := store.NewID()
	steps := []string{"restart podu", "overit disk"}
	raw, err := json.Marshal(map[string]any{"proposed_solution": map[string]any{"steps": steps}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	w := notifyTierWiring{reports: &fakeReportRepo{existing: &store.Report{JSON: raw}}}
	if got := w.reportBody(ctx, invID.String()).Steps; !slices.Equal(got, steps) {
		t.Errorf("kroky = %v, chcem %v", got, steps)
	}

	for name, ww := range map[string]notifyTierWiring{
		"nil report repository": {},
		"bez investigácie":      {reports: &fakeReportRepo{existing: &store.Report{JSON: raw}}},
		"nekorektné UUID":       {reports: &fakeReportRepo{existing: &store.Report{JSON: raw}}},
		"zlyhanie čítania":      {reports: &fakeReportRepo{getErr: errors.New("downtime")}},
		"poškodene JSON":        {reports: &fakeReportRepo{existing: &store.Report{JSON: []byte("{not json")}}},
	} {
		var id string
		switch name {
		case "bez investigácie":
			id = ""
		case "nekorektné UUID":
			id = "nie-uuid"
		default:
			id = invID.String()
		}
		if got := ww.reportBody(ctx, id).Steps; len(got) != 0 {
			t.Errorf("%s: kroky = %v, chcem prázdne (best-effort, nie chyba)", name, got)
		}
	}
}

// TestPreserveTier1MedianKeepsBaseline — medián baseline sa MUSÍ dediť z
// predchádzajúceho stavu, keď ho nová klasifikácia nenamenila. Strata baseline
// by spôsobila, že cooldown a tier decisions počítajú z nuly (falošný „nový"
// problém pri každom opakovani).
func TestPreserveTier1MedianKeepsBaseline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newFakeTierStateRepo()
	repo.rows["c1"] = store.NotificationTierState{ClusterID: "c1", LastSeverityMedian: "critical"}
	a := tierStateAdapter{repo: repo}

	t.Run("nový medián sa nesmie prepísať starým", func(t *testing.T) {
		got, err := a.preserveTier1Median(ctx, "c1", notify.TierState{LastSeverityMedian: "low"})
		if err != nil {
			t.Fatalf("preserve: %v", err)
		}
		if got.LastSeverityMedian != "low" {
			t.Errorf("medián = %q, chcem low (nový má prednosť)", got.LastSeverityMedian)
		}
	})

	t.Run("prázdny medián dedí baseline", func(t *testing.T) {
		got, err := a.preserveTier1Median(ctx, "c1", notify.TierState{})
		if err != nil {
			t.Fatalf("preserve dedenia: %v", err)
		}
		if got.LastSeverityMedian != "critical" {
			t.Errorf("medián = %q, chcem critical z predchádzajúceho riadku", got.LastSeverityMedian)
		}
	})

	t.Run("neznáma kopa nie je chyba", func(t *testing.T) {
		got, err := a.preserveTier1Median(ctx, "neexistuje", notify.TierState{})
		if err != nil {
			t.Errorf("ErrNotFound musí byť ticho (nová kopa), dostali sme %v", err)
		}
		if got.LastSeverityMedian != "" {
			t.Errorf("medián = %q, chcem prázdny baseline", got.LastSeverityMedian)
		}
	})

	t.Run("skutočná chyba musí prejsť nahor", func(t *testing.T) {
		failing := tierStateAdapter{repo: &fakeTierStateRepo{getErr: errors.New("downtime")}}
		if _, err := failing.preserveTier1Median(ctx, "c1", notify.TierState{}); err == nil {
			t.Error("zlyhanie DB musí byť chyba (inak by baseline zmizol ticho)")
		}
	})
}

// TestApplyClusterCategoryDedupsAndSorts — kategória kopy patrí do množiny
// kategórii kontextu (routing AI vs infra). Duplicitná kategória sa nesmie
// zdvojnásobiť a množina musí byť utriedená — inak je obsah správy
// nedeterministický medzi dvoma rovnakými incidente.
func TestApplyClusterCategoryDedupsAndSorts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clusterID := store.NewID()

	t.Run("kategória sa spojí s kategóriami členov a utriedi", func(t *testing.T) {
		l := notifyPayloadLoader{clusters: &ct10Clusters{
			category: map[string]string{clusterID.String(): "k8s"},
		}}
		nctx := domain.NotificationContext{MemberCategories: []string{"net", "k8s"}}
		l.applyClusterCategory(ctx, clusterID, &nctx)
		if want := []string{"k8s", "net"}; !slices.Equal(nctx.MemberCategories, want) {
			t.Errorf("kategórie = %v, chcem %v (dedup + sort)", nctx.MemberCategories, want)
		}
	})

	t.Run("prázdna kategória kopy nemení kontext", func(t *testing.T) {
		l := notifyPayloadLoader{clusters: &ct10Clusters{category: map[string]string{clusterID.String(): ""}}}
		nctx := domain.NotificationContext{MemberCategories: []string{"net"}}
		l.applyClusterCategory(ctx, clusterID, &nctx)
		if !slices.Equal(nctx.MemberCategories, []string{"net"}) {
			t.Errorf("kategórie = %v, chcem {net} bez zmeny", nctx.MemberCategories)
		}
	})

	t.Run("zlyhanie čítania kopy kontext nezmení", func(t *testing.T) {
		l := notifyPayloadLoader{clusters: &ct10Clusters{getErr: errors.New("downtime")}}
		nctx := domain.NotificationContext{MemberCategories: []string{"net"}}
		l.applyClusterCategory(ctx, clusterID, &nctx)
		if !slices.Equal(nctx.MemberCategories, []string{"net"}) {
			t.Errorf("kategórie = %v, chcem {net} (best-effort, nie pád alebo strata)", nctx.MemberCategories)
		}
	})
}

// TestInsertOutboxOnEmittedTier1 — jediné miesto, kde emit vstúpi do fronty
// doručenia (E-23). Invarianty s produktovou cenou: priorita MUSÍ sedieť nad
// tierom (tier1 nikdy nesmie čakať za digestom), prvý pokus je okamžitý
// (next_attempt_at = created_at), príjemcovia nesmú ostať prázdni (správa
// bez príjemcu visí vo fronte navečno) a chybný zápis MUSÍ ostať len
// WARN (fronta je best-effort, notifikácia nesmie zhodiť emit).
func TestInsertOutboxOnEmittedTier1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	in := notify.TierInput{
		Now:            now,
		SeverityMedian: "critical",
		Ctx: domain.NotificationContext{
			ClusterID: "c1", Services: []string{"api"},
			MaxSeverity: domain.SeverityCritical, RootCauseStatus: domain.RootCauseProven,
		},
	}
	dec := notify.TierDecision{Tier: notify.Tier1, Result: notify.ResultEmitted}

	t.Run("bez fronty sa preskočí bez chyby", func(t *testing.T) {
		w := notifyTierWiring{now: fixedNow(now)}
		w.insertOutbox(ctx, "inv-1", dec, in, invLogger{log: nilLoggerSlog()})
	})

	t.Run("tier1 s obsahom je zaradený s prioritou 0 a okamžitým pokusom", func(t *testing.T) {
		ob := &ct10Outbox{}
		w := notifyTierWiring{
			outbox: ob, now: fixedNow(now),
			authority: notify.AuthorityConfig{ServiceOwners: map[string]string{"api": "owner@ashlin"}},
		}
		w.insertOutbox(ctx, "inv-1", dec, in, invLogger{log: nilLoggerSlog()})

		if ob.calls != 1 {
			t.Fatalf("inserts = %d, chcem 1", ob.calls)
		}
		rec := ob.last
		if rec.Tier != notify.Tier1 || rec.Priority != notify.OutboxPriority(notify.Tier1) {
			t.Errorf("tier/priorita = %s/%d, chcem %s/%d", rec.Tier, rec.Priority, notify.Tier1, notify.OutboxPriority(notify.Tier1))
		}
		if !rec.CreatedAt.Equal(now) || !rec.NextAttemptAt.Equal(now) {
			t.Errorf("created/next = %s/%s, chcem oba %s (prvý pokus okamžitý)", rec.CreatedAt, rec.NextAttemptAt, now)
		}
		if strings.TrimSpace(rec.Subject) == "" || strings.TrimSpace(rec.Body) == "" {
			t.Errorf("predmet/telo sú prázdne (%q/%q) — emit musí niesť obsah", rec.Subject, rec.Body)
		}
		if !slices.Contains(rec.Recipients, "owner@ashlin") {
			t.Errorf("príjemcovia = %v, chcem owner@ashlin (bez príjemcu by správa visela vo fronte)", rec.Recipients)
		}
	})

	t.Run("zlyhanie zápisu je WARN, nie pád", func(t *testing.T) {
		logs, lg := ct8Buf()
		ob := &ct10Outbox{err: errors.New("fronta nedostupná")}
		w := notifyTierWiring{outbox: ob, now: fixedNow(now)}
		w.insertOutbox(ctx, "inv-1", dec, in, invLogger{log: lg})
		if !strings.Contains(logs.String(), "outboxu zlyhalo") {
			t.Errorf("zaradenie do fronty musí byť WARN počuteľné, log: %s", ct8Trim(logs.String()))
		}
	})

	t.Run("emit bez obsahu je WARN a žiadny riadok fronty", func(t *testing.T) {
		logs, lg := ct8Buf()
		ob := &ct10Outbox{}
		w := notifyTierWiring{outbox: ob, now: fixedNow(now)}
		w.insertOutbox(ctx, "inv-1", notify.TierDecision{Tier: notify.Tier2, Result: notify.ResultDeferredRetry},
			in, invLogger{log: lg})
		if ob.calls != 0 {
			t.Errorf("inserts = %d, chcem 0 (žiadny obsah = žiadna správa)", ob.calls)
		}
		if !strings.Contains(logs.String(), "bez obsahu") {
			t.Errorf("preskočenie musí byť WARN (inak je zmiznuty emit tichý), log: %s", ct8Trim(logs.String()))
		}
	})
}

// TestUnprovenSurvivorsPayload — C11: pri UNPROVEN nesie payload
// survivorov s ich citáciami; slovník survivorov rozhoduje
// agentloop.IsSurvivingHypothesisStatus (žiadna druhá definícia v adaptéri).
// Non-UNPROVEN verdikt payload NEČÍTA (zero-diff starých notifikácií),
// poškodený/prázdny report.json = prázdny zoznam (úprimná degradácia).
// unprovenSurvivorRawReport — report.json fixture pre C11 testy: survivor
// slovník (ACTIVE/survived/PROVEN), eliminovaná hypotéza a duplicitné citácie.
const unprovenSurvivorRawReport = `{"hypotheses":[
		{"id":"hyp-2","text":"model free text A","status":"ACTIVE","evidence_ids":["ev-2","ev-1","ev-2"]},
		{"id":"hyp-1","text":"model free text B","status":"survived","evidence_ids":[""]},
		{"id":"hyp-3","text":"model free text C","status":"ELIMINATED","evidence_ids":["ev-9"]},
		{"id":"hyp-4","text":"model free text D","status":"PROVEN","evidence_ids":["ev-4"]}
	]}`

func TestUnprovenSurvivorsPayload(t *testing.T) {
	t.Parallel()
	raw := []byte(unprovenSurvivorRawReport)

	got := unprovenSurvivors(domain.RootCauseUnproven, raw)
	assertUnprovenSurvivorIDs(t, got)
	assertUnprovenSurvivorsDeterministic(t, got, raw)
	assertNonUnprovenNoSurvivors(t, raw)
	assertDegradedReportNoSurvivors(t)
}

// assertUnprovenSurvivorIDs — poradie survivorov + triedené dedup citácie.
func assertUnprovenSurvivorIDs(t *testing.T, got []domain.Survivor) {
	t.Helper()
	want := []domain.Survivor{
		{ID: "hyp-2", EvidenceIDs: []string{"ev-1", "ev-2"}},
		{ID: "hyp-1", EvidenceIDs: []string{}},
		{ID: "hyp-4", EvidenceIDs: []string{"ev-4"}},
	}
	if len(got) != len(want) {
		t.Fatalf("survivori = %d, chcem %d (%+v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i].ID != want[i].ID {
			t.Fatalf("survivor[%d].ID = %q, chcem %q", i, got[i].ID, want[i].ID)
		}
		if !slices.Equal(got[i].EvidenceIDs, want[i].EvidenceIDs) {
			t.Fatalf("survivor[%d].EvidenceIDs = %v, chcem %v (sorted dedup, prázdne vyhodené)",
				i, got[i].EvidenceIDs, want[i].EvidenceIDs)
		}
	}
}

// assertUnprovenSurvivorsDeterministic — dva behy = rovnaký payload.
func assertUnprovenSurvivorsDeterministic(t *testing.T, got []domain.Survivor, raw []byte) {
	t.Helper()
	again := unprovenSurvivors(domain.RootCauseUnproven, raw)
	for i := range got {
		if got[i].ID != again[i].ID || !slices.Equal(got[i].EvidenceIDs, again[i].EvidenceIDs) {
			t.Fatalf("payload nie je deterministický: %+v vs %+v", got, again)
		}
	}
}

// assertNonUnprovenNoSurvivors — non-UNPROVEN stav sa neparsuje vôbec
// (zero-diff starých notifikácií).
func assertNonUnprovenNoSurvivors(t *testing.T, raw []byte) {
	t.Helper()
	for _, status := range []string{domain.RootCauseProven, domain.RootCauseUnresolved, domain.RootCauseEliminatedAll, ""} {
		if s := unprovenSurvivors(status, raw); len(s) != 0 {
			t.Fatalf("status %q nesmie niesť survivors: %+v", status, s)
		}
	}
}

// assertDegradedReportNoSurvivors — poškodený / prázdny report.json = prázdny
// zoznam, nikdy pád.
func assertDegradedReportNoSurvivors(t *testing.T) {
	t.Helper()
	for name, doc := range map[string][]byte{
		"malformed": []byte(`{"hypotheses":`),
		"empty":     []byte("   "),
		"nil":       nil,
	} {
		if s := unprovenSurvivors(domain.RootCauseUnproven, doc); len(s) != 0 {
			t.Fatalf("%s report.json: payload = %+v, chcem prázdny zoznam", name, s)
		}
	}
}

// TestSortedUniqueIDs — deterministický obsah notifikácie: prázdne ID sa
// zahadzuje, duplicity zlúčia, výsledok je lexikograficky triedený.
func TestSortedUniqueIDs(t *testing.T) {
	t.Parallel()
	got := sortedUniqueIDs([]string{"e-2", "", "e-1", "e-2", "e-10"})
	if want := []string{"e-1", "e-10", "e-2"}; !slices.Equal(got, want) {
		t.Fatalf("sortedUniqueIDs = %v, chcem %v", got, want)
	}
	if got := sortedUniqueIDs(nil); len(got) != 0 {
		t.Fatalf("nil vstup = prázdny výsledok, got %v", got)
	}
	// Vstup sa nemutuje (adapter drží pôvodné poradie reportu).
	in := []string{"b", "a"}
	_ = sortedUniqueIDs(in)
	if !slices.Equal(in, []string{"b", "a"}) {
		t.Fatalf("vstupný slice sa nesmie pretriediť: %v", in)
	}
}

// TestContentBodyRendersValuableFindNotes — C11: telo správy nesie
// Notes v sekcii „ČO SA DEJE" (explicitná veta o hlbšom prieskume + survivor
// riadky), pred krokmi. Bez Notes sa skladba nemení — iba sekcie (review finding S2).
func TestContentBodyRendersValuableFindNotes(t *testing.T) {
	t.Parallel()
	c := &notify.Content{
		Notes:  []string{notify.ContentValuableFindNote, "survivor hyp-1: dôkazy ev-1"},
		Steps:  []string{"krok 1"},
		UILink: "https://ui.example/investigations/c1",
	}
	c.Fields[0] = "f1"
	c.Fields[2] = "f3"

	want := "WHAT IS HAPPENING\nf1\nf3\n" + notify.ContentValuableFindNote +
		"\nsurvivor hyp-1: dôkazy ev-1\nWHAT TO CHECK\n- krok 1\n" +
		"Detail: https://ui.example/investigations/c1"
	if got := contentBody(c); got != want {
		t.Fatalf("telo s Notes = %q, chcem %q", got, want)
	}

	// Bez Notes: rovnaké sekcie, žiadna veta cenného nálezu.
	plain := &notify.Content{Steps: c.Steps, UILink: c.UILink}
	plain.Fields[0] = "f1"
	plain.Fields[2] = "f3"
	wantPlain := "WHAT IS HAPPENING\nf1\nf3\nWHAT TO CHECK\n- krok 1\n" +
		"Detail: https://ui.example/investigations/c1"
	if got := contentBody(plain); got != wantPlain {
		t.Fatalf("telo bez Notes = %q, chcem %q", got, wantPlain)
	}
	if strings.Contains(contentBody(plain), notify.ContentValuableFindNote) {
		t.Fatal("bežné telo nesmie niesť vetu cenného nálezu")
	}
}

// ------------------------------------------------------------- pomôcky ------

// ct10Clusters — ClusterRepository len s ListMembers/Get (zvyšok rozhrania nie
// je v teste), s riaditeľnými chybami.
type ct10Clusters struct {
	store.ClusterRepository

	members  map[string][]pgtype.UUID
	category map[string]string
	listErr  error
	getErr   error
}

func (f *ct10Clusters) ListMembers(_ context.Context, clusterID pgtype.UUID) ([]store.ClusterMember, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	ids := f.members[clusterID.String()]
	out := make([]store.ClusterMember, 0, len(ids))
	for _, id := range ids {
		out = append(out, store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: id})
	}
	return out, nil
}

func (f *ct10Clusters) Get(_ context.Context, clusterID pgtype.UUID) (store.ProblemCluster, error) {
	if f.getErr != nil {
		return store.ProblemCluster{}, f.getErr
	}
	return store.ProblemCluster{ID: clusterID, Category: f.category[clusterID.String()]}, nil
}

// ct10Outbox — notify.OutboxInserter s posledným záznamom a počítadlom.
type ct10Outbox struct {
	calls int
	last  notify.OutboxInsert
	err   error
}

func (o *ct10Outbox) InsertOutbox(_ context.Context, rec notify.OutboxInsert) error {
	o.calls++
	o.last = rec
	return o.err
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (Q8 C11: TestUnprovenSurvivorsPayload — survivor slovník cez agentloop, triedené citácie, non-UNPROVEN/degradovaný JSON bez payloadu; TestSortedUniqueIDs; TestContentBodyRendersValuableFindNotes — Notes za poľami, zero-diff bez Notes)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (S5b: TestUnprovenSurvivorsPayload split na assert helpery + fixture const — gocognit 16 → <15, odstránená duplicitná assertion, správanie nezmenené)
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
