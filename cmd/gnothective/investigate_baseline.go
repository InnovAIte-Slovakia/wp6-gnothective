package main

// Baseline/compare ORCHESTRÁCIA pre loki_query/prom_query (review finding
// STAGE-3b). Pure štatistika je v internal/core/ingest/obsbaseline.go; tento
// súbor drží I/O časť a KOMPOZÍCIU odpovede:
//
//  1. `baseline` argument sa parsuje PRED druhým ťahom (honest arg error).
//  2. Druhý query_range ide na [from-d, to-d] (LogQL offset neexistuje, preto
//     absolútne časy počíta nástroj; prom filter cesta použije rovnaký regexp).
//  3. Zlyhanie baseline ťahu NESMIE zlyhať nástroj — degradácia je viditeľná
//     v odpovedi (`baseline: unavailable (<trieda>)` vpredu pri pozitívnom
//     výsledku, `hint: baseline unavailable (<trieda>)` v tail pri absencii).
//  4. Meraný baseline → hlavičkový riadok `baseline:` PRED zvyškom odpovede
//     (HEAD-N render truncation ho zachová; prvý riadok nie je absence tvar →
//     payload je POSITIVE a môže sa stať COUNTER rolou).
//  5. Kontrolné okno bez vzoriek + kanonická absencia → absencia OSTATNE
//     kanonická, meraný hint ide do TAIL (`hint:` je povolený absence tail);
//     absencia sa nikdy nepredstiera na pozitivum.
//  6. DEFAULT-ON (STAGE C, Zadanie 3): prázdny alebo jednobodový
//     výsledok bez `baseline` argumentu spustí rovnaké merané porovnanie
//     s default oknom 6h — porovnanie je povinné, nie opt-in. Žiadny config
//     ani env prepínač; explicitný `baseline` argument má absolútnu prednosť
//     a správa sa bajtovo rovnako ako pred #274.
//
// Bez `baseline` argumentu a s ≥2 bodmi sa vracia `composed` VERBATIM (bajtová
// parita s predchádzajúcim správaním, žiadny druhý ťah) — meranie nemá zmysel
// pre viacbodový výsledok, ktorý sám nesie meranú informáciu.

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// obsBaselineDefaultWindow — okno automatického porovnania (STAGE C).
// Rovnakých 6h, ktoré núkal nudge `hint: compare:` — model nemusí nič posielať.
const obsBaselineDefaultWindow = 6 * time.Hour

// obsBaselineAutoEligible — jediný zdroj pravdy pre default-on porovnanie:
// prázdny alebo JEDNOBODOVÝ raw výsledok (presne tvary, ktoré pokrýval nudge).
// Volajú ho oba adaptérové funnels (potlačenie nudge) aj obsBaselineApply
// (rozhodnutie o druhom ťahu), takže sa nemôžu rozísť.
func obsBaselineAutoEligible(raw string) bool {
	return obsDataPoints(raw) <= 1
}

// obsBaselineRequest — vstupy baseline kompozície (jeden struct, žiadne
// pozičné parametre; hodnoty sú 1:1 pôvodné argumenty handlera).
type obsBaselineRequest struct {
	client   obsQuerier
	tool     string
	query    string
	from     time.Time
	to       time.Time
	args     map[string]any
	filterRe *regexp.Regexp
}

// obsBaselineApply — jediná vstupná brána baseline kompozície. Bez baseline
// argumentu a s ≥2 bodmi vracia (composed, nil) bez druhého ťahu; prázdny alebo
// jednobodový výsledok dostane default-on meranie s oknom
// obsBaselineDefaultWindow (STAGE C) — tá istá machinery ako
// explicitný opt-in. Chyba parsovania argumentu je honest tool error (nemenuje
// sa na degradáciu — zlý vstup nie je nedostupný zdroj).
func (r *mcpToolsRunner) obsBaselineApply(ctx context.Context, req obsBaselineRequest, rawCur, composed string) (string, error) {
	d, present, perr := ingest.ParseObsBaseline(req.args)
	if perr != nil {
		return "", perr
	}
	if !present {
		// STAGE C (Zadanie 3): merané porovnanie je DEFAULT-ON pre
		// prázdny/jednobodový výsledok. Žiadny env/config prepínač — porovnanie
		// sa nedá vypnúť, len explicitný `baseline` argument mení okno.
		if !obsBaselineAutoEligible(rawCur) {
			return composed, nil
		}
		d = obsBaselineDefaultWindow
	}
	bFrom, bTo := ingest.ObsBaselineWindow(req.from, req.to, d)
	baseText, berr := obsBaselineQuery(ctx, req, bFrom, bTo)
	if berr != nil {
		return obsBaselineDegraded(composed, berr), nil
	}
	stat := ingest.CompareObsBaseline(req.tool, rawCur, baseText, req.query)
	stat.From, stat.To = bFrom, bTo
	if stat.BaseSamples == 0 {
		return obsBaselineHintTail(composed, "hint: baseline no samples "+stat.Window()), nil
	}
	return obsBaselineHead(composed, stat.Line()), nil
}

// obsBaselineQuery — druhý query_range ťah. Prom filter cesta musí zachovať
// filter (inak by sa porovnávali rôzne populácie sérií).
func obsBaselineQuery(ctx context.Context, req obsBaselineRequest, from, to time.Time) (string, error) {
	if req.filterRe == nil {
		return req.client.QueryRange(ctx, req.query, from, to, 0)
	}
	fq, ok := req.client.(promSeriesFilterQuerier)
	if !ok {
		return "", errors.New("prom_query: klient nepodporuje filter (interná chyba)")
	}
	res, ferr := fq.QueryRangeFilter(ctx, req.query, from, to, 0, req.filterRe)
	return res.Text, ferr
}

// obsBaselineErrClass — krátka trieda chyby do degradačnej hlášky (bez leak-u
// celej chybovej správy do odpovede).
func obsBaselineErrClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case strings.Contains(err.Error(), "status"):
		return "status"
	case strings.Contains(err.Error(), "decode"):
		return "decode"
	default:
		return "error"
	}
}

// obsBaselineDegraded — baseline ťah zlyhal: nástroj pokračuje s pôvodným
// výsledkom + jednou viditeľnou poznámkou. Absencia ostáva kanonická (hint
// tail), pozitívny payload dostane hlavičku (prežije truncation).
func obsBaselineDegraded(composed string, err error) string {
	class := obsBaselineErrClass(err)
	if text, ok := obsBaselineEnvelopeText(composed); ok {
		return citableEmptyEnvelope(text + "\n" + "hint: baseline unavailable (" + class + ")")
	}
	return "baseline: unavailable (" + class + ")\n" + composed
}

// obsBaselineHintTail — tail `hint:` riadok; v citovateľnej prázdnej obálke sa
// vkladá do TEXT poľa (obálka ostáva kanonická absencia + povolený tail).
func obsBaselineHintTail(composed, hint string) string {
	if text, ok := obsBaselineEnvelopeText(composed); ok {
		return citableEmptyEnvelope(text + "\n" + hint)
	}
	return composed + "\n" + hint
}

// obsBaselineHead — meraný baseline riadok VPREDU. Pri absenčnej obálke sa
// používa jej VNÚTORNÝ text bez `empty` flagu: meraná hodnota v kontrolnom
// okne je pozitívny dôkaz (absencia sa už netvrdí).
func obsBaselineHead(composed, head string) string {
	if text, ok := obsBaselineEnvelopeText(composed); ok {
		return head + "\n" + text
	}
	return head + "\n" + composed
}

// obsBaselineEnvelopeText — rozbalí citovateľnú prázdnu obálku
// {"text":…,"empty":true} na text; iné tvary → ok=false.
func obsBaselineEnvelopeText(composed string) (string, bool) {
	var env citableEmptyPayload
	if err := json.Unmarshal([]byte(composed), &env); err != nil {
		return "", false
	}
	if !env.Empty || env.Text == "" {
		return "", false
	}
	return env.Text, true
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
