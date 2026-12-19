package textutil

import (
	"fmt"
	"strings"
)

// Key-line view geometria (requirements) — JEDEN zdieľaný zdroj
// pravdy pre obe strany parity invarianu dizajnu (3) "gate báza ⊇ agent view":
//
//   - agent view (agentloop doRefetch) = KeyLineAgentText — riadky s elision
//     markermi (agent musí vidieť, kde je obsah vynechaný),
//   - gate báza (cmd evidenceStoreView → citation.Material.Raw) = KeyLineView —
//     BEZ markerov (doktrína: marker nepatrí do porovnávacej bázy
//     je to token navyše, ktorý mení ratio voči tomu, čo videl agent).
//
// Obe funkcie počítajú pokrytie riadkov TOU ISTOU JADROVOU geometriou
// (keyLineKeep): view = prvých headN riadkov (head view) ∪ ±window riadkov
// okolo každého riadku, ktorý obsahuje niektorý anchor (substring,
// case-insensitive). Disjunktné úseky sa v textovom renderi spájajú "\n";
// elision marker nesie len agentská podoba. Parita je tak ŠTRUKTURÁLNA, nie
// konvenčná: nedá sa rozísť bez zmeny tohto súboru (drift testy v
// keylines_test.go + agentloop/citation testoch to pinujú).
//
// Riadková geometria = strings.Split(s, "\n") — rovnaká konvencia ako
// HeadLines/TruncateLines (a agentloop truncateLines): vstup s koncovým '\n'
// má na konci prázdny riadok (počíta sa). VÝNIMKA S-G (requirement)
// single-physical-line jsonb textová obálka {"text":"..."} (produkt
// jsonbSafeEvidence — reálne newlines uložené ako \n escape) sa rozbaľuje na
// LOGICKÉ riadky payloadu (envelope.go keyLineLines) — geometria nad
// logickými riadkami otvára key-line okná, ktoré sú nad glued obálkou
// inertné (review finding); nerozbaľované vstupy zostávajú byte-identické.

// DefaultKeyLineWindow — ±N riadkov okolo anchor matchu (bounded, dizajn (5):
// token ekonomika E7 — window z oboch strán entity riadku, NIKDY celý raw;
// alternatíva "zvýšiť DefaultLineTruncate 50→200+" je issue explicitne
// vylúčená).
const DefaultKeyLineWindow = 5

// keyLineKeep — jadro geometrie: keep[i] = riadok i je pokrytý view-om
// (i < headN alebo je v ±window okolo riadku obsahujúceho niektorý anchor).
// covered = žiadny riadok nevynechaný (view je kompletný obraz rawu).
//
// Hranice (deterministické, žiadny skrytý fallback):
//   - headN <= 0 → žiadny head riadok (volajúcich render funkcií sa to týka
//     až po ich vlastnej hranici — viz KeyLineView/KeyLineAgentText).
//   - window < 0 → 0 (match riadok len so sebou).
//   - prázdny/anchor s prázdnym trimom sa ignoruje (žiadny match všetkých
//     riadkov — prázdny substring by inak pokryl celý raw a zabil invariant
//     "no-anchor fallback = head view").
func keyLineKeep(lines []string, anchors []string, headN, window int) (keep []bool, covered bool) {
	keep = make([]bool, len(lines))
	if headN > len(lines) {
		headN = len(lines)
	}
	for i := 0; i < headN; i++ {
		keep[i] = true
	}
	if window < 0 {
		window = 0
	}
	if len(lines) == 0 || len(anchors) == 0 {
		return keep, allKept(keep)
	}
	lower := make([]string, len(lines))
	for i, ln := range lines {
		lower[i] = strings.ToLower(ln)
	}
	for _, a := range anchors {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		markAnchorWindow(keep, lower, strings.ToLower(a), window)
	}
	return keep, allKept(keep)
}

// markAnchorWindow — označ ±window riadkov okolo každého riadku, ktorý
// obsahuje anchor (lowercase substring); hranice sa klampujú na rozsah rawu.
func markAnchorWindow(keep []bool, lower []string, anchor string, window int) {
	for i, ln := range lower {
		if !strings.Contains(ln, anchor) {
			continue
		}
		lo := i - window
		if lo < 0 {
			lo = 0
		}
		hi := i + window
		if hi >= len(keep) {
			hi = len(keep) - 1
		}
		for j := lo; j <= hi; j++ {
			keep[j] = true
		}
	}
}

// allKept — true, ak každý riadok v keep je pokrytý (kompletný obraz rawu).
func allKept(keep []bool) bool {
	for _, k := range keep {
		if !k {
			return false
		}
	}
	return true
}

// KeyLineView — kanonický MARKERLESS view text: porovnávacia báza citation
// gate (do nej ide cmd evidenceStoreView cez citation.Material.Raw).
// Pokryté riadky spojené "\n" v pôvodnom poradí; disjunktné úseky bez
// akéhokoľvek delimitera (token sled tak ostáva čistý pre tokenWindowRatio;
// žiadny marker — doktrína #153 TestGateIssue153HeadViewMarkerless).
//
// Druhý návrat: covered = view pokrýva CELÝ raw (žiadny vynechaný riadok).
// Volajúci (evidenceStoreView) z neho počíta Material.Truncated = !covered —
// requirement guard: absence override vyžaduje kompletný pohľad.
//
// S-G (requirement): raw v tvare single-line jsonb textovej obálky
// {"text":"..."} sa pred geometriou rozbalí na LOGICKÉ riadky payloadu
// (envelope.go). Covered → vráti raw (obálka sama, byte-identicky —
// kompletný obraz rawu JE raw); nekrytá obálka → markerless render nad
// logickými riadkami (key-line okná sa otvoria, review finding).
//
// S-1 (requirement, H1): produkčné hranice (evidenceStoreView.material
// aj evidenceFetcherAdapter.Fetch) volajú NAJPRV textutil.EnvelopeText —
// do KeyLineView/KeyLineAgentText ide už dekódovaný payload, takže covered
// vetva vracia dekódovaný text a Anchors nad Material.Raw vidí reálne entity.
// Priame volanie s obálkou ostáva kontraktne nezmenené (piny
// envelope_test.go) — dekódovanie je zodpovednosťou hranice, nie geometrie.
//
// Hranice:
//   - headN <= 0 → HeadLines-hranica ("", false) — drží sa línie HeadLines
//     (n<=0 → 0 riadkov; efektívny strop v produkcii nikdy nie je <= 0).
//   - bez anchorov (alebo bez matchu) → presná byte-parita s HeadLines(
//     raw, headN): no-anchor fallback = head view (pin
//     TestEvidenceStoreViewAgentHeadView).
func KeyLineView(raw string, anchors []string, headN, window int) (view string, covered bool) {
	if headN <= 0 {
		return HeadLines(raw, headN), false
	}
	lines := keyLineLines(raw)
	keep, covered := keyLineKeep(lines, anchors, headN, window)
	if covered {
		return raw, true
	}
	kept := make([]string, 0, len(lines))
	for i, k := range keep {
		if k {
			kept = append(kept, lines[i])
		}
	}
	return strings.Join(kept, "\n"), false
}

// KeyLineAgentText — agentská podoba key-line view (agentloop doRefetch):
// pokryté úseky + elision markery v medzerách, aby agent videl, že obsah
// medzi úsekmi/by za posledným úsekom bol vynechaný (anti-halucinácia dizajn
// (6): agent cituje len to, čo SKUTOČNE vidí vo svojom view).
//
// Marker formát (rodina truncateLines, anglicky — prompt jazyk agenta):
//   - medzera medzi dvoma úsekmi: "... [truncated: %d lines omitted] ..."
//   - koniec po poslednom úseku:  "... [truncated: %d more lines]" (presne
//     existujúci truncateLines marker — byte-parita no-anchor prípadu: view
//     bez anchorov = truncateLines(raw, headN), vrátane počtu).
//
// Hranice:
//   - headN <= 0 → raw nezmenený (TruncateLines-línia: maxLines<=0 → bez
//     orezania; efektívny strop v produkcii nikdy nie je <= 0).
//   - view pokrýva celý raw → raw nezmenený, bez markerov.
//
// S-G (requirement): obálka {"text":"..."} → geometria nad LOGICKÝMI
// riadkami payloadu (envelope.go); covered → raw obálka bez markerov,
// nekrytá → elision markery v logickom riadkovom rozvrhu (agent vidí
// vynechaný obsah tam, kde reálne je).
func KeyLineAgentText(raw string, anchors []string, headN, window int) string {
	if headN <= 0 {
		return raw
	}
	lines := keyLineLines(raw)
	keep, covered := keyLineKeep(lines, anchors, headN, window)
	if covered {
		return raw
	}
	return keyLineAgentRender(lines, keep)
}

// keyLineAgentRender — spoločný render agentskej podoby key-line view
// (pokryté úseky doslovne + elision markery v medzerách); vyňaté z
// KeyLineAgentText, aby flagged variant mal bajtovo identické telo.
func keyLineAgentRender(lines []string, keep []bool) string {
	var b strings.Builder
	for i := 0; i < len(lines); {
		end := keyLineRunEnd(keep, i, keep[i])
		if i > 0 {
			b.WriteByte('\n') // oddeľovač úsekov (nikdy pred prvým)
		}
		writeKeyLineRun(&b, lines, i, end, keep[i])
		i = end
	}
	return b.String()
}

// KeyLineAgentTextFlagged — agentský key-line view + JSON príznak orezania
// (review finding S8, D3): príznak je PRVÝ riadok (head-keep konzumenti ho
// nikdy neo-režú), telo je presne KeyLineAgentText (elision markery zostávajú —
// sú anti-halucinačný signál agenta, nie duplikát príznaku).
//
// Jednotka je RIADOK: total = všetky logické riadky rawu (keyLineLines — jsonb
// obálka sa rozbaľuje), shown = riadky POKRYTÉ view-om (keep[]), omitted_hint
// nesie total-shown. Pri pokrytí celého rawu (covered) je telo raw
// byte-identicky a príznak nesie truncated=false, total == shown, prázdny hint
// (R2). Hranice zrkadlia KeyLineAgentText: headN <= 0 alebo prázdny raw →
// vstup nezmenený (žiadny strop/žiadny render = žiadny príznak).
func KeyLineAgentTextFlagged(raw string, anchors []string, headN, window int) string {
	if headN <= 0 || raw == "" {
		return raw
	}
	lines := keyLineLines(raw)
	keep, covered := keyLineKeep(lines, anchors, headN, window)
	body := raw
	if !covered {
		body = keyLineAgentRender(lines, keep)
	}
	shown := keyLineKeptCount(keep)
	flag := TruncationFlagLine(!covered, len(lines), shown, LinesOmittedHint(len(lines), shown))
	return flag + "\n" + body
}

// keyLineKeptCount — počet riadkov pokrytých view-om (shown v JSON príznaku).
func keyLineKeptCount(keep []bool) int {
	n := 0
	for _, k := range keep {
		if k {
			n++
		}
	}
	return n
}

// keyLineRunEnd — koniec (exkluzívny) súvislého úseku keep[] začínajúceho na
// indexe i, v ktorom všetky riadky zdieľajú hodnotu runValue (pokryté vs
// vynechané); klampované na len(keep). Extrakcia štiepi kognitívnu komplexitu
// renderu KeyLineAgentText pod Sonar prah (go:S3776).
func keyLineRunEnd(keep []bool, i int, runValue bool) int {
	j := i
	for j < len(keep) && keep[j] == runValue {
		j++
	}
	return j
}

// writeKeyLineRun — zapíše jeden úsek [i,j) do b: pokryté riadky doslovne
// (spojené "\n"); vynechaný úsek ako elision marker — "... [truncated: %d more
// lines]" ak úsek siaha po posledný riadok vstupu (presne existujúci
// truncateLines marker, byte-línia), inak "... [truncated: %d lines omitted]
// ..." (medzera medzi dvoma pokrytými úsekmi). Oddeľovač "\n" medzi úsekmi
// vkladá volajúci (KeyLineAgentText) — len pred úsekom nezačínajúcim na
// indexe 0 (bajtová parita s pôvodným renderom).
func writeKeyLineRun(b *strings.Builder, lines []string, i, j int, kept bool) {
	if kept {
		b.WriteString(strings.Join(lines[i:j], "\n"))
		return
	}
	if j >= len(lines) {
		fmt.Fprintf(b, "... [truncated: %d more lines]", j-i)
		return
	}
	fmt.Fprintf(b, "... [truncated: %d lines omitted] ...", j-i)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
