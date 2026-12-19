// Bajtovo ohraničený part-A render pre downsizing plných payloadov pri close
// (review finding S5). Testuje sa kontrakt JSON obálky, poradie príznaku
// (prvý logický riadok — HasTruncationFlag ho musí vidieť po EnvelopeText
// rozbalení), zachovanie head bajtov pôvodného obsahu a UTF-8 bezpečnosť rezu.
package textutil_test

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// envelopeRaw — uložená jsonb forma, ktorú produkuje jsonbSafeEvidence
// ({"text":…}) — downsizing ju musí rozbaliť, nie orezať escaped JSON.
func envelopeRaw(t *testing.T, payload string) []byte {
	t.Helper()
	raw, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: payload})
	if err != nil {
		t.Fatalf("marshal obálka: %v", err)
	}
	return raw
}

// TestRenderBoundedHeadFlagBytesJSON — veľký payload: výstup je platné JSON,
// po rozbalení je prvý riadok príznak truncated=true (bajtová jednotka),
// hlavička nesie prefix pôvodného textu a Hint počíta chýbajúce bajty.
func TestRenderBoundedHeadFlagBytesJSON(t *testing.T) {
	original := strings.Repeat("line-of-original-payload\n", 400) // ~10 KB
	out := textutil.RenderBoundedHeadFlagBytesJSON(envelopeRaw(t, original), 1000)

	if !json.Valid(out) {
		t.Fatalf("výstup nie je platné JSON: %q", string(out))
	}
	decoded := textutil.EnvelopeText(string(out))
	if decoded == string(out) {
		t.Fatal("výstup sa nerozbalil cez EnvelopeText — model by videl escaped obálku")
	}
	lines := strings.SplitN(decoded, "\n", 2)
	if len(lines) != 2 || !strings.HasPrefix(lines[0], textutil.TruncationFlagLinePrefix) {
		t.Fatalf("prvý riadok nie je part-A príznak: %q", decoded[:minInt(80, len(decoded))])
	}
	var flag struct {
		Truncated bool   `json:"truncated"`
		Total     int    `json:"total"`
		Shown     int    `json:"shown"`
		Hint      string `json:"omitted_hint"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &flag); err != nil {
		t.Fatalf("príznak nie je JSON: %v", err)
	}
	if !flag.Truncated || flag.Total != len(original) || flag.Shown > 1000 || flag.Shown <= 0 {
		t.Fatalf("príznak = %+v, chcem truncated=true total=%d shown<=1000", flag, len(original))
	}
	if !strings.Contains(flag.Hint, "bytes not shown") {
		t.Fatalf("hint nemá bajtovú jednotku: %q", flag.Hint)
	}
	if !strings.Contains(decoded, original[:500]) {
		t.Fatal("hlavička neobsahuje prefix pôvodného textu")
	}
	if !textutil.HasTruncationFlag(out) {
		t.Fatal("HasTruncationFlag nevidí príznak downsized formy")
	}
}

// TestRenderBoundedHeadFlagBytesJSONComplete — payload pod stropom: truncated
// = false, prázdny hint, celý text ostáva (obálka sa len normalizuje).
func TestRenderBoundedHeadFlagBytesJSONComplete(t *testing.T) {
	out := textutil.RenderBoundedHeadFlagBytesJSON([]byte(`{"plain":"x"}`), 1000)
	decoded := textutil.EnvelopeText(string(out))
	if !strings.Contains(decoded, `{"plain":"x"}`) {
		t.Fatalf("kompletný render stratil obsah: %q", decoded)
	}
	if textutil.HasTruncationFlag(out) {
		t.Fatal("kompletný render nesie truncated=true")
	}
	if !strings.Contains(decoded, `{"truncated": false`) || !strings.Contains(decoded, `"omitted_hint": ""`) {
		t.Fatalf("kompletný render nemá očakávaný príznak: %q", decoded)
	}
}

// TestRenderBoundedHeadFlagBytesJSONUTF8 — rez nesmie zlomiť viac-bajtový znak
// (UTF-8-safe prefix).
func TestRenderBoundedHeadFlagBytesJSONUTF8(t *testing.T) {
	original := strings.Repeat("ěščřžýáíé", 500) // 2-bajtové znaky
	out := textutil.RenderBoundedHeadFlagBytesJSON(envelopeRaw(t, original), 501)
	decoded := textutil.EnvelopeText(string(out))
	if !utf8.ValidString(decoded) {
		t.Fatal("render obsahuje neplatný UTF-8")
	}
}

// minInt — lokálna pomôcka pre skrátenie výpisu v chybovej hláške.
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
