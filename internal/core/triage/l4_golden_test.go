// requirement L4 golden replay — deterministická synthetická populácia
// kalibrovaná na overený triage funnel §2.3 a na L5 row "≈ 15–25
// problémov/deň vhodných na hĺbkovú investigáciu".
//
// KALIBRAČNÁ MAPOVACIA (fixtúra enkóduje dokumentované fakty, nie náhodné dáta):
//
//	§2.3 L3 "1 267 findings → 468 problémov" → 468 domain.Problem
//	§2.3 L4 "468 → ~380 clusterov (korelácia)" → 380 clusterov
//	§2.3 L5 "= ~15–25 problémov/deň" → |P1 band| = 18
//
// Redukcia 468 → 380 nie je v fixtúre natlačená naslepo: clustre počítava
// SKUTOČNÝ L3 predikát correlation.ShouldMerge (union-find z
// correlation_test.go) nad anchorami fixtúry, takže počet clusterov je
// dôsledkom L3 pravidiel (typed pair + kompatibilná kategória + 30-min okno),
// nie konštanty.
//
// Kalibrácia veľkosti percentilovej populácie: §2.3 L5 počíta 15–25/deň
// AŽ PO filtroch "noisy-flow penalty / test-flow blacklist / známy-trvalý stav
// downgrad". V kóde im zodpovedá (a) percentilová populácia =
// state ∈ {active, stale, muted} AND last_seen ≥ now−7 d (F-206, §2.2
// E3) — resolved a "známy/trvalý stav" starý ako okno do nej nevstupujú,
// (b) staleness penalita (trvalý stav znižuje skóre, F-206). Fixtúra má 380
// clusterov, z toho 180 v percentilovej populácii (6 × 30 = 100 aktívnych,
// 60 stale/muted) a 200 mimo nej (130 resolved + 70 naposledy videných pred
// > 7 d). Top-10 % z 180 = 18 → |P1| = 18 ∈ [15, 25].
//
// "selected/deň" sa tu definuje ako |P1 band| = critical ∨ top-10 % score
// (§2.2: P1 = critical ALEBO top-10 % L4 score; scheduler aj GUI
// berú tie isté bandy, P1 = vstup do hĺbkovej investigácie). Fronta je
// rolling bez kvóty (§4 L4 box) — počet "vhodných/deň" je teda
// počet P1, nie kapacity workerov.
//
// LIMITÁCIA (dokumentovaná, plán S3): reálne 24-h dáta (export findings z
// Orbitu) do tohto replayu nosí až úloha requirement. Fixtúra je SYNTHETICKÁ a
// SEEDOVANÁ (LCG s fixným semenom goldenSeed) — bez wall clocku, bez I/O,
// bez Dockera; dve spustenia dajú bitwise identický výsledok (test
// TestL4GoldenReplayDeterminism).
//
// Voľba aggregatora: L4 populácia sa stavia priamo na úrovni CLUSTROV
// (unit of investigation = cluster, F-406), nie per problém — korelácia je
// L3 krok a L4 priorizuje kopy. Zlúčenie problémov do clusteru robí
// ShouldMerge (žiadny vlastný klastrovací kód), agregáty (median severity
// F-210, distinct entities, max last_seen) počíta volajúci — tu test,
// produkčný wiring tie isté pravidlá aplikuje nad store.ProblemInstance.
package triage

import (
	"fmt"
	"math"
	"sort"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

const (
	// goldenSeed — fixné semeno LCG (determinizmus replayu; meniť = mení sa
	// kalibrácia, preto je konštanta a nie náhodný start).
	goldenSeed = 20260905

	// goldenProblemCount — L3 výstup z 24-h reálnych dát.
	goldenProblemCount = 468
	// goldenClusterCount — L4 výstup korelácie ("~380 clusterov").
	goldenClusterCount = 380
	// goldenBaseSize — percentilová populácia po filtroch (kalibrácia vyššie).
	goldenBaseSize = 180
	// goldenResolvedCount — resolved kopy "uzavretá minulosť" (vylúčené z
	// percentilov, AK requirement "percentily čisté").
	goldenResolvedCount = 130
	// goldenCriticalCount — kopny s median severity critical (P1 záchranná váha).
	goldenCriticalCount = 6

	// selectedMin/selectedMax — L5 row "~15–25 problémov/deň".
	selectedMin = 15
	selectedMax = 25
)

// gNow — pevný "teraz" golden replayu (24-h okno končí tu).
var gNow = time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)

// lcg — lineárny kongruenčný generátor (Knuth MMIX konštanty). Používa sa
// NIE na "náhodnosť", ale na deterministickú variabilitu fixtúry: rovnaké
// semeno = rovnaká populácia bez závislosti na runtime / Go implementácii
// (matematická aritmetika uint64, žiadne float matice).
type lcg uint64

func (r *lcg) next() float64 {
	*r = *r*6364136223846793005 + 1442695040888963407
	return float64(uint64(*r)>>11) / float64(uint64(1)<<53)
}

// goldenCluster — kalibrovaný plán jednej kopy (fakt, nie náhoda).
type goldenCluster struct {
	index       int
	size        int // problémov v kope (1 = singleton, 2/3 = korelácia)
	state       domain.ProblemState
	severity    domain.Severity
	hours       float64 // hours since last_seen (vstup novelty)
	delta       float64 // recurrence delta za 24 h (vstup trend)
	staleAnchor bool    // last_change = now − 120 h → penalita 0,4 (trvalý stav)
}

// goldenPlan — 380 kóp kalibrovaných na §2.3
//
//	kopy 0..29    veľkosť 3   (30 kóp → 90 problémov)
//	kopy 30..57   veľkosť 2   (28 kóp → 56 problémov)
//	kopy 58..379  veľkosť 1   (322 kóp → 322 problémov)
//	Σ = 468 problémov pri 380 kopách — presne L3→L4 riadky
//
// Percentilová populácia = kopy 0..179 (active|stale|muted, last_seen ≤ 7 d);
// kopy 180..309 resolved (last_seen v okne — vylúčené STAVOM, izolovaný fakt);
// kopy 310..379 active s last_seen pred 10 d (vylúčené OKNOM, izolovaný fakt).
func goldenPlan() []goldenCluster {
	rnd := lcg(goldenSeed)
	plan := make([]goldenCluster, 0, goldenClusterCount)
	critical := map[int]bool{0: true, 5: true, 11: true, 17: true, 23: true, 29: true}

	for g := 0; g < goldenClusterCount; g++ {
		size := 1
		switch {
		case g < 30:
			size = 3
		case g < 58:
			size = 2
		}

		c := goldenCluster{index: g, size: size, state: domain.ProblemActive}
		switch {
		case g < goldenBaseSize:
			// v populácii — stav mení len vnútornú klasifikáciu (muted/stale
			// sú podľa F-206 do percentilov ZAHRNUTÉ)
			switch {
			case g%9 == 8:
				c.state = domain.ProblemMuted
			case g%5 == 4:
				c.state = domain.ProblemStale
			}
			// kritické kopy sú čerstvé explodujúce incidenty (plné komponenty);
			// ostatné majú komponenty viazané tak, že žiadne nepekne nad
			// critical (vid' lowerBound v TestL4GoldenReplay)
			if critical[g] {
				c.severity = domain.SeverityCritical
				c.hours = 0.5
				c.delta = 20
			} else {
				c.severity = goldenPickSeverity(rnd.next())
				c.hours = 3 + 12*rnd.next() // 3–15 h → novelty ≤ 0,5
				c.delta = 5 * rnd.next()    // 0–5 → trend ≤ 0,25
				c.staleAnchor = g%5 == 0    // trvalý stav: penalita 0,4
			}
		case g < goldenBaseSize+goldenResolvedCount:
			// resolved s last_seen v okne — mimo populácie LEN stavom
			c.state = domain.ProblemResolved
			c.hours = 20
			c.severity = domain.SeverityMedium
			if g%2 == 1 {
				c.severity = domain.SeverityLow
			}
			c.delta = 5 * rnd.next()
		default:
			// "známy/trvalý stav": naposledy videný pred > 7 d — mimo okna
			c.state = domain.ProblemActive
			c.hours = 10 * 24
			c.severity = domain.SeverityMedium
			if g%3 == 1 {
				c.severity = domain.SeverityLow
			}
			c.delta = 5 * rnd.next()
		}
		plan = append(plan, c)
	}
	return plan
}

// goldenPickSeverity — deterministický výber severity z [0,1) (mix pre
// bandy: ~35 % high, ~40 % medium, ~25 % low).
func goldenPickSeverity(u float64) domain.Severity {
	switch {
	case u < 0.35:
		return domain.SeverityHigh
	case u < 0.75:
		return domain.SeverityMedium
	default:
		return domain.SeverityLow
	}
}

// goldenCategories — množina KATEGÓRIÍ vnútri kopy: dns/conn/http5xx/net sú
// navzájom kompatibilné priamo (categoryAdjacency), takže členovia kopy
// zlučujú pre shared host anchor + okno (realita DNS/OpenSearch prípadu
// §2.2). Izolované kategórie (auth/certs/generic) používajú len
// singletony — korelácia ich nemusí zlúčiť.
var goldenCategories = []string{"dns", "conn", "http5xx", "net"}

// goldenProblems — 468 problémov podľa plánu. Anchors: každá kopa má VLASTNÝ
// host anchor (唯一 v celom datasete) a members zdieľajú; extra ip anchory
// majú globálne unikátne adresy. Dôsledok: jediné zlučovacie hrany sú
// vnútorné kope, žiadny náhodný cross-cluster merge — počet clusterov je
// riadený plánom a overený ShouldMerge (nie ním prekvapený).
func goldenProblems(plan []goldenCluster) []domain.Problem {
	out := make([]domain.Problem, 0, goldenProblemCount)
	ipSeq := 0
	for _, c := range plan {
		host := fmt.Sprintf("gw-%03d.lab.example.com", c.index)
		crit := c.severity == domain.SeverityCritical
		for j := 0; j < c.size; j++ {
			// členovia kopy sa líšia o 10 min (max 20 min rozostup pre size 3)
			// → activityGap ≤ 20 min ≤ 30-min okno (F-205 default)
			seen := gNow.Add(-time.Duration(c.hours*float64(time.Hour)) - time.Duration(j)*10*time.Minute)
			anch := []domain.Anchor{
				{Type: "err", Value: "ECONNREFUSED"},
				{Type: "host", Value: host},
			}
			// extra entity: ip anchory (distinct count pre impact). Kritické
			// kopy majú 3 ip na člena → 9 ip + 1 host = 10 → impact saturácia;
			// bežné kopy majú 1 extra ip pre člena 2+ → 2–3 entity.
			extra := 1
			if crit {
				extra = 3
			}
			if j > 0 || crit {
				for k := 0; k < extra; k++ {
					anch = append(anch, domain.Anchor{
						Type:  "ip",
						Value: fmt.Sprintf("10.77.%d.%d", ipSeq/256, ipSeq%256),
					})
					ipSeq++
				}
			}
			out = append(out, domain.Problem{
				Fingerprint:  fmt.Sprintf("fp-%03d-%d", c.index, j),
				Flow:         "loki_app_logs",
				Category:     goldenCategories[(c.index+j)%len(goldenCategories)],
				FirstSeen:    seen.Add(-30 * time.Minute),
				LastSeen:     seen,
				LastSeverity: c.severity,
				MaxSeverity:  c.severity,
				Anchors:      anch,
			})
		}
	}
	return out
}

// goldenClusterOf — zlučnie cez SKUTOČNÝ L3 predikát (union-find z
// correlation_test.go, okno viazané na default aby ho iný test nemohol
// otočiť). Vracia pre každý problém koreň jeho kopy.
func goldenClusterOf(ps []domain.Problem) func(int) int {
	return unionFind(ps, func(a, b domain.Problem) bool {
		return ShouldMergeWithin(a, b, DefaultCorrelationWindow)
	})
}

// goldenMedianSeverity — median severity členov kopy (F-210: median, nie max).
// Párny počet → dolný prostriedok (konzervatívne, lower-median konvencia
// volajúceho; produkčný agregát nad store robí to isté).
func goldenMedianSeverity(sevs []domain.Severity) domain.Severity {
	s := append([]domain.Severity(nil), sevs...)
	sort.Slice(s, func(i, j int) bool { return s[i].Weight() < s[j].Weight() })
	return s[(len(s)-1)/2]
}

// goldenDistinctEntities — počet rôznych host/ip entít kopy (impact vstup;
// err:/svc: anchory nie sú entity).
func goldenDistinctEntities(members []domain.Problem) int {
	seen := map[string]bool{}
	for _, m := range members {
		for _, a := range m.Anchors {
			if a.Type == "host" || a.Type == "ip" {
				seen[a.Type+":"+a.Value] = true
			}
		}
	}
	return len(seen)
}

// goldenFirstMember — index prvého problému každej kopy pri zostavení
// goldenProblems (problémy sa pridávajú v poradí plánu, preto je mapovanie
// kopa → problém čistě aritmetické a test ho overí na súčte).
func goldenFirstMember(plan []goldenCluster) []int {
	out := make([]int, len(plan))
	pos := 0
	for i, c := range plan {
		out[i] = pos
		pos += c.size
	}
	return out
}

// goldenPopulation — cluster-level populácia pre L4: agregáty + skóre +
// BandInput. Volajúci (produkčný wiring) robí nad store.ProblemInstance to
// isté; tu nad fixtúrou.
func goldenPopulation(t *testing.T) ([]BandAssignment, []goldenCluster, map[int]float64) {
	t.Helper()
	plan := goldenPlan()
	ps := goldenProblems(plan)
	if len(ps) != goldenProblemCount {
		t.Fatalf("fixtúra má %d problémov, kalibrácia docs/03 §2.3 L3 očakáva %d", len(ps), goldenProblemCount)
	}
	first := goldenFirstMember(plan)
	if last := first[len(first)-1] + plan[len(plan)-1].size; last != len(ps) {
		t.Fatalf("mapovanie kopa→problém nesedí: súčet veľkostí kôp = %d, problémov = %d", last, len(ps))
	}

	find := goldenClusterOf(ps)
	members := map[int][]domain.Problem{}
	for i := range ps {
		root := find(i)
		members[root] = append(members[root], ps[i])
	}

	scores := map[int]float64{}
	in := make([]BandInput, 0, len(plan))
	for _, c := range plan {
		m, ok := members[find(first[c.index])]
		if !ok {
			t.Fatalf("kopa %d nemá členov (kalibrácia rozbitá)", c.index)
		}
		sevs := make([]domain.Severity, 0, len(m))
		var lastSeen time.Time
		for _, mem := range m {
			sevs = append(sevs, mem.LastSeverity)
			if mem.LastSeen.After(lastSeen) {
				lastSeen = mem.LastSeen
			}
		}
		med := goldenMedianSeverity(sevs)
		lastChange := gNow.Add(-time.Hour)
		if c.staleAnchor {
			lastChange = gNow.Add(-120 * time.Hour) // 2 dni za 72-h oknom → 0,4
		}
		score := Score(ScoreInput{
			SeverityMedian:     med,
			HoursSinceLastSeen: c.hours,
			DistinctEntities:   goldenDistinctEntities(m),
			RecurrenceDelta24h: c.delta,
			LastChange:         lastChange,
			Now:                gNow,
		}, DefaultL4Weights())
		scores[c.index] = score
		in = append(in, BandInput{
			Fingerprint:    fmt.Sprintf("cluster-%03d", c.index),
			State:          c.state,
			SeverityMedian: med,
			LastSeen:       lastSeen,
			Score:          score,
		})
	}
	return AssignBands(in, gNow), plan, scores
}

// TestL4GoldenFunnelShape — tvar funnru §2.3: 468 problémov →
// presne 380 clusterov SKUTOČNÝM L3 predikátom (korelácia 468 → ~380,
// a percentilová populácia 180 kop (resolved + "trvalý stav"
// mimo).
func TestL4GoldenFunnelShape(t *testing.T) {
	plan := goldenPlan()
	ps := goldenProblems(plan)
	if len(ps) != goldenProblemCount {
		t.Fatalf("L3 row docs/03:105: %d problémov, chcelo sa %d", len(ps), goldenProblemCount)
	}

	find := goldenClusterOf(ps)
	roots := map[int]int{}
	for i := range ps {
		roots[find(i)]++
	}
	if len(roots) != goldenClusterCount {
		t.Fatalf("L4 row docs/03:106: korelácia dala %d clusterov, chcelo sa %d", len(roots), goldenClusterCount)
	}
	// žiadny cluster nesmie presiahnuť plán (chráni pred náhodným merge)
	for root, n := range roots {
		if n > 3 {
			t.Fatalf("cluster %d má %d členov, plán max 3 → fixtúra sa zlučuje mimo kôp", root, n)
		}
	}

	assign, _, _ := goldenPopulation(t)
	var inBase, resolved, resolvedInBase, muted, stale int
	for i, a := range assign {
		if a.InPercentileBase {
			inBase++
			if plan[i].state == domain.ProblemResolved {
				resolvedInBase++
			}
			if a.State == domain.ProblemMuted {
				muted++
			}
			if a.State == domain.ProblemStale {
				stale++
			}
		}
		if plan[i].state == domain.ProblemResolved {
			resolved++
		}
	}
	if inBase != goldenBaseSize {
		t.Errorf("percentilová populácia = %d, kalibrácia očakáva %d", inBase, goldenBaseSize)
	}
	if resolved != goldenResolvedCount {
		t.Errorf("resolved kóp = %d, chcelo sa %d", resolved, goldenResolvedCount)
	}
	// AK requirement "percentily čisté" (§2.2 E3): resolved NIKDY
	// nezvyšuje prah pre ostatných
	if resolvedInBase != 0 {
		t.Errorf("resolved v percentilovej populácii: %d kop, AK vyžaduje 0", resolvedInBase)
	}
	if muted == 0 || stale == 0 {
		t.Errorf("muted=%d stale=%d — oba stavy patria do percentilov (F-206)", muted, stale)
	}
}

// TestL4GoldenSelectionPerDay — L5 row: výber na hĺbkovú
// investigáciu (|P1| = critical ∨ top-10 % score) lands 15–25/deň.
func TestL4GoldenSelectionPerDay(t *testing.T) {
	assign, plan, _ := goldenPopulation(t)

	selected := 0
	var selectedFPs []string
	for i, a := range assign {
		if a.Band == BandP1 {
			selected++
			selectedFPs = append(selectedFPs, fmt.Sprintf("%s(%s)", a.Fingerprint, plan[i].state))
		}
	}
	if selected < selectedMin || selected > selectedMax {
		t.Fatalf("L5 row docs/03:112: selected/deň = %d, kalibrácia očakáva %d–%d; P1 = %v",
			selected, selectedMin, selectedMax, selectedFPs)
	}
	t.Logf("funnel docs/03 §2.3: %d problémov → %d clusterov → %d v percentilovej populácii → %d P1/deň",
		goldenProblemCount, goldenClusterCount, goldenBaseSize, selected)
}

// TestL4GoldenP1Semantics — P1 = critical ∨ top-10 % AKTÍVNEJ populácie
// (F-206, §2.2). Rekonštrukcia nezávisle od AssignBands
// (a) top-10 % = ⌈0,10·N⌉ najlepších podľa (score desc, fingerprint asc),
// (b) critical kopy sú P1 aj mimo poradia, (c) mimo populácie rozhoduje
// len severity — žiadny resolved/trvalý stav nie je P1 pre percentil.
func TestL4GoldenP1Semantics(t *testing.T) {
	assign, plan, _ := goldenPopulation(t)

	base := make([]BandInput, 0, goldenBaseSize)
	for _, a := range assign {
		if a.InPercentileBase {
			base = append(base, BandInput{Fingerprint: a.Fingerprint, Score: a.Score})
		}
	}
	if len(base) != goldenBaseSize {
		t.Fatalf("pre rekonštrukciu treba %d kop v populácii, got %d", goldenBaseSize, len(base))
	}
	sort.Slice(base, func(i, j int) bool {
		if base[i].Score != base[j].Score {
			return base[i].Score > base[j].Score
		}
		return base[i].Fingerprint < base[j].Fingerprint
	})
	n := float64(len(base))
	wantTop10 := map[string]bool{}
	for pos, b := range base {
		if float64(pos)/n < TopFractionP1 {
			wantTop10[b.Fingerprint] = true
		}
	}
	if len(wantTop10) != 18 {
		t.Fatalf("top-10 %% z %d = %d, chcelo sa 18 (⌈0,10·180⌉)", len(base), len(wantTop10))
	}

	var critCount int
	for i, a := range assign {
		critical := plan[i].severity == domain.SeverityCritical
		if critical {
			critCount++
		}
		want := critical || wantTop10[a.Fingerprint]
		if got := a.Band == BandP1; got != want {
			t.Errorf("%s P1 = %v, nezávislá rekonštrukcia (critical=%v top10=%v) chce %v",
				a.Fingerprint, got, critical, wantTop10[a.Fingerprint], want)
		}
		if !a.InPercentileBase && a.Band == BandP1 && !critical {
			t.Errorf("%s je P1 bez percentilu aj bez critical (resolved/trvalý stav nemôže)", a.Fingerprint)
		}
	}
	if critCount != goldenCriticalCount {
		t.Errorf("critical kop = %d, chcelo sa %d", critCount, goldenCriticalCount)
	}

	// kritické kopy musia obsadiť top-10 % aj bez záchranného pravidla
	// severity: ich skóre je ostro nad maximom nekritických kop v populácii
	// (inak by "top-10 %" mohol critical vytlačiť a P1 by bol len náhodou)
	maxNonCrit, minCrit := 0.0, math.Inf(1)
	for i, a := range assign {
		if !a.InPercentileBase {
			continue
		}
		if plan[i].severity == domain.SeverityCritical {
			minCrit = math.Min(minCrit, a.Score)
			continue
		}
		maxNonCrit = math.Max(maxNonCrit, a.Score)
	}
	if !(minCrit > maxNonCrit) {
		t.Errorf("critical skóre min %.6f nie je ostro nad maximom nekritických %.6f — kalibrácia nezaručuje P1", minCrit, maxNonCrit)
	}
}

// TestL4GoldenStalenessWired — "známy/trvalý stav downgrad" je
// v replayi skutočne prítomný: kopa so starou kotvou má skóre presne o
// w5·0,4 nižšie ako tá istá kopa s čerstvou kotvou (zdieľaná
// StalenessPenalty, F-206 / §2.2 E3).
func TestL4GoldenStalenessWired(t *testing.T) {
	_, plan, scores := goldenPopulation(t)
	w := DefaultL4Weights()
	var staleSeen int
	for _, c := range plan {
		// kotvu "trvalý stav" nosia len kopy v percentilovej populácii
		if !c.staleAnchor || c.index >= goldenBaseSize {
			continue
		}
		in := ScoreInput{
			SeverityMedian:     c.severity,
			HoursSinceLastSeen: c.hours,
			// nekritická kopa má 1 host + (size−1) vlastných ip anchorov
			DistinctEntities:   c.size,
			RecurrenceDelta24h: c.delta,
			LastChange:         gNow.Add(-120 * time.Hour),
			Now:                gNow,
		}
		fresh := in
		fresh.LastChange = gNow
		penalty := StalenessPenalty(in.LastChange, gNow)
		if math.Abs(penalty-0.4) > 1e-9 {
			t.Fatalf("kopa %d: penalita = %v, 120 h od zmeny malo byť 0,4", c.index, penalty)
		}
		want := Score(fresh, w) - w.Staleness*penalty
		if want < 0 {
			want = 0
		}
		if got := Score(in, w); math.Abs(got-want) > 1e-9 {
			t.Errorf("kopa %d: skóre so starou kotvou = %.6f, chcelo sa %.6f (penalita 0,4)", c.index, got, want)
		}
		if got, ok := scores[c.index]; !ok || math.Abs(got-Score(in, w)) > 1e-9 {
			t.Errorf("kopa %d: skóre v populácii (%v) nesedí s nezávislým výpočtom (%v)", c.index, got, Score(in, w))
		}
		staleSeen++
	}
	if staleSeen == 0 {
		t.Fatal("fixtúra neobsahuje žiadnu kopu so starou kotvou — trvalý stav nie je v replayi")
	}
}

// TestL4GoldenReplayDeterminism — seedovaný replay je reprodukovateľný:
// dve zostavenia populácie dajú bitwise identické bandy aj skóre
// (žiadny wall clock, žiadny globálny stav, žiadna map-iterácia do výstupu).
func TestL4GoldenReplayDeterminism(t *testing.T) {
	a1, _, s1 := goldenPopulation(t)
	a2, _, s2 := goldenPopulation(t)
	if len(a1) != len(a2) {
		t.Fatalf("rozsah výstupu %d vs %d", len(a1), len(a2))
	}
	for i := range a1 {
		if a1[i] != a2[i] {
			t.Fatalf("kopa %d: %+v vs %+v — replay nie je deterministický", i, a1[i], a2[i])
		}
	}
	for k, v := range s1 {
		if s2[k] != v {
			t.Fatalf("skóre kopy %d: %v vs %v", k, v, s2[k])
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
