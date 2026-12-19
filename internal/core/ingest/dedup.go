// Dedup kľúč eventu (requirement F-102, requirement
// implementation-plan D1).
//
// F-102 doslovné znenie: dedup kľúč = sha256(loki_timestamp + raw_line).
// "Súčet" dvoch reťazcov je potrebné definovať — voľba je ZÁMERNÉ len tu,
// nikde inde (D1: Go kanonická forma v ONEJ pomôcke, aby replay toho istého
// okna produkoval bitovo rovnaký kľúč):
//
//	canonical(ts, raw_line) = ts.UTC().Format(time.RFC3339Nano) + "\n" + raw_line
//	dedup_hash              = hex(sha256(canonical))            // 64 hex znakov
//
// Prečo tieto tri časti:
//   - ts.UTC() — Loki dodáva pečiatku v ns a parser ju posiela further v UTC
//     (FetchWindow ju overrides embedded timestamp); bez normalizácie by
//     rovnaký okamih v dvoch časových pásmach dal dva rôzne kľúče.
//   - RFC3339Nano — najkratší tvar, ktorý nestráca nanosekundy (Loki ns
//     pečiatka; RFC3339 by ich zahodil a z dvoch rôznych riadkov v rovnakej
//     sekunde by bol ONEZ kľúč = tichá strata dát ON CONFLICT-om).
//   - "\n" oddeľovač — bez nej by sa vstupy posúvali: (ts="1", raw="23") a
//     (ts="12", raw="3") by mieli rovnaký reťazec "123" (trieda kolízií
//     zretcovaných kľúčov). newline je v reťazci bezpečne uniknuteľný a
//     nikdy nie súčasťou RFC3339 tvaru.
//
// ZÁVER KANONICKEJ FORMY: meniť ju = nová migrácia. Odblokovala by všetky
// existujúce riadky (ich dedup_hash je iný) a replay by znovu napísal celú
// retenciu. Presná forma je preto testovaná golden vektorom (dedup_test.go) —
// jej zmena rozbitie test, nie tichú zmenu správania.
//
// SQL strana migrácie 000021 túto formu NEMÔŽE opakovať (timestamptz má len
// mikrosekundy, RFC3339Nano kráti úvodné nuly desatín) — staré riadky
// dostávajú distinct namespace 'legacy:' (zdokumentované v migrácii),
// forward ingesty počítajú kľúč tu.
package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// dedupSeparator — oddeľovač canonical tvaru (vid. hlavička súboru).
const dedupSeparator = "\n"

// DedupCanonical — kanonický reťazec, z ktorého sa počíta dedup kľúč.
// Volá sa len z DedupHash; samostatne je exportovaný pre testy a pre
// diagnostiku (ladiaci výstup "z čoho sa to počítalo").
func DedupCanonical(ts time.Time, rawLine []byte) string {
	return ts.UTC().Format(time.RFC3339Nano) + dedupSeparator + string(rawLine)
}

// DedupHash — hex sha256 kanonickej formy (64 znakov, stĺpec
// orbit_event.dedup_hash). Deterministický: rovnaký (ts, raw_line) = rovnaký
// kľúč, kedykoľvek a kdekoľvek (žiadna náhoda, žiadny lokálny stav) — to je
// celý mechanizmus replay-odolnosti ingestu (ON CONFLICT (dedup_hash)).
//
// ts sa používa ako prišiel (vnútri sa UTC-ifikuje); raw_line je PÔVODNÝ
// log riadok, NIE jsonb obal z perzistencie — F-102 definuje kľúč nad
// raw_line, nie nad jeho úschovou formou.
func DedupHash(ts time.Time, rawLine []byte) string {
	sum := sha256.Sum256([]byte(DedupCanonical(ts, rawLine)))
	return hex.EncodeToString(sum[:])
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
