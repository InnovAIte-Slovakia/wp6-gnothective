package citation

// Deterministická normalizácia + miera podobnosti pre citation gate (requirement
// F-403). ČISTÉ jadro balíka: stdlib-only, žiadny I/O, žiadne
// vedľajšie účinky (D5).
//
// Cieľ normalizácie: porovnávať CITOVANÝ excerpt
// (claim text) s raw_result dôkazu na normalizovanom texte tak, aby stack-trace
// riadky a identifikátory nerozbíjali mieru podobnosti. Normalizácia REDUKUJE
// nestabilné lexikálne prvky na typové tokeny:
//
//   - lowercase + collapse whitespace,
//   - UUID → [uuid],
//   - ISO dátum/čas → [ts],
//   - dlhý hex run (>= 12 hex znakov: trace/span id, hash, object id) → [hex:N],
//   - číselný literál (celé/desatinné/percentá) → [num].
//
// Porovnanie = token-level Levenshtein ratio dvoch normalizovaných token
// sekvencií („token-level Levenshtein ratio"): každý token je atóm
// edit distance nad sekvenciou tokenov, ratio = 1 - d/max(|a|,|b|). Ekvivalentné
// excerpt-y (rozdiel iba v identifikátoroch/číslach/kaze/whitespace/typoch) sa
// znormalizujú na IDENTICKÚ token sekvenciu → ratio 1.0.

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// citationLexeme — master lexém na rozpoznanie „nestabilných" tokenov v
// normalizovanom (lowercase) texte. Alternatívy sú v poradí podľa priority
// (regex ich skúša zľava doprava na každej pozícii):
//
//	uuid  — kanonický 8-4-4-4-12 hex UUID
//	ts    — dátum (voliteľne + ISO čas s offsetom/z)
//	clock — čas HH:MM:SS (voliteľne .fff)
//	hex   — hex run dĺžky >= 12 (trace/span id, hash, object id)
//	num   — číselný literál (voliteľne desatinná čiarka + %)
//
// Poradie TS/HEX pred NUM je úmyselné: inak by sa číslice v dátume/hexe
// rozbili na jednotlivé [num] tokeny. Jednoriadkový vzor (nie (?x) režim):
// medzery by inak boli literál, nie štruktúra.
var citationLexeme = regexp.MustCompile(`(?P<uuid>[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})|(?P<ts>\d{4}-\d{2}-\d{2}(?:[ t]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:z|[+-]\d{2}:?\d{2})?)?)|(?P<clock>\d{2}:\d{2}:\d{2}(?:\.\d+)?)|(?P<hex>[0-9a-f]{12,})|(?P<num>\d+(?:\.\d+)?%?)`)

// indexy pomenovaných skupín (získané raz; SubexpIndex je nemenné).
var (
	citUUIDIdx  = citationLexeme.SubexpIndex("uuid")
	citTSIdx    = citationLexeme.SubexpIndex("ts")
	citClockIdx = citationLexeme.SubexpIndex("clock")
	citHexIdx   = citationLexeme.SubexpIndex("hex")
	citNumIdx   = citationLexeme.SubexpIndex("num")
)

// wordLexeme — slovný/identifikátorový token v medzere medzi špeciálnymi
// lexémami (lowercase alfanumerické + podtržník).
var wordLexeme = regexp.MustCompile(`[a-z0-9_]+`)

// normalizeTokens — normalizuj text na porovnávaciu token sekvenciu. Pure:
// žiadny stav, deterministické (ten istý vstup → tá istá sekvencia).
func normalizeTokens(s string) []string {
	s = strings.ToLower(s)
	toks := make([]string, 0, 32)
	last := 0
	appendWords := func(gap string) {
		for _, m := range wordLexeme.FindAllStringIndex(gap, -1) {
			toks = append(toks, gap[m[0]:m[1]])
		}
	}
	for _, m := range citationLexeme.FindAllStringSubmatchIndex(s, -1) {
		appendWords(s[last:m[0]]) // slovné tokeny v medzere pred lexémou
		// SubexpIndex vracia číslo skupiny g; v m poli z FindAllStringSubmatchIndex
		// zaberá skupina g indexy [2*g, 2*g+1] (m[0],m[1] = celá zhoda).
		switch {
		case m[2*citUUIDIdx] >= 0:
			toks = append(toks, "[uuid]")
		case m[2*citTSIdx] >= 0:
			toks = append(toks, "[ts]")
		case m[2*citClockIdx] >= 0:
			toks = append(toks, "[ts]")
		case m[2*citHexIdx] >= 0:
			toks = append(toks, fmt.Sprintf("[hex:%d]", m[2*citHexIdx+1]-m[2*citHexIdx]))
		case m[2*citNumIdx] >= 0:
			toks = append(toks, "[num]")
		}
		last = m[1]
	}
	appendWords(s[last:])
	if len(toks) == 0 {
		return nil
	}
	return toks
}

// tokenRatio — token-level Levenshtein ratio dvoch normalizovaných token
// sekvencií. Vráti 1.0 pre identické (vrátane dvoch prázdnych)
// inak 1 - editDistance/max(|a|,|b|) ∈ <0,1>.
func tokenRatio(a, b []string) float64 {
	la, lb := len(a), len(b)
	if la == 0 || lb == 0 {
		if la == 0 && lb == 0 {
			return 1.0
		}
		return 0.0 // jedna strana prázdna → žiadna podobnosť
	}
	d := levenshtein(a, b)
	max := la
	if lb > max {
		max = lb
	}
	if max == 0 {
		return 1.0
	}
	return 1.0 - float64(d)/float64(max)
}

// levenshtein — edit distance nad sekvenciou tokenov (klasická DP matica;
// porovnanie tokenov = rovnosť reťazcov). O(|a|*|b|) čas + priestor.
func levenshtein(a, b []string) int {
	la, lb := len(a), len(b)
	// dva riadky (current/prev) namiesto celej matice.
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev // prehoď buffere (cur sa prepíše v ďalšej iterácii)
	}
	return prev[lb]
}

func min3(xs ...int) int {
	m := xs[0]
	for _, x := range xs[1:] {
		if x < m {
			m = x
		}
	}
	return m
}

// S-5 (requirement, defekt H4) — numeric grounding lexikón. Gate musí
// overiť, že číselné tokeny v proze claimu (timestamps, counts, rates) sú
// prítomné v citovanej evidence — inak claim prejde s vymysleným číslom
// (H4: fb3130fb#8 cituje 18:35:24.353Z, ktoré v cited evidence nie je).
//
// Extrakcia je zámerne úzka (false-positive horší než false-negative, issue
// S-5): čísla sa delia na tri druhy —
//
//	t = timestamp (ISO dátum/čas),
//	c = clock (HH:MM:SS, voliteľne zlomky),
//	n = quantity (count/rate/percento).
//
// Z quantity univerza sa MASKUJÚ (nie sú to hodnoty dôkazu):
//   - UUID / dlhé hex run (trace/span id),
//   - IP adresy a CIDR prefixy (/24),
//   - časové výrazy (časové okná 09:00–09:22Z, samotné HH:MM),
//   - identifikátory, kde písmená predchádzajú prvej číslici (modelové mená
//     mistral-small-3.2-24b, pod mená payments-4d2a),
//   - kardinalitné sumáre typu "10+" (nie sú hodnota z jedného riadku).
//
// Timestamp/clock sa porovnávajú s presnosťou na sekundy a s fraction-prefix
// pravidlom: claim môže uviesť menej desatinných miest než báza (.950 vs
// .950820166 — GS-006), ale NIKDY iné zlomky (.353 vs .072 = H4 hallucination).
var (
	// numericTimestampRe — ISO dátum (voliteľne čas + zlomky + offset/z).
	numericTimestampRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}(?:[ t]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:z|[+-]\d{2}:?\d{2})?)?`)
	// numericClockRe — čas HH:MM:SS s voliteľnými zlomkami.
	numericClockRe = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:\.\d+)?`)
	// numericUUIDRe — kanonický UUID (maskovaný z quantity univerza).
	numericUUIDRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	// numericHexRe — hex run >= 12 (trace/span id, hash).
	numericHexRe = regexp.MustCompile(`\b[0-9a-f]{12,}\b`)
	// numericIPRe — IPv4 adresa (entitná zložka, nie quantity).
	numericIPRe = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	// numericCIDRRe — CIDR prefix (/24) — topologická notácia, nie hodnota.
	numericCIDRRe = regexp.MustCompile(`/\d{1,3}\b`)
	// numericTimeRangeRe — časové okno (09:00–09:22Z) alebo holé HH:MMz.
	// D1: leading `\b` nemôže začať medzi `T` a číslicou
	// (oba word chars), takže `2026-10-19T08:00Z–12:00Z` nechalo `T08:00Z`
	// nemaskované a orphan `00` prešiel do quantity. Preto alternatíva
	// `(?:\b|[a-z])` — okno môže začínať priamo za písmenom (T prefix);
	// `z?` je povolené aj na PRVEJ polovici (obe strany okna môžu mať TZ).
	numericTimeRangeRe = regexp.MustCompile(`(?:\b|[a-z])\d{1,2}:\d{2}(?::\d{2}(?:\.\d+)?)?z?\s*[–—-]\s*\d{1,2}:\d{2}(?::\d{2}(?:\.\d+)?)?z?\b|(?:\b|[a-z])\d{1,2}:\d{2}z?\b`)
	// numericHostTokenRe — token s písmenami/číslicami (detekcia identifikátorov).
	numericHostTokenRe = regexp.MustCompile(`[A-Za-z0-9_.-]+`)
	// numericQuantityRe — S-5b: MAXIMÁLNY súvislý číselný run
	// [0-9]+([.:,-][0-9]+)* — "3.4.5" je JEDEN token, nie "3.4"+"5";
	// fragmenty typu "00"/"59"/"0000" z časov/CIDR/TZ nevznikajú, lebo run
	// musí začínať číslicou a masking ich celé pokryje.
	numericQuantityRe = regexp.MustCompile(`[0-9]+(?:[.:,\-][0-9]+)*%?`)
	// numericTZOffsetRe — samostatný TZ offset (+0000 / +02:00) mimo timestampu.
	numericTZOffsetRe = regexp.MustCompile(`[+-]\d{2}:?\d{2}\b`)
	// numericDateRe — samotný ISO dátum (dátumová zložka raw riadku pre klog).
	numericDateRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	// numericWindowMetaRe — S-5c(b): window-meta frázy claimu
	// ("last N of M rows", "showing N of M", "top N of M", "N of M
	// rows/entries/results", slovenské "posledných N z M riadkov" vrátane
	// truncation header tvaru "zobrazených posledných N z M riadkov"). N a M
	// sú veľkosť okna, nie hodnoty dôkazu — maskujú sa PRED extrakciou
	// timestampov aj quantities (case #1: "last 50 of 72 rows").
	// D2: trailing „N-row window" / „N-item window" /
	// „window of N rows/items" (EN) a SK „N-riadkové okno" / „okno N riadkov"
	// — veľkosť okna, nie hodnota dôkazu; bez masky ostal `50-row` ako
	// required quantity (f37dd89a).
	numericWindowMetaRe = regexp.MustCompile(`\b(?:last|showing|top)\s+\d+\s+of\s+\d+\b|\b\d+\s+of\s+\d+\s+(?:rows|entries|results)\b|\b\d+-(?:row|item)\s+window\b|\bwindow\s+of\s+\d+\s+(?:rows|items)\b|\b(?:zobrazených\s+)?posledných\s+\d+\s+z\s+\d+|\b\d+-riadkové\s+okno\b|\bokno\s+\d+\s+riadkov\b`)
	// temporalModifierRes — B1 (review finding): CLAIM-SIDE modifikátorové
	// tvary numerickej hodnoty. Číslo, ktoré je súčasťou tvaru (±5 min,
	// 50±5 ms, ~30 s, ≈12 ms, approx 3 min, around 5 % , about 200 rows,
	// interval 3-5 min / 10–20 ms / 3 to 5 min), NIE JE doslovný požiadavek na
	// hodnotu v dôkaze — tolerancia/odhad nie je tvrdenie o presnom čísle
	// (reálny prípad d31146e0 „±5 min"). Maskuje sa IBA claim (claimSide);
	// univerzum báz ostáva nedotknuté (MUST NOT B1).
	temporalModifierRes = []*regexp.Regexp{
		// ±N a N±M (tolerancia; medzery tolerované: „± 5", „50 ± 5").
		regexp.MustCompile(`±\s*\d+(?:[.,]\d+)?|\d+(?:[.,]\d+)?\s*±\s*\d+(?:[.,]\d+)?`),
		// ~N / ≈N (približne; „~/cesta" bez číslice sa nematchuje).
		regexp.MustCompile(`[~≈]\s*\d+(?:[.,]\d+)?`),
		// approx / approximately / around / about N.
		regexp.MustCompile(`\b(?:approx|approximately|around|about)\s+\d+(?:[.,]\d+)?`),
		// Interval N-M / N–M / N—M / N to M (pomlčka, en/em dash, slovo „to").
		// Pomenovaný (review finding): ten istý tvar deteguje aj zložené ID.
		numericIntervalModifierRe,
	}
)

// numericIntervalPattern — B1 intervalový tvar (N-M / N–M / N—M / N to M).
// Jeden literál pre modifikátorovú masku aj detekciu zloženého ID (S1192).
const numericIntervalPattern = `\d+(?:[.,]\d+)?\s*(?:[-–—]|\bto\b)\s*\d+(?:[.,]\d+)?`

// numericIntervalModifierRe — skompilovaný numericIntervalPattern (B1 +
// review finding detekcia identifier-shaped tokenu, ktorý masky nesmú rozbiť).
var numericIntervalModifierRe = regexp.MustCompile(numericIntervalPattern)

// numericToken — jeden číselný token claimu/bázy. kind: 't' timestamp,
// 'c' clock, 'n' quantity; text je lowercase literál.
type numericToken struct {
	kind byte
	text string
}

// numericTokens — extrahuj číselné tokeny z textu (pure, deterministické).
// Timestamp/clock sa čítajú pred maskovaním (potrebujú presné hranice),
// quantity až nad zamaskovaným textom (bez UUID/IP/časov/identifikátorov).
// S-5c(b): window-meta frázy sa maskujú ako PRVÉ — ich N/M nie
// sú hodnoty dôkazu (maskovanie zachováva dĺžku, takže poradie ostatných
// spanov ostáva platné).
func numericTokens(s string) []numericToken { return numericTokensMode(s, false) }

// numericClaimTokens — B1 (review finding): claim-side variant extrakcie.
// Jediný rozdiel proti numericTokens: modifikátorové tvary claimu (±N, N±M,
// ~N, ≈N, approx/around/about N, intervaly N-M / N–M / N to M) sa pred
// quantity fázou vymažú — číslo, ktoré je súčasťou modifikátora, NIE JE
// doslovný požiadavek na hodnotu v dôkaze (prípad d31146e0 „±5 min").
// Bázová strana (newNumericUniverse) aj statement grounding používajú
// numericTokens — univerzum sa NEMENÍ (MUST NOT B1: exemption je claim-side).
func numericClaimTokens(s string) []numericToken { return numericTokensMode(s, true) }

// numericTokensMode — spoločné telo extrakcie; claimSide zapína B1 masku
// modifikátorov. Base/statement cesty volajú s false (pôvodné správanie).
// review finding: claimSide navyše maskuje zložené identifikátory ako
// JEDEN token PRED všetkými numerickými maskami (maskCompoundIdentifiers).
func numericTokensMode(s string, claimSide bool) []numericToken {
	// D5 (review finding): JSON príznak orezania sa maskuje PRVÝ — jeho
	// total/shown/omitted_hint čísla sú metadata renderu, nie hodnoty dôkazu
	// (rovnaká trieda výnimky ako window-meta fráza SK tail-keep hlavičky,
	// ktorá sa maskuje hneď za tým; S-5c(b)).
	lower := maskFlagLines(strings.ToLower(s))
	lower = numericWindowMetaRe.ReplaceAllStringFunc(lower, blankSpan)
	// review finding: zložené ID ako jeden token PRED časovými aj B1
	// maskami — inak maska zmaže len číslice VNÚTRI identifikátora a rezíduum
	// („-049") vyrobí quantity, ktorú univerzum bázy neobsahuje.
	if claimSide {
		lower = maskCompoundIdentifiers(lower)
	}
	var out []numericToken
	tsSpans := numericTimestampRe.FindAllStringIndex(lower, -1)
	for _, sp := range tsSpans {
		out = append(out, numericToken{kind: 't', text: lower[sp[0]:sp[1]]})
	}
	for _, sp := range numericClockRe.FindAllStringIndex(lower, -1) {
		if spanInside(sp, tsSpans) {
			continue // časť timestampu — už pokryté ako 't'
		}
		out = append(out, numericToken{kind: 'c', text: lower[sp[0]:sp[1]]})
	}
	// S-5b: poradie maskovania je záväzné — časové masky bežia
	// PRED CIDR/TZ, aby "08:00/09:00" neprišlo o "/09" (orphan ":00") a
	// "+0000" za časom sa maskoval ako offset, nie ako quantity.
	masked := lower
	for _, re := range []*regexp.Regexp{
		numericUUIDRe, numericIPRe,
		numericTimestampRe, numericClockRe, numericTimeRangeRe,
	} {
		masked = re.ReplaceAllStringFunc(masked, blankSpan)
	}
	// B1 (review finding): claim-side maska modifikátorov beží AŽ po
	// časových maskách (inak by „09:00–09:22" prišlo o číslice a vznikli by
	// orphan fragmenty) a PRED quantity extrakciou — čísla modifikátorového
	// tvaru sa tým nikdy nestanú required tokenmi claimu.
	if claimSide {
		masked = maskTemporalModifiers(masked)
	}
	masked = maskCIDR(masked)
	masked = maskTZOffsets(masked)
	masked = maskHexRuns(masked)
	masked = numericHostTokenRe.ReplaceAllStringFunc(masked, blankIdentifierToken)
	for _, sp := range numericQuantityRe.FindAllStringIndex(masked, -1) {
		if sp[1] < len(masked) && masked[sp[1]] == '+' {
			continue // kardinalitný sumár "10+"
		}
		out = append(out, numericToken{kind: 'n', text: masked[sp[0]:sp[1]]})
	}
	return out
}

// spanInside — true, ak je span [a,b) vnútri niektorého z outer spanov.
func spanInside(span []int, outer [][]int) bool {
	for _, o := range outer {
		if span[0] >= o[0] && span[1] <= o[1] {
			return true
		}
	}
	return false
}

// blankSpan — nahraď span rovnakým počtom medzier (zachová indexy).
func blankSpan(m string) string { return strings.Repeat(" ", len(m)) }

// numericFlagLinePrefix — D5 (review finding): začiatok JSON príznaku
// orezania renderu. Literál sa NEKOPÍRUJE — zdieľa ho emitent
// (textutil.TruncationFlagLine) aj táto detekcia (rovnaký princíp jedného
// zdroja pravdy emitent↔detekcia ako TailKeepMarkerPrefix, D4).
const numericFlagLinePrefix = textutil.TruncationFlagLinePrefix

// maskFlagLines — D5 (review finding): vyprázdni JSON príznak orezania.
// Jeho čísla (total, shown, K v omitted_hint) sú metadata renderu, nie hodnoty
// dôkazu — nesmú sa stať required numeric tokenmi claimu, presne ako
// window-meta fráza SK tail-keep hlavičky (S-5c(b)). Príznak sa
// rozpoznáva ako PRVÝ token riadku (prefix po odsadení) — môže byť prvý riadok
// (head-keep alebo kompletný render) aj druhý (za bajtovo zmrazenou review finding
// hlavičkou). Maže sa LEN samotný JSON objekt (po jeho uzatváraciu zátvorku),
// NIE celý riadok — prozaický text ani čísla za príznakom na tom istom riadku
// ostávajú hodnotami dôkazu. Dĺžka textu sa zachováva (rovnaká konvencia ako
// blankSpan/blankIdentifierToken), takže indexy ostatných spanov ostávajú
// platné a časová/ID extrakcia okolo príznaku sa nemení. Výnimka je IBA input
// hygiene extrakcie — gate ani verdikt sa nemenia (FCT-2026-1026-007).
func maskFlagLines(s string) string {
	if !strings.Contains(s, numericFlagLinePrefix) {
		return s
	}
	out := []byte(s)
	masked := false
	for lineStart := 0; lineStart <= len(s); {
		lineEnd, next := flagLineBounds(s, lineStart)
		if from, to, ok := flagLineSpan(s, lineStart, lineEnd); ok {
			blankRange(out, from, to)
			masked = true
		}
		lineStart = next
	}
	if !masked {
		return s
	}
	return string(out)
}

// flagLineBounds — hranice riadku začínajúceho na `lineStart`, ako ich
// počítala pôvodná slučka: `lineEnd` = index '\n' alebo koniec textu, `next` =
// začiatok ďalšieho riadku (bez '\n' > len(s), čo slučku ukončí).
func flagLineBounds(s string, lineStart int) (lineEnd, next int) {
	lineEnd = strings.IndexByte(s[lineStart:], '\n')
	if lineEnd < 0 {
		return len(s), len(s) + 1
	}
	lineEnd += lineStart
	return lineEnd, lineEnd + 1
}

// flagLineSpan — span JSON objektu príznaku v riadku [lineStart,lineEnd):
// preskočí odsadenie (medzery/taby), overí prefix na prvom tokene riadku a
// vráti span objektu (od '{' po uzatváraciu zátvorku vrátane) LEN ak celý
// objekt leží v tom istom riadku. Inak ok=false (riadok bez masky).
func flagLineSpan(s string, lineStart, lineEnd int) (from, to int, ok bool) {
	p := lineStart
	for p < lineEnd && (s[p] == ' ' || s[p] == '\t') {
		p++
	}
	if !strings.HasPrefix(s[p:], numericFlagLinePrefix) {
		return 0, 0, false
	}
	end := flagObjectEnd(s, p)
	if end <= p || end > lineEnd {
		return 0, 0, false
	}
	return p, end, true
}

// blankRange — vyprázdni bajty [from,to) medzerami (rovnaká dĺžka, indexy
// ostatných spanov ostávajú platné).
func blankRange(out []byte, from, to int) {
	for i := from; i < to; i++ {
		out[i] = ' '
	}
}

// flagObjectEnd — index za uzatváracou zátvorkou JSON objektu začínajúceho na
// `start` (očakáva sa '{'), alebo -1. Zátvorky v reťazcoch (vrátane escapov)
// sa nepočítajú — príznak môže mať hint s ľubovoľným textom.
func flagObjectEnd(s string, start int) int {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// maskCompoundIdentifiers — review finding: zložené alfanumerické ID
// (PC-YYYYMMDD-<ref>-<suffix>, SBVR-…, ANOM-…, sha-…) je JEDEN token a musí
// sa vyprázdniť PRED numerickými maskami (timestamp aj B1 interval): inak
// `\d+-\d+` alebo `\d{4}-\d{2}-\d{2}` matchnú VNÚTRI identifikátora, maska
// zmaže len číslice a rezíduum („-049") sa stane quantity claimu, ktorá
// v univerze bázy neexistuje → FP number_mismatch (a otrávený repair —
// model premapuje na dôkaz bez čísla).
//
// Maskuje sa iba identifier-shaped token (písmeno pred prvou číslicou —
// rovnaké pravidlo ako host-token maska blankIdentifierToken), ktorý obsahuje
// intervalový alebo dátumový tvar; ostatné identifikátory ostávajú neskoršej
// host-token maske, takže poradie CIDR/TZ/hex je pre ne nezmenené. Claim-side
// only: univerzum báz sa NEMENÍ (rovnaká zmluva ako B1).
func maskCompoundIdentifiers(s string) string {
	out := []byte(s)
	for _, sp := range numericHostTokenRe.FindAllStringIndex(s, -1) {
		tok := s[sp[0]:sp[1]]
		if blankIdentifierToken(tok) == tok {
			continue // nie je identifier-shaped — číslo pred písmenom
		}
		if !numericIntervalModifierRe.MatchString(tok) && !numericTimestampRe.MatchString(tok) {
			continue // ID bez tvaru, ktorý by mohla maska rozbiť
		}
		blankRange(out, sp[0], sp[1])
	}
	return string(out)
}

// maskTemporalModifiers — B1 (review finding): vymaž ČÍSLICE, ktoré sú
// súčasťou modifikátorového tvaru claimu (temporalModifierRes). Mažú sa len
// číslice, nie celý tvar — slová a symboly (±, ~, ≈, pomlčka, „to") ostávajú,
// takže maska nemôže zmeniť tokenizáciu okolia (a nesie sa len do quantity
// extrakcie; timestamp/clock sa čítajú pred maskovaním). Výnimka je
// identifier-shaped token: ten už pred touto maskou vyprázdnil
// maskCompoundIdentifiers (review finding), takže `\d+-\d+` nemá vnútri
// zloženého ID čo maskovať. Dĺžka textu sa zachováva (rovnaká konvencia ako
// blankSpan), deterministické.
func maskTemporalModifiers(s string) string {
	out := []byte(s)
	for _, re := range temporalModifierRes {
		for _, sp := range re.FindAllStringIndex(s, -1) {
			for i := sp[0]; i < sp[1]; i++ {
				if s[i] >= '0' && s[i] <= '9' {
					out[i] = ' '
				}
			}
		}
	}
	return string(out)
}

// maskCIDR — S-5b: maskuj "/N" iba ak '/' nie je priľahlý k
// číslici. V "08:00/09:00" a "23:58/23:59" je slash zlomok ČASU (časové
// masky ho už spracovali), nie CIDR prefix; IP adresa je zamaskovaná pred
// touto funkciou, takže "/24" za IP (aj holé "/24") zostáva maskovateľné.
func maskCIDR(s string) string {
	out := []byte(s)
	for _, sp := range numericCIDRRe.FindAllStringIndex(s, -1) {
		if sp[0] > 0 && s[sp[0]-1] >= '0' && s[sp[0]-1] <= '9' {
			continue
		}
		for i := sp[0]; i < sp[1]; i++ {
			out[i] = ' '
		}
	}
	return string(out)
}

// maskTZOffsets — S-5b: maskuj samostatné TZ offsety (+0000
// +02:00), ktoré prežili timestamp masku ("16:11:56 +0000" → clock maska
// vyprázdni čas, offset ostane). Offset priľahlý k číslici sa NEmaskuje
// (chráni číselné rozsahy "2026-2027", ktorý je jeden maximal run).
func maskTZOffsets(s string) string {
	out := []byte(s)
	for _, sp := range numericTZOffsetRe.FindAllStringIndex(s, -1) {
		if sp[0] > 0 && s[sp[0]-1] >= '0' && s[sp[0]-1] <= '9' {
			continue
		}
		for i := sp[0]; i < sp[1]; i++ {
			out[i] = ' '
		}
	}
	return string(out)
}

// maskHexRuns — maskuj hex runy >= 12 znakov (trace/span id), ale NIE
// desatinné zlomky: "0.0011904761904761904" obsahuje 19-ciferný run za bodkou,
// ktorý by holý \b[0-9a-f]{12,}\b zmazal ako hex (rate by sa zmenil na "0").
// Preto sa run začína iba na hranici, ktorá nie je číslica ani bodka.
func maskHexRuns(s string) string {
	out := []byte(s)
	for _, sp := range numericHexRe.FindAllStringIndex(s, -1) {
		if sp[0] > 0 {
			prev := s[sp[0]-1]
			if (prev >= '0' && prev <= '9') || prev == '.' {
				continue // súčasť desatinného čísla, nie samostatný hex run
			}
		}
		for i := sp[0]; i < sp[1]; i++ {
			out[i] = ' '
		}
	}
	return string(out)
}

// blankIdentifierToken — maskuj identifikátor, v ktorom písmeno predchádza
// prvej číslici (mistral-small-3.2-24b, payments-4d2a, checkout-svc-postgres-1).
// Token začínajúci číslicou (4-day-old, 203.0.113.47 — už maskované) ostáva.
func blankIdentifierToken(tok string) string {
	digit := -1
	for i := 0; i < len(tok); i++ {
		if tok[i] >= '0' && tok[i] <= '9' {
			digit = i
			break
		}
	}
	if digit < 0 {
		return tok
	}
	for i := 0; i < digit; i++ {
		c := tok[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return strings.Repeat(" ", len(tok))
		}
	}
	return tok
}

// splitTimeFraction — rozdeľ head (dátum/čas po sekundy) a zlomkovú časť;
// odstráni timezone suffix (z / +hh:mm) z konca. Pre timestamp aj clock.
func splitTimeFraction(s string) (head, frac string) {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		head, frac = s[:i], s[i+1:]
	} else {
		head = s
	}
	if i := strings.IndexAny(frac, "z+"); i >= 0 {
		frac = frac[:i]
	}
	if frac == "" {
		if i := strings.IndexAny(head, "z+"); i >= 0 {
			head = head[:i]
		}
	}
	return head, frac
}

// timeTokenMatches — claim token (môže mať menej presnosti) vs bázový token.
// S-5a: porovnanie je SEMANTICKÉ na instantoch
//   - rovnaký head: zlomky musia byť prefixom bázy (claim .950 ⊂ base
//     .950820166), nikdy iné zlomky (.353 vs .072 = FAIL, H4);
//   - iný head: ISO8601/klog instant s toleranciou ±2 s (ingest a klog pole
//     toho istého riadku majú milisekundový rozdiel). Tolerancia je
//     INSTANT-SCOPED — platí len pri redukovanej presnosti claimu (bez
//     zlomkov) alebo keď je zlomok claimu prefixom bázy; NIKDY všeobecná
//     stringová tolerancia (spec MUST NOT).
//
// Date-only claim (YYYY-MM-DD) matchuje prefix bázy (pôvodné pravidlo).
func timeTokenMatches(claim, base string) bool {
	claimHead, claimFrac := splitTimeFraction(claim)
	baseHead, baseFrac := splitTimeFraction(base)
	if claimHead == baseHead {
		return claimFrac == "" || strings.HasPrefix(baseFrac, claimFrac)
	}
	if len(claimHead) == 10 && strings.HasPrefix(baseHead, claimHead) {
		return true
	}
	if claimFrac != "" && !strings.HasPrefix(baseFrac, claimFrac) {
		return false
	}
	if c, ok := parseInstant(claim); ok {
		if b, ok := parseInstant(base); ok {
			return absDuration(c.Sub(b)) <= numericInstantTolerance
		}
	}
	if c, ok := parseClock(claim); ok {
		if b, ok := parseClock(base); ok {
			return absDuration(c.Sub(b)) <= numericInstantTolerance
		}
	}
	return false
}

// numericInstantTolerance — S-5a: ±2 s pre porovnanie instantov.
// Tolerancia je instant-scoped (nikdy všeobecná stringová/substring tolerancia
// — spec S-5a MUST NOT).
const numericInstantTolerance = 2 * time.Second

// numericInstantLayouts — ISO8601 tvary: T aj medzera, s/bez zlomkov, s/bez
// timezone (chýbajúca TZ = UTC — konzistentné s pôvodným porovnaním a klog
// clockom, ktorý TZ nemá).
var numericInstantLayouts = []string{
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05.999999999Z0700",
	"2006-01-02T15:04:05Z0700",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

// parseInstant — parsuj ISO8601 timestamp na instant (UTC). Vracia false pre
// date-only a holé clock tokeny (nemajú dátum).
func parseInstant(s string) (time.Time, bool) {
	if len(s) < 19 {
		return time.Time{}, false
	}
	u := strings.ToUpper(s) // token text je lowercase (t/z separátory)
	for _, layout := range numericInstantLayouts {
		if t, err := time.Parse(layout, u); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// parseClock — parsuj holý čas HH:MM:SS[.frac] (porovnáva sa rozdiel časov
// dňa; dátum nemá).
func parseClock(s string) (time.Time, bool) {
	t, err := time.Parse("15:04:05.999999999", s)
	return t, err == nil
}

// absDuration — absolútna hodnota trvania.
func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// instantEntry — instant prítomný v raw riadku + jeho text (fraction-prefix
// kompatibilita sa overuje na texte).
type instantEntry struct {
	at   time.Time
	text string
}

// rawInstants — S-5a: všetky časové okamihy raw textu, riadok po
// riadku:
//   - ISO8601 timestampy (ingest pole),
//   - holé clock polia (klog "E1019 17:19:30.820767") skombinované s PRVÝM
//     ISO dátumom toho istého riadku (klog clock + row date = jeden instant).
//
// Riadok "2026-10-19T17:19:31.760304948Z | E1019 17:19:30.820767" preto
// registruje OBA kandidátske okamihy (bec62db8 evidence 01a1552e-ef0f).
func rawInstants(text string) []instantEntry {
	var out []instantEntry
	for _, line := range strings.Split(text, "\n") {
		out = appendLineInstants(out, strings.ToLower(line))
	}
	return out
}

// appendLineInstants — S-5a: okamihy jedného riadku — ISO polia
// a klog clocky skombinované s PRVÝM ISO dátumom riadku. Poradie appendov je
// záväzné: najprv ISO okamihy, potom clock + dátum kombinácie.
func appendLineInstants(out []instantEntry, l string) []instantEntry {
	tsSpans := numericTimestampRe.FindAllStringIndex(l, -1)
	out = appendISOInstants(out, l, tsSpans)
	dates := numericDateRe.FindAllString(l, -1)
	if len(dates) == 0 {
		return out
	}
	for _, sp := range numericClockRe.FindAllStringIndex(l, -1) {
		if spanInside(sp, tsSpans) {
			continue // časť timestampu — už pokryté ako ISO instant
		}
		if at, ok := instantWithDate(l[sp[0]:sp[1]], dates[0]); ok {
			out = append(out, instantEntry{at: at, text: dates[0] + "t" + l[sp[0]:sp[1]]})
		}
	}
	return out
}

// appendISOInstants — S-5a: parsovateľné ISO timestampy riadku
// v poradí výskytu; clocky vnútri timestampov sa tu nezdvojujú.
func appendISOInstants(out []instantEntry, l string, tsSpans [][]int) []instantEntry {
	for _, sp := range tsSpans {
		if at, ok := parseInstant(l[sp[0]:sp[1]]); ok {
			out = append(out, instantEntry{at: at, text: l[sp[0]:sp[1]]})
		}
	}
	return out
}

// instantWithDate — skombinuj holý čas s dátumom riadku na instant (UTC).
func instantWithDate(clock, date string) (time.Time, bool) {
	ct, err := time.Parse("15:04:05.999999999", clock)
	if err != nil {
		return time.Time{}, false
	}
	d, err := time.Parse("2006-01-02", date)
	if err != nil {
		return time.Time{}, false
	}
	return time.Date(d.Year(), d.Month(), d.Day(), ct.Hour(), ct.Minute(), ct.Second(), ct.Nanosecond(), time.UTC), true
}

// instantListMatches — claim timestamp vs okamihy raw riadkov (klog clock +
// dátum riadku). Fraction-prefix pravidlo platí aj tu: claim bez zlomkov
// (redukovaná presnosť) alebo zlomok claimu je prefixom bázy; .353 vs .072 =
// FAIL (H4).
func instantListMatches(claim string, entries []instantEntry) bool {
	claimInstant, ok := parseInstant(claim)
	if !ok {
		return false
	}
	_, claimFrac := splitTimeFraction(claim)
	for _, e := range entries {
		_, baseFrac := splitTimeFraction(e.text)
		if claimFrac != "" && !strings.HasPrefix(baseFrac, claimFrac) {
			continue
		}
		if absDuration(claimInstant.Sub(e.at)) <= numericInstantTolerance {
			return true
		}
	}
	return false
}

// numericUniverse — číselné univerzum použiteľných báz: Raw ∪ SourceQuery
// (query je súčasť identity dôkazu — precedent entitnej bázy, F-311/requirement
// Zabbix trigger id 48250 žije v query, GS-128). Timestamp bázy prispieva aj
// svojou clock časťou (claim môže citovať len čas z plného timestampu).
type numericUniverse struct {
	timestamps map[string]bool
	clocks     map[string]bool
	numbers    map[string]bool
	// instants — S-5a: VŠETKY okamihy raw riadkov (ISO pole aj
	// klog clock + dátum riadku); claim timestamp sa porovnáva s nimi (±2 s).
	instants []instantEntry
}

// newNumericUniverse — postav univerzum z použiteľných citovaných báz.
func newNumericUniverse(bases []cited) numericUniverse {
	u := numericUniverse{
		timestamps: make(map[string]bool), clocks: make(map[string]bool), numbers: make(map[string]bool),
	}
	for _, c := range bases {
		text := string(c.raw) + "\n" + c.query
		for _, tok := range numericTokens(text) {
			switch tok.kind {
			case 't':
				u.timestamps[tok.text] = true
				if len(tok.text) > 11 {
					u.clocks[tok.text[11:]] = true // "YYYY-MM-DDT" = 11 znakov
				}
			case 'c':
				u.clocks[tok.text] = true
			default:
				u.numbers[tok.text] = true
			}
		}
		u.instants = append(u.instants, rawInstants(text)...)
	}
	return u
}

// contains — je token prítomný v univerze? Timestamp/clock s fraction-prefix
// pravidlom, quantity exactne (žiadne čiastočné zhody typu 4 ⊂ 42).
func (u numericUniverse) contains(tok numericToken) bool {
	switch tok.kind {
	case 't':
		for base := range u.timestamps {
			if timeTokenMatches(tok.text, base) {
				return true
			}
		}
		return instantListMatches(tok.text, u.instants)
	case 'c':
		for base := range u.clocks {
			if timeTokenMatches(tok.text, base) {
				return true
			}
		}
		return false
	default:
		return u.numbers[tok.text]
	}
}

// missingNumericTokens — číselné tokeny claimu, ktoré nie sú v univerze báz
// (poradie výskytu, deterministické). Prázdny výsledok = číslo je podporené.
//
// B1 (review finding): claim sa extrahuje cez numericClaimTokens — čísla
// modifikátorových tvarov (±N, N±M, ~N, ≈N, approx/around/about N, intervaly
// N-M / N–M / N to M) sú vyňaté z požiadavky, lebo vyjadrujú toleranciu/odhad,
// nie presnú hodnotu dôkazu. Non-modifikátorové čísla claimu sa vyžadujú
// doslovne ako doteraz a univerzum báz (newNumericUniverse) sa NEMENÍ.
func missingNumericTokens(claimText string, bases []cited) []string {
	u := newNumericUniverse(bases)
	var missing []string
	for _, tok := range numericClaimTokens(claimText) {
		if !u.contains(tok) {
			missing = append(missing, tok.text)
		}
	}
	return missing
}

// tokenWindowRatio — best-excerpt ratio: claim tokeny oproti NAJLEPŠÍMU
// SÚVISLÉMU oknu v b (geometria agent-view, CR-10(c), F-403).
//
// Dôvod (RC-C bug): claim (~30 tokenov) porovnávaný celo-reťazcovým
// tokenRatio s celým raw_result (~5K tokenov) má ratio 1 − d/max(|a|,|b|)
// matematicky ≤ ~0.02 AJ pre verbatim citát (menšina tokenov sa mení,
// maxima |b| je konštantne obrovská) → systematické falošné FAILy
// excerpt_mismatch pri prahu 0.85.
//
// Semantika:
//   - la==0 || lb==0 → rovnaká hrančná semantika ako tokenRatio (obe
//     prázdne → 1.0, jedna prázdna → 0.0).
//   - lb <= la → degeneruje na tokenRatio(a, b) (bytovo kompatibilné s
//     krátkymi fixture testmi — stará geometria na krátkych vstupoch).
//   - lb > la → semi-globálna Levenshteinova vzdialenosť (voľný prefix aj
//     suffix v b): d* = min. počet editov na zmatchedovanie celého a voči
//     ľubovoľnému súvislému oknu v b; ratio = 1 − d*/la. Inak povedané:
//     claim sa porovnáva s KEDÝMKOVEK súvislým výrezom view, nie s view
//     celý. Poznámka: d* ≤ la vždy (okno môže byť prázdne → len delécie),
//     teda ratio ∈ <0,1> — oplotenie je len defenzívna poistka.
//
// Zložitosť O(la·lb) čas, dva riadky DP buffer (rovnako ako levenshtein).
func tokenWindowRatio(a, b []string) float64 {
	la, lb := len(a), len(b)
	if la == 0 || lb == 0 {
		if la == 0 && lb == 0 {
			return 1.0
		}
		return 0.0 // jedna strana prázdna → žiadna podobnosť (parity tokenRatio)
	}
	if lb <= la {
		return tokenRatio(a, b)
	}
	d := windowMinEdits(a, b)
	r := 1.0 - float64(d)/float64(la)
	if r < 0 {
		return 0
	}
	if r > 1 {
		return 1
	}
	return r
}

// windowMinEdits — semi-globálna edit vzdialenosť: minimum editov na
// zmatchedovanie CELÉHO `a` voči SÚVISLÉMU oknu v `b` (voľný prefix aj suffix
// v b — klasický semi-global alignment). D[0][j] = 0 ∀j (voľný začiatok
// v b), D[i][0] = i (delécie z a), štandardná rekurencia vnútri;
// d* = min_j D[la][j] (voľný koniec v b). Volané len pre la,lb > 0, lb > la.
func windowMinEdits(a, b []string) int {
	la, lb := len(a), len(b)
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	// Riadok 0: voľný prefix v b → všetky nuly (nie 0..lb ako pri globálnej
	// Levenshtein — tu posun začiatku okna nič nestojí).
	for j := range prev {
		prev[j] = 0
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev // prehoď buffere (cur sa prepíše v ďalšej iterácii)
	}
	best := prev[0]
	for _, v := range prev[1:] {
		if v < best {
			best = v
		}
	}
	return best
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
