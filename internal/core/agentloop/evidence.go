// Evidence hashing + size-cap helpers (requirement F-401:156
// §DS-08:71). ČISTÉ core jadro (D5): stdlib-only.
//
// Dve pomôcky, ktoré riešia F-401/DS-08 na úrovni PROTOKOLU (content-addressing
// dôkazu), preto balík agentloop (tu je EvidenceRecorder port, loop.go:78–82):
//
//   - HashEvidence(raw)       — deterministický SHA-256 over raw_result,
//     forma "sha256:<hex>" (tá istá ako store.result_hash, napr. "sha256:z1").
//     Hashuje sa PÔVODNÝ (pre-truncation) obsah = verbatim odtlačok celého
//     výsledku nástroja, nie až truncovanej verzie (F-401 "verbatim").
//
//   - TruncateEvidence(raw, maxBytes) — DS-08 guardrail: ak raw ≤ maxBytes vráti
//     obsah nezmenený; inak vráti VŽDY platný JSON (jsonb-safe) obálku
//     {"_truncated":true,"original_bytes":N,"payload_head":"<utf8-safe prefix>"}.
//     Obálka je zámerne interpretovaná divergencia oproti doslovnému "_truncated
//
//   - count pridaný do raw_result" (DS-08): doslovné pridanie polí do veľkého
//     JSON by vyžadovalo jeho parsovanie/úpravu (nestabilné pre binárne payloady)
//     a byte-rez by pokazil JSON. Obálka garantuje parseovateľnosť (result_hash
//     ostáva jediný veritatívny odtlačok pôvodného obsahu).
//
// Konkrétny recorder adaptér (cmd wiring, dispatch F) volá HashEvidence +
// TruncateEvidence pred zápisom do evidence.raw_result; store DB CHECK
// (migrácia 000043: octet_length(raw_result) <= 16777216) je poistka.
package agentloop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// MaxEvidenceRawBytes — DS-08 guardrail pre evidence.raw_result (16 MiB,
// review finding D1, decision record-001: plný payload sa ULOŽÍ, orezáva sa
// až pri renderi; obálka je len anomália > strop). Rovnaká hodnota ako CHECK
// v migrácii 000043 (16777216 bajtov) = 2× headroom nad 8 MiB max obs fetch
// body (obsquery.go obsMaxBody); app-level pravidlo vynucuje recorder a
// poisťuje DB CHECK.
const MaxEvidenceRawBytes = 16 * 1024 * 1024

// evidenceEnvelopeReserved — rezerva v TruncateEvidence na štruktúru obálky
// („_truncated","original_bytes","payload_head") + únikovú rezervu (JSON escaping
// control znakov môže zväčšiť dĺžku prefixu). Pre typický JSON/text tool output
// (ASCII, minimálny escaping) je rezerva dostatočná; patologický vstup s množstvom
// control znakov skonverguje v dolaďovacej slučke nižšie.
const evidenceEnvelopeReserved = 1024

// HashEvidence — SHA-256 over raw_result (F-401). Vracia "sha256:<hex>";
// deterministické (ten istý obsah → ten istý reťazec), použiteľné ako content
// address aj ako veritatívny odtlačok pre excerpt materializáciu v store.
func HashEvidence(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// evidenceEnvelope — DS-08 obálka pre pre-tečúci raw_result. PayloadHead je
// UTF-8-safe prefix pôvodného obsahu; OriginalBytes je pôvodný počet bajtov
// (count z DS-08); Truncated je vždy true v tomto tvare.
type evidenceEnvelope struct {
	Truncated     bool   `json:"_truncated"`
	OriginalBytes int    `json:"original_bytes"`
	PayloadHead   string `json:"payload_head"`
}

// TruncateEvidence — DS-08 veľkostný strop. Návrat: (out, truncated, origSize).
//
//   - raw ≤ maxBytes (alebo maxBytes ≤ 0): raw nezmenený, truncated=false.
//   - inak: platná JSON obálka (vždy parseovateľná → jsonb-safe), truncated=true,
//     origSize = pôvodná dĺžka. Výsledné out je garantovane ≤ maxBytes (poisťuje
//     DB CHECK 16777216), aj pre vstup s náročným escapingom (dolaďovacia slučka).
func TruncateEvidence(raw []byte, maxBytes int) ([]byte, bool, int) {
	origSize := len(raw)
	if maxBytes <= 0 || origSize <= maxBytes {
		return raw, false, origSize
	}

	headBudget := maxBytes - evidenceEnvelopeReserved
	if headBudget < 64 {
		headBudget = maxBytes / 2
	}
	head := safeUTF8Prefix(raw, headBudget)

	env := evidenceEnvelope{Truncated: true, OriginalBytes: origSize, PayloadHead: string(head)}
	out, err := json.Marshal(env)
	if err != nil {
		// Marshal stringu zlyhá len pri programovej chybe → fallback bez head,
		// stále platný JSON s pôvodným count (DS-08 „count" zachovaný).
		return []byte(`{"_truncated":true,"original_bytes":` + itoa(origSize) + `,"payload_head":""}`), true, origSize
	}

	// Patologický vstup (hustý escaping control znakov): ak marshaled obálka
	// stále prekračuje strop, scvakni head (po štvrtinách) kým sa nezmestí.
	// Bežný JSON/text sem nikdy nedojde (jedna iterácia stačí).
	for len(out) > maxBytes && len(env.PayloadHead) > 0 {
		n := len(env.PayloadHead) * 3 / 4
		env.PayloadHead = string(safeUTF8Prefix(raw, n))
		out, err = json.Marshal(env)
		if err != nil {
			break
		}
	}
	return out, true, origSize
}

// safeUTF8Prefix — najdlhší prefix dĺžky ≤ maxBytes, rezaný na hranici UTF-8
// znaku (neprereže viac-bajtové pokračovanie 0b10xxxxxx). Pre ASCII (väčšina
// JSON/tool output) je to identita; k rezaniu dochádza len pri viac-bajtovom
// kóde, čím sa zachová korektnosť stringu v JSON obálke.
func safeUTF8Prefix(b []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return []byte{}
	}
	if len(b) <= maxBytes {
		return b
	}
	i := maxBytes
	for i > 0 && (b[i]&0xc0) == 0x80 {
		i--
	}
	return b[:i]
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
