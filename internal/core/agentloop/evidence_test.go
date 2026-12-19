// Evidence hashing + size-cap helpers (requirement F-401, DS-08).
// Čisto in-memory: žiadne I/O, overuje determinizmus hashu + DS-08 guardrail
// (malý aj stredný payload → untouched; prekročenie 16 MiB → platná JSON
// obálka s head prefixom + original_bytes; review finding D1).
// stdlib-only.
package agentloop

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// g1 — HashEvidence: deterministický + formát "sha256:<hex>" (F-401 verbatim).
func TestHashEvidence(t *testing.T) {
	raw := []byte(`{"lines":[1,2,3],"status":"ok"}`)

	// Forma: prefix "sha256:" + 64 hex znakov.
	got := HashEvidence(raw)
	if !strings.HasPrefix(got, "sha256:") {
		t.Fatalf("hash formát: chýba prefix sha256: v %q", got)
	}
	hexPart := strings.TrimPrefix(got, "sha256:")
	if len(hexPart) != 64 {
		t.Fatalf("hash formát: hex dĺžka = %d, očakávané 64", len(hexPart))
	}

	// Determinizmus: ten istý obsah → ten istý hash.
	if again := HashEvidence(raw); again != got {
		t.Fatalf("hash nie je deterministický: %q != %q", again, got)
	}

	// Očakávaná hodnota = sha256(raw) nezávisle prepočítaná.
	sum := sha256.Sum256(raw)
	want := "sha256:" + hex.EncodeToString(sum[:])
	if got != want {
		t.Fatalf("hash: got %q, want %q", got, want)
	}

	// Rozdielny obsah → rozdielny hash (content-addressing).
	if HashEvidence([]byte("iný výsledok")) == got {
		t.Fatalf("hash kolízia: rozdielny obsah má ten istý hash")
	}
}

// g2 — TruncateEvidence: malý obsah zostane nezmenený (truncated=false).
func TestTruncateEvidenceSmall(t *testing.T) {
	raw := []byte(`{"data":[{"ts":"1","line":"ok"}]}`)
	out, truncated, origSize := TruncateEvidence(raw, MaxEvidenceRawBytes)
	if truncated {
		t.Fatalf("malý obsah: truncated = true, očakávané false")
	}
	if origSize != len(raw) {
		t.Fatalf("origSize = %d, want %d", origSize, len(raw))
	}
	if string(out) != string(raw) {
		t.Fatalf("malý obsah zmenený: got %s, want %s", out, raw)
	}

	// Hranica: presne na cap (== maxBytes) je stále untouched.
	atCap := make([]byte, MaxEvidenceRawBytes)
	out2, tr2, sz2 := TruncateEvidence(atCap, MaxEvidenceRawBytes)
	if tr2 || sz2 != MaxEvidenceRawBytes || len(out2) != MaxEvidenceRawBytes {
		t.Fatalf("hraničný prípad == cap: tr=%v sz=%d len=%d", tr2, sz2, len(out2))
	}
}

// g3 — payload medzi starým 256 KiB stropom a novým 16 MiB guardrailom sa
// ukladá CELÝ: truncated=false, bajty nezmenené, žiadna DS-08 obálka
// (review finding R1: orezáva sa až pri renderi, nie pri zbere).
func TestTruncateEvidenceMidRangeStoredFull(t *testing.T) {
	// 512 KiB — nad bývalým 262144 stropom, hlboko pod novým 16 MiB.
	raw := []byte(`{"rows":["` + strings.Repeat("x", 512*1024) + `"]}`)
	if len(raw) <= 262144 {
		t.Fatalf("testové dáta musia prekročiť starý 256 KiB strop (len=%d)", len(raw))
	}
	if len(raw) >= MaxEvidenceRawBytes {
		t.Fatalf("testové dáta musia byť pod novým guardrailom (len=%d, cap=%d)", len(raw), MaxEvidenceRawBytes)
	}

	out, truncated, origSize := TruncateEvidence(raw, MaxEvidenceRawBytes)
	if truncated {
		t.Fatalf("stredný payload: truncated = true, očakávané false (plný sa ukladá)")
	}
	if origSize != len(raw) || !bytes.Equal(out, raw) {
		t.Fatalf("stredný payload zmenený: orig=%d/%d, out=%d", origSize, len(raw), len(out))
	}
	if bytes.Contains(out, []byte("_truncated")) {
		t.Fatalf("stredný payload nesie _truncated obálku — orezanie patrí až renderu")
	}
}

// g4 — prekročenie 16 MiB guardrailu: truncated=true, výsledok je VŽDY platný
// JSON, original_bytes = pôvodná dĺžka, payload_head je prefix pôvodného
// obsahu, a výsledok sa zmestí pod DB CHECK strop (≤ 16777216 bajtov).
func TestTruncateEvidenceOversized(t *testing.T) {
	// ~17 MiB JSON-podobný ASCII obsah (anomália nad guardrailom).
	prefix := strings.Repeat("a", 9*1024*1024)
	suffix := strings.Repeat("b", 8*1024*1024)
	raw := []byte(`{"head":"` + prefix + `","tail":"` + suffix + `"}`)
	origSize := len(raw)
	if origSize <= MaxEvidenceRawBytes {
		t.Fatalf("testové dáta nie sú väčšie ako cap (%d)", origSize)
	}

	out, truncated, gotOrig := TruncateEvidence(raw, MaxEvidenceRawBytes)
	if !truncated {
		t.Fatalf("oversized: truncated = false, očakávané true")
	}
	if gotOrig != origSize {
		t.Fatalf("original_bytes = %d, want %d", gotOrig, origSize)
	}
	if len(out) > MaxEvidenceRawBytes {
		t.Fatalf("truncovaný výsledok %d bajtov prekračuje cap %d (DB CHECK by spadol)",
			len(out), MaxEvidenceRawBytes)
	}

	// Platný JSON + dekodovateľná obálka (DS-08 parseovateľnosť).
	var env evidenceEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("truncovaný výsledok nie je platný JSON: %v", err)
	}
	if !env.Truncated {
		t.Fatalf("obálka: _truncated = false, očakávané true")
	}
	if env.OriginalBytes != origSize {
		t.Fatalf("obálka original_bytes = %d, want %d", env.OriginalBytes, origSize)
	}
	// payload_head je prefix pôvodného obsahu (verbatim-ish hlava zachovaná).
	if !strings.HasPrefix(string(raw), env.PayloadHead) {
		t.Fatalf("payload_head nie je prefix pôvodného obsahu")
	}
	if len(env.PayloadHead) == 0 {
		t.Fatalf("payload_head je prázdny — žiadna hlava nezachovaná")
	}
}

// g5 — viac-bajtový UTF-8 obsah: truncácia neláme znak (safeUTF8Prefix) a
// výsledok ostáva platný JSON so zachovaným original_bytes.
func TestTruncateEvidenceUTF8(t *testing.T) {
	// Viacbajtové znaky (2–3 bajty): á, € — rozmiestnené tak, aby cap rezal
	// dovnútra znaku, ak by safeUTF8Prefix nefungoval.
	unit := []byte("dát€") // 1+1+1+2 = 5 bajtov na 3 znaky
	// > 16 MiB: guardrail sa musí spustiť (predtým ~600 KB test).
	raw := bytes.Repeat(unit, MaxEvidenceRawBytes/len(unit)+1000)
	if len(raw) <= MaxEvidenceRawBytes {
		t.Fatalf("testové UTF-8 dáta nie sú väčšie ako cap (%d)", len(raw))
	}

	out, truncated, gotOrig := TruncateEvidence(raw, MaxEvidenceRawBytes)
	if !truncated || gotOrig != len(raw) {
		t.Fatalf("UTF-8 oversized: tr=%v orig=%d", truncated, gotOrig)
	}
	var env evidenceEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("UTF-8 trunc: výsledok nie je platný JSON: %v (len=%d)", err, len(out))
	}
	// Dekódovateľný prefix je korektný UTF-8 reťazec (json.Unmarshal by inak
	// zlyhal na neúplnom viac-bajtovom znaku).
	if !strings.HasPrefix(string(raw), env.PayloadHead) {
		t.Fatalf("UTF-8 payload_head nie je prefix pôvodného obsahu")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
