// Testy JSON príznaku orezania renderu (review finding D3): bajtové piny
// tvarov truncated/complete, predvolené hlášky (entries/lines), umiestnenie
// príznaku pri tail-keep variante (ZA bajtovo zmrazenou review finding hlavičkou) a
// head-keep variante (prvý riadok), platnosť JSON aj pri vlastnom hinte.
package textutil

import (
	"encoding/json"
	"strings"
	"testing"
)

// flagDecoded — round-trip podoba príznaku (overuje, že emitované bajty sú
// platné JSON s presne pomenovanými poľami).
type flagDecoded struct {
	Truncated   bool   `json:"truncated"`
	Total       int    `json:"total"`
	Shown       int    `json:"shown"`
	OmittedHint string `json:"omitted_hint"`
}

func decodeFlag(t *testing.T, line string) flagDecoded {
	t.Helper()
	if !json.Valid([]byte(line)) {
		t.Fatalf("príznak nie je platné JSON: %q", line)
	}
	var d flagDecoded
	if err := json.Unmarshal([]byte(line), &d); err != nil {
		t.Fatalf("unmarshal príznaku %q: %v", line, err)
	}
	return d
}

// TestTruncationFlagLineExactTruncatedForm — presné bajty orezaného tvaru
// (príklad z: 78 endpointov, 11 zobrazených, 67 chýbajúcich).
func TestTruncationFlagLineExactTruncatedForm(t *testing.T) {
	got := TruncationFlagLine(true, 78, 11, EntriesOmittedHint(78, 11))
	want := `{"truncated": true, "total": 78, "shown": 11, "omitted_hint": "67 entries not shown; refine the query or fetch full payload"}`
	if got != want {
		t.Fatalf("príznak = %q, čakám %q", got, want)
	}
	if !strings.HasPrefix(got, TruncationFlagLinePrefix) {
		t.Fatalf("príznak musí začínať zdieľaným prefixom %q: %q", TruncationFlagLinePrefix, got)
	}
	if d := decodeFlag(t, got); !d.Truncated || d.Total != 78 || d.Shown != 11 {
		t.Fatalf("round-trip = %+v", d)
	}
}

// TestTruncationFlagLineExactCompleteForm — kompletný render (nič orezané)
// nesie truncated=false, total == shown a PRÁZDNY hint (R2).
func TestTruncationFlagLineExactCompleteForm(t *testing.T) {
	got := TruncationFlagLine(false, 5, 5, EntriesOmittedHint(5, 5))
	want := `{"truncated": false, "total": 5, "shown": 5, "omitted_hint": ""}`
	if got != want {
		t.Fatalf("kompletný príznak = %q, čakám %q", got, want)
	}
	if d := decodeFlag(t, got); d.Truncated || d.Total != 5 || d.Shown != 5 || d.OmittedHint != "" {
		t.Fatalf("round-trip = %+v", d)
	}
}

// TestOmittedHintBuilders — predvolené hlášky: entries/lines variant, K =
// total-shown; kompletný render → "" (žiadne "0 ... not shown").
func TestOmittedHintBuilders(t *testing.T) {
	if got, want := EntriesOmittedHint(78, 11), "67 entries not shown; refine the query or fetch full payload"; got != want {
		t.Errorf("entries hint = %q, čakám %q", got, want)
	}
	if got, want := LinesOmittedHint(93, 30), "63 lines not shown; refine the query or fetch full payload"; got != want {
		t.Errorf("lines hint = %q, čakám %q", got, want)
	}
	for _, tc := range []struct{ total, shown int }{{5, 5}, {5, 6}, {0, 0}} {
		if got := EntriesOmittedHint(tc.total, tc.shown); got != "" {
			t.Errorf("entries hint pri total=%d shown=%d = %q, čakám prázdny", tc.total, tc.shown, got)
		}
		if got := LinesOmittedHint(tc.total, tc.shown); got != "" {
			t.Errorf("lines hint pri total=%d shown=%d = %q, čakám prázdny", tc.total, tc.shown, got)
		}
	}
}

// TestTruncationFlagLineCustomHintEscaped — vlastný hint s úvodzovkami a
// spätným lomítkom nesmie rozbiť JSON (escapuje sa len hodnota hintu; poradie
// polí ostáva pevné).
func TestTruncationFlagLineCustomHintEscaped(t *testing.T) {
	hint := `a "quoted" \ value`
	got := TruncationFlagLine(true, 3, 1, hint)
	d := decodeFlag(t, got)
	if d.OmittedHint != hint {
		t.Fatalf("hint round-trip = %q, čakám %q (raw %q)", d.OmittedHint, hint, got)
	}
	if !strings.HasPrefix(got, `{"truncated": true, "total": 3, "shown": 1, "omitted_hint": `) {
		t.Fatalf("poradie polí sa zmenilo: %q", got)
	}
}

// TestTruncationFlagLineDeterministic — dva behy nad tým istým vstupom dajú
// bajtovo identický riadok.
func TestTruncationFlagLineDeterministic(t *testing.T) {
	a := TruncationFlagLine(true, 78, 11, EntriesOmittedHint(78, 11))
	b := TruncationFlagLine(true, 78, 11, EntriesOmittedHint(78, 11))
	if a != b {
		t.Fatalf("nedeterministické: %q vs %q", a, b)
	}
}

// TestRenderBoundedTailFlagJSONPlacement — tail-keep variant: PRVÝ riadok je
// bajtovo zmrazená review finding hlavička (nezmenená), DRUHÝ riadok JSON príznak
// potom POSLEDNÝCH `limit` riadkov.
func TestRenderBoundedTailFlagJSONPlacement(t *testing.T) {
	in := linesN(93)
	_, frozenHeader := TailKeepLines(in, 30)
	got, truncated := RenderBoundedTailFlagJSON(in, 30)
	if !truncated {
		t.Fatal("93 riadkov / limit 30 → truncated musí byť true")
	}
	lines := strings.Split(got, "\n")
	if len(lines) != 32 {
		t.Fatalf("riadkov = %d, čakám 32 (hlavička + príznak + 30)", len(lines))
	}
	if lines[0] != frozenHeader {
		t.Fatalf("hlavička = %q, čakám bajtovo zmrazenú %q", lines[0], frozenHeader)
	}
	wantFlag := `{"truncated": true, "total": 93, "shown": 30, "omitted_hint": "63 lines not shown; refine the query or fetch full payload"}`
	if lines[1] != wantFlag {
		t.Fatalf("príznak = %q, čakám %q", lines[1], wantFlag)
	}
	if lines[2] != "L63" || lines[31] != "L92" {
		t.Fatalf("držané riadky = %q..%q, čakám L63..L92", lines[2], lines[31])
	}
}

// TestRenderBoundedTailFlagJSONComplete — bez orezania: žiadna hlavička,
// príznak (truncated=false, total == shown) je prvý riadok, potom všetky riadky.
func TestRenderBoundedTailFlagJSONComplete(t *testing.T) {
	got, truncated := RenderBoundedTailFlagJSON(linesN(5), 10)
	if truncated {
		t.Fatal("5 riadkov / limit 10 → truncated musí byť false")
	}
	want := `{"truncated": false, "total": 5, "shown": 5, "omitted_hint": ""}`
	lines := strings.Split(got, "\n")
	if len(lines) != 6 || lines[0] != want {
		t.Fatalf("riadky = %v, čakám príznak %q + 5 riadkov", lines, want)
	}
	if lines[1] != "L00" || lines[5] != "L04" {
		t.Fatalf("obsah = %q..%q, čakám L00..L04", lines[1], lines[5])
	}
}

// TestRenderBoundedTailFlagJSONLimitZeroEdge — limit <= 0 ponechá 0 riadkov
// (deterministicky, bez skrytého defaultu); hlavička aj príznak zostávajú.
func TestRenderBoundedTailFlagJSONLimitZeroEdge(t *testing.T) {
	got, truncated := RenderBoundedTailFlagJSON(linesN(5), 0)
	if !truncated {
		t.Fatal("limit 0 → truncated musí byť true")
	}
	want := "[limit: zobrazených posledných 0 z 5 riadkov, 5 najstarších orezaných]\n" +
		`{"truncated": true, "total": 5, "shown": 0, "omitted_hint": "5 lines not shown; refine the query or fetch full payload"}`
	if got != want {
		t.Fatalf("výstup = %q, čakám %q", got, want)
	}
}

// TestRenderBoundedTailFlagJSONEmpty — prázdny vstup → "" a false (žiadny
// render, teda ani príznak).
func TestRenderBoundedTailFlagJSONEmpty(t *testing.T) {
	for _, in := range [][]string{nil, {}} {
		if got, truncated := RenderBoundedTailFlagJSON(in, 10); got != "" || truncated {
			t.Fatalf("prázdny vstup → (%q, %v), čakám (\"\", false)", got, truncated)
		}
	}
}

// TestRenderBoundedHeadFlagJSONPlacement — head-keep variant: PRVÝ riadok JSON
// príznak, potom PRVÝCH `limit` riadkov.
func TestRenderBoundedHeadFlagJSONPlacement(t *testing.T) {
	got, truncated := RenderBoundedHeadFlagJSON(linesN(93), 30)
	if !truncated {
		t.Fatal("93 riadkov / limit 30 → truncated musí byť true")
	}
	lines := strings.Split(got, "\n")
	if len(lines) != 31 {
		t.Fatalf("riadkov = %d, čakám 31 (príznak + 30)", len(lines))
	}
	wantFlag := `{"truncated": true, "total": 93, "shown": 30, "omitted_hint": "63 lines not shown; refine the query or fetch full payload"}`
	if lines[0] != wantFlag {
		t.Fatalf("prvý riadok = %q, čakám príznak %q", lines[0], wantFlag)
	}
	if lines[1] != "L00" || lines[30] != "L29" {
		t.Fatalf("držané riadky = %q..%q, čakám L00..L29", lines[1], lines[30])
	}
}

// TestRenderBoundedHeadFlagJSONComplete — bez orezania: príznak s
// truncated=false je stále prvý riadok (R2: kompletný render nesie príznak).
func TestRenderBoundedHeadFlagJSONComplete(t *testing.T) {
	got, truncated := RenderBoundedHeadFlagJSON(linesN(5), 10)
	if truncated {
		t.Fatal("5 riadkov / limit 10 → truncated musí byť false")
	}
	want := `{"truncated": false, "total": 5, "shown": 5, "omitted_hint": ""}`
	lines := strings.Split(got, "\n")
	if len(lines) != 6 || lines[0] != want || lines[1] != "L00" || lines[5] != "L04" {
		t.Fatalf("riadky = %v, čakám príznak %q + L00..L04", lines, want)
	}
}

// TestRenderBoundedHeadFlagJSONLimitZeroEdge — limit 0 aj záporný limit
// ponechajú 0 riadkov; príznak nesie shown=0 a všetko je orezané.
func TestRenderBoundedHeadFlagJSONLimitZeroEdge(t *testing.T) {
	for _, limit := range []int{0, -3} {
		got, truncated := RenderBoundedHeadFlagJSON(linesN(5), limit)
		if !truncated {
			t.Fatalf("limit %d → truncated musí byť true", limit)
		}
		want := `{"truncated": true, "total": 5, "shown": 0, "omitted_hint": "5 lines not shown; refine the query or fetch full payload"}`
		if got != want {
			t.Fatalf("limit %d → výstup %q, čakám %q", limit, got, want)
		}
	}
}

// TestRenderBoundedHeadFlagJSONEmpty — prázdny vstup → "" a false.
func TestRenderBoundedHeadFlagJSONEmpty(t *testing.T) {
	if got, truncated := RenderBoundedHeadFlagJSON(nil, 10); got != "" || truncated {
		t.Fatalf("prázdny vstup → (%q, %v), čakám (\"\", false)", got, truncated)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash

// TestRenderBoundedHeadFlagStringPlacement — S8: príznak NAD existujúcim
// TruncateLines (riadková jednotka, legacy marker ostáva za držanými riadkami).
func TestRenderBoundedHeadFlagStringPlacement(t *testing.T) {
	raw := strings.Join(linesN(93), "\n")
	got := RenderBoundedHeadFlag(raw, 30)
	lines := strings.Split(got, "\n")
	// 1 príznak + 30 držaných riadkov + legacy marker.
	if len(lines) != 32 {
		t.Fatalf("lines=%d, čakám 32 (príznak + 30 + marker): %v", len(lines), lines)
	}
	want := `{"truncated": true, "total": 93, "shown": 30, "omitted_hint": "63 lines not shown; refine the query or fetch full payload"}`
	if lines[0] != want {
		t.Fatalf("príznak = %q, čakám %q", lines[0], want)
	}
	if lines[1] != "L00" || lines[30] != "L29" {
		t.Fatalf("držané riadky = %q..%q, čakám L00..L29", lines[1], lines[30])
	}
	if lines[31] != "... [truncated: 63 more lines]" {
		t.Fatalf("legacy marker = %q", lines[31])
	}
}

// TestRenderBoundedHeadFlagComplete — kompletný render: príznak truncated=false
// (R2) + telo byte-identické TruncateLines (bez zmeny vstupu).
func TestRenderBoundedHeadFlagComplete(t *testing.T) {
	raw := strings.Join(linesN(5), "\n")
	want := `{"truncated": false, "total": 5, "shown": 5, "omitted_hint": ""}` + "\n" + raw
	if got := RenderBoundedHeadFlag(raw, 10); got != want {
		t.Fatalf("kompletný render = %q, čakám %q", got, want)
	}
}

// TestRenderBoundedHeadFlagBoundaries — prázdny vstup → "" (žiadny príznak);
// maxLines <= 0 → vstup nezmenený (hranica TruncateLines: žiadny strop).
func TestRenderBoundedHeadFlagBoundaries(t *testing.T) {
	if got := RenderBoundedHeadFlag("", 10); got != "" {
		t.Fatalf("prázdny vstup = %q, čakám \"\"", got)
	}
	for _, maxLines := range []int{0, -1} {
		if got := RenderBoundedHeadFlag("a\nb", maxLines); got != "a\nb" {
			t.Fatalf("maxLines=%d = %q, čakám vstup nezmenený", maxLines, got)
		}
	}
}

// TestRenderBoundedTailFlagRunesJSONPlacement — S8 + W4: zmrazená review finding runová
// hlavička PRVÁ, príznak DRUHÝ, za ním posledných `budget` RUN (jednotka runy).
func TestRenderBoundedTailFlagRunesJSONPlacement(t *testing.T) {
	in := "aaaa\nbbbb\ncccc" // 14 runov
	got, truncated := RenderBoundedTailFlagRunesJSON(in, 9)
	if !truncated {
		t.Fatal("14 runov / budget 9 → truncated musí byť true")
	}
	lines := strings.SplitN(got, "\n", 3)
	if len(lines) != 3 {
		t.Fatalf("riadky=%d, čakám 3 (hlavička + príznak + tail): %q", len(lines), got)
	}
	if lines[0] != "[excerpt truncated: shown last 9 of 14 runes, first 5 trimmed]" {
		t.Fatalf("hlavička = %q (musí ostať zmrazená a PRVÁ)", lines[0])
	}
	want := `{"truncated": true, "total": 14, "shown": 9, "omitted_hint": "5 runes not shown; refine the query or fetch full payload"}`
	if lines[1] != want {
		t.Fatalf("príznak = %q, čakám %q", lines[1], want)
	}
	if lines[2] != "bbbb\ncccc" {
		t.Fatalf("tail = %q, čakám posledných 9 runov", lines[2])
	}
}

// TestRenderBoundedTailFlagRunesJSONComplete — bez orezania: hlavička sa
// neemituje, príznak truncated=false je prvý riadok a telo je byte-identické.
func TestRenderBoundedTailFlagRunesJSONComplete(t *testing.T) {
	in := "alpha\nbeta"
	want := `{"truncated": false, "total": 10, "shown": 10, "omitted_hint": ""}` + "\n" + in
	got, truncated := RenderBoundedTailFlagRunesJSON(in, 8192)
	if truncated {
		t.Fatal("10 runov / budget 8192 → truncated musí byť false")
	}
	if got != want {
		t.Fatalf("kompletný render = %q, čakám %q", got, want)
	}
}

// TestRenderBoundedTailFlagRunesJSONEmpty — prázdny vstup → ("", false).
func TestRenderBoundedTailFlagRunesJSONEmpty(t *testing.T) {
	if got, truncated := RenderBoundedTailFlagRunesJSON("", 10); got != "" || truncated {
		t.Fatalf("prázdny vstup → (%q, %v), čakám (\"\", false)", got, truncated)
	}
}

// TestRenderBoundedTailFlagRunesJSONBudgetZero — budget 0 ponechá 0 runov:
// hlavička + príznak, žiadny tail, žiadny trailing newline (deterministicky).
func TestRenderBoundedTailFlagRunesJSONBudgetZero(t *testing.T) {
	got, truncated := RenderBoundedTailFlagRunesJSON("abc", 0)
	if !truncated {
		t.Fatal("budget 0 → truncated musí byť true")
	}
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("budget 0 → hlavička + príznak (jeden oddeľovač): %q", got)
	}
}

// TestTruncationFlagLineIsNotTailKeepMarker — negatívny test inertnosti pre
// absence-kind detektor: JSON príznak NESIE prefix tail-keep hlavičky
// (TailKeepTruncated = false), takže detekcia orezania z hlavičky ho nezamení.
func TestTruncationFlagLineIsNotTailKeepMarker(t *testing.T) {
	flag := TruncationFlagLine(true, 9, 4, LinesOmittedHint(9, 4))
	if TailKeepTruncated(flag) {
		t.Fatalf("príznak nesmie byť detegovaný ako tail-keep hlavička: %q", flag)
	}
	if !strings.HasPrefix(flag, TruncationFlagLinePrefix) {
		t.Fatalf("príznak musí začínať zdieľaným prefixom: %q", flag)
	}
}
