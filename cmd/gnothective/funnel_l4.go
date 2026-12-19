// L3 korelácia + L4 priorizácia — tick worker funnela (requirement).
//
// Prečo tick a nie event-driven: L3 je agregát N problémov (korelácia vzniká
// až keď existujú oba problémy v okne) a L4 percentily potrebujú celú
// populáciu naraz (F-206 "top-10 %"). Fronta je DB (problem_instance
// state active|stale), nie memory — to je aj dôvod, preč DepthGauge nepotrebuje
// druhého pisovateľa (decision record rozhodnutie 2).
//
// Vrstvenie §4.5: L3 predikát (triage.ShouldMerge) a L4 vzorec
// (triage.Score + triage.AssignBands) sú ČISTÉ funkcie v core; union-find,
// aggregáty a perzistenciu drží volajúci — tu, v kompozičnom koreni.
// Presne tak to isté robí l4_golden_test.go:39-44 (kalibračný replay), čo je
// zámer: produkčná kompozícia = testovaná kompozícia.
//
// Kadiaľ NEchodíme: band sa do DB nepisuje (žiadny stĺpec, migrácia 000019 má
// len priority_score) — perzistuje skóre, band ide do counteru
// gnothective_funnel_l4_bands_total{band}.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// defaultFlowRegistryCap — tvrdý strop registry fingerprint→flow. Drží
	// sa nad reálnou dennou inventúrou fingerprintov (§2.3: ~468
	// problémov/deň), takže map nerastie neobmedzene ani pri anomálii.
	defaultFlowRegistryCap = 8192

	// l3StateLimit — rozpočet pairwise porovnania za tick. ListByState radí
	// last_seen DESC, takže orezanie je deterministicky "najnovší". 2·1000
	// problémov = ~10^6 predikátov za tick (5 min), čistej CPU práce radovo
	// desiatky ms; bez orezania by rast fronty mohol tick predražieť.
	l3StateLimit = int32(1000)

	// l3ClusterLookupLimit — ClusterRepository vyžaduje limit; kopy hľadáme
	// jeden existujúci (merge-only, bez splitovania).
	l3ClusterLookupLimit = int32(1)

	// l3MergedBy — audit stopa mergeu (E-03b merged_by); korelácia je strojová.
	l3MergedBy = "l3-correlation"

	// l4SingletonMergedBy — audit stopa členstva singleton kopy (#170 Gap B):
	// kopu nevytvorila L3 korelácia, ale L4 investigate stage — iný strojový
	// pôvod, preto vlastný stamp (merged_by nesmie klamať; cf. clustersplit.go
	// aktér vs. "l3-correlation").
	l4SingletonMergedBy = "l4-singleton"
)

// flowRegistry — bounded čítací model fingerprint problému → meno flowu.
//
// Existuje preto, lebo E-02 problem_instance nemá stĺpec flow (schéma requirement je
// fixná, migrácie sú OUT of scope) a L4 má uplatniť noisy-flow penalty
// (§4.1 "noisy-flow penalty 0.3", rozhodnutie U1: penalita sa aplikuje v L4).
// Sémantika = rovnaká trieda riešenia ako StateTracker inventár: in-memory,
// po reštarte sa doplní prvým eventom, žiadne dáta sa tým nestrácajú
// (research report R5). Prázdny záznam = penalty 0 = konzervatívne
// (žiadne falošné znižovania priority).
type flowRegistry struct {
	mu   sync.Mutex
	ttl  time.Duration
	max  int
	flow map[string]string
	seen map[string]time.Time
}

// newFlowRegistry — registry s TTL oknom (recommend triage.PercentileWindow:
// dlhšie ako okno nikto nepotrebuje, L4 pracuje len nad tou istou populáciou).
func newFlowRegistry(maxEntries int, ttl time.Duration) *flowRegistry {
	if maxEntries <= 0 {
		maxEntries = defaultFlowRegistryCap
	}
	if ttl <= 0 {
		ttl = triage.PercentileWindow
	}
	return &flowRegistry{
		ttl:  ttl,
		max:  maxEntries,
		flow: make(map[string]string, 256),
		seen: make(map[string]time.Time, 256),
	}
}

// note — zapamätaj si flow pre fingerprint (volá L1 zápisná cesta).
func (r *flowRegistry) note(fp, flow string, now time.Time) {
	if r == nil || fp == "" || flow == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.flow[fp]; !ok && len(r.flow) >= r.max {
		// overrun = nepomér medzi očakávaním a realitou; vyprázdnime staršie
		// položky, neveríme new entries ticho (prázdny záznam = penalty 0).
		r.pruneLocked(now)
		if len(r.flow) >= r.max {
			return
		}
	}
	r.flow[fp] = flow
	r.seen[fp] = now
}

// flowOf — meno flowu pre fingerprint; "" = neznámy (penalty 0).
func (r *flowRegistry) flowOf(fp string) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flow[fp]
}

// len — aktuálny počet zapamätaných fingerprintov (dierometria stropu,
// volá test a Debug log; zámok rovnaký ako note).
func (r *flowRegistry) len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.flow)
}

// prune — zahoď záznamy staršie ako ttl (volá sa na začiatku ticku).
func (r *flowRegistry) prune(now time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
}

func (r *flowRegistry) pruneLocked(now time.Time) {
	cutoff := now.Add(-r.ttl)
	for fp, seen := range r.seen {
		if seen.Before(cutoff) {
			delete(r.flow, fp)
			delete(r.seen, fp)
		}
	}
}

// RunRecompute — L3+L4 worker: okamžitý prvý tick + ticker (kanonický tvar
// workera v repozitári: orbit-sync/supervisor/flowack/lokipull všetky rovnako).
// Vracia sa po zrušení ctx; chýba tick len loguje (crash-nesmie).
func (f *funnel) RunRecompute(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return
	default:
	}
	f.recomputeTick(ctx, time.Now().UTC())

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.recomputeTick(ctx, time.Now().UTC())
		}
	}
}

// recomputeTick — jeden tik: L3 korelácia, potom L4 priorizácia. Poradie je
// viazané (§4: L3 → kopa → L4): priorita sa počíta nad stavom po
// korelácii, nie pred ňou.
func (f *funnel) recomputeTick(ctx context.Context, now time.Time) {
	if f.maintenanceGate != nil && f.maintenanceGate.Enabled() {
		return // requirement #47 maintenance gate: pauza L3 korelácie + L4 priorizácie
	}
	if f.repos.Problems == nil {
		return
	}
	f.fpFlow.prune(now)

	merged, err := f.correlateL3(ctx, now)
	if err != nil {
		telemetry.LogError(ctx, f.log, "funnel: L3 korelácia zlyhala (tick pokračuje v L4)", err)
	}
	if merged > 0 {
		// counter počíta NOVÉ zlučovacie hrany (nie opakované idempotentné
		// ticky) — inak by hodnota rástla lineárne s počtom tickov (AC3).
		if f.metrics != nil {
			f.metrics.FunnelL3MergedTotal.Add(ctx, merged)
		}
		f.log.Info("funnel: L3 korelácia pridala členov kôp", "new_members", merged)
	}

	decisions, err := f.rescoreL4(ctx, now)
	if err != nil {
		telemetry.LogError(ctx, f.log, "funnel: L4 priorizácia zlyhala", err)
		return
	}
	// investigate stage až PO rescoreL4 (poradie viazané: band = vstup pre
	// P1/P2 filter). Self-gated: runInvestigateStage je no-op keď
	// investigateTrigger == nil (worker vypnutý).
	f.runInvestigateStage(ctx, decisions, now)
	f.log.Debug("funnel: L3/L4 tick dokončený", "now", now.Format(time.RFC3339))
}

// -- L3 --------------------------------------------------------------------

// correlateL3 — pairwise ShouldMerge nad frontou (active+stale), union-find
// nad výsledkom predikátu (predikát NIKdy neruší existujúce kopy — merge-only,
// correlation.go:256). Vracia počet NOVÝCH členov kôp (pre counter).
func (f *funnel) correlateL3(ctx context.Context, now time.Time) (int64, error) {
	rows, err := f.queueCandidates(ctx)
	if err != nil {
		return 0, err
	}
	if len(rows) < 2 {
		return 0, nil
	}

	probs := make([]domain.Problem, len(rows))
	for i, p := range rows {
		probs[i] = l3Problem(p)
	}

	groups := unionFindGroups(probs, len(probs))

	var added int64
	for _, g := range groups {
		if len(g) < 2 {
			continue // singleton = žiadna korelácia, žiadny cluster
		}
		n, err := f.mergeGroup(ctx, rows, g, now)
		if err != nil {
			return added, err
		}
		added += n
	}
	return added, nil
}

// queueCandidates — active + stale inštancie do pairwise rozpočtu, bez
// duplicitných fingerprintov (dedup po fingerprintu je poistka — E-02 má
// fingerprint ako identitu, ale listing ide po stave).
func (f *funnel) queueCandidates(ctx context.Context) ([]store.ProblemInstance, error) {
	seen := make(map[string]bool, 2*int(l3StateLimit))
	var out []store.ProblemInstance
	for _, st := range []domain.ProblemState{domain.ProblemActive, domain.ProblemStale} {
		rows, err := f.repos.Problems.ListByState(ctx, string(st), l3StateLimit)
		if err != nil {
			return nil, fmt.Errorf("cmd: funnel L3 list %s: %w", st, err)
		}
		for _, p := range rows {
			if seen[p.Fingerprint] {
				continue
			}
			seen[p.Fingerprint] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// l3Problem — store.ProblemInstance → domain.Problem pre L3 predikát.
//
// Flow nechávame prázdny VEDOMO: E-02 nemá stĺpec flow a predikát ho potrebuje
// len pre výnimku "dva generic problémy z rôznych flowov sa nespájajú"
// (correlation.go:243). Generic kategória pritom nemá host/ip/k8s anchor —
// a bez typovo kompatibilného pairu sa problemy nespájú ani tak
// (CorrelatedAnchorPair, correlation.go:202), takže prázdne flow pole
// rozhodnutie nemení. Category derivujeme z perzistentných anchorov — tá istá
// funkcia ako pri fingerprinte, takže identita a korelácia sedia nad tou
// istou množinou entít.
func l3Problem(p store.ProblemInstance) domain.Problem {
	an := decodeAnchors(p.Anchors)
	return domain.Problem{
		Fingerprint: p.Fingerprint,
		Category:    triage.Category(an),
		FirstSeen:   p.FirstSeen,
		LastSeen:    p.LastSeen,
		Anchors:     an,
	}
}

// unionFindGroups — zlučovanie cez korelačný predikát (union-find s path
// compressionom). Voliteľné susedné hrany: predikát sa pýta O(n²)-krát, čo je
// pre l3StateLimit rozpočet (vid konštanta).
//
// Kontrakt: výstup = skupiny (korene v poradí PRVÉHO výskytu, členovia
// vzostupne) — číta ho correlateL3 (skip singletonov + mergeGroup). Testy
// pokrývajú kontrakt cez tick testy (funnel_test.go TestFunnelRecomputeTickL3L4,
// golden DB test) — unit test nad funkciou neexistuje.
func unionFindGroups(probs []domain.Problem, n int) [][]int {
	parent := newUnionFindParent(n)
	// Iteratívne skracanie cesty (path halving), nie rekurzia — preto bežné
	// `find := func(...)` a nie `var find func(int) int` + neskôr priradené.
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	unionCorrelatedPairs(probs, find, parent)
	return groupByRoot(find, n)
}

// newUnionFindParent — inicializácia union-find lesa (každý prvok vlastný koreň).
func newUnionFindParent(n int) []int {
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	return parent
}

// unionCorrelatedPairs — O(n²) prechod párov: korelujúce páry zlúči do lesa.
// find je path-halving lookup (uzáver nad parent), union priraďuje koreň rj
// pod ri (deterministicky bez ranku — poradie koreňov sa zachováva).
func unionCorrelatedPairs(probs []domain.Problem, find func(int) int, parent []int) {
	for i := range probs {
		for j := i + 1; j < len(probs); j++ {
			if !triage.ShouldMerge(probs[i], probs[j]) {
				continue
			}
			ri, rj := find(i), find(j)
			if ri != rj {
				parent[rj] = ri
			}
		}
	}
}

// groupByRoot — jeden deterministický priechod: skupiny v poradí prvého
// výskytu koreňa, členovia vzostupne. Nepoužíva range nad mapou (nedeterminizmus).
func groupByRoot(find func(int) int, n int) [][]int {
	byRoot := make(map[int][]int, n)
	order := make([]int, 0, n)
	for i := 0; i < n; i++ {
		r := find(i)
		if _, ok := byRoot[r]; !ok {
			order = append(order, r)
		}
		byRoot[r] = append(byRoot[r], i)
	}
	out := make([][]int, 0, len(order))
	for _, r := range order {
		out = append(out, byRoot[r])
	}
	return out
}

// mergeGroup — zlúči skupinu do JEDNEJ kopy: existujúca kopa členov sa reuse
// (merge-only), inak sa vytvorí nová. AddMember je idempotentný (ON CONFLICT
// DO NOTHING, repo_problem.go:500), preto sa tick dá opakovať bez znalosti stavu.
// Vracia počet NOVÝCH členov (nová zlučovacia hrana), nie počet zápisov — to je
// hodnota AC3 počítadla. Rozdelené na helpery, aby každá rozhodovacia vetva
// ostala čitateľná (funlen/gocognit advisory).
func (f *funnel) mergeGroup(ctx context.Context, rows []store.ProblemInstance, group []int,
	now time.Time) (int64, error) {
	memberIDs := make([]pgtype.UUID, 0, len(group))
	for _, idx := range group {
		memberIDs = append(memberIDs, rows[idx].ID)
	}

	target, err := f.existingClusterFor(ctx, memberIDs)
	if err != nil {
		return 0, err
	}
	created := false
	if !target.Valid {
		if target, err = f.createClusterFor(ctx, rows, group, sharedAnchors(rows, group), now); err != nil {
			return 0, err
		}
		created = true // práve vzniknutá nová kopa — kandidát na fast-path lookup
	}

	have, err := f.clusterMemberSet(ctx, target)
	if err != nil {
		return 0, err
	}
	added, err := f.addGroupMembers(ctx, target, memberIDs, have, now)
	if err != nil {
		return added, err
	}
	// requirement S3: fast-path known-pattern lookup len pre NOVÉ kopy (nie merge do
	// existujúcej). Beží až PO addGroupMembers, aby vyšetrovací trigger našiel
	// členov kopy; best-effort (chyba sa loguje, merge už prebehol).
	if created {
		f.fastPathLookup(ctx, rows, group, target)
	}
	return added, nil
}

// existingClusterFor — kopa, do ktorej už patrí aspoň jeden člen skupiny.
// Merge-only invariant: existujúca kopa sa nikdy nerazí, len rozširuje, preto
// stačí nájsť prvú. Nulové UUID = skupina zatiaľ žiadnu kopu nemá.
func (f *funnel) existingClusterFor(ctx context.Context, memberIDs []pgtype.UUID) (pgtype.UUID, error) {
	var target pgtype.UUID
	for _, id := range memberIDs {
		cl, err := f.repos.Clusters.ListClustersForInstance(ctx, id, l3ClusterLookupLimit)
		if err != nil {
			return target, fmt.Errorf("cmd: funnel L3 lookup cluster %s: %w", id, err)
		}
		if len(cl) > 0 {
			return cl[0].ID, nil
		}
	}
	return target, nil
}

// createClusterFor — nová kopa. shared_anchors perzistujú dôvod zlúčenia
// (anchor aspoň u dvoch členov), nie zjednotenie všetkých entít (E-03).
// Kategóriu derivujeme zo zdieľaných anchorov; ak sú empty (cez inventár),
// vezmeme kategóriu prvého člena, aby kopa nebola bez triedy.
func (f *funnel) createClusterFor(ctx context.Context, rows []store.ProblemInstance,
	group []int, shared []domain.Anchor, now time.Time) (pgtype.UUID, error) {
	ab, err := json.Marshal(shared)
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("cmd: funnel L3 shared_anchors: %w", err)
	}
	target := store.NewID()
	cat := triage.Category(shared)
	if cat == "" {
		cat = triage.Category(decodeAnchors(rows[group[0]].Anchors))
	}
	if err := f.repos.Clusters.Create(ctx, store.ProblemCluster{
		ID:            target,
		Category:      cat,
		SharedAnchors: ab,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		return pgtype.UUID{}, fmt.Errorf("cmd: funnel L3 cluster create: %w", err)
	}
	return target, nil
}

// clusterMemberSet — množina už-perzistentných členov kôpy. Nutná len preto,
// aby počítadlo rátalo NOVÉ hrany a nie opakované idempotentné zápisy (AC3).
func (f *funnel) clusterMemberSet(ctx context.Context, clusterID pgtype.UUID) (map[pgtype.UUID]bool, error) {
	existing, err := f.repos.Clusters.ListMembers(ctx, clusterID)
	if err != nil {
		return nil, fmt.Errorf("cmd: funnel L3 cluster members: %w", err)
	}
	have := make(map[pgtype.UUID]bool, len(existing))
	for _, m := range existing {
		have[m.ProblemInstanceID] = true
	}
	return have, nil
}

// addGroupMembers — AddMember pre každého člena skupiny. Zlyhanie jedného
// člena ukončí skupinu s doterajším počtom nových hrán (časť je lepšia ako
// ticho, chybu volajúci loguje a ďalší tick je idempotentný).
func (f *funnel) addGroupMembers(ctx context.Context, clusterID pgtype.UUID,
	memberIDs []pgtype.UUID, have map[pgtype.UUID]bool, now time.Time) (int64, error) {
	var added int64
	for _, id := range memberIDs {
		if err := f.repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID:         clusterID,
			ProblemInstanceID: id,
			MergedAt:          now,
			MergedBy:          store.Text(l3MergedBy),
		}); err != nil {
			return added, fmt.Errorf("cmd: funnel L3 add member %s: %w", id, err)
		}
		if !have[id] {
			added++ // nová zlučovacia hrana (nie idempotentné opakovanie)
		}
	}
	return added, nil
}

// sharedAnchors — anchors, ktoré sú dôkazom korelácie: vyskytujúci sa aspoň
// u dvoch členov kopy (typ+hodnota). Kopa si pamätá dôvod zlúčenia, nie zjednotenie
// všetkých entít (E-03 shared_anchors).
func sharedAnchors(rows []store.ProblemInstance, group []int) []domain.Anchor {
	count := make(map[domain.Anchor]int, 8)
	for _, idx := range group {
		seen := make(map[domain.Anchor]bool, 4)
		for _, a := range decodeAnchors(rows[idx].Anchors) {
			if seen[a] {
				continue
			}
			seen[a] = true
			count[a]++
		}
	}
	out := make([]domain.Anchor, 0, len(count))
	for a, n := range count {
		if n >= 2 {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Value < out[j].Value
	})
	return out
}

// -- L4 --------------------------------------------------------------------

// rescoreL4 — percentilová populácia → Score → AssignBands → priority_score.
//
// Kompozícia je tá istá ako l4_golden_test.go: base z store, skóre čisté
// triage.Score s DefaultL4Weights, bandy AssignBands (percentily + záchranná
// váha severity). Perzistuje sa SKÔRE (UpdatePriorityScore), band nie (stĺpec
// neexistuje) — rozdelenie bandov ide do counteru s bounded labelom.
//
// RecurrenceDelta24h = 0: store neuchováva históriiu recurrence_count (E-02 má
// len aktuálnu hodnotu), therefore trend component je neutrálny. Nie je to
// tichá redukcia: komponent by vyžadoval SNAPSHOTOVANÝ recurrence_count, ktorý
// schéma requirement neobsahuje (migrácie sú OUT of scope, spec §Scope OUT).
func (f *funnel) rescoreL4(ctx context.Context, now time.Time) ([]l4Decision, error) {
	base, err := f.repos.Problems.ListPercentileBase(ctx, now.Add(-triage.PercentileWindow))
	if err != nil {
		return nil, fmt.Errorf("cmd: funnel L4 percentile base: %w", err)
	}
	// B-135-2: percentilovú populáciu zrežeme na clusterovateľné
	// inštancie (≥1 typed kotva S L3 HRANOU: host/ip/k8s/proc,
	// correlation.go:182-205). Ghost inštancie BEZ kotvy (anchors=[] alebo len
	// svc/err/model) nemajú zdrojový event v orbit_event ani lifecycle exit,
	// tvoria väčšinu aktívnej populácie a skresľujú P1/P2 percentilné prahy
	// (top-10 %/top-25 %) aj počítadlo bandov. B-135-2 AMENDMENT
	// (requirement AK-4): `proc` je LEGITÍMNA identita (ghost s flow) — patrí do
	// populácie, nie je skew; svc/err/model ostávajú vylúčené (zodpovedá L3:
	// bez hrany niet klastrovateľnosti). Filter je na strane volajúceho —
	// ListPercentileBase SQL ostáva bez anchor filtera (store je dumb,
	// migrácie OUT of scope). clamp01 guard (pitfall note) ostáva
	// nedotknutý.
	base = filterClusterableBase(base)
	if len(base) == 0 {
		return nil, nil
	}

	inputs := make([]triage.BandInput, len(base))
	for i, p := range base {
		sev := domain.Severity(p.SeverityMedian.String)
		in := triage.ScoreInput{
			SeverityMedian:     sev,
			HoursSinceLastSeen: now.Sub(p.LastSeen).Hours(),
			DistinctEntities:   distinctEntities(decodeAnchors(p.Anchors)),
			RecurrenceDelta24h: 0,
			LastChange:         p.LastChange,
			Now:                now,
			NoisePenalty:       f.channels.PenaltyFor(f.fpFlow.flowOf(p.Fingerprint)),
		}
		inputs[i] = triage.BandInput{
			Fingerprint:    p.Fingerprint,
			State:          domain.ProblemState(p.State),
			SeverityMedian: sev,
			LastSeen:       p.LastSeen,
			Score:          triage.Score(in, triage.DefaultL4Weights()),
		}
	}

	// AssignBands vracia výstup v poradí vstupu → indexová korešpondencia s
	// base[] je platná (l4.go:303). Zachovávame interný tvar (skóre
	// perzistujeme, band rátame do counteru) a navyše vraciame zoznam
	// rozhodnutí — runInvestigateStage z neho vyberie P1/P2 klastre.
	decisions := make([]l4Decision, 0, len(base))
	for i, a := range triage.AssignBands(inputs, now) {
		if err := f.repos.Problems.UpdatePriorityScore(ctx, base[i].ID, a.Score); err != nil {
			return decisions, fmt.Errorf("cmd: funnel L4 score %s: %w", base[i].Fingerprint, err)
		}
		if f.metrics != nil {
			f.metrics.FunnelL4BandsTotal.Add(ctx, 1,
				metric.WithAttributes(attribute.String("band", string(a.Band))))
		}
		decisions = append(decisions, l4Decision{
			ID:          base[i].ID,
			Fingerprint: base[i].Fingerprint,
			Band:        a.Band,
		})
	}
	return decisions, nil
}

// l4Decision — jedno L4 priradenie (problém + jeho P-band). Problém ≠ klaster:
// ruvisitigateStage mapuje problém na klaster cez ListClustersForInstance.
type l4Decision struct {
	ID          pgtype.UUID
	Fingerprint string
	Band        triage.L4Band
}

// bandPriority — L4 band → investigate priorita (R1b). P1 band → PrioP1,
// P2 band → PrioP2; runInvestigateStage filter púšťa len P1|P2, preto fallback
// na PrioP2 pre akúkoľvek inú hodnotu (obrana, nie produkčná cesta).
func bandPriority(b triage.L4Band) investigate.Priority {
	if b == triage.BandP1 {
		return investigate.PrioP1
	}
	return investigate.PrioP2
}

// -- pomôcky ---------------------------------------------------------------

// decodeAnchors — jsonb → []domain.Anchor; nečitateľný/prázdny obsah = prázdna
// množina (anchorless problém), nie chyba: L3/L4_tick nesmie zhodiť kvôli
// jednému ručne upravovanému riadku.
func decodeAnchors(b []byte) []domain.Anchor {
	if len(b) == 0 {
		return nil
	}
	var out []domain.Anchor
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

// distinctEntities — počet rôznych FYZICKÝCH entít (host + ip). L4 impact
// komponent (F-206 "počet afektovaných entít") počíta entity, nie kotvy:
// err:/svc:/k8s: labely nie sú samostatné entity (sú to vlastnosti entity).
func distinctEntities(anchors []domain.Anchor) int {
	seen := make(map[domain.Anchor]bool, len(anchors))
	for _, a := range anchors {
		if a.Type == "host" || a.Type == "ip" {
			seen[a] = true
		}
	}
	return len(seen)
}

// hasTypedAnchor — inštancia je clusterovateľná, ak nesie aspoň jednu typovanú
// kotvu S L3 HRANOU (host/ip/k8s/proc) — jediné kotvy, ktoré L3 korelácia
// spája do kôp (correlation.go:182-205). svc/err/model kotvy nekorelujú
// (over-merge guard; model↔model hrana je len v2), preto sa za clusterovateľné
// nepovažujú. `proc` (requirement AK-4, B-135-2 AMENDMENT — rozhodnutie
// majiteľa 10-11): ghost inštancia s flow identitou je LEGITÍMNA populácia
// percentilov, nie skew; bez tohoto rozšírenia by proc-anchored findingy
// (295/393 reálnych ghostov) ostali mimo P-bandov. Ghost (bez kotvy alebo len
// svc/err/model) sem neprejde.
func hasTypedAnchor(anchors []domain.Anchor) bool {
	for _, a := range anchors {
		if a.Type == "host" || a.Type == "ip" || a.Type == "k8s" ||
			a.Type == anchorextract.ProcAnchorType {
			return true
		}
	}
	return false
}

// filterClusterableBase — vyradí ghost inštancie z percentilovej populácie
// (B-135-2, amendment #165: kotvy s L3 hranou = host/ip/k8s/proc)
// bez takejto kotvy instancie nezvyšujú skutočnú prioritu, skres-ľujú však
// percentilné prahy aj P1/P2 KPI. Filter je nad už načítaným store
// výsledkom, nie v SQL — store ostáva dumb (rovnaký precedens ako queue-
// Candidates, ktoré dedupuje po fingerprintu až tu, nie v ListByState).
func filterClusterableBase(rows []store.ProblemInstance) []store.ProblemInstance {
	out := make([]store.ProblemInstance, 0, len(rows))
	for _, p := range rows {
		if hasTypedAnchor(decodeAnchors(p.Anchors)) {
			out = append(out, p)
		}
	}
	return out
}

// -- investigate stage (requirement) ---------------------------------------------

// runInvestigateStage — vyšetrovací hook nad P1/P2 klastrami. Volá sa až po
// rescoreL4 (band je vstup pre filter). Self-gated dvoma nezávislými spôsobmi:
//
//  1. f.investigateTrigger == nil → worker vypnutý
//     (GNOT_INVESTIGATE_ENABLED=false, default); stage je vtedy no-op,
//     ani nečíta DB.
//  2. Manager duplicate guard: aj keď sa spustí, Manager.Trigger →
//     ListByCluster(non-terminal) → *ErrInvestigationInProgress nedovolí
//     duplicitu, takže tick je idempotentný (rovnaká vlastnosť ako L3
//     AddMember ON CONFLICT).
//
// Gap B (requirement): P1/P2 inštancia BEZ klastre (model/proc singleton alebo
// iný orphan — fingerprint dedup drží jednu inštanciu a L3 hrana nemá s kým
// korelovať) → L4 jej vytvorí singleton kopu (createSingletonClusterFor —
// rovnaká perzistencia ako L3 merge) a stage pokračuje; jednotka práce =
// klaster (decision record) ostáva zachovaná, instance-level investigate je
// vylúčené. Idempotencia: kopa sa vytvára LEN keď resolve zlyhal, opakovaný
// tick ju nájde (member JOIN); F-208 cooldown sa aplikuje automaticky
// (história je cluster-keyed — antiRedundancyPolicy, investigate.go).
//
// Nil-safe cluster resolution: repos.Clusters == nil (test), L4 list prázdny,
// alebo ListClustersForInstance error → problém sa preskočí (log), tick sa
// NEzrúti; repos.Problems == nil (stará test montáž) → singleton fallback sa
// preskočí (rovnaký skip ako pred #170). P1/P2 band = triage.BandP1|BandP2;
// P3/P4 problémy stage ignoruje.
//
// GAP (dokumentovaný, decision record pending): CurrentSeverityState nie je v
// tomto kroku dostupný, preto predicates (a)/(b) ( escalated / escalatedB)
// vyhodnocujeme ako FALSE — gate redukuje na (1) InProgress / (2) Suppress /
// (4) AllowNew bez eskalácie. Predvolený inertný mód (worker vypnutý) robí
// túto cestu v production zatiaľ nedosiahnuteľnou.
func (f *funnel) runInvestigateStage(ctx context.Context, decisions []l4Decision, now time.Time) {
	if f == nil || f.investigateTrigger == nil || f.repos.Clusters == nil {
		return
	}
	triggered := make(map[string]bool, len(decisions))
	for _, d := range decisions {
		if ctx.Err() != nil {
			return
		}
		if d.Band != triage.BandP1 && d.Band != triage.BandP2 {
			continue // P3/P4 neescalujú do vyšetrovania (requirement scope)
		}
		// #170 Gap B: resolve so singleton fallbackom — detail v
		// resolveOrCreateClusterID (extrakcia kvôli go:S3776, správanie
		// identické).
		clusterID, ok := f.resolveOrCreateClusterID(ctx, d.ID, now)
		if !ok {
			continue // bez klastra niet jednotky práce (defenzívne)
		}
		if triggered[clusterID] {
			continue // ten istý klaster už tento tick spustený bol
		}
		triggered[clusterID] = true
		if err := f.investigateTrigger(ctx, clusterID, bandPriority(d.Band)); err != nil {
			f.handleTriggerError(ctx, clusterID, err)
		}
	}
}

// handleTriggerError — klasifikácia chyby triggeru (#136 CR-136-2, S3776
// extrakcia z runInvestigateStage — gocognit 21>20): AntiRedundancy Suppress
// (recidíva <12 h bez eskalácie, F-208) je by-design zamietnutie, nie chyba —
// INFO log + počítadlo trigger_suppressed_total; doteraz ERRO spam (759/8 h
// v deme) zamlžoval reálne zlyhania triggeru. ErrInvestigationInProgress
// (duplicate guard / policy carrier) je tiež benigna kolícia — bežiaca či
// stalled investigácia klastra, nie zlyhanie: INFO log s investigation_id
// a deklarovaným backoffom, bez stacku (review finding AK-3). Ostatné chyby
// ostanú ERRO so stackom (LogError, §2.8).
func (f *funnel) handleTriggerError(ctx context.Context, clusterID string, err error) {
	if investigate.IsTriggerDenied(err) {
		if f.metrics != nil {
			f.metrics.TriggerSuppressedTotal.Add(ctx, 1)
		}
		f.log.Info("funnel: trigger potlačený AntiRedundancy (Suppress)",
			"cluster_id", clusterID,
			"error", err.Error())
		return
	}
	var inProgress *investigate.ErrInvestigationInProgress
	if errors.As(err, &inProgress) {
		f.log.Info("funnel: trigger blokovaný bežiacou/stalled investigáciou",
			"cluster_id", clusterID,
			"investigation_id", inProgress.InvestigationID,
			"retry_after", inProgress.RetryAfter.String())
		return
	}
	telemetry.LogError(ctx, f.log, "funnel: vyšetrovací trigger zlyhal",
		fmt.Errorf("cluster %s: %w", clusterID, err))
}

// createSingletonClusterFor — #170 Gap B (requirement): zabalí P1/P2 inštanciu bez
// klastre do singleton kopy. Znovupoužíva presne cestu L3 merge — createClusterFor
// (E-03 insert) + AddMember (E-03b, ON CONFLICT DO NOTHING) — žiadna nová
// perzistentná mechanika. SharedAnchors singletonu = vlastné kotvy inštancie
// (nemá s kým zdieľať; kopa je jednotka práce, nie dôkaz korelácie), kategóriu
// derivuje createClusterFor z tých istých kotiev. Idempotenciu drží volajúci:
// vytvára sa len keď resolveClusterID predtým zlyhal; opakovaný tick po
// úspešnom zápise kopu nájde (member JOIN v ListClustersForInstance). Jediný
// pisovateľ = tick (rovnaký predpoklad ako L3 mergeGroup, funnel_l4.go:376).
func (f *funnel) createSingletonClusterFor(ctx context.Context, problemID pgtype.UUID, now time.Time) (pgtype.UUID, error) {
	if f.repos.Problems == nil {
		// Stará test montáž bez Problems repa — fallback sa preskočí (skip).
		return pgtype.UUID{}, fmt.Errorf("cmd: funnel singleton: problem repository not wired")
	}
	inst, err := f.repos.Problems.Get(ctx, problemID)
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("cmd: funnel singleton get %s: %w", problemID, err)
	}
	anchors := decodeAnchors(inst.Anchors)
	if anchors == nil {
		anchors = []domain.Anchor{} // jsonb 'null' nechceme zapísať do shared_anchors
	}
	target, err := f.createClusterFor(ctx, []store.ProblemInstance{inst}, []int{0}, anchors, now)
	if err != nil {
		return pgtype.UUID{}, err
	}
	if err := f.repos.Clusters.AddMember(ctx, store.ClusterMember{
		ClusterID:         target,
		ProblemInstanceID: inst.ID,
		MergedAt:          now,
		MergedBy:          store.Text(l4SingletonMergedBy),
	}); err != nil {
		return pgtype.UUID{}, fmt.Errorf("cmd: funnel singleton member %s: %w", problemID, err)
	}
	return target, nil
}

// resolveOrCreateClusterID — #170 Gap B (requirement): cluster ID pre P1/P2
// rozhodnutie so singleton fallbackom. Najprv resolve; keď klaster neexistuje
// (typicky model/proc singleton — identita existuje, kopa nie: fingerprint
// dedup drží jednu inštanciu a L3 hrana nemá s kým korelovať, alebo iný
// orphan), vytvorí singleton kopu (createSingletonClusterFor, rovnaká
// perzistencia ako L3 merge) a resolve zopakuje — jednotka práce = klaster
// (decision record) ostáva zachovaná (requirement AK-7). Vytvára sa LEN keď resolve
// zlyhal → opakovaný tick je idempotentný (druhý beh kopu nájde cez member
// JOIN). Vracia false, keď klaster ani po vytvorení neexistuje (volajúci
// preskočí — defenzívne). Extrakcia z runInvestigateStage kvôli go:S3776
// (kognitívna komplexita 20 > limit 15), správanie identické.
func (f *funnel) resolveOrCreateClusterID(ctx context.Context, problemID pgtype.UUID, now time.Time) (string, bool) {
	clusterID, ok := f.resolveClusterID(ctx, problemID)
	if ok {
		return clusterID, true
	}
	created, err := f.createSingletonClusterFor(ctx, problemID, now)
	if err != nil {
		telemetry.LogError(ctx, f.log, "funnel: singleton klaster pre P1/P2 inštanciu zlyhal", err)
		return "", false // bez klastra niet jednotky práce (defenzívne)
	}
	clusterID, ok = f.resolveClusterID(ctx, problemID)
	if !ok {
		telemetry.LogError(ctx, f.log, "funnel: singleton klaster vytvorený, ale nerozpoznaný",
			fmt.Errorf("cluster %s, instance %s", created.String(), problemID.String()))
		return "", false // ďalší tick skúsi znova (idempotentné)
	}
	return clusterID, true
}

// resolveClusterID — nil-safe mapa problém → klaster (jednotka práce pre
// vyšetrovanie je klaster, nie fingerprint). ListClustersForInstance vracia
// klastre, kde problém patrí (merge-only union-find z L3); berieme prvý
// (problém patrí do jednej kopy, correlation.go:256 merge-only). Chyba =
// log + preskoč (L3/L4 tick nesmie zhodiť pre jeden riadok).
func (f *funnel) resolveClusterID(ctx context.Context, problemID pgtype.UUID) (string, bool) {
	if f == nil || f.repos.Clusters == nil {
		return "", false
	}
	cl, err := f.repos.Clusters.ListClustersForInstance(ctx, problemID, l3ClusterLookupLimit)
	if err != nil {
		telemetry.LogError(ctx, f.log, "funnel: rozpoznanie klastra zlyhalo", err)
		return "", false
	}
	for _, c := range cl {
		if c.ID.Valid {
			return c.ID.String(), true
		}
	}
	return "", false
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: funnel fast-path wiring — mergeGroup volá f.fastPathLookup IBA pre novo-vzniknuté kopy (created==true), až PO addGroupMembers; best-effort, chyby logované)
// Modified by AI Kilo, used model litellm/ornith-1.5 (B-135-2: L4 percentilová báza filtrovaná na clusterovateľné inštancie (≥1 host/ip/k8s anchor, hasTypedAnchor/filterClusterableBase) — ghosty vyradené z percentilu aj P-bandov; clamp01 guard zachovaný)
// Modified by AI Hermes Agent, used model gti-litellm/glm-5.3 (CR-136-2: Suppress vetva triggeru — INFO log + trigger_suppressed_total counter namiesto ERRO; IsTriggerDenied predicate v investigate)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (requirement S3: L4 hasTypedAnchor+proc — B-135-2 amendment, proc-anchored ghosty do percentilovej populácie; svc/err/model ostávajú von)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement Gap B: runInvestigateStage singleton fallback pre P1/P2 inštancie bez klastre — createSingletonClusterFor (createClusterFor + AddMember, merged_by=l4-singleton), re-resolve + defenzívny skip; now parameter = tick timestamp; F-208 cooldown platí automaticky — história je cluster-keyed)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement follow-up: go:S3776 — singleton fallback extrahovaný z runInvestigateStage do resolveOrCreateClusterID, kognitívna komplexita pod limit 15; správanie identické)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
