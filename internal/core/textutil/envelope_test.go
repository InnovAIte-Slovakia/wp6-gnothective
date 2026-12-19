package textutil

// envelope_test.go — requirement S-G (review finding): logical-lines geometria
// nad jsonb textovou obálkou. Pokrýva: konzervatívnu detekciu
// (envelopeLogicalLines — produkt jsonbSafeEvidence áno, všetky susedné
// tvary passthrough), expanznú sanity ({"text":"a\nb"} = 2 logické riadky),
// byte-identitu nerozbaľovaných vstupov (plain, multi-physical-line podľa
// hand-computed starej geometrie, invalid JSON, valid JSON mimo obálky),
// covered obálku → raw, a AK-4 (>50 logických riadkov + anchor subset →
// key-line okná sa otvoria, agent elision markery, parita agent ⊆ view).
// Existujúce keylines_test.go piny (10 testov) ostávajú nedotknuté —
// nepokrývajú obálkové vstupy (fixtúry sú multi-physical-line plain).

import (
	"encoding/json"
	"strings"
	"testing"
)

// klEnvelope — syntetická single-physical-line jsonb textová obálka PRESNE
// v tvare produktu jsonbSafeEvidence (json.Marshal map[string]string{"text":
// payload}): reálne newlines payloadu sa stanú 2-znakovými \n escape
// sekvenciami, celý reťazec je jeden fyzický riadok.
func klEnvelope(t *testing.T, payload string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"text": payload})
	if err != nil {
		t.Fatalf("envelope fixture: %v", err)
	}
	return string(b)
}

// TestEnvelopeLogicalLinesDetection — konzervatívna detekcia: rozbaľuje SA
// iba single-physical-line objekt s presne jedným kľúčom "text" (string);
// každý iný tvar (aj keď je platné JSON) prechádza passthrough.
func TestEnvelopeLogicalLinesDetection(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int // počet logických riadkov; -1 = passthrough (nie obálka)
	}{
		{"jsonbSafeEvidence produkt a\\nb", klEnvelope(t, "a\nb"), 2},
		{"jeden logický riadok", klEnvelope(t, "abc"), 1},
		{"prázdny payload", klEnvelope(t, ""), 1},
		{"trailing newline payload", klEnvelope(t, "a\n"), 2},
		{"multi-physical-line plain", "a\nb", -1},
		{"multi-physical-line JSON", "{\"text\":\"a\"}\nx", -1},
		{"invalid JSON (neuzavretý string)", "{\"text\":\"a", -1},
		{"kanonický empty stamp (2 kľúče)", "{\"text\":\"\",\"empty\":true}", -1},
		{"citable empty (2 kľúče)", "{\"text\":\"no entries\",\"empty\":true}", -1},
		{"DS-08 truncate obálka", "{\"_truncated\":true,\"original_bytes\":9,\"payload_head\":\"x\"}", -1},
		{"text non-string", "{\"text\":42}", -1},
		{"iný kľúč", "{\"msg\":\"x\"}", -1},
		{"viackľúčový string map", "{\"text\":\"a\",\"extra\":\"b\"}", -1},
		{"prázdny raw", "", -1},
		{"bare JSON string", "\"hello\"", -1},
		{"JSON číslo", "42", -1},
	}
	for _, tc := range cases {
		lines, ok := envelopeLogicalLines(tc.raw)
		if tc.want < 0 {
			if ok {
				t.Fatalf("%s: envelopeLogicalLines(%q) rozbalil vstup, want passthrough", tc.name, tc.raw)
			}
			continue
		}
		if !ok {
			t.Fatalf("%s: envelopeLogicalLines(%q) passthrough, want obálka", tc.name, tc.raw)
		}
		if len(lines) != tc.want {
			t.Fatalf("%s: logických riadkov = %d, want %d", tc.name, len(lines), tc.want)
		}
	}
}

// TestKeyLineEnvelopeExpansionSanity — {"text":"a\nb"} sa berie ako 2
// logické riadky: headN=1 pokryje prvý, druhý vynechá (keby bola obálka
// brananá ako 1 fyzický riadok — stav pred S-G — covered by bolo true a
// view by bol raw).
func TestKeyLineEnvelopeExpansionSanity(t *testing.T) {
	env := klEnvelope(t, "a\nb")
	view, covered := KeyLineView(env, nil, 1, 0)
	if covered {
		t.Fatal("2 logické riadky s headN=1: covered musí byť false (riadok 2 vynechaný)")
	}
	if view != "a" {
		t.Fatalf("view = %q, want \"a\" (head nad logickými riadkami)", view)
	}
	agent := KeyLineAgentText(env, nil, 1, 0)
	if agent != "a\n... [truncated: 1 more lines]" {
		t.Fatalf("agent = %q, want head + tail marker nad logickými riadkami", agent)
	}
}

// TestKeyLineEnvelopePassThroughByteIdentity — nulový dopad na súčasné
// dáta: nerozbaľované vstupy vrácené byte-identicky (plain single line;
// multi-physical-line podľa hand-computed starej geometrie; invalid JSON;
// valid JSON, čo nie je single-string text obálka).
func TestKeyLineEnvelopePassThroughByteIdentity(t *testing.T) {
	// (a) plain single-line text: 1 fyzický riadok → covered → raw.
	plain := "plain single line without newline"
	if view, covered := KeyLineView(plain, nil, 50, DefaultKeyLineWindow); view != plain || !covered {
		t.Fatalf("plain single line: view=%q covered=%v, want raw/true (byte-identicky)", view, covered)
	}
	if got := KeyLineAgentText(plain, nil, 50, DefaultKeyLineWindow); got != plain {
		t.Fatalf("plain single line agent: %q, want raw (byte-identicky)", got)
	}

	// (b) multi-physical-line: geometria po starej fyzickej línii —
	// hand-computed expected (head 1..2 ∪ okno 7..8, vynechané 3..6).
	raw := "r1\nr2\nr3\nr4\nr5\nr6\nr7\nr8 host=" + klEntity + " state=broken"
	wantView := "r1\nr2\nr7\nr8 host=" + klEntity + " state=broken"
	wantAgent := "r1\nr2\n... [truncated: 4 lines omitted] ...\nr7\nr8 host=" + klEntity + " state=broken"
	if view, covered := KeyLineView(raw, []string{klEntity}, 2, 1); view != wantView || covered {
		t.Fatalf("multiline: view=%q covered=%v, want hand-computed stará geometria/%v", view, covered, false)
	}
	if got := KeyLineAgentText(raw, []string{klEntity}, 2, 1); got != wantAgent {
		t.Fatalf("multiline agent: %q, want hand-computed stará geometria %q", got, wantAgent)
	}

	// (c) single-line vstupy mimo detekcie: passthrough → 1 fyzický riadok →
	// covered → raw byte-identicky (empty stamp rodina, DS-08, viackľúčové,
	// iný kľúč, invalid JSON).
	for _, passthrough := range []string{
		"{\"text\":\"a",                                // invalid JSON
		"{\"text\":\"a\",\"empty\":true}",              // citable-empty rodina
		"{\"_truncated\":true,\"payload_head\":\"x\"}", // DS-08 obálka
		"{\"text\":\"a\",\"extra\":\"b\"}",             // viackľúčový
		"{\"msg\":\"x\"}",                              // iný kľúč
	} {
		if view, covered := KeyLineView(passthrough, nil, 50, DefaultKeyLineWindow); view != passthrough || !covered {
			t.Fatalf("passthrough %q: view/covered sa zmenili (chceme raw/true)", passthrough)
		}
		if got := KeyLineAgentText(passthrough, nil, 50, DefaultKeyLineWindow); got != passthrough {
			t.Fatalf("passthrough %q: agent text sa zmenil (chceme raw)", passthrough)
		}
	}
}

// TestKeyLineEnvelopeFullyCoveredRaw — covered obálka: všetky logické
// riadky pokryté → view/agent vracia raw obálku SAMU (jeden fyzický
// riadok, byte-identicky — kompletný obraz rawu JE raw; rozbalený text by
// bol iný reťazec než uložený raw_result).
func TestKeyLineEnvelopeFullyCoveredRaw(t *testing.T) {
	env := klEnvelope(t, "a\nb\nc")
	if view, covered := KeyLineView(env, []string{klEntity}, 50, DefaultKeyLineWindow); view != env || !covered {
		t.Fatalf("covered obálka: view=%q covered=%v, want raw obálku byte-identicky/true", view, covered)
	}
	if got := KeyLineAgentText(env, []string{klEntity}, 50, DefaultKeyLineWindow); got != env {
		t.Fatalf("covered obálka agent: %q, want raw obálku byte-identicky (bez markerov)", got)
	}

	// aj keď anchory (nie head) pokrývajú všetky logické riadky.
	envAB := klEnvelope(t, "a\nb")
	if view, covered := KeyLineView(envAB, []string{"b"}, 1, 1); view != envAB || !covered {
		t.Fatalf("covered obálka s anchorom: view=%q covered=%v, want raw/true", view, covered)
	}
	if got := KeyLineAgentText(envAB, []string{"b"}, 1, 1); got != envAB {
		t.Fatalf("covered obálka s anchorom agent: %q, want raw", got)
	}
}

// TestKeyLineEnvelopeAK4WindowsOpen — AK-4: single-line JSON
// obálka s > 50 logickými riadkami, anchor pokrýva len subset → key-line
// okná sa OTVORIA nad logickými riadkami (stav pred S-G: 1 fyzický riadok →
// covered → raw, key-line inertná). Geometria: head 1..50 ∪ okno 48..58
// okolo anchoru na logickom riadku 53; 59..60 vynechané. Agent nesie tail
// elision marker; parita gate báza ⊇ agent view (ne-marker riadky agenta
// sú vo view).
func TestKeyLineEnvelopeAK4WindowsOpen(t *testing.T) {
	payload := klFixture(60, 53)
	env := klEnvelope(t, payload)

	lines, ok := envelopeLogicalLines(env)
	if !ok || len(lines) != 60 {
		t.Fatalf("obálka má mať 60 logických riadkov (>50), got ok=%v n=%d", ok, len(lines))
	}

	view, covered := KeyLineView(env, []string{klEntity}, 50, DefaultKeyLineWindow)
	if covered {
		t.Fatal("okná sa musia otvoriť: covered=false (logické riadky 59..60 vynechané)")
	}
	if view == env {
		t.Fatal("view nesmie byť raw obálka (key-line otvorená nad logickými riadkami)")
	}
	viewLines := strings.Split(view, "\n")
	if len(viewLines) != 58 {
		t.Fatalf("view = %d logických riadkov, want 58 (head 1..50 ∪ okno 48..58)", len(viewLines))
	}
	if !strings.Contains(view, klLine(payload, 53)) {
		t.Fatal("logický riadok 53 (anchor entita) musí byť vo view")
	}
	if strings.Contains(view, klLine(payload, 59)) || strings.Contains(view, klLine(payload, 60)) {
		t.Fatal("logické riadky 59..60 (mimo okna) nesmú byť vo view")
	}

	agent := KeyLineAgentText(env, []string{klEntity}, 50, DefaultKeyLineWindow)
	if !strings.HasSuffix(agent, "\n... [truncated: 2 more lines]") {
		t.Fatalf("agent musí niesť tail elision marker pre 2 vynechané logické riadky: ...%q", agent[min(60, len(agent)):])
	}
	if !strings.Contains(agent, "[truncated:") {
		t.Fatal("agent musí niesť elision markery (anti-halucinácia dizajn (6))")
	}

	// parita (dizajn (3)): každý ne-marker riadok agentského view je v gate
	// báze — štrukturálne cez zdieľané keyLineKeep nad keyLineLines.
	inView := make(map[string]bool)
	for _, ln := range viewLines {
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

// TestEnvelopeText — S-1 (requirement, H1): dekódovanie na hranici
// dôkazu. Payload s reálnymi newlines, úvodzovkami/backslashom a unicode sa
// vráti PRESNE ako string (žiadne JSON escape sekvencie); všetky
// nerozbaľované tvary prechádzajú byte-identicky (empty stamp rodina, DS-08,
// array-valued JSON, viackľúčové, iný kľúč, invalid JSON, multi-line, empty).
func TestEnvelopeText(t *testing.T) {
	for _, tc := range []struct{ name, payload string }{
		{"newlines", "x\nLiteLLM y"},
		{"quotes a backslash", `say "hi" \ back`},
		{"unicode", "kotva ✓ — ľščťžýáíé"},
		{"empty", ""},
	} {
		env := klEnvelope(t, tc.payload)
		if got := EnvelopeText(env); got != tc.payload {
			t.Fatalf("%s: EnvelopeText(%q) = %q, want %q", tc.name, env, got, tc.payload)
		}
	}

	for _, passthrough := range []string{
		`{"text":"a","empty":true}`,              // citable-empty rodina
		`{"_truncated":true,"payload_head":"x"}`, // DS-08 obálka
		`{"lines":["a","b"]}`,                    // array hodnota (non-string)
		`{"text":"a","extra":"b"}`,               // viackľúčový
		`{"msg":"x"}`,                            // iný kľúč
		`{"text":"a`,                             // invalid JSON
		"a\nb",                                   // už multi-physical-line
		"",                                       // prázdny raw
	} {
		if got := EnvelopeText(passthrough); got != passthrough {
			t.Fatalf("passthrough %q zmenený na %q", passthrough, got)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
