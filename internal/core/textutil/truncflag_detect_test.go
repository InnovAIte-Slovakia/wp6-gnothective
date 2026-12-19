// Testy detekcie part-A príznaku orezania v uloženom raw (review finding
// S4, P3 `complete=false`): head varianta (príznak prvý), tail-keep varianta
// (príznak za zmrazenou review finding hlavičkou), jsonb obálka {"text":...} a
// negatívne prípady (kompletný render truncated=false, obyčajný text, prázdny
// vstup). Detekcia je read-only — emitor sa nemení.
package textutil

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestHasTruncationFlagHeadAndEnvelope — head-keep príznak (prvý riadok) je
// detegovaný v holom renderi aj v jsonb obálke, ktorú ukladá evidence recorder.
func TestHasTruncationFlagHeadAndEnvelope(t *testing.T) {
	render := RenderBoundedHeadFlag(detectLinesN(80), 50)
	if !HasTruncationFlag([]byte(render)) {
		t.Fatal("head-keep orezaný render musí byť detegovaný")
	}
	envelope, err := json.Marshal(map[string]string{"text": render})
	if err != nil {
		t.Fatalf("obálka: %v", err)
	}
	if !HasTruncationFlag(envelope) {
		t.Fatal("jsonb obálka {\"text\":...} s orezaným renderom musí byť detegovaná")
	}
}

// TestHasTruncationFlagTailKeepSecondLine — tail-keep varianty nesú príznak
// hneď za review finding hlavičkou; detekcia číta prvé dve logické riadky.
func TestHasTruncationFlagTailKeepSecondLine(t *testing.T) {
	out, truncated := RenderBoundedTailFlagJSON(splitLines(detectLinesN(80)), 50)
	if !truncated {
		t.Fatal("fixture musí byť orezaná (test by nemeral intended cestu)")
	}
	if !HasTruncationFlag([]byte(out)) {
		t.Fatalf("tail-keep orezaný render (príznak na 2. riadku) musí byť detegovaný: %q", out)
	}
	runes, truncated := RenderBoundedTailFlagRunesJSON(detectLinesN(400), 40)
	if !truncated || !HasTruncationFlag([]byte(runes)) {
		t.Fatal("runový tail-keep orezaný render musí byť detegovaný")
	}
}

// TestHasTruncationFlagNegative — kompletný render nesie truncated=false a
// NIE je dôkazom orezania; obyčajný text ani prázdny vstup sa nedetegujú.
func TestHasTruncationFlagNegative(t *testing.T) {
	complete := RenderBoundedHeadFlag(detectLinesN(5), 50)
	if HasTruncationFlag([]byte(complete)) {
		t.Fatalf("kompletný render (truncated=false) nesmie byť označený ako orezaný: %q", complete)
	}
	if HasTruncationFlag([]byte("bežný text bez príznaku\ndruhý riadok")) {
		t.Fatal("text bez príznaku nesmie byť detegovaný")
	}
	for _, in := range [][]byte{nil, {}, []byte("{\"truncated\": true")} {
		if HasTruncationFlag(in) {
			t.Fatalf("neplatný/prázdny vstup %q nesmie byť detegovaný", in)
		}
	}
}

// detectLinesN — n riadkov "line-000".. ako JEDEN text (tailkeep_test.linesN
// vracia []string, preto vlastné meno bez kolízie).
func detectLinesN(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "line-%03d\n", i)
	}
	return strings.TrimRight(b.String(), "\n")
}

// splitLines — text → []string (riadková geometria RenderBoundedTailFlagJSON).
func splitLines(s string) []string { return strings.Split(s, "\n") }

// Generated/modified by AI Kilo, used model deepseek-v4.1-flash
