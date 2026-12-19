// Read API adaptéry nad store.Repos (requirement §4.5).
//
// Kompozičný koreň je JEDINÉ miesto, kde sa store stretáva s api (api nesmie
// importovať store — readapi.go hlavička). Rovnaký režim ako idempotencyStore
// (idempotency.go), orbitEnvStore (orbit.go), lokiPullStore (lokipull.go) a
// problemQueue (capacity.go): adaptér mapuje typy, nepridáva logiku;
// jediný kontrolný bod je kompilácia (compile-time asserts pod importmi).
//
// Dva druhy mostíkov:
//   - S1 read rozhrania (store.EventReadRepository, ProblemReadRepository,
//     InvestigationReadRepository) nie sú na poliach Repos (tie nesú plné
//     pisárske rozhrania) — typu-assertujeme ich na bežiacich Pgx inštanciách.
//     Store drží compile-time assert (_ EventReadRepository =
//     (*PgxEventRepository)(nil)), takže assert je v produkcii vždy pravdivý;
//     readAPIOptions predsa len zlyhá hlasne (chyba, nie tichá nepritomnosť
//     rout — kultúra cursorGuard).
//   - stats: kompozícia CountCreatedBetween/CountQueue (requirement) + StatsReader
//     agregáty (repo_stats.go) + L5 kapacitný read-model (triage slider,
//     ThroughputPerHour, CatchUpETA — jediná normatívna definícia, F-209).
//
// Honestita (zdokumentovaná v decision record)
//   - arrival_rate_per_hour = priamy odčet CountCreatedBetween(now-1h, now],
//     NIE EWMA L5 dohľadu (ten žije vnútri supervisor trackeru, neexportuje
//     stav) — pre D12 "príchodová rýchlosť" stačí pravdivý odčet okna;
//   - backlog_eta nulový ⇒ pole sa v odpovedi vynechá (CatchUpETA ok=false:
//     rastúcu frontu nefarbíme konkrétnym časom);
//   - ack list číta E-10 celú (ListActive bez SQL keysetu): tabuľa je
//     viazaná na muty (stovky riadkov), filter kind/expires_before + kľúčen
//     (expires_at,id) sú in-memory; precedens MaxInt32 limitu = capacity.go.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// Compile-time kontrakty: každý adaptér plní práve svoj api seam (D1-D8/D11/D12).
var (
	_ api.AnomalyReadProvider         = anomalyReadAdapter{}
	_ api.ProblemReadProvider         = problemReadAdapter{}
	_ api.InvestigationReadProvider   = investigationReadAdapter{}
	_ api.AcknowledgementReadProvider = ackReadAdapter{}
	_ api.StatsReadProvider           = statsReadAdapter{}
	_ api.InvestigationFeedbackStore  = (*investigationFeedbackStoreAdapter)(nil)
)

// statsArrivalWindow — okna priameho odčtu príchodov do fronty pre D12
// (1 hodina: hodnota je priamo "za hodinu", delenie 1 je identita).
const statsArrivalWindow = time.Hour

// limit32 — limit prichádza vždy ako výstup parseReadLimit (rozsah 1..200,
// nula/hranice sú pinované kontraktovými testmi) alebo ako fixná konštanta
// handleru (problemClusterLookupLimit = 8). Explicitné ohraničenie je obrana
// do hĺbky a viditeľný dôkaz pre gosec G115 (CWE-190): žiadny tichý prepad
// nie je možný — rozsah mimo [1,200] sa vráti na bezpečné defaulty (parsing
// v handleri túto vetu nikdy neumožní).
func limit32(n int) int32 {
	switch {
	case n < 1:
		return 50
	case n > 200:
		return 200
	default:
		return int32(n)
	}
}

// readAPIOptions — montáž read seam-ov pre api.Server (requirement).
//
// Vracia chybu, KEĎ store repository nesú S1 read rozhrania: v produkcii
// nemožné (compile-time assert v repo_readapi.go viaže Pgx typy), ale ticho
// bez rout by bol klamlivý úspech — kompozičný koreň to oznámi fatálne.
func readAPIOptions(repos store.Repos, slider triage.ConcurrencySlider,
	avgHours float64) ([]api.ServerOption, error) {
	eventRead, okEv := repos.Events.(store.EventReadRepository)
	problemRead, okPr := repos.Problems.(store.ProblemReadRepository)
	invRead, okIr := repos.Investigations.(store.InvestigationReadRepository)
	if !okEv || !okPr || !okIr {
		return nil, fmt.Errorf("cmd: read API montáž: store repository nesú read rozhrania (events=%v problems=%v investigations=%v)",
			okEv, okPr, okIr)
	}
	// UI-16: signály statusbandu nesie read repozitár problémov.
	// Podmienené (nil seam = statusband NEZNÁMY, D3), aby montáž nepadala kvôli
	// doplnkovému dashboardovému čítaniu — PgxProblemRepository ho vždy nesie.
	dashboardSignals, okSig := repos.Problems.(store.DashboardSignalsRepository)

	opts := []api.ServerOption{
		api.WithAnomalyReader(anomalyReadAdapter{read: eventRead, get: repos.Events}),
		api.WithProblemReader(problemReadAdapter{read: problemRead, get: repos.Problems, clus: repos.Clusters}),
		api.WithInvestigationReader(investigationReadAdapter{
			read: invRead, inv: repos.Investigations, hyp: repos.Hypotheses,
			ev: repos.Evidence, mem: repos.InvestigationMemory, rep: repos.Reports,
		}),
		api.WithAcknowledgementReader(ackReadAdapter{acks: repos.Acks, now: time.Now}),
		// UI-11: item-bound excerpt dôkazu pre GUI popover
		// (GET /review-queue/{id}/evidence/{evid} + /investigations/{id}/evidence/{evid}).
		// repos.EvidenceExcerpt je vždy namontovaný (NewRepos, tá istá Pgx
		// inštancia ako Evidence) — žiadny „prázdny excerpt" stav nevzniká.
		api.WithEvidenceExcerptReader(evidenceExcerptAdapter{
			rq: repos.ReviewQueue, inv: repos.Investigations, ev: repos.EvidenceExcerpt,
		}),
		api.WithStatsReader(statsReadAdapter{
			repos: repos, slider: slider, avgHours: avgHours, now: time.Now,
		}),
		// UI-16: signály statusbandu (čerstvosť, expirácia, P1 bez
		// investigácie, top služba, verdikty dnes) — R6 snapshot nad tou istou
		// DB. Montáž je podmienená (pod okom nižšie), aby doplnkové dashboardové
		// čítanie neblokovalo boot; nil seam = statusband NEZNÁMY (D3).
		// requirement: feedback seam nad E-08 (migration 000009). repos.Feedback
		// je vždy nenulový (NewRepos ho montuje vždy, repos.go:119), takže montujeme
		// bez podmienky — route sa aj tak NEREGISTRUJE kým je seam v api nil (server.go
		// guard `s.feedback != nil`), takže neexistuje „prázdny feedback".
		api.WithInvestigationFeedbackStore(newInvestigationFeedbackStoreAdapter(repos)),
	}
	// UI-16: signály statusbandu sa montujú len keď ich repozitár
	// nesie (podmienené, viď komentár vyššie) — inak ostáva s.signals nil
	// a statusband hlási NEZNÁMY (úprimná absencia, D3).
	if okSig {
		opts = append(opts, api.WithDashboardSignals(dashboardSignalsAdapter{signals: dashboardSignals}))
	}
	// UI-16 bod 4: band verdiktných riadkov nesie ten istý read
	// repozitár problémov (D1 klasifikácia klastra) — montáž podmienená ako
	// signály; bez nej riadky úprimne nesú „—" (D3).
	if verdictBands, okBands := repos.Problems.(store.VerdictBandRepository); okBands {
		opts = append(opts, api.WithVerdictBands(verdictBands))
	}
	// requirement: SSE stream montáž. Nil-guard: stream sa namontuje len
	// keď store nesie zdroj eventov (repos.InvEvents). Bez zdroja option
	// NEmontujeme → s.stream ostáva nil → route sa NEREGISTRUJE (server.go:231,
	// guard `s.stream != nil`), takže neexistuje „prázdny prúd" (handler by na
	// nil repos.InvEvents padol). Mapper (S3 E-16→SSE transformácia) a lístky
	// (S1 single-use) idú spolu so zdrojom; bez lístkov handler → 500 (hlasné,
	// nie tichá ilúzia funkčného prúdu). Subjekt pre-auth odvodí sám handler z
	// requestu (identityFromRequest = anonymousSubject, requirement prinesie skutočnú
	// identitu); Mint aj Consume idú cez tú istú hodnotu, takže lístok sedí.
	if repos.InvEvents != nil {
		opts = append(opts,
			api.WithStreamEventSource(newStreamEventSourceAdapter(repos)),
			api.WithStreamEventMapper(api.NewStreamEventMapper()),
			api.WithStreamTicketStore(api.NewStreamTicketStore(time.Now)),
		)
	}
	return opts, nil
}

// ---- mapovacie pomocníci (store → api, kanonický text cez seam) ------------

// uuidText — pgtype.UUID → kanonický lowercase text; neplatný (NULL) = "".
// (pgtype cez seam netekkne — text je jazyk api, readapi.go hlavička.)
func uuidText(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return id.String()
}

// tsVal — pgtype.Timestamptz → time.Time (NULL = nulový čas).
func tsVal(t pgtype.Timestamptz) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time.UTC()
}

// textVal — pgtype.Text → string (NULL = "").
func textVal(t pgtype.Text) string {
	if !t.Valid {
		return ""
	}
	return t.String
}

// uuidTexts — []pgtype.UUID → kanonické texty (NULL prvky sa vypustia).
// Použité pre eliminated_by (UI-14): protidôkaz eliminácie sa
// zobrazuje ako zoznam evidence ID, nie ako pgtype.
func uuidTexts(ids []pgtype.UUID) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id.Valid {
			out = append(out, id.String())
		}
	}
	return out
}

// quotedEvidenceTexts — hypothesis.quoted_evidence (jsonb pole textov, 000032)
// → []string. Prázdny/neplatný dokument ⇒ nil: protidôkaz sa v GUI degraduje na
// „neuložený", nikdy nevznikne falošný snippet (úprimná absencia).
func quotedEvidenceTexts(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// ---- E-01 anomalies (D1/D2/D5) ----------------------------------------------

type anomalyReadAdapter struct {
	read store.EventReadRepository
	get  store.EventRepository
}

func (a anomalyReadAdapter) ListAnomalies(ctx context.Context, q api.AnomalyListQuery) ([]api.AnomalyRow, error) {
	cur, err := toStoreCursor(q.After)
	if err != nil {
		return nil, err
	}
	rows, err := a.read.ListAnomalies(ctx, store.AnomalyQuery{
		Flow: q.Flow, Level: q.Level, Since: q.Since, Until: q.Until,
		Limit: limit32(q.Limit), Cursor: cur,
	})
	if err != nil {
		return nil, err
	}
	return mapAnomalyRows(rows), nil
}

func (a anomalyReadAdapter) GetAnomaly(ctx context.Context, id string) (api.AnomalyRow, bool, error) {
	uid, err := store.ParseUUID(id)
	if err != nil {
		return api.AnomalyRow{}, false, err
	}
	ev, err := a.get.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.AnomalyRow{}, false, nil
		}
		return api.AnomalyRow{}, false, err
	}
	return toAnomalyRow(ev), true, nil
}

func (a anomalyReadAdapter) ListOccurrences(ctx context.Context, fingerprint string,
	q api.OccurrenceListQuery) ([]api.AnomalyRow, error) {
	cur, err := toStoreCursor(q.After)
	if err != nil {
		return nil, err
	}
	rows, err := a.read.ListOccurrences(ctx, fingerprint, store.OccurrenceQuery{
		Limit: limit32(q.Limit), Cursor: cur, Descending: q.Descending,
	})
	if err != nil {
		return nil, err
	}
	return mapAnomalyRows(rows), nil
}

func mapAnomalyRows(rows []store.OrbitEvent) []api.AnomalyRow {
	out := make([]api.AnomalyRow, 0, len(rows))
	for _, ev := range rows {
		out = append(out, toAnomalyRow(ev))
	}
	return out
}

func toAnomalyRow(ev store.OrbitEvent) api.AnomalyRow {
	return api.AnomalyRow{
		ID: uuidText(ev.ID), Ts: ev.Ts.UTC(), Flow: ev.Flow, FlowType: ev.FlowType,
		Source: ev.Source, Level: textVal(ev.Severity), Fingerprint: ev.Fingerprint,
		Truncated: ev.Truncated, Raw: json.RawMessage(ev.Raw),
	}
}

// ---- E-02/E-03 problems (D2/D3/D4) -------------------------------------------

type problemReadAdapter struct {
	read store.ProblemReadRepository
	get  store.ProblemRepository
	clus store.ClusterRepository
}

func (a problemReadAdapter) ListProblems(ctx context.Context, q api.ProblemListQuery) ([]api.ProblemRow, error) {
	cur, err := toStoreCursor(q.After)
	if err != nil {
		return nil, err
	}
	rows, err := a.read.ListProblems(ctx, store.ProblemQuery{
		State: q.State, Flow: q.Flow, EntityHost: q.EntityHost, EntityIP: q.EntityIP,
		Since: q.Since, Band: q.Band, Now: q.Now, Ascending: q.Ascending,
		// D2 okno + ⚑ filter MUSIA prejsť do SQL — inak by GUI
		// segment chip len vyzeral prepnutý a zoznam by ticho ukazoval všetko.
		TimeWindow: q.TimeWindow, ReviewOnly: q.ReviewOnly,
		Limit: limit32(q.Limit), Cursor: cur,
	})
	if err != nil {
		return nil, err
	}
	out := make([]api.ProblemRow, 0, len(rows))
	for _, p := range rows {
		out = append(out, toProblemRow(p))
	}
	return out, nil
}

// BandCounts — pravdivé P-band počty (D1) + D2 24h okná pre KPI
// store počíta COUNT(*), adaptér len prekladá int64 → int (cez countToInt,
// gosec G115 obrana do hĺbky).
func (a problemReadAdapter) BandCounts(ctx context.Context, now time.Time) (api.BandCounts, error) {
	c, err := a.read.BandCounts(ctx, now)
	if err != nil {
		return api.BandCounts{}, err
	}
	return api.BandCounts{
		P1: countToInt(c.P1), P2: countToInt(c.P2), P3: countToInt(c.P3), P4: countToInt(c.P4),
		Total: countToInt(c.Total), P1New24h: countToInt(c.P1New24h), P1Prev24h: countToInt(c.P1Prev24h),
	}, nil
}

// ChipCounts — pravdivé počty segment chipov zoznamu problémov
// D3): store počíta COUNT(*) v D2 okne (+ ⚑ filter) jedným grupovaným dotazom,
// adaptér len prekladá int64 → int.
func (a problemReadAdapter) ChipCounts(ctx context.Context, now time.Time,
	timeWindow string, reviewOnly bool) (api.ProblemChipCounts, error) {
	c, err := a.read.ChipCounts(ctx, now, timeWindow, reviewOnly)
	if err != nil {
		return api.ProblemChipCounts{}, err
	}
	return api.ProblemChipCounts{
		P1: countToInt(c.P1), P2: countToInt(c.P2), P3: countToInt(c.P3), P4: countToInt(c.P4),
		Total: countToInt(c.Total), Review: countToInt(c.Review),
	}, nil
}

// countToInt — int64 počítadlo → int s explicitnými hranicami (gosec G115
// obrana do hĺbky: počítadlá sú bounded počtom problémov; strop nenastane).
func countToInt(n int64) int {
	switch {
	case n < 0:
		return 0
	case n > math.MaxInt32:
		return math.MaxInt32
	default:
		return int(n)
	}
}

func (a problemReadAdapter) GetProblem(ctx context.Context, id string) (api.ProblemRow, bool, error) {
	uid, err := store.ParseUUID(id)
	if err != nil {
		return api.ProblemRow{}, false, err
	}
	p, err := a.get.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.ProblemRow{}, false, nil
		}
		return api.ProblemRow{}, false, err
	}
	return toProblemRow(p), true, nil
}

func (a problemReadAdapter) GetProblemByFingerprint(ctx context.Context, fingerprint string) (api.ProblemRow, bool, error) {
	p, err := a.get.GetByFingerprint(ctx, fingerprint)
	if err != nil {
		if isNotFound(err) {
			return api.ProblemRow{}, false, nil
		}
		return api.ProblemRow{}, false, err
	}
	return toProblemRow(p), true, nil
}

func (a problemReadAdapter) ClustersForProblem(ctx context.Context, problemID string,
	limit int) ([]api.ClusterRow, error) {
	uid, err := store.ParseUUID(problemID)
	if err != nil {
		return nil, err
	}
	rows, err := a.clus.ListClustersForInstance(ctx, uid, limit32(limit))
	if err != nil {
		return nil, err
	}
	out := make([]api.ClusterRow, 0, len(rows))
	for _, c := range rows {
		out = append(out, api.ClusterRow{
			ID: uuidText(c.ID), Category: c.Category,
			SharedAnchors: json.RawMessage(c.SharedAnchors),
			CreatedAt:     c.CreatedAt.UTC(), UpdatedAt: c.UpdatedAt.UTC(),
		})
	}
	return out, nil
}

func (a problemReadAdapter) ClusterMemberCount(ctx context.Context, clusterID string) (int64, error) {
	uid, err := store.ParseUUID(clusterID)
	if err != nil {
		return 0, err
	}
	return a.clus.MemberCount(ctx, uid)
}

func (a problemReadAdapter) ClusterProblemIDs(ctx context.Context, clusterID string) ([]string, error) {
	uid, err := store.ParseUUID(clusterID)
	if err != nil {
		return nil, err
	}
	members, err := a.clus.ListMembers(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(members))
	for _, m := range members {
		out = append(out, uuidText(m.ProblemInstanceID))
	}
	return out, nil
}

func toProblemRow(p store.ProblemInstance) api.ProblemRow {
	row := api.ProblemRow{
		ID: uuidText(p.ID), Fingerprint: p.Fingerprint,
		FirstSeen: p.FirstSeen.UTC(), LastSeen: p.LastSeen.UTC(),
		RecurrenceCount: int(p.RecurrenceCount), Severity: textVal(p.SeverityMedian),
		State: p.State, Anchors: json.RawMessage(p.Anchors),
		LastChange: p.LastChange.UTC(),
		// Verdict-first polia zoznamu (UI-7) — nulové pri cestách
		// ktoré ich nevyberajú (Get/detail), čo je zdokumentovaná konvencia.
		Band: p.Band, Verdict: textVal(p.Verdict), InvestigationState: textVal(p.InvestigationState),
		HasPendingReview: p.HasPendingReview,
		Occ24h:           int(p.Occ24h), OccPrev24h: int(p.OccPrev24h),
	}
	if p.PriorityScore != nil {
		v := *p.PriorityScore
		row.PriorityScore = &v
	}
	return row
}

// ---- E-04..E-07 investigations (D6/D7/D8) -------------------------------------

type investigationReadAdapter struct {
	read store.InvestigationReadRepository
	inv  store.InvestigationRepository
	hyp  store.HypothesisRepository
	ev   store.EvidenceRepository
	mem  store.InvestigationMemoryRepository
	rep  store.ReportRepository
}

func (a investigationReadAdapter) ListInvestigations(ctx context.Context,
	q api.InvestigationListQuery) ([]api.InvestigationRow, error) {
	var sq store.InvestigationQuery
	sq.State, sq.Verdict, sq.Since = q.State, q.Verdict, q.Since
	sq.Limit = limit32(q.Limit)
	if q.ProblemID != "" {
		uid, err := store.ParseUUID(q.ProblemID)
		if err != nil {
			return nil, err
		}
		sq.ProblemClusterID = uid
	}
	if q.AfterID != "" {
		uid, err := store.ParseUUID(q.AfterID)
		if err != nil {
			return nil, err
		}
		sq.CursorID = uid
	}
	rows, err := a.read.ListInvestigations(ctx, sq)
	if err != nil {
		return nil, err
	}
	out := make([]api.InvestigationRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, toInvestigationRow(r))
	}
	return out, nil
}

func (a investigationReadAdapter) GetInvestigation(ctx context.Context, id string) (api.InvestigationRow, bool, error) {
	uid, err := store.ParseUUID(id)
	if err != nil {
		return api.InvestigationRow{}, false, err
	}
	inv, err := a.inv.Get(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.InvestigationRow{}, false, nil
		}
		return api.InvestigationRow{}, false, err
	}
	// List row-ové pole (verdict join) tu nie je: detail číta report samostatne
	// (GetReport), D7 odpoveď verdict nepovinne nečínuje — prázdne pole je
	// pravdivé "zatiaľ bez verdiktu", nie "nezisteno".
	row := api.InvestigationRow{
		ID: uuidText(inv.ID), ProblemClusterID: uuidText(inv.ProblemClusterID),
		State: inv.State, Attempt: int(inv.Attempt),
		StartedAt: tsVal(inv.StartedAt), FinishedAt: tsVal(inv.FinishedAt),
		AgentModel: textVal(inv.AgentModel), VerifierModel: textVal(inv.VerifierModel),
		FallbackUsed: json.RawMessage(inv.FallbackUsed), StallReason: textVal(inv.StallReason),
		Budget: json.RawMessage(inv.Budget), BudgetUsed: json.RawMessage(inv.BudgetUsed),
		TokenCost: inv.TokenCost,
	}
	// data_limited (000031, requirement #177): CRUD riadok investigation príznak
	// nemá — jediný zdroj je E-07 report. Chyba čítania je chyba seamu
	// (hlasné 500, kultúra cursorGuard), NIKDY tiché false; bez reportu =
	// false (tá istá sémantika ako COALESCE v ListInvestigations join).
	rep, repErr := a.rep.GetByInvestigation(ctx, uid)
	if repErr != nil && !isNotFound(repErr) {
		return api.InvestigationRow{}, false, repErr
	}
	row.DataLimited = repErr == nil && rep.DataLimited
	return row, true, nil
}

func (a investigationReadAdapter) ListHypotheses(ctx context.Context,
	investigationID string) ([]api.HypothesisRow, error) {
	uid, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil, err
	}
	rows, err := a.hyp.ListByInvestigation(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := make([]api.HypothesisRow, 0, len(rows))
	for _, h := range rows {
		out = append(out, api.HypothesisRow{
			ID: uuidText(h.ID), Ord: int(h.Ord), Text: h.Text,
			Status: h.Status, EvidenceIDs: uuidTexts(h.EvidenceIDs),
			Reason:         textVal(h.Reason),
			EliminatedBy:   uuidTexts(h.EliminatedBy),
			QuotedEvidence: quotedEvidenceTexts(h.QuotedEvidence),
		})
	}
	return out, nil
}

func (a investigationReadAdapter) ListEvidence(ctx context.Context,
	investigationID string) ([]api.EvidenceRow, error) {
	uid, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil, err
	}
	rows, err := a.ev.ListByInvestigation(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := make([]api.EvidenceRow, 0, len(rows))
	for _, e := range rows {
		out = append(out, api.EvidenceRow{
			ID: uuidText(e.ID), Tool: e.Tool, Query: e.Query,
			Ts: e.Ts.UTC(), ResultHash: e.ResultHash,
			RawResult: json.RawMessage(e.RawResult),
		})
	}
	return out, nil
}

// ListInvestigationMemory — investigation_memory (000044, review finding
// AK-7): riadky v poradí zápisu (turn ASC) + odvodený P3 príznak FullBacked.
// Stav dôkazov sa číta jedným ListByInvestigation (plný = complete=true alebo
// full_loaded_at NOT NULL — rovnaký predikát ako S4 EvidenceFullBacked); mapa
// id → plný, fakt je full-backed len keď sú plné VŠETKY jeho dôkazy. Dôkaz
// chýbajúci v mape (napr. už zmazaný retentionom) = nie je plný — úprimne
// false, nikdy tichý true.
func (a investigationReadAdapter) ListInvestigationMemory(ctx context.Context,
	investigationID string) ([]api.MemoryRow, error) {
	uid, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil, err
	}
	rows, err := a.mem.ListByInvestigation(ctx, uid)
	if err != nil {
		return nil, err
	}
	evRows, err := a.ev.ListByInvestigation(ctx, uid)
	if err != nil {
		return nil, err
	}
	full := make(map[string]bool, len(evRows))
	for _, e := range evRows {
		full[uuidText(e.ID)] = e.Complete || e.FullLoadedAt.Valid
	}
	out := make([]api.MemoryRow, 0, len(rows))
	for _, m := range rows {
		ids := make([]string, 0, len(m.EvidenceIDs))
		backed := true
		for _, e := range m.EvidenceIDs {
			if !e.Valid {
				continue
			}
			key := e.String()
			ids = append(ids, key)
			if !full[key] {
				backed = false
			}
		}
		out = append(out, api.MemoryRow{
			Turn: int(m.Turn), Fact: m.Fact, EvidenceIDs: ids,
			FullBacked: backed && len(ids) > 0, CreatedAt: m.CreatedAt.UTC(),
		})
	}
	return out, nil
}

func (a investigationReadAdapter) GetReport(ctx context.Context,
	investigationID string) (api.ReportRow, bool, error) {
	uid, err := store.ParseUUID(investigationID)
	if err != nil {
		return api.ReportRow{}, false, err
	}
	r, err := a.rep.GetByInvestigation(ctx, uid)
	if err != nil {
		if isNotFound(err) {
			return api.ReportRow{}, false, nil
		}
		return api.ReportRow{}, false, err
	}
	row := api.ReportRow{
		ID: uuidText(r.ID), InvestigationID: uuidText(r.InvestigationID),
		RootCauseStatus: r.RootCauseStatus, Markdown: r.Markdown,
		Document: json.RawMessage(r.JSON), VerifierVerdict: textVal(r.VerifierVerdict),
		QuorumDegraded: r.QuorumDegraded, CreatedAt: r.CreatedAt.UTC(),
	}
	if r.Confidence.Valid {
		v := r.Confidence.Float64
		row.Confidence = &v
	}
	return row, true, nil
}

func toInvestigationRow(r store.InvestigationRow) api.InvestigationRow {
	return api.InvestigationRow{
		ID: uuidText(r.ID), ProblemClusterID: uuidText(r.ProblemClusterID),
		State: r.State, Attempt: int(r.Attempt),
		StartedAt: tsVal(r.StartedAt), FinishedAt: tsVal(r.FinishedAt),
		AgentModel: textVal(r.AgentModel), VerifierModel: textVal(r.VerifierModel),
		FallbackUsed: json.RawMessage(r.FallbackUsed), StallReason: textVal(r.StallReason),
		Budget: json.RawMessage(r.Budget), BudgetUsed: json.RawMessage(r.BudgetUsed),
		TokenCost:       r.TokenCost,
		RootCauseStatus: textVal(r.RootCauseStatus),
		VerifierVerdict: textVal(r.VerifierVerdict),
		DataLimited:     r.DataLimited,
	}
}

// ---- E-10 acknowledgements (D11) ----------------------------------------------

type ackReadAdapter struct {
	acks store.AcknowledgementRepository
	now  func() time.Time
}

// ListAcknowledgements — ListActive (ORDER BY expires_at, id = kľúčenová
// poradia D11) + in-memory filter kind/expires_before + kľúčen skip.
// MaxInt32 limit: E-10 je viazaná tabuľa mutov (precedens ListQueueOldest
// v capacity.go); triedenie reťazcov kanonických UUID je binárne korektné
// (rovnaká dĺžka, lowercase, rovnaká verzia).
func (a ackReadAdapter) ListAcknowledgements(ctx context.Context,
	q api.AcknowledgementListQuery) ([]api.AckRow, error) {
	rows, err := a.acks.ListActive(ctx, a.now().UTC(), math.MaxInt32)
	if err != nil {
		return nil, err
	}
	out := make([]api.AckRow, 0, q.Limit)
	for _, r := range rows {
		if q.Kind != "" && r.Kind != q.Kind {
			continue
		}
		if !q.ExpiresBefore.IsZero() && !r.ExpiresAt.Before(q.ExpiresBefore) {
			continue
		}
		if q.After != nil && !ackAfterCursor(q.After, r) {
			continue
		}
		out = append(out, api.AckRow{
			ID: uuidText(r.ID), Kind: r.Kind, Target: r.Target,
			TTLHours: int(r.TTLHours), Note: textVal(r.Note),
			CreatedBy: r.CreatedBy, ExpiresAt: r.ExpiresAt.UTC(),
		})
		if len(out) >= q.Limit {
			break
		}
	}
	return out, nil
}

// ackAfterCursor — prísne "za" pozíciu (expires_at, id): porovnanie času
// a pri rovnosti lexikálne porovnanie kanonických UUID textov (rovnaké
// poradie ako DB uuid triedenie).
func ackAfterCursor(c *api.ReadCursor, r store.Acknowledgement) bool {
	if !r.ExpiresAt.Equal(c.Ts) {
		return r.ExpiresAt.After(c.Ts)
	}
	return uuidText(r.ID) > c.ID
}

// ---- stats (D12) ---------------------------------------------------------------

type statsReadAdapter struct {
	repos    store.Repos
	slider   triage.ConcurrencySlider
	avgHours float64
	now      func() time.Time
}

// NewProblemCount — CountCreatedBetween (from, to]: pre denné dlaždice
// to hraničný okamih patrí do predchádzajúceho dňa (polootvorená mriežka
// requirement, zdokumentované v StatsDay OpenAPI — nie tichá zmena semantiky).
func (a statsReadAdapter) NewProblemCount(ctx context.Context, from, to time.Time) (int64, error) {
	return a.repos.Problems.CountCreatedBetween(ctx, from, to)
}

func (a statsReadAdapter) QueueDepth(ctx context.Context) (int64, error) {
	return a.repos.Problems.CountQueue(ctx)
}

// QueueSplit — split hĺbky fronty na clusterovateľné (≥1 typed host/ip/k8s
// kotva) vs ghost inštancie (CR-135-2). Iba mapovanie typov
// store.QueueSplit → api.QueueSplit; klasifikáciu robí store SQL (dopyt nad
// anchors jsonb), adaptér nepridáva logiku (rovnaký režim ako QueueDepth).
func (a statsReadAdapter) QueueSplit(ctx context.Context) (api.QueueSplit, error) {
	sp, err := a.repos.Problems.CountQueueSplit(ctx)
	if err != nil {
		return api.QueueSplit{}, err
	}
	return api.QueueSplit{Clusterable: sp.Clusterable, Ghost: sp.Ghost}, nil
}

func (a statsReadAdapter) VerdictStatsByDay(ctx context.Context, from, to time.Time) ([]api.VerdictDayRow, error) {
	rows, err := a.repos.Stats.VerdictStatsByDay(ctx, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]api.VerdictDayRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, api.VerdictDayRow{
			Day: r.Day, RootCauseStatus: r.RootCauseStatus,
			VerifierVerdict: r.VerifierVerdict, Reports: r.Reports,
		})
	}
	return out, nil
}

func (a statsReadAdapter) TokenCostByDay(ctx context.Context, from, to time.Time) ([]api.TokenCostDayRow, error) {
	rows, err := a.repos.Stats.TokenCostByDay(ctx, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]api.TokenCostDayRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, api.TokenCostDayRow{
			Day: r.Day, Investigations: r.Investigations, TokenCost: r.TokenCost,
		})
	}
	return out, nil
}

// Capacity — L5 kapacitný pohľad (F-209): slider + normatívna
// priepustnosť (triage.ThroughputPerHour) + priamy odčet príchodov za
// statsArrivalWindow + CatchUpETA. Chyba throughput (neplatný slider)
// sa NIKDY nekráti na nulu — ide cez seam error do 500 (tichá nula by
// naštartovala falošné ETA).
func (a statsReadAdapter) Capacity(ctx context.Context) (api.CapacityRow, error) {
	depth, err := a.repos.Problems.CountQueue(ctx)
	if err != nil {
		return api.CapacityRow{}, err
	}
	maxConcurrent := a.slider.MaxConcurrent()
	thr, err := triage.ThroughputPerHour(maxConcurrent, a.avgHours)
	if err != nil {
		return api.CapacityRow{}, err
	}
	now := a.now().UTC()
	arrivals, err := a.repos.Problems.CountCreatedBetween(ctx, now.Add(-statsArrivalWindow), now)
	if err != nil {
		return api.CapacityRow{}, err
	}
	arrivalPerHour := float64(arrivals) * float64(time.Hour) / float64(statsArrivalWindow)

	eta, hasETA := triage.CatchUpETA(now, int(depth), arrivalPerHour, thr)
	if !hasETA {
		eta = time.Time{} // pole sa vynechá — otvorené "nedohoniteľné" (F-209 doktrína)
	}
	return api.CapacityRow{
		MaxConcurrent: maxConcurrent, ThroughputPerHour: thr,
		ArrivalRatePerHour: arrivalPerHour, BacklogETA: eta,
	}, nil
}

// ---- zdieľané prevody ------------------------------------------------------------

// toStoreCursor — api.ReadCursor → store.KeysetCursor (nil stays nil =
// prvá strana). ID musí byť kanonický UUID: volajúci (handler) krájal
// pozíciu z námi podpísaného kurzora, nekanonický text je vnútorná chyba
// kódovania — ide seam-chybou do 500, nie do 400 (zákazník s tým nič nevie).
func toStoreCursor(c *api.ReadCursor) (*store.KeysetCursor, error) {
	if c == nil {
		return nil, nil
	}
	uid, err := store.ParseUUID(c.ID)
	if err != nil {
		return nil, fmt.Errorf("cmd: read cursor id: %w", err)
	}
	return &store.KeysetCursor{Ts: c.Ts, ID: uid}, nil
}

// isNotFound — jednotný not-found jazyk store (wrapNoRows → ErrNotFound).
func isNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}

// ---- Item-bound excerpt dôkazu (UI-11) --------------------------

// evidenceExcerptAdapter — api.EvidenceExcerptProvider nad store
// UI-11). Jediné miesto, kde sa api seam stretne s review_queue +
// investigation + evidence repository (vrstvenie §4.5: api nesmie
// importovať store). Väzbu `evidence.investigation_id` vynucuje STORE (SQL
// `WHERE id=$1 AND investigation_id=$2`), adaptér len prekladá stavy:
// ItemNotFound/Foreign → 404, Missing → 200 „dôkaz nedostupný".
type evidenceExcerptAdapter struct {
	rq  store.ReviewQueueRepository
	inv store.InvestigationRepository
	ev  store.EvidenceExcerptRepository
}

var _ api.EvidenceExcerptProvider = evidenceExcerptAdapter{}

// ReviewItemEvidenceExcerpt — review_queue.id → jeho investigation_id → dôkaz
// viazaný na tú investigáciu. Neznámy review bod = ItemNotFound (404); chyba
// čítania = hlasná chyba (handler → 500, nikdy falošný excerpt).
func (a evidenceExcerptAdapter) ReviewItemEvidenceExcerpt(ctx context.Context,
	reviewQueueID, evidenceID string) (api.EvidenceExcerpt, api.EvidenceExcerptStatus, error) {
	rqID, err := store.ParseUUID(reviewQueueID)
	if err != nil {
		return api.EvidenceExcerpt{}, api.EvidenceExcerptItemNotFound, nil
	}
	row, err := a.rq.Get(ctx, rqID)
	if err != nil {
		if isNotFound(err) {
			return api.EvidenceExcerpt{}, api.EvidenceExcerptItemNotFound, nil
		}
		return api.EvidenceExcerpt{}, api.EvidenceExcerptItemNotFound, err
	}
	return a.bound(ctx, row.InvestigationID, evidenceID)
}

// InvestigationEvidenceExcerpt — investigation.id → dôkaz viazaný naň.
// Neznáma investigácia = ItemNotFound (404; „neexistujúce item id ⇒ 404").
func (a evidenceExcerptAdapter) InvestigationEvidenceExcerpt(ctx context.Context,
	investigationID, evidenceID string) (api.EvidenceExcerpt, api.EvidenceExcerptStatus, error) {
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return api.EvidenceExcerpt{}, api.EvidenceExcerptItemNotFound, nil
	}
	if _, gerr := a.inv.Get(ctx, invID); gerr != nil {
		if isNotFound(gerr) {
			return api.EvidenceExcerpt{}, api.EvidenceExcerptItemNotFound, nil
		}
		return api.EvidenceExcerpt{}, api.EvidenceExcerptItemNotFound, gerr
	}
	return a.bound(ctx, invID, evidenceID)
}

// bound — spoločná väzbová časť oboch ciest: identita dôkazu sa vždy vráti
// (fragment nesie tool/ts/id aj v prázdnom stave), text len pri Bound.
func (a evidenceExcerptAdapter) bound(ctx context.Context, invID pgtype.UUID,
	evidenceID string) (api.EvidenceExcerpt, api.EvidenceExcerptStatus, error) {
	base := api.EvidenceExcerpt{EvidenceID: evidenceID, InvestigationID: uuidText(invID)}
	evID, err := store.ParseUUID(evidenceID)
	if err != nil {
		return base, api.EvidenceExcerptMissing, nil
	}
	ex, binding, err := a.ev.EvidenceExcerptBound(ctx, invID, evID)
	if err != nil {
		return base, api.EvidenceExcerptMissing, err
	}
	out := api.EvidenceExcerpt{
		EvidenceID: uuidText(ex.ID), InvestigationID: uuidText(ex.InvestigationID),
		Tool: ex.Tool, Ts: ex.Ts.UTC(), Text: ex.Text,
	}
	if out.EvidenceID == "" {
		out.EvidenceID = evidenceID
	}
	if out.InvestigationID == "" {
		out.InvestigationID = base.InvestigationID
	}
	switch binding {
	case store.EvidenceExcerptForeign:
		return out, api.EvidenceExcerptForeign, nil
	case store.EvidenceExcerptMissing:
		return out, api.EvidenceExcerptMissing, nil
	default:
		return out, api.EvidenceExcerptFound, nil
	}
}

// dashboardSignalsAdapter — most store → api pre signály statusbandu (issue
// #301/UI-16). Mapuje typy, nepridáva logiku (rovnaký režim ako ostatné
// adaptéry v tomto súbore).
type dashboardSignalsAdapter struct {
	signals store.DashboardSignalsRepository
}

var _ api.DashboardSignalsProvider = dashboardSignalsAdapter{}

// DashboardSignals — preklad store.DashboardSignals na api DTO; chyba sa
// propaguje (dashboard ju premení na úprimnú absenciu, nie na 500).
func (a dashboardSignalsAdapter) DashboardSignals(ctx context.Context, now time.Time) (api.DashboardSignals, error) {
	sig, err := a.signals.DashboardSignals(ctx, now)
	if err != nil {
		return api.DashboardSignals{}, err
	}
	return api.DashboardSignals{
		HasProblems:            sig.HasProblems,
		NewestLastSeen:         sig.NewestLastSeen,
		NearestReviewExpiry:    sig.NearestReviewExpiry,
		P1WithoutInvestigation: sig.P1WithoutInvestigation,
		TopService:             sig.TopService,
		TopServiceCount:        sig.TopServiceCount,
		TopServiceCount24h:     sig.TopServiceCount24h,
		VerdictsToday:          sig.VerdictsToday,
		VerdictMix:             sig.VerdictMix,
		InvestigationStates:    sig.InvestigationStates,
		OrbitToday:             sig.OrbitToday,
		ClustersToday:          sig.ClustersToday,
		ProblemsToday:          sig.ProblemsToday,
		FinishedToday:          sig.FinishedToday,
	}, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
