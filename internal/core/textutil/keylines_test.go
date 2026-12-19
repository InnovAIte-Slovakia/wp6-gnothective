package textutil

// keylines_test.go — requirement S1: key-line geometria pin.
// Pokrýva: merge okien, hranice (prvý/posledný riadok), anchor na riadku 53
// z 60-riadkovej fixture (za head-50 hranicou), no-anchor fallback = head
// view byte-parita (HeadLines/TruncateLines), elision markery (tail aj mid),
// covered flag, case-insensitive match, parita oboch renderov (agent text
// obsah ⊆ view), headN<=0 hranice.

import (
	"fmt"
	"strings"
	"testing"
)

// klEntity — anchor hodnota fixture (v raw sa vyskytuje LEN na anchorAt riadku).
const klEntity = "report-service.example.com"

// klFixture — n riadkov "line-XXX ..."; riadok anchorAt nesie entitu
// (case-insensitive substring match), ostatné sú bez anchorov.
func klFixture(n, anchorAt int) string {
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		if i == anchorAt {
			out = append(out, fmt.Sprintf("line-%03d host=%s state=broken", i, klEntity))
			continue
		}
		out = append(out, fmt.Sprintf("line-%03d shard=%02d state=steady", i, i))
	}
	return strings.Join(out, "\n")
}

func klLine(raw string, i int) string { return strings.Split(raw, "\n")[i-1] }

// TestKeyLineViewWindowMerge — anchor na riadku 53/60: head 1..50 ∪ okno
// 48..58 (window 5) = riadky 1..58; riadok 53 (entita) prítomný, 59/60 nie
// (vynechané), covered=false. Toto je AK-1 geometria (doRefetch/adapter).
func TestKeyLineViewWindowMerge(t *testing.T) {
	raw := klFixture(60, 53)
	view, covered := KeyLineView(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	if covered {
		t.Fatal("covered musí byť false (riadky 59..60 vynechané)")
	}
	lines := strings.Split(view, "\n")
	if len(lines) != 58 {
		t.Fatalf("view riadkov = %d, want 58 (1..50 ∪ 48..58)", len(lines))
	}
	if !strings.Contains(view, klLine(raw, 53)) {
		t.Fatal("riadok 53 (anchor) musí byť vo view")
	}
	if !strings.Contains(view, klLine(raw, 58)) {
		t.Fatal("riadok 58 (posledný okna) musí byť vo view")
	}
	if strings.Contains(view, klLine(raw, 59)) || strings.Contains(view, klLine(raw, 60)) {
		t.Fatal("riadky 59..60 nesmú byť vo view")
	}
}

// TestKeyLineKeepMergesOverlapping — dva anchory (10, 12) s oknom 5 → JEDEN
// zlúčený úsek 5..17 (merge, žiadne duplicity).
func TestKeyLineKeepMergesOverlapping(t *testing.T) {
	raw := klFixture(30, 10) + "\n" + klEntity // druhý výskyt entity na riadku 31
	lines := strings.Split(raw, "\n")
	keep, covered := keyLineKeep(lines, []string{klEntity}, 1, 5)
	if covered {
		t.Fatal("covered=false want (30+ riadkov, head=1, okná 5..15 a 30..31)")
	}
	want := map[int]bool{0: true} // head riadok 1 (index 0)
	for i := 4; i <= 14; i++ {
		want[i] = true
	}
	for i := 25; i <= 30; i++ {
		want[i] = true // okno 26..30 (indexy) okolo druhého výskytu (riadok 31)
	}
	if !keep[30] {
		t.Fatal("anchor riadok 31 musí byť pokrytý (druhé okno)")
	}
	if keep[15] || keep[24] {
		t.Fatalf("medzery medzi oknami nesmú byť pokryté (keep[15]=%v keep[24]=%v)", keep[15], keep[24])
	}
	for i := 0; i <= 14; i++ {
		if keep[i] != want[i] {
			t.Fatalf("keep[%d] = %v, want %v (zlúčené okno 5..15)", i, keep[i], want[i])
		}
	}
}

// TestKeyLineViewBoundary — anchor na PRVOM riadku (okno sa clampuje, žiadny
// negatívny index) a na POSLEDNOM riadku (clamp na koniec).
func TestKeyLineViewBoundary(t *testing.T) {
	raw := klFixture(20, 1)
	view, covered := KeyLineView(raw, []string{klEntity}, 3, 5)
	if covered {
		t.Fatal("covered=false want (20 riadkov, head=3, okno 1..6)")
	}
	if n := strings.Count(view, "\n") + 1; n != 6 {
		t.Fatalf("riadkov view = %d, want 6 (head 1..3 ∪ okno 1..6)", n)
	}

	raw2 := klFixture(20, 20)
	view2, _ := KeyLineView(raw2, []string{klEntity}, 3, 5)
	if !strings.Contains(view2, klLine(raw2, 20)) {
		t.Fatal("anchor na poslednom riadku musí byť pokrytý (okno clamp na koniec)")
	}
	if !strings.Contains(view2, klLine(raw2, 19)) {
		t.Fatal("riadok 19 je v okne posledného riadku (15..20) — musí byť pokrytý")
	}
	if strings.Contains(view2, klLine(raw2, 13)) {
		t.Fatal("riadok 13 je mimo okna posledného riadku aj head — nesmie byť pokrytý")
	}
}

// TestKeyLineNoAnchorFallback — bez anchorov (a bez matchu) = presná
// byte-parita s existujúcimi primitívmi: KeyLineView == HeadLines (gate báza,
// #153 pin), KeyLineAgentText == TruncateLines (agentský view, marker
// family). Prázdny/whitespace anchor sa ignoruje (nezhodí fallback).
func TestKeyLineNoAnchorFallback(t *testing.T) {
	raw := klFixture(80, 0) // žiadny anchor v raw
	if view, covered := KeyLineView(raw, nil, 50, DefaultKeyLineWindow); view != HeadLines(raw, 50) || covered {
		t.Fatal("bez anchorov: KeyLineView musí byť byte-parita HeadLines(raw,50)")
	}
	for _, anchors := range [][]string{nil, {}, {"", "   "}, {"no-such-entity-xyz"}} {
		if view, covered := KeyLineView(raw, anchors, 50, DefaultKeyLineWindow); view != HeadLines(raw, 50) || covered {
			t.Fatalf("anchors=%v: KeyLineView musí ostať HeadLines fallback", anchors)
		}
		if got := KeyLineAgentText(raw, anchors, 50, DefaultKeyLineWindow); got != TruncateLines(raw, 50) {
			t.Fatalf("anchors=%v: KeyLineAgentText musí byť byte-parita TruncateLines(raw,50)", anchors)
		}
	}
	// krátky raw → obe strany vracajú vstup nezmenený (bez markeru).
	short := klFixture(10, 3)
	if view, covered := KeyLineView(short, []string{klEntity}, 50, DefaultKeyLineWindow); view != short || !covered {
		t.Fatal("krátky raw: KeyLineView == raw, covered=true")
	}
	if got := KeyLineAgentText(short, []string{klEntity}, 50, DefaultKeyLineWindow); got != short {
		t.Fatal("krátky raw: agent text == raw (žiadny marker)")
	}
}

// TestKeyLineAgentTextMarker — anchor na 53/60: agentská podoba = riadky 1..58
// + tail marker "... [truncated: 2 more lines]" (presne formát truncateLines);
// entita (riadok 53) vo view, riadky 59..60 NIE; žiadny mid marker (okno
// 48..58 prekrýva head 1..50 → jediný súvislý úsek).
func TestKeyLineAgentTextMarker(t *testing.T) {
	raw := klFixture(60, 53)
	got := KeyLineAgentText(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	if !strings.HasSuffix(got, "\n... [truncated: 2 more lines]") {
		t.Fatalf("tail marker chýba/zlý (want suffix okolo posledných 2 vynechaných riadkov)")
	}
	if !strings.Contains(got, klLine(raw, 53)) {
		t.Fatal("riadok 53 (anchor entita) musí byť v agentskom view")
	}
	if strings.Contains(got, klLine(raw, 59)) || strings.Contains(got, klLine(raw, 60)) {
		t.Fatal("riadky 59..60 nesmú byť v agentskom view")
	}
	if strings.Contains(got, "lines omitted") {
		t.Fatal("jediný súvislý úsek nesmie niesť mid marker")
	}
}

// TestKeyLineAgentTextMidGap — anchor na 60/60: head 1..50 ∪ okno 55..60 →
// medzera 51..54 dostane mid marker, žiadny tail (posledný riadok pokrytý).
func TestKeyLineAgentTextMidGap(t *testing.T) {
	raw := klFixture(60, 60)
	got := KeyLineAgentText(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	if !strings.Contains(got, "... [truncated: 4 lines omitted] ...") {
		t.Fatalf("mid marker medzery 51..54 chýba: %q", got)
	}
	if strings.Contains(got, "more lines") {
		t.Fatal("tail marker nesmie byť (posledný riadok je pokrytý oknom)")
	}
	if !strings.Contains(got, klLine(raw, 60)) {
		t.Fatal("riadok 60 (anchor) musí byť vo view")
	}
	if strings.Contains(got, klLine(raw, 52)) {
		t.Fatal("riadok 52 (medzera) nesmie byť vo view")
	}
	// gate báza tej istej geometrie: markerless, medzera len vynechaná.
	view, covered := KeyLineView(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	if covered {
		t.Fatal("covered=false want")
	}
	if strings.Contains(view, "truncated") || strings.Contains(view, klLine(raw, 52)) {
		t.Fatal("gate báza musí byť markerless a bez medzery")
	}
}

// TestKeyLineCaseInsensitive — match je case-insensitive na oboch stranách.
func TestKeyLineCaseInsensitive(t *testing.T) {
	raw := "prefix state=UP HOST=REPORT-SERVICE.EXAMPLE.COM x\nother line\nother line2"
	view, _ := KeyLineView(raw, []string{strings.ToLower(klEntity)}, 1, 0)
	if !strings.Contains(view, "REPORT-SERVICE.EXAMPLE.COM") {
		t.Fatal("uppercase výskyt entity musí byť pokrytý (case-insensitive)")
	}
}

// TestKeyLineParityAgentTextSubsetView — parita je štrukturálna: každý
// NE-markerový riadok agentskej podoby sa nachádza aj v gate view (gate báza
// ⊇ agent view; dizajn (3)); markery sú len agentská dekorácia (doktrína #153).
func TestKeyLineParityAgentTextSubsetView(t *testing.T) {
	raw := klFixture(60, 53)
	agent := KeyLineAgentText(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	view, _ := KeyLineView(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	inView := make(map[string]bool)
	for _, ln := range strings.Split(view, "\n") {
		inView[ln] = true
	}
	for _, ln := range strings.Split(agent, "\n") {
		if strings.Contains(ln, "[truncated:") {
			continue // marker = dekorácia, nie obsah dôkazu
		}
		if !inView[ln] {
			t.Fatalf("riadok agentského view chýba v gate báze: %q", ln)
		}
	}
}

// TestKeyLineHeadBoundaries — headN<=0 hranice podľa rodovej línie:
// KeyLineView ide HeadLines líniou (n<=0 → ""), KeyLineAgentText
// TruncateLines líniou (maxLines<=0 → vstup nezmenený). window<0 → 0.
func TestKeyLineHeadBoundaries(t *testing.T) {
	raw := "a\nb\nc"
	if view, covered := KeyLineView(raw, []string{"a"}, 0, 5); view != "" || covered {
		t.Fatalf("headN=0: view=%q covered=%v, want \"\"/false (HeadLines línia)", view, covered)
	}
	if got := KeyLineAgentText(raw, []string{"a"}, 0, 5); got != raw {
		t.Fatalf("headN=0: agent text=%q, want raw (TruncateLines línia)", got)
	}
	if _, covered := keyLineKeep(strings.Split(raw, "\n"), []string{"a"}, 2, -1); covered {
		t.Fatal("window=-1: clamp na 0 → match riadok len so sebou")
	}
	keep, _ := keyLineKeep(strings.Split(raw, "\n"), []string{"b"}, 0, -1)
	if !keep[1] || keep[0] || keep[2] {
		t.Fatalf("window=-1: keep=%v, want len match riadok 2", keep)
	}
}

// TestKeyLineEmptyRaw — prázdny raw: jedna prázdna linka (Split konvencia),
// view == "" a covered=true; agent text == "".
func TestKeyLineEmptyRaw(t *testing.T) {
	if view, covered := KeyLineView("", []string{klEntity}, 50, DefaultKeyLineWindow); view != "" || !covered {
		t.Fatalf("prázdny raw: view=%q covered=%v", view, covered)
	}
	if got := KeyLineAgentText("", []string{klEntity}, 50, DefaultKeyLineWindow); got != "" {
		t.Fatalf("prázdny raw agent text: %q", got)
	}
}

// TestKeyLineAgentTextFlagged_BoundedBodyParity — S8: flagged agent view má
// príznak PRVÝ (riadková jednotka: total = logické riadky rawu, shown = pokryté
// riadky) a telo bajtovo identické KeyLineAgentText (elision markery ostávajú —
// anti-halucinačný signál agenta).
func TestKeyLineAgentTextFlagged_BoundedBodyParity(t *testing.T) {
	raw := klFixture(60, 53)
	body := KeyLineAgentText(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	got := KeyLineAgentTextFlagged(raw, []string{klEntity}, 50, DefaultKeyLineWindow)
	want := TruncationFlagLine(true, 60, 58, LinesOmittedHint(60, 58)) + "\n" + body
	if got != want {
		t.Fatalf("flagged view = %q, čakám %q", got, want)
	}
	if !strings.Contains(got, "... [truncated: 2 more lines]") {
		t.Fatal("elision marker tela musí zostať (anti-halucinačná poctivosť)")
	}
}

// TestKeyLineAgentTextFlagged_CompleteRender — pokrytý raw (žiadne okno
// vynechané): príznak truncated=false, total == shown, telo = raw byte-identicky.
func TestKeyLineAgentTextFlagged_CompleteRender(t *testing.T) {
	raw := klFixture(10, 3)
	want := TruncationFlagLine(false, 10, 10, "") + "\n" + raw
	if got := KeyLineAgentTextFlagged(raw, []string{klEntity}, 50, DefaultKeyLineWindow); got != want {
		t.Fatalf("kompletný flagged view = %q, čakám %q", got, want)
	}
}

// TestKeyLineAgentTextFlagged_Boundaries — headN <= 0 aj prázdny raw → vstup
// nezmenený (žiadny strop/render = žiadny príznak; zrkadlí KeyLineAgentText).
func TestKeyLineAgentTextFlagged_Boundaries(t *testing.T) {
	raw := klFixture(10, 3)
	if got := KeyLineAgentTextFlagged(raw, nil, 0, DefaultKeyLineWindow); got != raw {
		t.Fatalf("headN=0 → vstup nezmenený, got %q", got)
	}
	if got := KeyLineAgentTextFlagged("", nil, 50, DefaultKeyLineWindow); got != "" {
		t.Fatalf("prázdny raw → \"\", got %q", got)
	}
}

// TestKeyLineAgentTextFlagged_PrefixIsNotTailKeepMarker — negatívny test pre
// absence-kind detektor: príznak v agent view nemá tail-keep prefix, takže
// textutil.TailKeepTruncated ho ako orezanú hlavičku nevyhodnotí.
func TestKeyLineAgentTextFlagged_PrefixIsNotTailKeepMarker(t *testing.T) {
	got := KeyLineAgentTextFlagged(klFixture(60, 53), []string{klEntity}, 50, DefaultKeyLineWindow)
	if TailKeepTruncated(got) {
		t.Fatal("flagged agent view nesmie začínať tail-keep hlavičkou")
	}
	if !strings.HasPrefix(got, TruncationFlagLinePrefix) {
		t.Fatalf("flagged agent view musí začínať JSON príznakom: %q", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
