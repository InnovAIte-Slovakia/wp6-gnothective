// requirement L3 korelácia — AK golden testy (requirement, F-205)
// (1) DNS 4→1: 4 DNS problémy v 30-min okne → presne 1 cluster;
// (2) 53 problémov cez svc:litellm sa NEzlúči (over-merge guard).
// + typed-pair matica, oknové testy, merge-only invariant, backward compat.
package triage

import (
	"fmt"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

var t0 = time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)

func at(m time.Duration) time.Time { return t0.Add(m * time.Minute) }

// unionFind — merge-only clustering: párové ShouldMerge rozhodnutia sa iba
// zlučujú (nikdy rozdeľujú). Vracia find(i) → koreň clusteru.
func unionFind(ps []domain.Problem, merge func(a, b domain.Problem) bool) func(i int) int {
	parent := make([]int, len(ps))
	for i := range parent {
		parent[i] = i
	}
	var find func(i int) int
	find = func(i int) int {
		if parent[i] != i {
			parent[i] = find(parent[i])
		}
		return parent[i]
	}
	for i := range ps {
		for j := i + 1; j < len(ps); j++ {
			if merge(ps[i], ps[j]) {
				ri, rj := find(i), find(j)
				if ri != rj {
					parent[ri] = rj
				}
			}
		}
	}
	return find
}

func clusterCount(ps []domain.Problem) int {
	find := unionFind(ps, ShouldMerge)
	seen := map[int]bool{}
	for i := range ps {
		seen[find(i)] = true
	}
	return len(seen)
}

// goldenDNSProblem — DNS problém z 24-h replay (F-205: korelácia DNS/OpenSearch
// prípadov — ENOTFOUND na tom istom hosti + IP, rôzne formulácie agenta).
func goldenDNSProblem(i int, off time.Duration) domain.Problem {
	return domain.Problem{
		Fingerprint: fmt.Sprintf("dns-golden-%d", i),
		Flow:        "loki_app_logs",
		Category:    "dns",
		FirstSeen:   at(off),
		LastSeen:    at(off),
		Anchors: []domain.Anchor{
			{Type: "err", Value: "ENOTFOUND"},
			{Type: "host", Value: "observability.example.local"},
			{Type: "ip", Value: "192.0.2.7"},
		},
	}
}

// TestGoldenDNSFourToOne — AK (requirement): DNS 4→1. Štyri DNS problémy
// zdieľajúce host+ip anchor, pairwise do 24 min (≤ 30-min okno) → 1 cluster.
func TestGoldenDNSFourToOne(t *testing.T) {
	ps := []domain.Problem{
		goldenDNSProblem(0, 0),
		goldenDNSProblem(1, 8),
		goldenDNSProblem(2, 16),
		goldenDNSProblem(3, 24),
	}
	for i := range ps {
		for j := i + 1; j < len(ps); j++ {
			if !ShouldMerge(ps[i], ps[j]) {
				t.Fatalf("DNS pár (%d,%d) v okne sa NEZLÚČIL — golden 4→1 porušený", i, j)
			}
		}
	}
	if got := clusterCount(ps); got != 1 {
		t.Fatalf("DNS 4→1 golden: cluster count = %d, want 1", got)
	}
}

// TestGoldenDNSOutsideWindowExPost — dlhé incidenty nehnú oknom (F-205):
// pair mimo okna sa nespája automaticky (ex-post merge = UC-17, mimo L3).
func TestGoldenDNSOutsideWindowExPost(t *testing.T) {
	ps := []domain.Problem{
		goldenDNSProblem(0, 0),
		goldenDNSProblem(1, 8),
		goldenDNSProblem(2, 31), // 31 min od 0 → mimo okno, ale 23 min od 8? — 8→31 = 23 ≤ 30
	}
	// 0–1 merge, 1–2 merge (23 min), 0–2 nie (31 min) → tranzitivitou 1 cluster
	// (merge-only: raz zlučené sa nerozdeľuje; ex-post merge dorieši zvyšok).
	if ShouldMerge(ps[0], ps[2]) {
		t.Errorf("pár 0–2 (31 min) musí zostať mimo priameho okna")
	}
	if got := clusterCount(ps); got != 1 {
		t.Errorf("tranzitívny merge-only cluster = %d, want 1", got)
	}
}

// goldenLitellmProblems — 53 rôznych problémov cez svc:litellm (dátooverený
// failure-mode čistého shared-anchor union-findu, F-205): všetky zdieľajú
// svc:litellm + err:HTTP 500, každý má vlastného volajúceho hostiteľa;
// všetky v jednom 30-min okne a časť v kompatibilných kategóriách —
// okno ani kategória-guard ich nespasi, musí platiť entitový guard.
func goldenLitellmProblems() []domain.Problem {
	cats := []string{"conn", "http5xx", "dns", "auth"}
	ps := make([]domain.Problem, 0, 53)
	for i := 0; i < 53; i++ {
		ps = append(ps, domain.Problem{
			Fingerprint: fmt.Sprintf("litellm-%d", i),
			Flow:        "prometheus_litellm_failed_requests",
			Category:    cats[i%len(cats)],
			FirstSeen:   at(time.Duration(i % 25)),
			LastSeen:    at(time.Duration(i % 25)),
			Anchors: []domain.Anchor{
				{Type: "err", Value: "HTTP 500"},
				{Type: "svc", Value: "litellm"},
				{Type: "host", Value: fmt.Sprintf("caller-%02d.team.example.com", i)},
			},
		})
	}
	return ps
}

// TestGoldenSvcLitellm53NotMerged — AK (requirement): 53 problémov cez
// svc:litellm sa NEzlúči. err:/svc: anchor nikdy nekoreluje (over-merge guard).
func TestGoldenSvcLitellm53NotMerged(t *testing.T) {
	ps := goldenLitellmProblems()
	if got := clusterCount(ps); got != 53 {
		t.Fatalf("svc:litellm golden: cluster count = %d, want 53 (žiadny merge)", got)
	}
	// Guard musí platiť aj pre dvojicu v ROVNAKEJ kategórii + okne —
	// zdieľaný iba svc:litellm + err anchor, žiadny entitový anchor.
	a, b := ps[0], ps[4] // oba cat "conn" (index %4==0), oba v okne
	if a.Category != b.Category {
		t.Fatalf("fixture očakáva rovnaké kategórie, got %s/%s", a.Category, b.Category)
	}
	if ShouldMerge(a, b) {
		t.Errorf("zdieľaný svc:litellm bez entitového anchora MUSÍ ostať nezlúčený")
	}
}

// TestCorrelationWindowBoundary — 30-min okno: dnu zluč, von nie, hranica
// (≤) patrí dnu; v2 rekalibračný seam (15/30/60) mení rozhodnutie.
func TestCorrelationWindowBoundary(t *testing.T) {
	mk := func(mins time.Duration) domain.Problem { // mins = minút od t0
		return goldenDNSProblem(9, mins)
	}
	near, far, edge := mk(0), mk(31), mk(30)
	if !ShouldMerge(mk(0), mk(29)) {
		t.Errorf("29 min < 30-min okno musí zlučovať")
	}
	if !ShouldMerge(near, edge) {
		t.Errorf("hranica okna (presne 30 min) patrí do okna (≤)")
	}
	if ShouldMerge(near, far) {
		t.Errorf("31 min mimo okno nesmie zlučovať")
	}
	// Rekalibrácia: 20-min pair pri okne 15 min NEzlučí, pri 30 min zlučí.
	p20 := mk(20)
	if ShouldMergeWithin(near, p20, 15*time.Minute) {
		t.Errorf("okno 15 min: 20-min pair nesmie zlučovať")
	}
	if !ShouldMergeWithin(near, p20, 30*time.Minute) {
		t.Errorf("okno 30 min: 20-min pair musí zlučovať")
	}
	if !ShouldMergeWithin(near, far, 60*time.Minute) {
		t.Errorf("okno 60 min: 31-min pair musí zlučovať")
	}
}

// TestCorrelationWindowGlobalConfig — CorrelationWindow je konfigurovateľné
// balíkovo (seam pre wiring/v2); ShouldMerge rešpektuje aktuálnu hodnotu.
func TestCorrelationWindowGlobalConfig(t *testing.T) {
	if DefaultCorrelationWindow != 30*time.Minute {
		t.Fatalf("v1 default okna = %v, want 30m", DefaultCorrelationWindow)
	}
	defer func(prev time.Duration) { CorrelationWindow = prev }(CorrelationWindow)

	pair := []domain.Problem{goldenDNSProblem(0, 0), goldenDNSProblem(1, 45)}
	CorrelationWindow = 60 * time.Minute
	if !ShouldMerge(pair[0], pair[1]) {
		t.Errorf("okno 60 min: 45-min pair musí zlučovať")
	}
	CorrelationWindow = DefaultCorrelationWindow
	if ShouldMerge(pair[0], pair[1]) {
		t.Errorf("default 30 min: 45-min pair nesmie zlučovať")
	}
}

// TestWindowIntervalSemantics — okno merané medzi intervalmi aktivity
// [FirstSeen, LastSeen]: prekrýv = vzdialenosť 0 (dlhý incident koreluje
// s krátkym štartujúcim do 30 min od jeho behu); chýbajúce časy =
// konzervatívne nekorelujú (nulová verzus reálna aktivita).
func TestWindowIntervalSemantics(t *testing.T) {
	long := domain.Problem{
		Category: "net", Flow: "f",
		FirstSeen: at(0), LastSeen: at(120),
		Anchors: []domain.Anchor{{Type: "host", Value: "node01.dc.example.com"}},
	}
	near := domain.Problem{
		Category: "net", Flow: "f",
		FirstSeen: at(145), LastSeen: at(145),
		Anchors: []domain.Anchor{{Type: "ip", Value: "192.0.2.7"}},
	}
	// long ip↔host bez inventára nekoreluje — porovnajme host↔host verziu:
	nearHost := near
	nearHost.Anchors = []domain.Anchor{{Type: "host", Value: "node01.dc.example.com"}}
	if !ShouldMergeWithin(long, nearHost, 30*time.Minute) {
		t.Errorf("medzera 25 min medzi intervalmi ([0–120] vs [145]) musí zlučovať")
	}
	farHost := nearHost
	farHost.FirstSeen, farHost.LastSeen = at(151), at(151)
	if ShouldMergeWithin(long, farHost, 30*time.Minute) {
		t.Errorf("medzera 31 min ([0–120] vs [151]) nesmie zlučovať")
	}
	// Chýbajúce časové údaje: dva nulové problémy = medzera 0 (zpätná
	// kompatibilita), nulový verzus reálny = nekorelujú (konzervatívne).
	zero := domain.Problem{Category: "net", Flow: "f", Anchors: nearHost.Anchors}
	zero2 := zero
	if !ShouldMergeWithin(zero, zero2, DefaultCorrelationWindow) {
		t.Errorf("dva nulové časy (medzera 0) musia korelovať — backward compat")
	}
	if ShouldMergeWithin(zero, nearHost, DefaultCorrelationWindow) {
		t.Errorf("nulové pečiatky verzus reálna aktivita musia ostať nekorelované")
	}
}

// TestMergeOnlyInvariant — koreláca nikdy neruší existujúce zloženie:
// prídavný problém cluster len zväčšuje alebo ignoruje, existujúce členstvo
// (0..3 v jednom clusteri) zostáva po každom ďalšom kole.
func TestMergeOnlyInvariant(t *testing.T) {
	ps := []domain.Problem{
		goldenDNSProblem(0, 0), goldenDNSProblem(1, 8),
		goldenDNSProblem(2, 16), goldenDNSProblem(3, 24),
	}
	find := unionFind(ps, ShouldMerge)
	root := find(0)
	for i := 1; i < 4; i++ {
		if find(i) != root {
			t.Fatalf("pred pridaním: %d nie je v clustri 0", i)
		}
	}
	// Nový člen v okne → pripojí sa; pôvodné členstvo nedelí.
	extended := append(append([]domain.Problem{}, ps...), goldenDNSProblem(4, 28))
	find2 := unionFind(extended, ShouldMerge)
	for i := 0; i < 4; i++ {
		if find2(i) != find2(4) {
			t.Errorf("merge-only porušený: člen %d oddelený po pridaní 5. problému", i)
		}
	}
	// Problém mimo okna s nikým → vlastný cluster, nič sa nerozdeľuje.
	far := goldenDNSProblem(5, 24*60)
	extended = append(extended, far)
	find3 := unionFind(extended, ShouldMerge)
	if find3(5) == find3(0) {
		t.Errorf("24-h starý problém sa zlučil do aktívneho clusteru (okno ignorované)")
	}
	for i := 0; i < 4; i++ {
		if find3(i) != find3(4) {
			t.Errorf("pridanie vzdialeného problému rozdelilo existujúci cluster")
		}
	}
}

// TestTypedPairMatrix — F-205 typové páry: host↔host, ip↔ip, ip↔host
// (Zabbix inventár), k8s-pod↔k8s-svc, proc↔proc (CR-12 #165); err:/svc:
// a ostatné kombinácie nekorelujú. Všetky prípady v rovnakej kategórii +
// okne (isoľujeme anchorovu úroveň).
func TestTypedPairMatrix(t *testing.T) {
	cases := []struct {
		name string
		a, b []domain.Anchor
		want bool
	}{
		{"host↔host zhodný",
			[]domain.Anchor{{Type: "host", Value: "insight.hq.example.com"}},
			[]domain.Anchor{{Type: "host", Value: "insight.hq.example.com"}}, true},
		{"host↔host rôzny",
			[]domain.Anchor{{Type: "host", Value: "insight.hq.example.com"}},
			[]domain.Anchor{{Type: "host", Value: "orbit.hq.example.com"}}, false},
		{"ip↔ip zhodný",
			[]domain.Anchor{{Type: "ip", Value: "198.51.100.195"}},
			[]domain.Anchor{{Type: "ip", Value: "198.51.100.195"}}, true},
		{"ip↔ip s portom (rovnaká IP entita)",
			[]domain.Anchor{{Type: "ip", Value: "198.51.100.195:5004"}},
			[]domain.Anchor{{Type: "ip", Value: "198.51.100.195"}}, true},
		{"ip↔ip rôzny",
			[]domain.Anchor{{Type: "ip", Value: "198.51.100.195"}},
			[]domain.Anchor{{Type: "ip", Value: "198.51.100.9"}}, false},
		{"k8s pod↔svc (ns+base zhodné)",
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend-7d4f8b9c6-x2k1p"}},
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend"}}, true},
		{"k8s pod↔pod (mimo typu páru)",
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend-7d4f8b9c6-x2k1p"}},
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend-7d4f8b9c6-z9m8n"}}, false},
		{"k8s svc↔svc identický (prísne: nekoreluje)",
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend"}},
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend"}}, false},
		{"k8s pod↔svc ns nesúhlasí",
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend-7d4f8b9c6-x2k1p"}},
			[]domain.Anchor{{Type: "k8s", Value: "litellm/backend"}}, false},
		{"k8s pod↔svc ns neznáma na jednej strane (konzervatívne)",
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend-7d4f8b9c6-x2k1p"}},
			[]domain.Anchor{{Type: "k8s", Value: "backend"}}, false},
		{"proc↔proc zhodný (rovnaký producentský proces)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}}, true},
		{"proc↔proc rôzny (cross-flow NE)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-enrich"}}, false},
		{"proc↔host cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "host", Value: "gnotheia.hq.example.com"}}, false},
		{"proc↔ip cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "ip", Value: "192.0.2.7"}}, false},
		{"proc↔k8s cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend"}}, false},
		{"proc↔svc cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "svc", Value: "gnotheia"}}, false},
		{"proc↔err cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "err", Value: "HTTP 500"}}, false},
		{"proc↔model cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}},
			[]domain.Anchor{{Type: "model", Value: "hosted_vllm/demo-pp"}}, false},
		{"err↔err identický (nikdy nekoreluje)",
			[]domain.Anchor{{Type: "err", Value: "ECONNREFUSED"}},
			[]domain.Anchor{{Type: "err", Value: "ECONNREFUSED"}}, false},
		{"svc↔svc identický (over-merge guard)",
			[]domain.Anchor{{Type: "svc", Value: "litellm"}},
			[]domain.Anchor{{Type: "svc", Value: "litellm"}}, false},
		{"host↔svc cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "host", Value: "litellm.example.com"}},
			[]domain.Anchor{{Type: "svc", Value: "litellm"}}, false},
		{"k8s↔host cross-type (nekoreluje)",
			[]domain.Anchor{{Type: "k8s", Value: "orbit/backend"}},
			[]domain.Anchor{{Type: "host", Value: "orbit.hq.example.com"}}, false},
	}
	for _, c := range cases {
		p1 := domain.Problem{Category: "net", Flow: "f", FirstSeen: at(0), LastSeen: at(0), Anchors: c.a}
		p2 := domain.Problem{Category: "net", Flow: "f", FirstSeen: at(0), LastSeen: at(0), Anchors: c.b}
		if got := ShouldMerge(p1, p2); got != c.want {
			t.Errorf("%s: ShouldMerge = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestProcPairGhostCluster — AK-2 (#165): reálny tvar ghost inštancií —
// kotva VÝHRADNE `proc` (D2 potlačenie), kategória "generic" a flow
// producenta. Rovnaký proc (totožný flow) sa v okne zlúči (generic guard
// nebráni — patrí len párom rôznych flowov); iný proc = vlastný cluster.
func TestProcPairGhostCluster(t *testing.T) {
	ghost := func(fp, flow, proc string, off time.Duration) domain.Problem {
		return domain.Problem{
			Fingerprint: fp, Flow: flow, Category: "generic",
			FirstSeen: at(off), LastSeen: at(off),
			Anchors: []domain.Anchor{{Type: "proc", Value: proc}},
		}
	}
	a := ghost("g-a", "demo_pp_injection", "demo-pp-injection", 0)
	b := ghost("g-b", "demo_pp_injection", "demo-pp-injection", 10)
	if !ShouldMerge(a, b) {
		t.Errorf("rovnaký proc v okne musí zlučovať — ghost cesta do L3 (CR-A)")
	}
	c := ghost("g-c", "demo_pp_enrich", "demo-pp-enrich", 5)
	if ShouldMerge(a, c) {
		t.Errorf("rôzny proc (cross-flow) nesmie zlučovať — exkluzívna identita")
	}
	if got := clusterCount([]domain.Problem{a, b, c}); got != 2 {
		t.Errorf("ghost klaster count = %d, want 2 (a+b spolu, c samostatne)", got)
	}
}

// TestProcMegaClusterGuard — AK-5 (requirement S3): jedna flow = jedna
// identita, počet kôp NErastie s počtom inštancií. 30 inštancií tej istej
// flow (rôzne fingerprinty a časy — realita opakovaných výskytov/parafráz;
// text a model producenta do korelácie nevstupujú) sa cez `proc↔proc` hranu
// v okne zlúči do ≤ 3 kôp (skutočnosť: 1 kopa na flow — žiadny mega-cluster
// cez pseudo-kotvu, vylúčená alternatíva (a) v #165). Inštancie druhej flow
// sa NIKDY nepripoja (0 cross-flow mergeov), hoci sú v okne aj v rovnakej
// kategórii — exkluzívna identita producenta.
func TestProcMegaClusterGuard(t *testing.T) {
	const (
		flowA, procA = "demo_pp_injection", "demo-pp-injection"
		flowB, procB = "demo_pp_sbvr_guardrails", "demo-pp-sbvr-guardrails"
		n            = 30
		// maxClusters — strop guardu: počet kôp na flow nesmie s N rásť.
		maxClusters = 3
	)
	mk := func(tag, flow, proc string, i int) domain.Problem {
		return domain.Problem{
			Fingerprint: fmt.Sprintf("%s-%02d", tag, i),
			Flow:        flow,
			Category:    "generic",
			FirstSeen:   at(time.Duration(i)),
			LastSeen:    at(time.Duration(i)),
			Anchors:     []domain.Anchor{{Type: "proc", Value: proc}},
		}
	}
	ps := make([]domain.Problem, 0, 2*n)
	for i := 0; i < n; i++ {
		ps = append(ps, mk("mega-a", flowA, procA, i))
	}
	for i := 0; i < n; i++ {
		ps = append(ps, mk("mega-b", flowB, procB, i))
	}

	find := unionFind(ps, func(a, b domain.Problem) bool {
		return ShouldMergeWithin(a, b, DefaultCorrelationWindow)
	})

	rootsA, rootsB := map[int]bool{}, map[int]bool{}
	for i := range ps {
		r := find(i)
		if i < n {
			rootsA[r] = true
		} else {
			rootsB[r] = true
		}
	}
	if len(rootsA) > maxClusters || len(rootsB) > maxClusters {
		t.Fatalf("kopy flow A/B = %d/%d, guard očakáva ≤ %d (mega-cluster)", len(rootsA), len(rootsB), maxClusters)
	}
	if len(rootsA) != 1 || len(rootsB) != 1 {
		t.Errorf("kopy flow A/B = %d/%d, očakávam 1/1 (proc↔proc v okne zlučuje celú flow)", len(rootsA), len(rootsB))
	}

	// cross-flow: ANI JEDEN pár (30×30) sa nesmie zlúčiť — 0 cross-flow mergeov
	cross := 0
	for i := 0; i < n; i++ {
		for j := n; j < 2*n; j++ {
			if find(i) == find(j) {
				cross++
			}
		}
	}
	if cross != 0 {
		t.Errorf("cross-flow mergeov = %d, očakávam 0 (flow B sa nesmie pripojiť k flow A)", cross)
	}
	// priamy predikát pre diagnostiku: rovnaký pár je v okne, ale rôzny proc
	if ShouldMergeWithin(ps[0], ps[n], DefaultCorrelationWindow) {
		t.Error("ShouldMergeWithin(injection, sbvr_guardrails) = true — cross-flow NE porušené")
	}
}

// TestIPHostInventoryDegradation — F-205 Zabbix W2: bez inventára ip↔host
// deaktivovaný (under-merge len); s inventárom koreluje (obojsmerne).
func TestIPHostInventoryDegradation(t *testing.T) {
	hostP := domain.Problem{
		Category: "net", Flow: "f", FirstSeen: at(0), LastSeen: at(0),
		Anchors: []domain.Anchor{{Type: "host", Value: "node01.dc.example.com"}},
	}
	ipP := domain.Problem{
		Category: "net", Flow: "f", FirstSeen: at(5), LastSeen: at(5),
		Anchors: []domain.Anchor{{Type: "ip", Value: "192.0.2.7:951"}},
	}
	inv := map[string][]string{"node01.dc.example.com": {"192.0.2.7", "198.51.100.10"}}
	prev := HostIPInventory
	defer func() { HostIPInventory = prev }()

	HostIPInventory = nil // degradácia W2 (default)
	if ShouldMerge(hostP, ipP) || ShouldMerge(ipP, hostP) {
		t.Errorf("bez inventára (W2 degradácia) musí ip↔host ostať nekorelovaný")
	}
	HostIPInventory = func(host string) []string { return inv[host] }
	if !ShouldMerge(hostP, ipP) {
		t.Errorf("s inventárom: host↔ip (s portom) musí korelovať")
	}
	if !ShouldMerge(ipP, hostP) {
		t.Errorf("s inventárom: obojsmerná symmetrickosť musí platiť")
	}
	unrelated := ipP
	unrelated.Anchors = []domain.Anchor{{Type: "ip", Value: "10.30.40.50"}}
	if ShouldMerge(hostP, unrelated) {
		t.Errorf("inventár nespájané entity nesmú korelovať")
	}
}

// TestCategoryAdjacencyOneHop — §2.2: kompatibilita = priamo alebo
// cez jeden susedný hop; izolované kategórie len samy so sebou.
func TestCategoryAdjacencyOneHop(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"dns", "dns", true},
		{"dns", "conn", true},    // validovaná dáta hrana (priama)
		{"dns", "http5xx", true}, // priama (pôvodný plošný súbor)
		{"conn", "net", true},
		{"http5xx", "net", true},
		{"k8s", "net", true},  // §2.2 „k8s↔network“ (priama)
		{"k8s", "dns", true},  // jeden hop cez net
		{"k8s", "conn", true}, // jeden hop cez net
		{"auth", "auth", true},
		{"auth", "conn", false}, // izolované — žiadny hop
		{"auth", "dns", false},
		{"auth", "certs", false},
		{"certs", "http5xx", false},
		{"generic", "net", false},
		{"dns", "k8s", true}, // symetria 1-hop
	}
	for _, c := range cases {
		if got := categoriesCompatible(c.a, c.b); got != c.want {
			t.Errorf("categoriesCompatible(%s,%s) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// TestBackwardCompatZeroTimestamps — pôvodní používatelia ShouldMerge bez
// časovýchúdajov (fingerprint_test.go) sa správajú identicky ako pred requirement.
func TestBackwardCompatZeroTimestamps(t *testing.T) {
	p3 := domain.Problem{Category: "dns", Anchors: []domain.Anchor{
		{Type: "host", Value: "insight.hq.example.com"}}}
	p4 := domain.Problem{Category: "conn", Anchors: []domain.Anchor{
		{Type: "host", Value: "insight.hq.example.com"}}}
	if !ShouldMerge(p3, p4) {
		t.Errorf("dns+conn na shared host bez časovýchúdajov musí zlučovať (compat)")
	}
	if !SharedHostOrIP(p3.Anchors, p4.Anchors) {
		t.Errorf("SharedHostOrIP legacy predikát musí zostať funkčný")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
