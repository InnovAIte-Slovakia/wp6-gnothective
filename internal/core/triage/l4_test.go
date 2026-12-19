// requirement L4 priorizácia — testy čistého L4 skóre a P-bandov bez DB.
//
// Viazané zdroje: F-206 (vzorec, normalizácie, GPT S-03 pozn. o
// first_seen, P-bandy), §4 L4 box + §4.1 (defaulty váh a noriem
// requirement), §2.2 E3 (staleness −0,2/deň cap −0,6, percentilová
// populácia bez resolved), §2.4b (stavy), requirement AK
// "percentily čisté".
//
// Hranice sa počítajú z pevnej pečiatky l4T0 a z presných dĺžok
// (6 * time.Hour, 72 * time.Hour, 7 * 24 * time.Hour) — žiadne násobenie
// "od oka" (pitfall note: unit-doubling v časových helperoch posúva hranice).
package triage

import (
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// l4T0 — pevný "teraz" pre L4 testy (deterministické, bez wall clocku).
var l4T0 = time.Date(2026, 9, 5, 18, 0, 0, 0, time.UTC)

// l4Ago — pečiatka offset dozadu od l4T0 (presná dĺžka, bez násobenia).
func l4Ago(d time.Duration) time.Time { return l4T0.Add(-d) }

// near — porovnanie float64 s toleranciou (sčítanie váh v binárnej aritmetike).
func near(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s = %.12f, chcelo sa %.12f", label, got, want)
	}
}

// TestL4Constants — konštanty viazané dokumentom (F-206, §4.1).
// Ich zmena = zmena dokumentu, preto ju chytí test.
func TestL4Constants(t *testing.T) {
	if NoveltyWindow != 6*time.Hour {
		t.Errorf("NoveltyWindow = %v, očakávaných 6 h (F-206, docs/03 §4.1 recurrence window)", NoveltyWindow)
	}
	if PercentileWindow != 7*24*time.Hour {
		t.Errorf("PercentileWindow = %v, očakávaných 7 dní (F-206 last_seen ≤ 7 d)", PercentileWindow)
	}
	if SeverityMaxWeight != 4 {
		t.Errorf("SeverityMaxWeight = %d, očakávaných 4 (critical)", SeverityMaxWeight)
	}
	if ImpactSaturation != 10 {
		t.Errorf("ImpactSaturation = %d, očakávaných 10 (U3)", ImpactSaturation)
	}
	if TrendSaturation != 20 {
		t.Errorf("TrendSaturation = %d, očakávaných 20 (U3)", TrendSaturation)
	}
	near(t, "noveltyWindowHours", noveltyWindowHours, 6)
	if TopFractionP1 != 0.10 || TopFractionP2 != 0.25 {
		t.Errorf("top-podiely = %v/%v, očakávaných 0,10/0,25 (F-206)", TopFractionP1, TopFractionP2)
	}
	if ExcludedRank >= 0 && ExcludedRank < 1 {
		t.Errorf("ExcludedRank = %v, musí spadať MIMO percentilový rozsah [0,1)", ExcludedRank)
	}
}

// TestL4DefaultWeights — defaulty w1–w5 sú kotvou §4.1 (rozhodnutie U3
// Zmena na jednej strane (kod vs dokument) = červený test.
func TestL4DefaultWeights(t *testing.T) {
	w := DefaultL4Weights()
	near(t, "w1 severity", w.Severity, 0.40)
	near(t, "w2 novelty", w.Novelty, 0.20)
	near(t, "w3 impact", w.Impact, 0.15)
	near(t, "w4 trend", w.Trend, 0.15)
	near(t, "w5 staleness", w.Staleness, 0.15)

	pos := w.Severity + w.Novelty + w.Impact + w.Trend
	near(t, "súčet kladných váh", pos, 0.90)
	if !(w.Staleness >= 0) {
		t.Errorf("w5 = %v, staleness sa odčítava ako kladná magnitúda (F-206)", w.Staleness)
	}
}

// TestSeverityComponent — normalizácia Severity.Weight/4 (F-206)
// {0,25; 0,5; 0,75; 1}, neznáma hodnota = 0 (nie záporná).
func TestSeverityComponent(t *testing.T) {
	cases := []struct {
		s    domain.Severity
		want float64
	}{
		{domain.SeverityCritical, 1},
		{domain.SeverityHigh, 0.75},
		{domain.SeverityMedium, 0.5},
		{domain.SeverityLow, 0.25},
		{domain.Severity(""), 0},
		{domain.Severity("bogus"), 0},
	}
	for _, c := range cases {
		got := severityComponent(c.s)
		near(t, fmt.Sprintf("severityComponent(%q)", c.s), got, c.want)
		if got < 0 || got > 1 {
			t.Errorf("severityComponent(%q) = %v mimo [0,1]", c.s, got)
		}
	}
}

// TestNoveltyComponent — max(0, 1 − hours/6 h) (F-206): čerstvý výskyt = 1,
// lineárny pokles, za oknom 0, nikdy viac ako 1 (budúca pečiatka = skew).
func TestNoveltyComponent(t *testing.T) {
	cases := []struct {
		hours float64
		want  float64
	}{
		{0, 1},
		{1, 1 - 1.0/6.0},
		{3, 0.5},
		{5, 1.0 / 6.0},
		{6, 0},       // hranica okna = nula (window uplynul)
		{6.5, 0},     // za oknom
		{24 * 30, 0}, // mesačný "trvalý stav"
		{-1, 1},      // budúca pečiatka (skew) = plná novelty, nikdy > 1
		{-100, 1},
	}
	for _, c := range cases {
		got := noveltyComponent(c.hours)
		near(t, fmt.Sprintf("noveltyComponent(%v)", c.hours), got, c.want)
		if got < 0 || got > 1 {
			t.Errorf("noveltyComponent(%v) = %v mimo [0,1]", c.hours, got)
		}
	}
}

// TestImpactComponent — min(1, entities/10) (U3); nulový/záporný počet = 0.
func TestImpactComponent(t *testing.T) {
	cases := []struct {
		entities int
		want     float64
	}{
		{-5, 0},
		{0, 0},
		{1, 0.1},
		{3, 0.3},
		{5, 0.5},
		{9, 0.9},
		{10, 1}, // saturácia
		{50, 1}, // nad saturáciou
	}
	for _, c := range cases {
		got := impactComponent(c.entities)
		near(t, fmt.Sprintf("impactComponent(%d)", c.entities), got, c.want)
	}
}

// TestTrendComponent — min(1, max(0, delta)/20) (F-206 "rastúci
// recurrence_count"); klesajúca recidíva = 0, nie trest.
func TestTrendComponent(t *testing.T) {
	cases := []struct {
		delta float64
		want  float64
	}{
		{-100, 0},
		{-1, 0},
		{0, 0},
		{2, 0.1},
		{10, 0.5},
		{19, 0.95},
		{20, 1},
		{1000, 1},
	}
	for _, c := range cases {
		got := trendComponent(c.delta)
		near(t, fmt.Sprintf("trendComponent(%v)", c.delta), got, c.want)
	}
}

// TestScoreIsolation — každý komponent sa do skóre dostane nezávisle: s vahami,
// kde je nenulová len jedna váha, je skóre = váha · komponent. Testuje
// simultaneously znamienko mínus pri staleness a to, že komponenty sa
// nesčítavajú navzájom.
func TestScoreIsolation(t *testing.T) {
	full := ScoreInput{
		SeverityMedian:     domain.SeverityCritical,
		HoursSinceLastSeen: 0,
		DistinctEntities:   10,
		RecurrenceDelta24h: 20,
		LastChange:         l4T0,
		Now:                l4T0,
	}
	// všetky komponenty = 1 (critical, čerstvý, saturácie, žiadna penalita)
	zero := L4Weights{}

	onlySev := zero
	onlySev.Severity = 0.40
	near(t, "len w1 · critical", Score(full, onlySev), 0.40)

	onlyNov := zero
	onlyNov.Novelty = 0.20
	near(t, "len w2 · novelty(0 h)", Score(full, onlyNov), 0.20)

	onlyImp := zero
	onlyImp.Impact = 0.15
	near(t, "len w3 · impact(10)", Score(full, onlyImp), 0.15)

	onlyTrd := zero
	onlyTrd.Trend = 0.15
	near(t, "len w4 · trend(20)", Score(full, onlyTrd), 0.15)

	// staleness: znamienko mínus (in by "trvalý stav" zvyšoval prioritu)
	onlyStale := zero
	onlyStale.Staleness = 0.15
	if got := Score(full, onlyStale); got != 0 {
		t.Errorf("sama odčítaná penalita by sa mala orezať na 0, got %v", got)
	}
	in20 := full
	in20.LastChange = l4Ago(72*time.Hour + 24*time.Hour) // penalita 0,2
	pos := zero
	pos.Severity = 1.0  // kompenzácia, aby výsledok neorezal clamp
	pos.Staleness = 1.0 // penalita naplno (w5 = 1,0), znamienko mínus má l4.go
	near(t, "staleness odčítáva (penalita 0,2 · w5 1,0)", Score(in20, pos), 1-0.2)

	// defaultné váhy, plné komponenty, nulová penalita = súčet kladných = 0,90
	near(t, "plné komponenty na defaultných váhach", Score(full, DefaultL4Weights()), 0.90)
}

// TestScoreStalenessUsesSharedPenalty — L4 staleness spotrebúva TENTÚ ISTÚ
// zdieľanú funkciu ako lifecycle (S2/requirement): expected počítame priamo zo
// StalenessPenalty, nie z duplikovaného vzorca.
func TestScoreStalenessUsesSharedPenalty(t *testing.T) {
	w := DefaultL4Weights()
	in := ScoreInput{
		SeverityMedian:     domain.SeverityCritical,
		HoursSinceLastSeen: 0,
		DistinctEntities:   10,
		RecurrenceDelta24h: 20,
		Now:                l4T0,
	}
	offsets := []time.Duration{
		0,
		71 * time.Hour,
		72 * time.Hour,
		72*time.Hour + time.Second,
		73 * time.Hour,
		96 * time.Hour,  // 1 deň za oknom → 0,2
		120 * time.Hour, // 2 dni → 0,4
		144 * time.Hour, // 3 dni → cap 0,6
		72*time.Hour + 30*24*time.Hour,
	}
	for _, off := range offsets {
		in.LastChange = l4T0.Add(-off)
		p := StalenessPenalty(in.LastChange, in.Now)
		want := 0.90 - w.Staleness*p
		if want < 0 {
			want = 0
		}
		got := Score(in, w)
		near(t, fmt.Sprintf("Score(lastChange = −%v)", off), got, want)
	}
}

// TestScoreClampBounds — clamp na [0,1] obojsmerne: ručne nastavené váhy
// môžu súčet dostať nad 1 (horná hranica) aj pod 0 (ťah staleness, dolná
// hranica); NaN defenzívne = spodná hranica.
func TestScoreClampBounds(t *testing.T) {
	fresh := ScoreInput{
		SeverityMedian:     domain.SeverityCritical,
		HoursSinceLastSeen: 0,
		DistinctEntities:   10,
		RecurrenceDelta24h: 20,
		LastChange:         l4T0,
		Now:                l4T0,
	}
	hot := L4Weights{Severity: 1, Novelty: 1, Impact: 1, Trend: 1}
	if got := Score(fresh, hot); got != 1 {
		t.Errorf("horná hranica: Score = %v, chcelo sa 1 (clamp)", got)
	}

	// dolná hranica: slabé komponenty, veľká penalita (w5 > súčet kladných)
	cold := ScoreInput{SeverityMedian: domain.SeverityLow, HoursSinceLastSeen: 30, Now: l4T0}
	coldWeights := L4Weights{Severity: 0.40, Staleness: 1}
	cold.LastChange = l4Ago(72*time.Hour + 10*24*time.Hour)
	if got := Score(cold, coldWeights); got != 0 {
		t.Errorf("dolná hranica: Score = %v, chcelo sa 0 (clamp záporného súčtu)", got)
	}

	nan := fresh
	nan.RecurrenceDelta24h = math.NaN()
	if got := Score(nan, DefaultL4Weights()); got != 0 {
		t.Errorf("NaN vstup: Score = %v, chcelo sa 0 (defenzívna spodná hranica)", got)
	}

	// rozsah pre množinu vstupov (žiadny komponent nesmie prerásť [0,1])
	for _, sev := range []domain.Severity{domain.SeverityLow, domain.SeverityMedium, domain.SeverityHigh, domain.SeverityCritical} {
		for _, hours := range []float64{-1, 0, 2, 6, 100} {
			in := ScoreInput{
				SeverityMedian:     sev,
				HoursSinceLastSeen: hours,
				DistinctEntities:   7,
				RecurrenceDelta24h: 12,
				LastChange:         l4Ago(100 * time.Hour),
				Now:                l4T0,
			}
			if got := Score(in, DefaultL4Weights()); got < 0 || got > 1 {
				t.Errorf("Score = %v mimo [0,1] (sev=%s hours=%v)", got, sev, hours)
			}
		}
	}
}

// TestScoreInputHasNoFirstSeen — GPT S-03 (F-206): first_seen NIE JE
// vstupom L4 a v API nesmie ani existovať (inak by reopen vracal plnú
// novelty — zombie fingerprint z auditu C-2). Test ide po MENÁCH polí,
// aby návrat prvého výskytu neodniesol len komentár.
func TestScoreInputHasNoFirstSeen(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(ScoreInput{}), reflect.TypeOf(BandInput{})} {
		for i := 0; i < typ.NumField(); i++ {
			name := strings.ToLower(typ.Field(i).Name)
			if strings.Contains(name, "first") {
				t.Fatalf("%s má pole %s — first_seen musí ostať mimo L4 API (GPT S-03)",
					typ.Name(), typ.Field(i).Name)
			}
		}
	}
	if _, ok := reflect.TypeOf(ScoreInput{}).FieldByName("HoursSinceLastSeen"); !ok {
		t.Fatal("ScoreInput.HoursSinceLastSeen chýba — novelty sa počítava z last_seen")
	}
}

// TestScorePureFunction — Score je čistá funkcia (žiadny globálny stav,
// žiadna mutácia vstupu): rovnaký vstup = rovnaký výsledok.
func TestScorePureFunction(t *testing.T) {
	in := ScoreInput{
		SeverityMedian:     domain.SeverityHigh,
		HoursSinceLastSeen: 2,
		DistinctEntities:   4,
		RecurrenceDelta24h: 6,
		LastChange:         l4Ago(90 * time.Hour),
		Now:                l4T0,
	}
	before := in
	first := Score(in, DefaultL4Weights())
	second := Score(in, DefaultL4Weights())
	if first != second {
		t.Fatalf("Score nie je deterministická: %v vs %v", first, second)
	}
	if in != before {
		t.Errorf("Score mutuje vstup: %+v vs %+v", in, before)
	}
}

// TestBandMatrix — P-bandy z dvoch rozhodnutí (F-206): záchranná váha severity
// NEZÁVISLE od poradia (critical → P1 za akéhokoľvek ranku) a percentilové
// prahy top-10 % / top-25 % (ostre hranice: rank = 0,10 už nie je top-10 %).
func TestBandMatrix(t *testing.T) {
	cases := []struct {
		name     string
		severity domain.Severity
		rank     float64
		want     L4Band
	}{
		// záchranná váha severity — regardless of rank
		{"critical mimo top", domain.SeverityCritical, 0.95, BandP1},
		{"critical mimo populáciu", domain.SeverityCritical, ExcludedRank, BandP1},
		{"critical v top-10 %", domain.SeverityCritical, 0, BandP1},
		{"high mimo top-25 %", domain.SeverityHigh, 0.99, BandP2},
		{"high v top-10 % (P1 má prednosť)", domain.SeverityHigh, 0.05, BandP1},
		{"medium v top-10 %", domain.SeverityMedium, 0.0999, BandP1},
		{"medium v top-25 %", domain.SeverityMedium, 0.2499, BandP2},
		{"medium mimo top-25 %", domain.SeverityMedium, 0.25, BandP3},
		{"low v top-10 %", domain.SeverityLow, 0.02, BandP1},
		{"low v top-25 %", domain.SeverityLow, 0.20, BandP2},
		{"low mimo top-25 %", domain.SeverityLow, 0.90, BandP4},
		{"neznáma severity mimo populáciu", domain.Severity("bogus"), ExcludedRank, BandP4},
		{"prázdna severity mimo populáciu", domain.Severity(""), ExcludedRank, BandP4},

		// ostré hranice prahov (<, nie ≤)
		{"rank presne 0,10 — už nie top-10 %", domain.SeverityMedium, TopFractionP1, BandP2},
		{"rank tesne pod 0,10 — top-10 %", domain.SeverityMedium, TopFractionP1 - (1.0 / 1024), BandP1},
		{"rank presne 0,25 — už nie top-25 %", domain.SeverityMedium, TopFractionP2, BandP3},
		{"rank tesne pod 0,25 — top-25 %", domain.SeverityMedium, TopFractionP2 - (1.0 / 1024), BandP2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Band(c.severity, c.rank); got != c.want {
				t.Fatalf("Band(%s, rank=%v) = %s, chcelo sa %s", c.severity, c.rank, got, c.want)
			}
		})
	}
}

// TestAssignBandsResolvedExcludedFromBase — AK requirement "percentily čisté"
// (§2.2 E3): resolved nie je v percentilovej populácii, takže
// nezvyšuje prah pre ostatných; active|stale|muted v nej sú.
func TestAssignBandsResolvedExcludedFromBase(t *testing.T) {
	states := []domain.ProblemState{domain.ProblemActive, domain.ProblemStale, domain.ProblemMuted, domain.ProblemResolved}
	in := make([]BandInput, 0, len(states))
	for i, st := range states {
		in = append(in, BandInput{
			Fingerprint:    fmt.Sprintf("fp-base-%d", i),
			State:          st,
			SeverityMedian: domain.SeverityMedium,
			LastSeen:       l4Ago(time.Duration(i) * time.Hour),
			Score:          0.5,
		})
	}

	got := AssignBands(in, l4T0)
	if len(got) != len(in) {
		t.Fatalf("výstup = %d, očakávaných %d (poradie vstupu zachované)", len(got), len(in))
	}
	for i, a := range got {
		wantIn := states[i] != domain.ProblemResolved
		if a.InPercentileBase != wantIn {
			t.Errorf("InPercentileBase(%s) = %v, chcelo sa %v", states[i], a.InPercentileBase, wantIn)
		}
		if states[i] == domain.ProblemResolved {
			if a.PercentileRank != ExcludedRank {
				t.Errorf("resolved rank = %v, chcelo sa ExcludedRank %v", a.PercentileRank, ExcludedRank)
			}
		} else {
			if a.PercentileRank < 0 || a.PercentileRank >= 1 {
				t.Errorf("%s rank = %v, člen populácie má mať rank ∈ [0,1)", states[i], a.PercentileRank)
			}
		}
		if a.Fingerprint != in[i].Fingerprint {
			t.Errorf("výstup [%d] = %s, chcelo sa %s", i, a.Fingerprint, in[i].Fingerprint)
		}
	}

	// 3 členovia populácie → ranky 0, 1/3, 2/3. medium: rank 0 < 0,10 → P1,
	// 1/3 a 2/3 sú nad 0,25 → P3 (top-25 % pri N=3 nikoho neobsiahne —
	// prah je ostrý, ⌈0,25·3⌉ = 1 člen a to je rank 0)
	wantRank := []float64{0, 1.0 / 3.0, 2.0 / 3.0}
	wantBand := []L4Band{BandP1, BandP3, BandP3}
	for i := range wantRank {
		near(t, fmt.Sprintf("rank aktívneho člena [%d]", i), got[i].PercentileRank, wantRank[i])
		if got[i].Band != wantBand[i] {
			t.Errorf("band aktívneho člena [%d] = %s, chcelo sa %s", i, got[i].Band, wantBand[i])
		}
	}
	// resolved medium = mimo populáciu → P3 (rozhoduje len severity, nie percentil)
	if got[3].Band != BandP3 {
		t.Errorf("resolved medium band = %s, chcelo sa P3", got[3].Band)
	}
}

// TestAssignBandsPopulationWindow — percentilová populácia vidí len last_seen
// z posledných 7 dní (F-206): hranica je inkluzívna (rovnaká konektivita ako
// store.ListPercentileBase last_seen ≥ since), nulový LastSeen = "čas neznámy"
// = mimo konzervatívne.
func TestAssignBandsPopulationWindow(t *testing.T) {
	in := []BandInput{
		{Fingerprint: "fp-edge", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(7 * 24 * time.Hour), Score: 0.5},
		{Fingerprint: "fp-fresh", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(7*24*time.Hour - time.Second), Score: 0.5},
		{Fingerprint: "fp-old", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(7*24*time.Hour + time.Second), Score: 0.9},
		{Fingerprint: "fp-zero", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, Score: 0.9},
		{Fingerprint: "fp-future", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4T0.Add(time.Hour), Score: 0.5},
	}
	got := AssignBands(in, l4T0)

	if !got[0].InPercentileBase {
		t.Errorf("last_seen presne now−7 d patrí do populácie (inkluzívna hranica)")
	}
	if !got[1].InPercentileBase {
		t.Errorf("last_seen tesne pred hranicou patrí do populácie")
	}
	if got[2].InPercentileBase {
		t.Errorf("last_seen o 1 s starší než 7 d mimo populáciu")
	}
	if got[2].PercentileRank != ExcludedRank {
		t.Errorf("starý problém rank = %v, chcelo sa ExcludedRank", got[2].PercentileRank)
	}
	if got[3].InPercentileBase {
		t.Errorf("nulový LastSeen = čas neznámy → mimo populáciu (konzervatívne)")
	}
	if !got[4].InPercentileBase {
		t.Errorf("last_seen v budúcnosti (skew) patrí do populácie — nie je starší ako okno")
	}
	// vysoko skórovaný starý problém nesmie byť P1 cez percentil (len severity)
	if got[2].Band != BandP3 {
		t.Errorf("starý medium band = %s, chcelo sa P3 (percentil ho nevidí)", got[2].Band)
	}
}

// TestAssignBandsDeterministicTieBreak — dokumentované pravidlo l4.go: score
// zostupne, pri zhode fingerprint lexikograficky vzostupne. Band teda
// nezavisí od poradia vstupu a výstup je v poradí vstupu.
func TestAssignBandsDeterministicTieBreak(t *testing.T) {
	mk := func(order []string) []BandInput {
		out := make([]BandInput, 0, len(order))
		for _, fp := range order {
			out = append(out, BandInput{
				Fingerprint:    fp,
				State:          domain.ProblemActive,
				SeverityMedian: domain.SeverityMedium,
				LastSeen:       l4Ago(time.Hour),
				Score:          0.5, // zhodné skóre → rozhoduje tie-break
			})
		}
		return out
	}
	// päť prvkov s rovnakým skóre v štyroch rôznych vstupných poradí →
	// bandy musia byť identické per fingerprint (žiadna závislosť od vstupu)
	perm := [][]string{
		{"fp-c", "fp-a", "fp-e", "fp-b", "fp-d"},
		{"fp-e", "fp-d", "fp-c", "fp-b", "fp-a"},
		{"fp-b", "fp-e", "fp-a", "fp-d", "fp-c"},
		{"fp-a", "fp-b", "fp-c", "fp-d", "fp-e"},
	}
	byFingerprint := map[string]L4Band{}
	for _, order := range perm {
		got := AssignBands(mk(order), l4T0)
		if len(got) != len(order) {
			t.Fatalf("dĺžka výstupu = %d, chcelo sa %d", len(got), len(order))
		}
		for i, a := range got {
			if a.Fingerprint != order[i] {
				t.Fatalf("výstup nie je v poradí vstupu: [%d] = %s, chcelo sa %s", i, a.Fingerprint, order[i])
			}
			if prev, seen := byFingerprint[a.Fingerprint]; seen && prev != a.Band {
				t.Fatalf("tie-break nie je deterministický: %s = %s a %s", a.Fingerprint, prev, a.Band)
			}
			byFingerprint[a.Fingerprint] = a.Band
		}
	}
	// lexikografické poradie pri zhode skóre: a rank 0 (top-10 %) → P1,
	// b rank 1/5 = 0,2 (top-25 %) → P2, c/d/e ranky 0,4+ → P3 (medium)
	want := map[string]L4Band{"fp-a": BandP1, "fp-b": BandP2, "fp-c": BandP3, "fp-d": BandP3, "fp-e": BandP3}
	for fp, wb := range want {
		if byFingerprint[fp] != wb {
			t.Errorf("tie-break: %s = %s, chcelo sa %s (celkovo %v)", fp, byFingerprint[fp], wb, byFingerprint)
		}
	}
}

// TestAssignBandsSortsByScore — poradie v populácii je zostupne podľa skóre
// (F-206 "top-X % L4 score"); band z neho vychádza.
func TestAssignBandsSortsByScore(t *testing.T) {
	in := []BandInput{
		{Fingerprint: "fp-5", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(time.Hour), Score: 0.10},
		{Fingerprint: "fp-1", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(time.Hour), Score: 0.90},
		{Fingerprint: "fp-3", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(time.Hour), Score: 0.50},
		{Fingerprint: "fp-2", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(time.Hour), Score: 0.70},
		{Fingerprint: "fp-4", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(time.Hour), Score: 0.30},
	}
	got := AssignBands(in, l4T0)
	// ranky 0, 1/5, 2/5, 3/5, 4/5 → medium: P1 (0 < 0,10), P2 (0,2 < 0,25),
	// P3, P3, P3 — poradie podľa skóre, nie podľa vstupu
	wantRank := []float64{0.8, 0, 0.4, 0.2, 0.6} // index vstupu → rank (pos/5)
	wantBand := []L4Band{BandP3, BandP1, BandP3, BandP2, BandP3}
	for i := range in {
		near(t, in[i].Fingerprint+" rank", got[i].PercentileRank, wantRank[i])
		if got[i].Band != wantBand[i] {
			t.Errorf("%s band = %s, chcelo sa %s", in[i].Fingerprint, got[i].Band, wantBand[i])
		}
	}
	if got[1].PercentileRank != 0 {
		t.Errorf("najlepšie skóre rank = %v, chcelo sa 0", got[1].PercentileRank)
	}
}

// TestAssignBandsTopFractionCount — veľkosť top-10 % populácie = ⌈0,10·N⌉
// (l4.go: rank = poradie/N, prah ostre <): pre N = 380 presne 38,
// pre malé N aspoň jeden člen (rank 0).
func TestAssignBandsTopFractionCount(t *testing.T) {
	n := 380 // §2.3: ~380 clusterov po korelácii
	in := make([]BandInput, 0, n)
	for i := 0; i < n; i++ {
		in = append(in, BandInput{
			Fingerprint:    fmt.Sprintf("fp-n%03d", i),
			State:          domain.ProblemActive,
			SeverityMedian: domain.SeverityMedium,
			LastSeen:       l4Ago(time.Duration(i%24) * time.Hour),
			// skóre rôzne pre každý indeks → poradie je jednoznačné
			Score: 1 - float64(i)/float64(n+1),
		})
	}
	got := AssignBands(in, l4T0)

	var top10, top25 int
	for _, a := range got {
		if !a.InPercentileBase {
			t.Fatalf("%s by mal byť v populácii", a.Fingerprint)
		}
		if a.PercentileRank < TopFractionP1 {
			top10++
		}
		if a.PercentileRank < TopFractionP2 {
			top25++
		}
	}
	if top10 != 38 {
		t.Errorf("top-10 %% z %d = %d, chcelo sa 38 (docs/03 §2.3)", n, top10)
	}
	if top25 != 95 {
		t.Errorf("top-25 %% z %d = %d, chcelo sa 95", n, top25)
	}
	// najlepší podľa skóre je v top-10 % a je P1
	if got[0].Fingerprint != "fp-n000" || got[0].Band != BandP1 {
		t.Errorf("najlepší kandidát = %s band %s, chcelo sa fp-n000 P1", got[0].Fingerprint, got[0].Band)
	}

	// malé N: rank 0 je vždy < 0,10 → aspoň jeden P1
	small := AssignBands([]BandInput{
		{Fingerprint: "s-a", State: domain.ProblemActive, SeverityMedian: domain.SeverityLow, LastSeen: l4Ago(time.Hour), Score: 0.9},
		{Fingerprint: "s-b", State: domain.ProblemActive, SeverityMedian: domain.SeverityLow, LastSeen: l4Ago(time.Hour), Score: 0.8},
		{Fingerprint: "s-c", State: domain.ProblemActive, SeverityMedian: domain.SeverityLow, LastSeen: l4Ago(time.Hour), Score: 0.7},
	}, l4T0)
	if small[0].Band != BandP1 || small[1].Band != BandP4 || small[2].Band != BandP4 {
		t.Errorf("malé N bandy = %s/%s/%s, chcelo sa P1/P4/P4 (rank 0 jediny pod prahom)",
			small[0].Band, small[1].Band, small[2].Band)
	}
}

// TestAssignBandsEmptyBase — populácia bez členov (všetci resolved / starí):
// band rozhoduje iba záchranná váha severity, rank = ExcludedRank pre všetkých
// — resolved teda nikdy nie je "top 10 %", ale critical zostáva P1 (F-206).
func TestAssignBandsEmptyBase(t *testing.T) {
	in := []BandInput{
		{Fingerprint: "e-crit", State: domain.ProblemResolved, SeverityMedian: domain.SeverityCritical, LastSeen: l4Ago(30 * 24 * time.Hour), Score: 0.9},
		{Fingerprint: "e-high", State: domain.ProblemResolved, SeverityMedian: domain.SeverityHigh, LastSeen: l4Ago(time.Hour), Score: 0.8},
		{Fingerprint: "e-med", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(30 * 24 * time.Hour), Score: 0.7},
		{Fingerprint: "e-low", State: domain.ProblemResolved, SeverityMedian: domain.SeverityLow, LastSeen: l4Ago(time.Hour), Score: 0.6},
	}
	got := AssignBands(in, l4T0)
	want := []L4Band{BandP1, BandP2, BandP3, BandP4}
	for i, a := range got {
		if a.InPercentileBase {
			t.Errorf("%s v prázdnej populácii — nemôže byť člen", a.Fingerprint)
		}
		if a.PercentileRank != ExcludedRank {
			t.Errorf("%s rank = %v, chcelo sa ExcludedRank %v", a.Fingerprint, a.PercentileRank, ExcludedRank)
		}
		if a.Band != want[i] {
			t.Errorf("%s band = %s, chcelo sa %s (len severity)", a.Fingerprint, a.Band, want[i])
		}
	}
	if got[0].Band != BandP1 {
		t.Errorf("resolved critical by mal zostať P1 (záchranná váha severity)")
	}
}

// TestAssignBandsNilAndPure — prázdny/nulový vstup = prázdny výstup bez paniky;
// funkcia nemutuje vstup (percentily počítame nad kópiou indexov).
func TestAssignBandsNilAndPure(t *testing.T) {
	if got := AssignBands(nil, l4T0); len(got) != 0 {
		t.Errorf("nil vstup → %d výsledkov, chcelo sa 0", len(got))
	}
	if got := AssignBands([]BandInput{}, l4T0); len(got) != 0 {
		t.Errorf("prázdny vstup → %d výsledkov, chcelo sa 0", len(got))
	}

	in := []BandInput{
		{Fingerprint: "p-a", State: domain.ProblemActive, SeverityMedian: domain.SeverityHigh, LastSeen: l4Ago(time.Hour), Score: 0.7},
		{Fingerprint: "p-b", State: domain.ProblemStale, SeverityMedian: domain.SeverityLow, LastSeen: l4Ago(2 * time.Hour), Score: 0.3},
	}
	before := append([]BandInput(nil), in...)
	_ = AssignBands(in, l4T0)
	for i := range in {
		if in[i] != before[i] {
			t.Errorf("AssignBands mutuje vstup [%d]: %+v vs %+v", i, in[i], before[i])
		}
	}
}

// TestAssignBandsBandConsistency —∀ kandidátov platí definícia bandu
// (P1 = critical ∨ rank < 0,10; P2 = high ∨ rank < 0,25; P3 = medium;
// P4 = low): band sa dá nezávisle zrekonštruovať zo severity + ranku.
func TestAssignBandsBandConsistency(t *testing.T) {
	in := []BandInput{
		{Fingerprint: "x-1", State: domain.ProblemActive, SeverityMedian: domain.SeverityCritical, LastSeen: l4Ago(time.Hour), Score: 0.1},
		{Fingerprint: "x-2", State: domain.ProblemStale, SeverityMedian: domain.SeverityHigh, LastSeen: l4Ago(2 * time.Hour), Score: 0.2},
		{Fingerprint: "x-3", State: domain.ProblemMuted, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(3 * time.Hour), Score: 0.8},
		{Fingerprint: "x-4", State: domain.ProblemActive, SeverityMedian: domain.SeverityLow, LastSeen: l4Ago(4 * time.Hour), Score: 0.9},
		{Fingerprint: "x-5", State: domain.ProblemResolved, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(time.Hour), Score: 0.95},
		{Fingerprint: "x-6", State: domain.ProblemActive, SeverityMedian: domain.SeverityMedium, LastSeen: l4Ago(9 * 24 * time.Hour), Score: 0.85},
	}
	got := AssignBands(in, l4T0)
	for i, a := range got {
		if want := Band(a.SeverityMedian, a.PercentileRank); a.Band != want {
			t.Errorf("%s band = %s, nezávislá rekonštrukcia Band(%s, %v) = %s",
				a.Fingerprint, a.Band, a.SeverityMedian, a.PercentileRank, want)
		}
		if a.InPercentileBase && in[i].State == domain.ProblemResolved {
			t.Errorf("resolved %s v percentilovej populácii (AK percentily čisté)", a.Fingerprint)
		}
	}

	// nezávislé počítadlo: top-10 % členovia majú band P1 (rank < 0,10)
	var ranks []float64
	for _, a := range got {
		if a.InPercentileBase {
			ranks = append(ranks, a.PercentileRank)
		}
	}
	sort.Float64s(ranks)
	if len(ranks) != 4 || ranks[0] != 0 {
		t.Fatalf("populácia = %d členovia s rankmi %v, chceli sa 4 členovia s rankom 0 na prvej pozícii", len(ranks), ranks)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
