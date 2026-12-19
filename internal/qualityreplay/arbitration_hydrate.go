package qualityreplay

import (
	"encoding/json"
	"fmt"
)

// HydrationResult — výsledok prenosu arbitrážnych entries z perzistovaného behu
// do korpusu (review finding, AK-3).
//
// Matched je výsledok POROVNANIA corpus_digest (strojový reťazec z c.Digest(),
// nikdy ručne prepísaný hex — pitfall note): false = perzistovaný beh
// patrí inému korpusu a korpus sa NESMEL zmeniť, takže caller nechá M2/M6/M7
// v awaiting_arbitration. Cudzie entries by vyrobili číslo, ktoré tomuto
// korpusu nepatrí — honest semantics je awaiting, nie falošná hodnota.
// Entries = počet entries v korpuse PO volaní (pri mismatch teda pôvodný,
// nedotknutý počet).
type HydrationResult struct {
	Matched bool
	Entries int
}

// HydrateArbitrationFromRun — prenesie entries perzistovaného behu arbitráže
// (arbitration.entries JSONB, review finding) do korpusu, aby M2/M6/M7
// neostali v awaiting_arbitration po behu, ktorý reálne prebehol.
//
// Čisto in-memory (žiadny zápis súborov, žiadna DB — pitfall note)
// vstupom sú bajty z ArbitrationRow.Entries, ktoré store NEDEKÓDUJE; tvar
// entries je by-construction identický s qualityreplay.ArbitrationEntry (cmd
// vrstva marshaluje ten istý typ), preto unmarshal nemá vlastnú schému.
//
// Zmluva:
//   - corpusDigest != c.Digest() → NO-OP bez chyby (Matched=false);
//   - digest sedí → entries sa NAHRADIA (nie appendnú — beh je zdroj pravdy);
//   - neplatné JSON → chyba (fail-loud, korpus ostáva nedotknutý).
//
// qualityreplay neimportuje internal/store: store ostáva surový (bajty) a
// kvalitatívna vrstva ostáva závislá len od core (rovnaká hranica ako
// corpusEvidenceStore).
func (c *Corpus) HydrateArbitrationFromRun(corpusDigest string, entriesJSON []byte) (HydrationResult, error) {
	if corpusDigest != c.Digest() {
		return HydrationResult{Matched: false, Entries: len(c.Arbitration.Entries)}, nil
	}
	var entries []ArbitrationEntry
	if err := json.Unmarshal(entriesJSON, &entries); err != nil {
		return HydrationResult{Matched: true, Entries: len(c.Arbitration.Entries)},
			fmt.Errorf("qualityreplay: arbitration entries parse: %w", err)
	}
	c.Arbitration.Entries = entries
	return HydrationResult{Matched: true, Entries: len(entries)}, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
