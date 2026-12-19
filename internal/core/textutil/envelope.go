package textutil

import (
	"encoding/json"
	"strings"
)

// Envelope expanzia (requirements S-G; špecifikácia §S-G) —
// logical-lines geometria nad jsonb textovou obálkou.
//
// Mechanizmus (overené na main 80d3467, research E004): evidence recorder
// (cmd jsonbSafeEvidence) balí non-JSON tool output do {"text":"..."} cez
// json.Marshal — reálne newlines v origináli sa uložia ako 2-znakové \n
// escape sekvencie, takže celý raw_result je JEDEN fyzický riadok. Riadková
// geometria key-line (strings.Split(raw,"\n")) preto nad takouto evidenciou
// vidí 1 riadok → vždy covered → view = raw (key-line inertná, review finding)
// vedľajší efekt: anchor regexy (anchorextract) nad glued textom vidia
// zlepené slová ("ntekton", "npostgres") — vedúce \b sa nepáruje a svc
// kotvy miznú z bázy.
//
// S-G riešenie: KONZERVATÍVNA detekcia obálky + expanzia na LOGICKÉ riadky
// (newlines v JSON string payloade po unmarshal). Geometria (keyLineKeep)
// beží nad logickými riadkami; render oboch strán (KeyLineView markerless
// gate báza, KeyLineAgentText s elision markermi) ostáva štrukturálne
// viazaný na zdieľané jadro — parita gate báza ⊇ agent view nedotknutá
// (obe strany počítajú keep[] nad TÝM istým keyLineLines vstupom).
//
// Detekčné pravidlo (konzervatívne — "when in doubt, pass through"):
//   1. raw nesmie obsahovať fyzický '\n' (single-physical-line),
//   2. raw musí byť platný JSON objekt so stringovými hodnotami,
//   3. objekt má PRESNE jeden kľúč "text" typu string.
// Presne tento tvar produkuje jsonbSafeEvidence (json.Marshal
// map[string]string{"text":...}). Susedné obálky sa NErozbaľujú:
//   - {"text":"","empty":true} — kanonický empty stamp aj citable-empty
//     rodina (príznak empty=true je ich POVINNÝ druhý kľúč, requirements)
//   - {"_truncated":true,...,"payload_head":"..."} — DS-08 truncate obálka,
//   - viackľúčové objekty, kľúč != "text", non-string hodnoty, invalid JSON,
//     plain text a už multi-physical-line vstupy.
// Nulový dopad na súčasné dáta: všetky nerozbaľované vstupy prechádzajú
// byte-identicky starou fyzickou geometriou (piny keylines_test.go, cmd
// evidenceStoreView a agentloop doRefetch testy).

// envelopeLogicalLines — detekcia + expanzia single-physical-line JSON
// textovej obálky. Vráti (logické riadky payloadu, true), ak je raw
// jsonbSafeEvidence produkt `{"text":"..."}`; inak (nil, false) — volajúci
// musí vstup brať byte-identicky po starej fyzickej geometrii.
//
// Semantika "covered → vráti raw" pre obálky (rozhodnutie S-G): ak sú
// všetky logické riadky pokryté, view je KOMPLETNÝ obraz rawu — a raw JE
// obálka — tak KeyLineView/KeyLineAgentText vrátia raw obálku sama
// (jeden fyzický riadok, byte-identicky), NIE rozbalený text. Rozbalený
// reťazec by bol iný reťazec než uložený raw_result (reálne newlines
// namiesto \n escape) a zaviedol by falošnú divergenciu medzi view a
// materializovaným raw (Material.Raw / store evidence).
func envelopeLogicalLines(raw string) ([]string, bool) {
	if strings.Contains(raw, "\n") {
		return nil, false // už multi-physical-line → stará fyzická geometria
	}
	var env map[string]string
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return nil, false // invalid JSON / non-object / non-string hodnoty
	}
	if len(env) != 1 {
		return nil, false // viackľúčové (empty stamp, citable-empty, DS-08) — passthrough
	}
	text, ok := env["text"]
	if !ok {
		return nil, false // jediný kľúč nie je "text" — passthrough
	}
	return strings.Split(text, "\n"), true
}

// keyLineLines — riadky pre key-line geometriu: LOGICKÉ riadky rozbalenej
// obálky (single-line `{"text":...}` produkt), inak fyzické riadky
// (strings.Split — pôvodná konvencia HeadLines/TruncateLines). JEDEN zdroj
// riadkov pre KeyLineView aj KeyLineAgentText → parita gate báza ⊇ agent
// view ostáva štrukturálna (keep[] počítané nad tým istým vstupom).
func keyLineLines(raw string) []string {
	if lines, ok := envelopeLogicalLines(raw); ok {
		return lines
	}
	return strings.Split(raw, "\n")
}

// EnvelopeText — S-1 (requirement, defekt H1): vráti DEKÓDOVANÝ payload
// pre single-key `{"text":"…"}` jsonb obálku (payload = reťazec po unmarshal,
// teda reálne newlines namiesto `\n` escape sekvencií), inak raw byte-identicky.
//
// Prečo: S-G rozbaľuje obálku len pre GEOMETRIU, ale covered view vracia raw
// obálku samu (viď komentár vyššie) — `Anchors(Material.Raw)` potom beží nad
// ESCAPOVANÝM textom, kde za `\n` escape nasleduje zlepené `n` a `\b` svcRe
// sa nerozhodí: `Anchors('{"text":"x\nLiteLLM y"}')` = [], kým
// `Anchors("x\nLiteLLM y")` = [svc|litellm]. review finding S-1 preto posúva expanziu
// na HRANICU dôkazu: gate báza (evidenceStoreView.material) AJ agent view
// (evidenceFetcherAdapter.Fetch) dostanú TEN ISTÝ dekódovaný text cez tento
// jediný helper — parita "gate báza ⊇ agent view" (dizajn (3)) ostáva
// štrukturálna.
//
// Detekcia je tá istá konzervatívna množina ako pre geometriu (zdieľaný
// envelopeLogicalLines): empty stamp, citable-empty rodina, DS-08 truncate
// obálka, viackľúčové objekty, non-string hodnoty, invalid JSON a už
// multi-physical-line vstupy prechádzajú byte-identicky.
func EnvelopeText(raw string) string {
	lines, ok := envelopeLogicalLines(raw)
	if !ok {
		return raw
	}
	return strings.Join(lines, "\n")
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
