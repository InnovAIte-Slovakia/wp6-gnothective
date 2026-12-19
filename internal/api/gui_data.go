// gui_data.go — requirement read-view dáta + Server-metódy (S1 zo 4).
//
// D1 (U1): GUI handlere presunuté z viewRenderer na Server, aby mali prístup
// k čítacím seamom (s.problems/s.stats/s.investigations/s.anomalies). Handler
// dáta zo seamov zloží do payload structu a odovzdá ho viewRenderer.render
// (dátovo-agnostický: render signature nezmenená, gui_views.go). viewRenderer
// zostáva bez poznania store (§4.5) — táto vrstva je Server-metóda.
//
// Úprimná absencia (D3): chýbajúci (nil) seam ⇒ príslušné payload pole ostane
// nil/prázdne a pohľad sa vykreslí s „—" (HTTP 200, NIKDY nie 500 za chýbajúce
// dáta). Namontovaný seam, ktorý VRÁTI chybu, je degradovaný rovnako (sekcia
// „—") — dashboard a detail sú prehľadové čítania, nie transakcie.
//
// Žiadna business logika v šablóne: Server derivuje dáta (P-band validácia,
// okno štatistík, triedenie, kurzor), šablóna ich len zobrazuje podmienenými
// {{ if }} (D4, žiadne hx-*). Čas formátovaný server-side (guiTime), žiadny JS.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---- payload structy (pohľad-špecifické dáta, guiViewData.Payload) ----------

// guiDashboardData — payload pre GET / (D3 mapping: denné stats + aktívne
// P1/P2 bandy + bežiace investigácie). Všetky polia môžu byť nil — každý
// seam je volaný s nil-strážou a pri chýbajúcom/chybujúcom seame ostane jeho
// sekcia prázdna (úprimná absencia, gui_views render ju zobrazí ako „—").
type guiDashboardData struct {
	Stats          *statsResponse     // nil → sekcia štatistík „—"
	ActiveP1       []ProblemRow       // nil → „žiadne aktívne P1"
	ActiveP2       []ProblemRow       // nil → „žiadne aktívne P2"
	RunningInvests []InvestigationRow // nil → „žiadna bežiaca investigácia"
	// Investigating — investigating-only rez (#172, CR-13/B): plní ho
	// guiRunningInvestigations v TOM ISTOM loope (0 nových query, M2); KPI karta
	// „Running investigations" berie z neho pravdivý počet state=investigating,
	// kým zoznamová sekcia ďalej zobrazuje všetky neterminálne stavy. Fetch je
	// cap-ovaný guiDashboardListLimit ⇒ len ≥ Limit znamená „10+" (cap-aware).
	Investigating []InvestigationRow
	// RecentlyFinished — dokončené investigácie (D7, §5.1): terminálne
	// stavy (reported/failed/canceled) za oknom guiRecentlyFinishedSinceDays,
	// triedené FinishedAt DESC, cap guiRecentlyFinishedLimit. Prázdne ⇒ sekcia
	// sa nevykreslí (šablóna guarded {{ if .Payload.RecentlyFinished }), nil-safe
	// (pitfall note). 0 nových query (M2): ten istý ListInvestigations seam
	// čo bežiace investigácie, len s State-filtrom na terminálny stav.
	RecentlyFinished []InvestigationRow
	// KPI — KPI strip (D5, §5.1): 5 klikateľných kariet (P1 active / P2
	// active / Queue depth / Running investigations / Outbox) zostavených serverom z už
	// prítomných payload polí + health seamu (0 nových query, M2). Prázdne ⇒
	// strip sa nevykreslí (šablóna guarded {{ if .Payload.KPI }}); handler ho
	// plní vždy (guiDashboardKPI), nil-safe hodnoty (pitfall note).
	KPI []guiKPICard
	// Bands — pravdivé P-band počty (D1/D3): COUNT(*) nad tou istou
	// klasifikáciou ako zoznam + D2 24h okná P1. Jeden dotaz pre všetky bandy
	// (guiDashboardBands). Cap guiDashboardListLimit sa do počtu NEsmie
	// premietnuť (nález A) — patrí len zoznamom ActiveP1/ActiveP2. Nil seam /
	// chyba čítania ⇒ nil a KPI P-band karty ukážu „—" (úprimná absencia, D3).
	Bands *BandCounts
	// VerdictRows — najnovšie verdikty (10) pre verdict-first zoznam prehľadu
	// (UI-16): chip · veta · band · čas; riadok je klikateľný a
	// Enter na ňom vedie na /investigations/{ID} TOHO riadku. Odvodené z
	// RecentlyFinished (0 nových query).
	VerdictRows []guiVerdictRow
	// Statusband — statusband + KPI riadok 5 (UI-16): stav systému
	// review pending + najbližšia expirácia, nové/24 h, AI krok, top služba
	// s deltou, degradované deps, čerstvosť dát. Vždy vyplnený (pri chýbajúcich
	// seamoch nesie NEZNÁMY / „—", nikdy falošnú nulu — D3).
	Statusband guiStatusbandData
	// Funnel — funnel dneška (UI-17): orbit → klastry → problémy →
	// dokončené → verdikty, každá stage COUNT v JEDNOM okne DNES z JEDNÉHO
	// snapshotu (ten istý DashboardSignals ako statusband — žiadna druhá
	// transakcia). Seam chýba/zlyhal ⇒ Known=false a stage nesú „—" (D3).
	Funnel guiFunnelData
	// DailyFlow — denný tok 10 dní (bod 4): nové/dokončené stĺpce
	// s hodnotou v title. Zdroj = už prítomné Stats.Days (0 nových query, M2);
	// chýbajúci deň alebo zdroj ⇒ „—" + tooltip, nikdy vymyslená nula (D3).
	DailyFlow []guiFlowDay
	// Wall — wall-display režim (UI-19): GET /?wall=1 renderuje
	// wall.html nad TÝM ISTÝM dátovým modelom (rovnaká assembly, rovnaké seamy,
	// 0 nových query — M2). Jediný rozdiel je šablóna + to, že blok
	// "dashboardKPI" v wall režime NEnesie vlastný polling (refresh celého
	// #wall-root raz za 15 s, žiadne dve súbežné obnovy). Bez parametra je
	// hodnota false ⇒ dashboard sa nemení.
	Wall bool
}

// guiKPICard — jedna karta KPI stripu (D5). Value = veľké číslo (--fs-2xl,
// tabular-nums), Label = uppercase popis (--fs-xs), Href = cieľ kliku
// (prefiltrovaný view), Alert = červený 3px left-border + červené číslo keď je
// P1 aktívne (§5.1: count>0). Žiadna business logika v šablóne (D4)
// derivuje server (guiDashboardKPI).
type guiKPICard struct {
	Value string // zobrazená hodnota: počet, "10+" (cap dosiahnutý), "—" (nil seam)
	Label string // uppercase label (§5.1)
	Href  string // cieľ kliku karty (prefiltrovaný /problems, výnimočne /review-queue alebo kotva)
	// Tone — farba karty (UI-16: najviac 3 horúce farby v rade)
	// "" = neutrál, "alert" = P1 červená (count>0, §5.1), "review" = zlatá
	// (fronta revízie), "ok" = zelená (verdikty dnes). Šablóna vykreslí
	// kpi-card--<Tone>; prázdne ⇒ karta ostane neutrálna.
	Tone     string
	Subtitle string // voliteľný sekundárny riadok (queue split "X clusterovateľné / Y ghost"); prázdny ⇒ šablóna nevykreslí
	Tooltip  string // voliteľný title atribút vysvetľujúci zloženie; prázdny ⇒ šablóna vynechá
	// TestID — stabilný data-testid karty (pytest test_63 selektuje
	// výlučne data-testid, nikdy CSS triedu/text). Hodnota spanu = TestID,
	// karta (anchor) = "<TestID>-card"; prázdne ⇒ atribút sa nevykreslí.
	TestID string
}

// guiProblemsData — payload pre GET /problems. Rows sú aktuálna strana zoznamu
// (môže byť prázdna aj pri prázdnom výsledku), Filters vracia späť hodnoty,
// ktoré divák zadal do filtra (aby GET formulár zostal vyplnený), NextCursor
// je podpisovaný token ďalšej strany (prázdny = koniec stránkovania), Err je
// text validáčnej chyby (400 stránka, HTML-first — nie problem+json).
type guiProblemsData struct {
	Rows       []ProblemRow
	Filters    guiProblemFilters
	NextCursor string
	// Err — validáčná chyba query (400, neplatný filter). ActionErr — chyba
	// mutujúcej akcie (investigate/acknowledge, 404/409/422/429/500 zrkadlené
	// z API handlerov). Dve samostatné polia: iný zdroj + iný banner (S2, requirement).
	Err       string
	ActionErr string
	// Chips — pravdivé počty segment chipov (D3): bandy P1..P4
	// VŠETKO a ⚑ pending review v AKTUÁLNOM časovom okne. nil = count seam
	// nedostupný ⇒ šablóna vykreslí „—" (úprimná absencia, nikdy falošná nula).
	Chips *ProblemChipCounts
	// Shown = počet riadkov aktuálnej strany; Total = počet, ktorý zodpovedá
	// aktuálnemu segmentu (band > review > všetko) — text „zobrazených X z N";
	// More = koľko riadkov ešte zostáva (NextCursor) pre „+ ďalších".
	Shown int
	Total int
	More  int
}

// guiProblemFilters — echo-back query hodnôt do GET formulára. Drží SUROVÉ
// reťazce (aj neplatné), aby ich divák mohol opraviť bez straty ostatných
// filtrov; na server sa späť vracajú 1:1 (html/template ich url-escapuje).
type guiProblemFilters struct {
	State      string
	Flow       string
	EntityHost string
	EntityIP   string
	Band       string
	Since      string
	Sort       string
	Limit      int
	// Time — D2 časové okno: dnes|24h|7d|all; default 7d sa do
	// URL neposiela (implicitný default drží odkazy krátke a čitateľné).
	Time string
	// Review — ⚑ segment (pending review)
	Review bool
	// Cursor — podpísaný cursor ZOBRAZENEJ strany z URL. Nastaví
	// sa LEN po úspešnom dekódovaní (bindGUIProblemCursor z parseGUIProblemQuery);
	// 400 branch ho necháva prázdny, takže poll wrappera sa z neplatného
	// cursora sám vylieči.
	// Do guiProblemFilterQuery sa NEZAPOČÍTAVA — cursor nikdy nepatrí do URL
	// chipu (klik na segment = prvá strana nového výberu, guiSegmentURL).
	Cursor string
}

// guiProblemFilterQuery — url-encoded query reťazec aktívnych filtrov GET
// /problems (BEZ úvodného "?"). Prázdne hodnoty sa vynechávajú; `omit` vynechá
// jeden parameter (odstránenie chipu, §5.2 „× = remove one"). Výsledok sa v
// šablóne skladá s "/problems" a prípadným cursor parametrom (stránkovanie).
// Návratový typ template.URL je zámerný: href kontext v html/template by inak
// percent-kódoval „="/„&" query častí (%3d/%26); keďže reťazec skladáme z
// fixných mien parametrov + url.Values.Encode() (bezpečne kóduje hodnoty), je
// výsledná URL bezpečná a template.URL ju prepustí bez escapeshopu. GUI-path-
// only (pattern): pomocník pre removable filter chips, 0 bytes v
// readapi/store.
func guiProblemFilterQuery(f guiProblemFilters, omit string) template.URL {
	// Tabuľkový zoznam reťazcových filtrov (NIR: 8 if-blokov → 1 slučka,
	// gocyclo 17→6). `omit` vynechá práve jeden kľúč podľa mena (alias
	// "priority" pre pole Band); prázdna hodnota sa vynechá vždy. Limit je int
	// s nulovou defaultnou hodnotou, preto ostáva mimo tabuľky: 0 = „nenastavené"
	// a musel by kolízne kolidovať s reťazcom "" v tabuľke.
	items := []struct{ key, value string }{
		{"state", f.State},
		{"flow", f.Flow},
		{"entity_host", f.EntityHost},
		{"entity_ip", f.EntityIP},
		{"priority", f.Band},
		{"since", f.Since},
		{"sort", f.Sort},
	}
	v := url.Values{}
	for _, it := range items {
		if it.value != "" && omit != it.key {
			v.Set(it.key, it.value)
		}
	}
	if f.Limit != 0 && omit != "limit" {
		v.Set("limit", strconv.Itoa(f.Limit))
	}
	// D2 okno a ⚑ filter: default okno sa neposiela — implicitný
	// default 7d drží URL krátke (a F5 ho vráti späť rovnako).
	if f.Time != "" && f.Time != defaultProblemWindow && omit != "time" {
		v.Set("time", f.Time)
	}
	if f.Review && omit != "review" {
		v.Set("review", "1")
	}
	return template.URL(v.Encode())
}

// guiProblemPanelURL — hx-push-url riadku pre bočný panel (UI-9)
// /problems so VŠETKÝMI aktívnymi filtrami + sel={id}. Filtre sa nesmú stratiť
// (P-2: panel nesmie zmeniť kontext zoznamu — inak by F5/Back vrátil iný zoznam);
// cursor sa resetuje (nový výber = prvá strana, rovnaká konvencia ako chipy).
// GUI-path-only helper (0 bytes readapi/store), návratový typ template.URL drží
// html/template URL kontext bez dvojitého escapovania.
func guiProblemPanelURL(f guiProblemFilters, id string) template.URL {
	q := string(guiProblemFilterQuery(f, ""))
	if q != "" {
		q += "&"
	}
	return template.URL("/problems?" + q + "sel=" + url.QueryEscape(id))
}

// guiSegmentURL — href segment chipu: prepne PRÁVE jeden
// segmentový parameter (band = toggle, review = toggle, time = nastav) a ostatné
// filtre zachová, aby klik na segment nezhodil ručne zadané filtre (URL
// readback, F5). `path` rozlíši plnú stránku ("/problems", href + hx-push-url)
// od partial route ("/partials/problems", hx-get nahradí #problems-list).
// Band ide v URL pod menom `band` (kontrakt); `priority` je
// legacy alias, ktorý parser prijíma ďalej.
func guiSegmentURL(f guiProblemFilters, path, param, value string) template.URL {
	g := f
	switch param {
	case "band":
		if g.Band == value {
			g.Band = "" // druhý klik na aktívny band = zrušenie filtra
		} else {
			g.Band = value
		}
	case "review":
		g.Review = !g.Review
	case "time":
		g.Time = value
	}
	// Základ = tie isté filtre ako odstrániteľné chipy, len bez bandu (ten ide
	// pod menom band, viď vyššie).
	v, err := url.ParseQuery(string(guiProblemFilterQuery(g, "priority")))
	if err != nil {
		return template.URL(path)
	}
	if g.Band != "" {
		v.Set("band", g.Band)
	}
	q := v.Encode()
	if q == "" {
		return template.URL(path)
	}
	return template.URL(path + "?" + q)
}

// guiProblemsPollURL — hx-get wrappera #problems-list: kanonický
// AKTUÁLNY query zoznamu vrátane cursora ZOBRAZENEJ strany. Wrapper prestal
// používať hx-include + hx-vals, lebo htmx 2 dedí hx-vals do potomkov (chip
// klik posielal cursor podpísaný pre starý filter ⇒ errCursorScope 400) a poll
// s NextCursorom posúval zobrazenú stranu každých 15 s. Vlastný hx-get preto
// nesie presne ten istý query ako URL stránky: 15 s refresh = tá istá strana;
// chip klik (bez cursora, konvencia guiSegmentURL) = prvá strana nového výberu.
// f.Cursor je nastavený LEN po úspešnom dekódovaní v parseGUIProblemQuery —
// 400 branch ho nechá prázdny, takže poll z neplatného cursora žiada bez neho.
// GUI-path-only helper (0 bytes readapi/store), template.URL drží URL kontext
// html/template bez dvojitého escapovania (rovnaký dôvod ako filter query).
func guiProblemsPollURL(f guiProblemFilters) template.URL {
	q := string(guiProblemFilterQuery(f, ""))
	if f.Cursor != "" {
		if q != "" {
			q += "&"
		}
		q += "cursor=" + url.QueryEscape(f.Cursor)
	}
	if q == "" {
		return template.URL("/partials/problems")
	}
	return template.URL("/partials/problems?" + q)
}

// guiProblemMuteURL — row-menu „Mute…" odkaz pre konkrétny problém
// S3, DEC-3 alt. b). Neexistuje samostatná GUI route na utíšenie problému (mute
// CRUD žije v /config, requirement, MIMO /api/v1), preto odkaz naviguje na vytvorenie
// nového mute-pravidla v /config/mute-rules s predvyplnenou service/flow
// dimenziou z ukotvení problému (anchor type „svc"/„service" a „flow") — operátor
// tak jedným krokom otvorí utíšenie pre service/flow daného problému. Žiadna nová
// route ani backend logika (pattern, GUI-path-only, 0 bytes readapi/
// store). Value je url-encoding-bezpečná (url.Values.Encode, mirror
// guiProblemFilterQuery). Neznáme/žiadne ukotvenia ⇒ čistý /config/mute-rules.
func guiProblemMuteURL(raw json.RawMessage) template.URL {
	v := url.Values{}
	if as, aerr := decodeAnchors(raw); aerr == nil {
		for _, a := range as {
			switch strings.ToLower(strings.TrimSpace(a.Type)) {
			case "svc", "service":
				if a.Value != "" {
					v.Set("service", a.Value)
				}
			case "flow":
				if a.Value != "" {
					v.Set("flow", a.Value)
				}
			}
		}
	}
	return template.URL("/config/mute-rules?" + v.Encode())
}

// guiAnchorCell — bunka „Zdroj / anchors" riadku problémov (UI-7).
// Text = čitateľné ukotvenia v poradí, v akom ich problém nesie; host a ip
// dostanú prefix „@" (prototyp v1.2 anchorTxt), ostatné typy (svc/proc/model/
// err/port) idú bez prefixu. Title nesie typy („ip: 203.0.113.6") — farba ani
// skratka nie sú jediný nosič významu. Prázdne/nečitateľné anchors ⇒ „—"
// (úprimná absencia, mirror guiDash), nikdy prázdna bunka.
type guiAnchorCell struct {
	Text  string
	Title string
}

// guiAnchorPrefixes — prefix podľa typu ukotvenia (prototyp v1.2 anchorTxt:
// svc/host/ip/proc/model/err/port). Neznámy typ = bez prefixu (hodnota je
// čitateľná sama; title nesie typ).
var guiAnchorPrefixes = map[string]string{
	"svc": "", "service": "", "host": "@", "ip": "@",
	"proc": "", "model": "", "err": "", "port": "", "k8s": "",
}

func guiAnchorsCell(raw json.RawMessage) guiAnchorCell {
	as, aerr := decodeAnchors(raw)
	if aerr != nil || len(as) == 0 {
		return guiAnchorCell{Text: "—"}
	}
	parts := make([]string, 0, len(as))
	types := make([]string, 0, len(as))
	for _, a := range as {
		typ := strings.ToLower(strings.TrimSpace(a.Type))
		val := strings.TrimSpace(a.Value)
		if val == "" {
			continue
		}
		parts = append(parts, guiAnchorPrefixes[typ]+val)
		types = append(types, typ+": "+val)
	}
	if len(parts) == 0 {
		return guiAnchorCell{Text: "—"}
	}
	return guiAnchorCell{Text: strings.Join(parts, " · "), Title: strings.Join(types, " · ")}
}

// guiTrend — trend bunka (UI-7): glyf + trieda + tooltip s číslami
// („24h: n · pred. 24h: p"). Nahor = viac výskytov (tr-bad), nadol = menej
// (tr-good), rovnosť = tr-flat, nula v oboch oknách = „·0" (prototyp v1.2
// trendCell). Farba NIE JE jediný nosič — glyf aj tooltip nesú ten istý údaj.
func guiTrend(row ProblemRow) template.HTML {
	n, p := row.Occ24h, row.OccPrev24h
	tip := fmt.Sprintf("24h: %d · prev. 24h: %d", n, p)
	switch {
	case n == 0 && p == 0:
		return template.HTML(fmt.Sprintf(`<span class="tr tr-flat" title="%s">·0</span>`, tip))
	case n > p:
		return template.HTML(fmt.Sprintf(`<span class="tr tr-bad" title="%s">↑</span>`, tip))
	case n < p:
		return template.HTML(fmt.Sprintf(`<span class="tr tr-good" title="%s">↓</span>`, tip))
	default:
		return template.HTML(fmt.Sprintf(`<span class="tr tr-flat" title="%s">→</span>`, tip))
	}
}

// guiNormalizeSinceParam — GUI-path-only úprava pre <input type="datetime-local">
// (§4.5/§5.2, D2): browser pošle lokálny čas bez časovej zóny (napr.
// "2026-09-28T08:00"), čo parseReadTimeParam (RFC 3339, shared readhandlers)
// odmietne ako 400. Naivný datetime-local tvar preto doplníme o sekundy (ak
// chýbajú) a UTC zónu "Z". Predpoklad UTC je pre filter "since" dostatočný;
// presný lokálny offset by vyžadoval JS (decision record zakazuje) alebo
// time.Now().Local() a je pre filter zanedbateľný. Hodnoty už RFC 3339
// ("Z"/"+hh:mm") alebo nie datetime-local (bez "T") ostávajú nezmenené — echo-
// back guiProblemFilters.Since zostáva surový, aby ho datetime-local vstup vedel
// späť zobraziť.
func guiNormalizeSinceParam(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.Contains(raw, "T") {
		return raw
	}
	timeIdx := strings.Index(raw, "T")
	timePart := raw[timeIdx+1:]
	// už má časovú zónu → nemeníme
	if strings.HasSuffix(raw, "Z") || strings.Contains(timePart, "+") || strings.Contains(timePart, "-") {
		return raw
	}
	if strings.Count(timePart, ":") == 1 {
		raw += ":00" // doplnenie sekúnd (HH:MM → HH:MM:00)
	}
	return raw + "Z"
}

// guiProblemDetailData — payload pre GET /problems/{id}. Problem je jadro
// detailu (GetProblem), Clusters korelačná kopa s veľkosťou, Occurrences
// posledných N výskytov (anomalies seam), Anchors ukotvenia problému. Err
// nesie dôvod 404/500 keď sa detail nedá zostaviť.
type guiProblemDetailData struct {
	Problem     *ProblemRow
	Clusters    []guiClusterRow
	Occurrences []occurrenceItemDTO
	Anchors     []anchorDTO
	// Investigations — história investigácií tohto problému (D5, §5.3
	// join cez cluster_id): zoznam investigácií viazaných na kôp problému
	// (ListInvestigations{ProblemID: clusterID}, pattern, GUI-path-only
	// ten istý čítací seam čo guiRecentlyFinished/guiRunningInvestigations).
	// Prázdne ⇒ sekcia „—" (úprimná absencia, detail sa renderuje ďalej, nie 500).
	// Nil-safe (pitfall note).
	Investigations []guiProblemInvestigationRow
	// LastInvestigation — posledná investigácia problému (prvý riadok Investigations;
	// store radí ListInvestigations ORDER BY id DESC, uuidv7 = časovo usporiadateľné
	// ⇒ prvý = najnovší). Panel ju renderuje ako inline verdikt s odkazom na
	// investigations/{id} (UI-9). Nil = žiadna investigácia („— inv").
	LastInvestigation *guiProblemInvestigationRow
	// ReviewID — pending bod fronty revízie naviazaný na niektorú z investigácií
	// problému (⚑ odkaz /review-queue?item={review_id}, UI-9). Prázdne =
	// žiadny pending bod (úprimná absencia — žiadny vymyslený link).
	ReviewID string
	// RedirectTo — cieľ 302 keď {id} nie je inštancia problému, ale kôp s členmi
	// (breadcrumb /investigations/{id} linkuje /problems/{ProblemClusterID}).
	// Handler ho vykoná PRED renderom (žiadny render payloadu pri redirecte).
	RedirectTo string
	// Err — 404/500 dôvod keď sa detail nedá zostaviť. ActionErr — chyba
	// mutujúcej akcie (investigate/acknowledge) vykreslená ako banner (S2, requirement).
	Err       string
	ActionErr string
}

// guiProblemInvestigationRow — jeden riadok histórie investigácií problému
// (D5, §5.3). IID = identifikátor (detail link /investigations/{id})
// State = raw stav pre chip class state-{state} (farba cez CSS alias), VerdictText
// = zložený verdikt (guiInvestigationVerdict: running ⇒ "Pending", done ⇒
// root_cause_status + verifier_verdict), StartedAt/FinishedAt = časy (guiTime).
// Server derivované display hodnoty, žiadna business logika v šablóne (D4).
type guiProblemInvestigationRow struct {
	ID          string
	State       string
	VerdictText string
	StartedAt   time.Time
	FinishedAt  time.Time
}

// guiProblemInvestigationRowFrom — InvestigationRow ⇒ display riadok histórie
// (D5): derivuje VerdictText (guiInvestigationVerdict) z done-semantiky (S1,
// guiInvestigationDone), časy ponecháva na guiTime v šablóne. Žiadna logika v
// šablóne (D4).
func guiProblemInvestigationRowFrom(inv InvestigationRow) guiProblemInvestigationRow {
	return guiProblemInvestigationRow{
		ID:          inv.ID,
		State:       inv.State,
		VerdictText: guiInvestigationVerdict(inv),
		StartedAt:   inv.StartedAt,
		FinishedAt:  inv.FinishedAt,
	}
}

// guiProblemInvestigations — história investigácií problému (D5, §5.3)
// ListInvestigations{ProblemID: clusterID} — ten istý čítací seam čo
// guiRecentlyFinished/guiRunningInvestigations (pattern: GUI-path-only
// 0 bytes v readapi/store/core). clusterID prázdny alebo nil seam ⇒ nil (úprimná
// absencia, sekcia „—"). Chyba seamu ⇒ nil (degradované, detail sa renderuje
// ďalej, nie 500). Výsledok = najnovšie investigácie (store ORDER BY id DESC,
// problemDetailInvestigationsLimit = defensívny query bound, §5.3 count nešpecifikuje).
func (s *Server) guiProblemInvestigations(ctx context.Context, clusterID string) []guiProblemInvestigationRow {
	if clusterID == "" || s.investigations == nil {
		return nil
	}
	rows, err := s.investigations.ListInvestigations(ctx, InvestigationListQuery{
		ProblemID: clusterID, Limit: problemDetailInvestigationsLimit,
	})
	if err != nil {
		return nil // úprimne parciálne (degradované, nie 500)
	}
	out := make([]guiProblemInvestigationRow, 0, len(rows))
	for _, inv := range rows {
		out = append(out, guiProblemInvestigationRowFrom(inv))
	}
	return out
}

// guiClusterRow — kôp problému pre šablónu: kanonický riadok E-03 (ClusterRow)
// + veľkosť kopy a ID členov (member_count/member_problem_ids z clusterDTO,
// zdané cez problemClusters zrkadlenie). Vložený ClusterRow = prístup k .ID,
// .Category, .SharedAnchors priamo; MemberCount/MemberIDs navyše.
type guiClusterRow struct {
	ClusterRow
	MemberCount int64
	MemberIDs   []string
}

// ---- GET / — dashboard ------------------------------------------------------

// guiWallView — kľúč wall-display view v per-view cache (UI-19)
// wall.html je samostatný minimálny dokument (vlastný <html>/<body>, žiadny
// layout.html ⇒ žiadne search/sign-out formuláre na NOC obrazovke), ktorý
// renderuje TEN ISTÝ guiDashboardData ako dashboard — čísla nesie blok
// "dashboardKPI" (partials.html), takže wall nikdy nemá druhý zdroj pravdy.
const guiWallView = "wall"

// handleGUIDashboard — GET / (viewer+, D3). Server-metóda (má prístup k seamom,
// na rozdiel od pôvodnej viewRenderer.handleDashboard kostry). Zloží dáta z
// troch seamov (stats dní, aktívne P1/P2, bežiace investigácie) a vykreslí
// pohľad; chýbajúce seamy sekciu degradujú na „—" (200, nie 500).
//
// UI-19: `?wall=1` prepína LEN šablónu (wall.html) nad tým istým
// payloadom — wall-display je čítací NOC režim (0 formulárov, 0 hx-post), takže
// dátová cesta zostáva jediná (žiadna druhá assembly). Bez parametra (aj pri
// `?wall=0`) sa renderuje dashboard.html bez zmeny.
func (s *Server) handleGUIDashboard(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["dashboard"])
	if !ok {
		return
	}
	payload := s.guiDashboardPayload(r.Context())
	// KPI rad 5 (D5 + #301): čísla zložené z payloadu — P-bandy (D1), review
	// pending, bežiace a verdikty dnes nesie statusband toho istého payloadu
	// (0 nových query, M2).
	payload.KPI = guiDashboardKPI(payload)
	if r.URL.Query().Get("wall") == "1" {
		payload.Wall = true
		data.Payload = payload
		vr.render(w, guiWallView, data)
		return
	}
	data.Payload = payload
	vr.render(w, "dashboard", data)
}

// handleGUIThemeToggle — POST /theme (D3, session-auth viewer+). Prezentáčný
// stav (vizuálna téma), NIE mutácia dát (M7: téma nemení oprávnenia): guard je
// guiGuard(LevelViewer) = ktorýkoľvek prihlásený session (guest ⇒ 302 /login,
// pod úrovňou ⇒ 403; viewer je najnižšia auth úroveň). Prečíta form hodnotu
// `theme` (akceptované iba "dark"/"light", inak fallback "dark"), nastaví cookie
// `theme` (Path=/, MaxAge ~1 rok, SameSite=Lax, zámerne NIE HttpOnly — číta ju
// server pri renderi layoutu, decision record D-A) a 303 See Other vráti späť na
// sanitizovaný referer (guiActionReturnPath, ten istý mutačný-pattern ako
// handleGUIProblemInvestigate, FCT-2026-0924-003).
func (s *Server) handleGUIThemeToggle(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	if _, ok := vr.guiGuard(w, r, LevelViewer); !ok {
		return
	}
	theme := "dark"
	if v := strings.TrimSpace(r.FormValue("theme")); v == "light" || v == "dark" {
		theme = v
	}
	http.SetCookie(w, &http.Cookie{
		Name:   themeCookieName,
		Value:  theme,
		Path:   "/",
		MaxAge: 365 * 24 * 60 * 60, // ~1 rok; téma pretrvá medzi reláciami (ADR D-A)
		// Atribúty mirror session cookie (gui_login.go:380) — Secure+HttpOnly
		// saturovali gosec G124 aj Sonar hotspot; HttpOnly je bezpečné,
		// toggle je server-render form POST (0 JS, M3) a server číta cookie
		// z request headeru, nie JS.
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   true,
	})
	http.Redirect(w, r, guiActionReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiActionReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// handleGINavHealthPartial — GET /partials/nav-health (D2, F-803, session-auth
// viewer+). Vráti health-chip partial HTML (block "navHealthChip", nav_health.html)
// — identické HTML ako layout-embed chip (D2: route aj embed = ten istý chip).
// Reťaz: session (injectne identitu) → guiGuard(LevelViewer) rieši unauth⇒302
// /login / below⇒403 (rovnaký režim ako GET views, nie guiActionGuard: chip je
// prezentačný signál, viewer+ stačí, M7). Dáta = guiHealthChipFrom(s.health) =
// HealthStatusProvider.HealthStatus(), TEN ISTÝ seam čo /admin (gui_config_admin.go:446)
// — 0 nových query (M2). Nil seam ⇒ úprimná neprítomnosť (prázdny HealthStatus:
// 0 deps ⇒ health-unknown fallback, žiadny outbox badge; pitfall note, ADR D-B).
// Cesta mimo /api/v1 (F16); registrovaná VŽDY (routesGUI, nie seam-gated).
func (s *Server) handleGINavHealthPartial(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, LevelViewer)
	if !ok {
		return
	}
	vr.renderNavHealthPartial(w, data.HealthChip)
}

// handleGUIPartialDashboardKPI — GET /partials/dashboard-kpi (P3 S4
// §6.1/§6.2, session-auth viewer+). Polling partial: vykreslí KPI strip
// (block "dashboardKPI", partials.html) — identické HTML ako layout-embed KPI strip
// v dashboard.html (D5: route aj embed = ten istý KPI strip, single source of truth).
// Reťaz: session → guiGuard(LevelViewer) (rovnaký režim ako GET views / /partials/
// nav-health, nie guiActionGuard) → payload = guiDashboardPayload(ctx) + KPI karty
// (guiDashboardKPI, pendingCount z HealthChip.PendingCount = TEN ISTÝ health seam čo
// layout-embed chip, 0 nových query M2) → renderDashboardKPIPartial. Cesta VŽDY
// (nie seam-gated, mirror /partials/nav-health): guiDashboardKPI je fully nil-safe
// (5 kariet, nil seam ⇒ hodnota „—"), takže partial renderí úprimné stavy aj bez
// nasadených čítacích seamov. Payload.KPI je vždy 5 kariet (guiDashboardKPI vracia
// pevný rez), takže strip sa vykreslí vždy (karty niesú „—" pri chýbajúcich seamoch).
// Cesta mimo /api/v1 (F16). chi {id} precedencia: /partials/dashboard-kpi je statický
// dvoj-segmentový path, nekoliduje s /problems/{id} ani /investigations/{id}.
func (s *Server) handleGUIPartialDashboardKPI(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, LevelViewer)
	if !ok {
		return
	}
	payload := s.guiDashboardPayload(r.Context())
	payload.KPI = guiDashboardKPI(payload)
	data.Payload = payload
	vr.renderDashboardKPIPartial(w, data)
}

// handleGUIPartialProblems — GET /partials/problems (P3 S4
// §6.1/§6.2, session-auth viewer+). Polling partial: vykreslí problems list section
// (block "problemsList", partials.html) — identické HTML ako list v problems.html
// (single source of truth). Reťaz: session → guiGuard(guiViewMinRole["problems"])
// (rovnaký režim ako GET /problems) → EXACT tá istá query parse + build cesta ako
// handleGUIProblems: parseGUIProblemQuery (state/flow/entity_host/entity_ip/priority/
// since/sort/limit + cursor, validácia limit→sort→band→since, Err→400 branch) →
// s.problems.ListProblems → pageFromSentinel → lastRowKeysetPosition → nextCursorPtr
// → guiProblemsData{Filters, Rows, NextCursor}; neplatný query ⇒ renderProblemsListPartial
// so status 400 + {Filters, Err} (rovnaká 400 branch parita ako full view, HTML-first
// Err banner); chyba seamu ⇒ Rows nil (úprimná absencia, 200). Jediný rozdiel oproti
// handleGUIProblems = render (fragment block namiesto celej view so layoutom). Cesta
// VŽDY (nie seam-gated, mirror /partials/nav-health; guiProblemsData je nil-safe).
// Cesta mimo /api/v1 (F16). chi {id} precedencia: /partials/problems je statický
// dvoj-segmentový path, nekoliduje s /problems/{id} ani /investigations/{id}.
func (s *Server) handleGUIPartialProblems(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["problems"])
	if !ok {
		return
	}
	plq, filters, fp, perr := s.parseGUIProblemQuery(r)
	if perr != "" {
		data.Payload = guiProblemsData{Filters: filters, Err: perr}
		vr.renderProblemsListPartial(w, http.StatusBadRequest, data)
		return
	}
	data.Payload = s.guiProblemsPayload(r.Context(), plq, filters, fp)
	vr.renderProblemsListPartial(w, http.StatusOK, data)
}

// handleGUIPartialMuteRules — GET /partials/mute-rules-table (G1
// §6.2, session-auth editor+). Inline-refresh partial: vykreslí mute-rules
// table section (block "muteRulesTable", partials.html) — identické HTML ako
// mute-rules section v config.html (single source of truth, D5). Reťaz: session →
// guiGuard(guiViewMinRole["config"]=LevelEditor, rovnaký režim ako GET /config) →
// payload = guiConfigPayload(ctx) (MuteRules z muteRules seamu, nil-strážené) →
// renderMuteRulesPartial. Cesta registrovaná v routesGUIConfigAdmin VŽDY (nie
// seam-gated: guiConfigPayload je nil-safe, úprimná absencia aj bez seamu). Listener
// na section (hx-trigger="refreshMuteRules from:body") spúšťa túto cestu po
// mute create/delete (guiHXTrigger HX-Trigger hlavička z handlera, bubbluje z
// #toast-stack na body). chi {id} precedencia: /partials/mute-rules-table je
// statický dvoj-segmentový path, nekoliduje s /problems/{id} ani /config/{section}.
func (s *Server) handleGUIPartialMuteRules(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["config"])
	if !ok {
		return
	}
	data.Payload = s.guiConfigPayload(r.Context())
	vr.renderMuteRulesPartial(w, data)
}

// handleGUIPartialConfigSections — GET /partials/config-sections (G1
// §6.2, session-auth editor+). Inline-refresh partial: vykreslí config
// sections card-grid (block "configSections", partials.html) — single source of
// truth s config.html. Reťaz: session → guiGuard(guiViewMinRole["config"]) →
// guiConfigPayload(ctx) (Sections + QuorumWarningParts, nil-strážené) →
// renderConfigSectionsPartial. Listener na card-grid (hx-trigger=
// "refreshConfigSection from:body") spúšťa cestu po config save (guiHXTrigger z
// handleGUIConfigPut). Rovnaký always-on režim ako handleGUIPartialMuteRules.
func (s *Server) handleGUIPartialConfigSections(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["config"])
	if !ok {
		return
	}
	data.Payload = s.guiConfigPayload(r.Context())
	vr.renderConfigSectionsPartial(w, data)
}

// handleGUIPartialAdminRuntime — GET /partials/admin-runtime (G1
// §6.2, session-auth admin). Inline-refresh partial: vykreslí runtime card
// (block "adminRuntime", partials.html) — single source of truth s admin.html.
// Reťaz: session → guiGuard(guiViewMinRole["admin"]=LevelAdmin) → guiAdminPayload
// (Runtime + Health, nil-strážené, rovnaký build ako GET /admin) →
// renderAdminRuntimePartial. Listener na card (hx-trigger="refreshAdminRuntime
// from:body") spúšťa cestu po POST /admin/runtime (guiHXTrigger). Cesta VŽDY v
// routesGUIConfigAdmin (nie seam-gated, guiAdminPayload nil-safe).
func (s *Server) handleGUIPartialAdminRuntime(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["admin"])
	if !ok {
		return
	}
	data.Payload = s.guiAdminPayload(r.Context(), r)
	vr.renderAdminRuntimePartial(w, data)
}

// handleGUIPartialAdminMaintenance — GET /partials/admin-maintenance
// G1, §6.2, session-auth admin). Inline-refresh partial: vykreslí
// maintenance card (block "adminMaintenance", partials.html) — single source of
// truth s admin.html. Reťaz: session → guiGuard(guiViewMinRole["admin"]) →
// guiAdminPayload (Runtime.Maintenance, nil-strážené) → renderAdminMaintenancePartial.
// Listener na card (hx-trigger="refreshAdminMaintenance from:body") spúšťa cestu po
// POST /admin/maintenance (guiHXTrigger). Rovnaký always-on režim ako
// handleGUIPartialAdminRuntime.
func (s *Server) handleGUIPartialAdminMaintenance(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["admin"])
	if !ok {
		return
	}
	data.Payload = s.guiAdminPayload(r.Context(), r)
	vr.renderAdminMaintenancePartial(w, data)
}

// guiDashboardPayload — zostaví dashboard zo seamov; každá sekcia je nil-strážená
// a pri chýbajúcom/chybujúcom seame ostane prázdna (úprimná absencia).
func (s *Server) guiDashboardPayload(ctx context.Context) guiDashboardData {
	recent := s.guiRecentlyFinished(ctx)
	d := guiDashboardData{
		Stats:    s.guiDashboardStats(ctx),
		ActiveP1: s.guiDashboardActive(ctx, "P1"),
		ActiveP2: s.guiDashboardActive(ctx, "P2"),
		Bands:    s.guiDashboardBands(ctx),
		// #301: verdict-first zoznam berie prvých 10 dokončených, zachovaná
		// sekcia „Recently finished" ostáva na svojich 5 riadkoch (jeden seam
		// fetch, žiadna druhá query — M2).
		VerdictRows:      guiVerdictRows(recent),
		RecentlyFinished: guiFirstRows(recent, guiRecentlyFinishedLimit),
	}
	// Jedna cesta, jeden loop (#172): running zoznam + investigating-only rez.
	d.RunningInvests, d.Investigating = s.guiRunningInvestigations(ctx)
	// #301 bod 4: band verdiktného riadku = D1 band klastra jeho problému
	// (jeden dotaz pre celý zoznam; bez seamu riadky úprimne nesú „—").
	s.guiFillVerdictBands(ctx, d.VerdictRows)
	// Statusband (#301) sa skladá až nad hotovým payloadom — berie P-bandy
	// z BandCounts (D1), AI krok z investigating rezu a posledný verdict
	// z RecentlyFinished (0 nových query, M2). Vracia AJ surový signál, takže
	// funnel dneška (#302) kreslí z TOHO ISTÉHO snapshotu — žiadna druhá
	// transakcia a žiadne druhé okno (R6).
	var sig DashboardSignals
	var sigKnown bool
	d.Statusband, sig, sigKnown = s.guiStatusband(ctx, &d)
	d.Funnel = guiFunnelToday(sig, sigKnown)
	d.DailyFlow = guiDailyFlow(d.Stats, s.now().UTC())
	return d
}

// guiDashboardBands — pravdivé P-band počty pre KPI (D1/D3)
// COUNT(*) cez BandCounts (jeden dotaz pre všetky bandy + D2 24h okná P1).
// Cap guiDashboardListLimit sa NEuplatňuje — limit patrí zoznamu, nie počtu
// (nález A). Nil seam / chyba čítania ⇒ nil (KPI P-band karty ukážu „—",
// žiadnu falošnú nulu — D3 úprimná absencia).
func (s *Server) guiDashboardBands(ctx context.Context) *BandCounts {
	if s.problems == nil {
		return nil
	}
	c, err := s.problems.BandCounts(ctx, s.now().UTC())
	if err != nil {
		return nil
	}
	return &c
}

// guiDashboardKPI — KPI strip (D5, §5.1): 5 kariet bez nových query (M2)
// hodnoty odvodené z už zostaveného payloadu + health seamu:
//   - P1 active = COUNT(*) podľa D1 (Bands.P1, bez capu 10 —
//     nález A; len(ActiveP1) je zoznam cap-ovaný guiDashboardListLimit);
//     Alert = count>0 (červený left-border + červené číslo, §5.1); sublabel
//     „nové P1 24h: X (pred. 24h: Y)" = dve D2 24h okná (K-9: žiadny „critical");
//   - P2 active = COUNT(*) podľa D1 (Bands.P2); nil Bands ⇒ „—" (D3);
//   - Queue depth = Stats.Queue.Depth (skutočná hĺbka fronty, int64); nil Stats
//     ⇒ "—" (úprimná absencia, D3 «—» pattern, pitfall note)
//   - Running investigations = len(Investigating) (investigating-only rez z toho
//     istého loopu, cap-10 fetch) s cap-aware zobrazením "10+" keď dosiahne Limit
//     (decision record D-C); Tooltip „state=investigating" (#172: karta nesie
//     PRESNE investigating, nie všetky neterminálne stavy);
//   - Outbox = PendingCount zo health seamu (HealthChip, už v guiViewData).
//
// HealthStatus je hodnotový typ: PendingCount=0 = seam nil AJ prázdna fronta
// (nerozlíšené — KPI je počítadlo, nie indikátor zdravia; neznámy stav rozlíši
// health chip D2 cez down bodky). Všetky karty kliky (D5): P-band ⇒
// /problems?state=active&priority=Pn (parseGUIProblemQuery: kľúč "priority"→Band,
// akceptované P1..P4; kľúč "state"→State, "active" kanonická hodnota, overené v
// gui_e2e_test UC-09); Queue ⇒ /problems?state=active (D5 "pre-filtered
// problems (state=+priority=)", žiadny samostatný list investigácií —
// §9); Outbox ⇒ /admin#outbox (§5.1 výnimka). Running inv ⇒ /#running-investigations
// (kotva na dashboard Running sekciu, #140: GUI nemá list-route pre investigácie,
// klik teda ukáže bežiace investigácie priamo na dashborde; §5.1 „klik =
// detail" cieľená na túto sekciu, nie na zoznam problémov).
func guiDashboardKPI(d guiDashboardData) []guiKPICard {
	// P1/P2 = COUNT(*) podľa D1 (D3): cap guiDashboardListLimit sa
	// do počtu nepremieta. Bands nil (seam chýba/zlyhal) ⇒ „—" — úprimná
	// absencia, žiadna falošná nula.
	p1, p2 := "—", "—"
	p1Tone, p2Subtitle, p1Subtitle := "", "", ""
	if d.Bands != nil {
		p1 = strconv.Itoa(d.Bands.P1)
		p2 = strconv.Itoa(d.Bands.P2)
		if d.Bands.P1 > 0 {
			p1Tone = "alert" // §5.1: červená patrí výhradne P1 count>0
		}
		// D2: „24h" = last_seen >= now-24h; „pred. 24h" = predchádzajúce okno.
		p1Subtitle = fmt.Sprintf("new P1 24h: %d (prev. 24h: %d)", d.Bands.P1New24h, d.Bands.P1Prev24h)
		// #301 bod 3: P2 nesie sublabel „P3 · P4 · z N" (pôvodný pband-summary
		// panel sa doň skladá — P3/P4/total tak ostávajú viditeľné bez ďalšej sekcie).
		p2Subtitle = fmt.Sprintf("P3 %d · P4 %d · of %d", d.Bands.P3, d.Bands.P4, d.Bands.Total)
	}
	runningDisplay := strconv.Itoa(len(d.Investigating))
	if len(d.Investigating) >= guiDashboardListLimit {
		runningDisplay = "10+" // cap-10 slice: presná hodnota >Limit neznáma (§8 click-budget)
	}
	// Review pending (#301): pravdivý COUNT(*) fronty zo statusbandu — neznámy
	// počet ⇒ „—" (nikdy falošná nula, D3). Zlatá karta = fronta revízie.
	review, reviewTone := "—", ""
	if d.Statusband.ReviewPendingKnown {
		review = strconv.FormatInt(d.Statusband.ReviewPending, 10)
		reviewTone = "review"
	}
	// Verdicty dnes (#301): COUNT reportov v DNES okne (kalendárny deň v zóne
	// GNOT_TIMEZONE, default UTC —) + mix dnes v sublibere; zelená
	// karta.
	return []guiKPICard{
		{Value: p1, Label: "P1 active", Href: "/problems?state=active&priority=P1", Tone: p1Tone, Subtitle: p1Subtitle, TestID: "kpi-p1"},
		{Value: p2, Label: "P2 active", Href: "/problems?state=active&priority=P2", Subtitle: p2Subtitle, TestID: "kpi-p2"},
		{Value: review, Label: "Review pending", Href: "/review-queue", Tone: reviewTone, Tooltip: guiReviewPendingTooltip(d.Statusband), TestID: "kpi-review"},
		{Value: runningDisplay, Label: "Running investigations", Href: "/#running-investigations", Tooltip: "state=investigating", TestID: "kpi-running"},
		{Value: strconv.Itoa(d.Statusband.VerdictsToday), Label: "Verdicts today", Href: "#verdikty", Tone: "ok", Subtitle: guiVerdictMixText(d.Statusband.VerdictMix), TestID: "kpi-verdicts-dnes"},
	}
}

// guiReviewPendingTooltip — vysvetlenie zlatej Review karty (#301): čo pending
// znamená a kde sa rozhoduje (rozhodnutie NIE je z prehľadu).
func guiReviewPendingTooltip(sb guiStatusbandData) string {
	if !sb.ReviewPendingKnown {
		return "Review queue unavailable — the pending item count is unknown (honest absence, not 0)"
	}
	return "Pending review queue items (COUNT(*)); decisions happen exclusively in Review"
}

// guiVerdictMixText — „mix dnes" (#301) ako jeden deterministický reťazec:
// stavy zoradené podľa počtu (DESC) a mena, takže render nie je závislý od
// iterácie mapy. Prázdny mix ⇒ „" (šablóna sublabel nevykreslí).
func guiVerdictMixText(mix map[string]int64) string {
	if len(mix) == 0 {
		return ""
	}
	keys := make([]string, 0, len(mix))
	for k := range mix {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if mix[keys[i]] != mix[keys[j]] {
			return mix[keys[i]] > mix[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, mix[k]))
	}
	return strings.Join(parts, " · ")
}

// ---- funnel dneška + denný tok (UI-17) ---------------------------

// guiFunnelStage — jedna stage funnelu dneška (#302): COUNT v okne DNES,
// label okna „dnes" a klik na /problems?time=dnes. Poradie a názvy stage sú
// verbatim z issue textu (orbit → klastry → problémy → dokončené → verdikty).
type guiFunnelStage struct {
	Key   string // stabilný kľúč pre data-testid (orbit | klastry | problemy | dokoncene | verdikty)
	Label string // verbatim label stage (s diakritikou)
	// Count — COUNT(*) zo snapshotu; Value = jeho textová podoba, alebo „—"
	// keď zdroj nie je dostupný (D3: úprimná absencia, nikdy fiktívna nula).
	Count       int64
	Value       string
	Window      string // label okna, ktorý stage nesie (#302 bod 3: každá stage „dnes")
	WindowLabel string // textový label okna pre render (#314: UI EN „Today"; Window = wire „dnes")
	Href        string // klik stage: /problems?time=dnes (UI-8 okno DNES)
	// Tooltip — predikát stage (auditovateľné, odkiaľ číslo je) alebo dôvod
	// absencie pri Known=false.
	Tooltip string
	Known   bool
}

// guiFunnelData — funnel dneška (#302): päť stage + verdikt mix z JEDNÉHO
// snapshotu (R6). Known=false ⇒ všetky stage nesú „—" (seam chýba/zlyhal);
// Mix je ten istý rozpad, ktorý nesie KPI karta Verdicty dnes — súčet mixu sa
// rovná stage „verdikty" konštrukciou (obe čísla vznikajú v jednej transakcii).
type guiFunnelData struct {
	Stages  []guiFunnelStage
	Mix     map[string]int64
	MixText string
	Known   bool
}

// guiFunnelUnknownTooltip — tooltip stage, keď zdroj dnešného okna nie je
// dostupný (D3: nedostatok dát sa nikdy nezobrazí ako 0).
const guiFunnelUnknownTooltip = "today's window source is not available — honest absence, no fabricated zero (D3)"

// problemWindowTodayLabel — viditeľný label okna DNES v renderi (#314: UI EN;
// wire hodnota problemWindowToday zostáva „dnes" — data-window/?time sa nemenia).
const problemWindowTodayLabel = "Today"

// guiFunnelToday — poskladá funnel dneška zo signálového snapshotu (#302):
// žiadne nové čítanie, žiadna druhá matematika dňa — okno spočítal store
// (pTimeWindowSQL, DNES = kalendárny deň v zóne GNOT_TIMEZONE od 00:00 —
// D2).
func guiFunnelToday(sig DashboardSignals, known bool) guiFunnelData {
	href := "/problems?time=" + problemWindowToday
	stages := []guiFunnelStage{
		{Key: "orbit", Label: "orbit", Count: sig.OrbitToday,
			Tooltip: "orbit_event.ts in today's window (calendar day in the configured time zone, from 00:00)"},
		{Key: "klastry", Label: "clusters", Count: sig.ClustersToday,
			Tooltip: "problem_cluster.created_at in today's window"},
		{Key: "problemy", Label: "problems", Count: sig.ProblemsToday,
			Tooltip: "problem_instance.first_seen in today's window"},
		{Key: "dokoncene", Label: "finished", Count: sig.FinishedToday,
			Tooltip: "investigation.finished_at in today's window"},
		{Key: "verdikty", Label: "verdicts", Count: sig.VerdictsToday,
			Tooltip: "report.created_at in today's window — the verdict mix sum equals this count"},
	}
	for i := range stages {
		stages[i].Window = problemWindowToday
		stages[i].WindowLabel = problemWindowTodayLabel
		stages[i].Href = href
		stages[i].Known = known
		if known {
			stages[i].Value = strconv.FormatInt(stages[i].Count, 10)
			continue
		}
		stages[i].Value = "—"
		stages[i].Tooltip = guiFunnelUnknownTooltip
	}
	return guiFunnelData{
		Stages:  stages,
		Mix:     sig.VerdictMix,
		MixText: guiVerdictMixText(sig.VerdictMix),
		Known:   known,
	}
}

// guiDailyFlowDays — dĺžka denného toku (#302 bod 4: 10 dní).
const guiDailyFlowDays = 10

// guiFlowDay — jeden deň denného toku: nové/dokončené, hodnota v title
// (tooltip) a úprimné „—", keď deň v denných štatistikách chýba (D3).
type guiFlowDay struct {
	Day   string // YYYY-MM-DD (UTC dlaždica stats seamu)
	New   string // textová hodnota alebo „—"
	Done  string
	NewN  int64 // surový count pre CSS --n (výška stĺpca); 0 pri neznámom dni
	DoneN int64
	Known bool
	Title string // tooltip: deň + hodnoty, alebo dôvod absencie
}

// guiDailyFlow — posledných 10 dní denného toku z UŽ prítomných Stats.Days
// (#302 bod 4; 0 nových query, M2). Deň, ktorý v denných štatistikách nie je,
// sa vykreslí ako „—" s tooltipom — nikdy vymyslená nula (D3). Stats nil
// (seam chýba/zlyhal) ⇒ nil a sekcia nesie placeholder (úprimná absencia).
func guiDailyFlow(stats *statsResponse, now time.Time) []guiFlowDay {
	if stats == nil {
		return nil
	}
	byDay := make(map[string]statsDayDTO, len(stats.Days))
	for _, day := range stats.Days {
		byDay[day.Day] = day
	}
	base := now.UTC()
	base = time.Date(base.Year(), base.Month(), base.Day(), 0, 0, 0, 0, time.UTC)
	out := make([]guiFlowDay, 0, guiDailyFlowDays)
	for i := guiDailyFlowDays - 1; i >= 0; i-- {
		key := base.AddDate(0, 0, -i).Format(statsDayLayout)
		day, ok := byDay[key]
		if !ok {
			out = append(out, guiFlowDay{
				Day: key, New: "—", Done: "—",
				Title: key + ": data for the day is not available (—)",
			})
			continue
		}
		out = append(out, guiFlowDay{
			Day: key, New: strconv.FormatInt(day.NewProblems, 10),
			Done: strconv.FormatInt(day.InvestigationsFinished, 10),
			NewN: day.NewProblems, DoneN: day.InvestigationsFinished, Known: true,
			Title: fmt.Sprintf("%s: new %d · finished %d", key, day.NewProblems, day.InvestigationsFinished),
		})
	}
	return out
}

// guiDashboardStats — denné súhrny s days=14 oknom (D6, sparkline; zrkadlí
// handleStats default statsWindowDefaultDays=14), zrkadlící handleStats
// (polootvorené [from,to), floor(now), buildStatsResponse). Nil seam alebo
// chyba seamu ⇒ nil (šablóna ukáže „—"), žiadna falošná štatistika.
func (s *Server) guiDashboardStats(ctx context.Context) *statsResponse {
	if s.stats == nil {
		return nil
	}
	today := s.now().UTC()
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	from := today.AddDate(0, 0, -(guiDashboardWindowDays - 1))
	to := today.AddDate(0, 0, 1)
	in, _, err := s.fetchStatsInput(ctx, from, to, guiDashboardWindowDays)
	if err != nil {
		return nil // degradované: sekcia „—", nie 500 (prehľadová absencia)
	}
	resp := buildStatsResponse(in)
	return &resp
}

// guiDashboardActive — aktívne problémy bandy (P1/P2), Limit 10, DESC. Nil seam
// alebo chyba ⇒ nil (úprimná absencia). Now ide do seamu na percentilové okno
// P-bandu (pitfall note: čas cez parameter, nie time.Now vnútri seamu).
func (s *Server) guiDashboardActive(ctx context.Context, band string) []ProblemRow {
	if s.problems == nil {
		return nil
	}
	rows, err := s.problems.ListProblems(ctx, ProblemListQuery{
		Band: band, State: "active", Limit: guiDashboardListLimit,
		Now: s.now().UTC(), Ascending: false,
	})
	if err != nil {
		return nil
	}
	return rows
}

// guiRunningInvestigations — bežiace investigácie: ListInvestigations per
// neteeminálny stav {queued, investigating, verifying, stalled}, zlúčené a
// triedené zostupne (StartedAt, potom UUIDv7 ID), cap 10. Stavy, ktorých
// volanie zlyhá, sa preskočia (úprimne parciálne). Nil seam ⇒ nil.
//
// Interpretácia: InvestigationRow nepozná CreatedAt (overené v readapi.go) —
// „recency" mapujeme na StartedAt (kedy investigácia beží/najnovšie spustená)
// s UUIDv7 ID ako tiebreakom (lexikálne = chronologické poradie).
//
// Vracia DVOJICU (všetky neterminálne, investigating-only) — investigating rez
// sa zachytáva v tom istom loope (#172: KPI karta „Running investigations" bez
// novej query, M2); poradie investigating rezu nie je potrebné (karta používa
// len počet, cap-aware).
func (s *Server) guiRunningInvestigations(ctx context.Context) ([]InvestigationRow, []InvestigationRow) {
	if s.investigations == nil {
		return nil, nil
	}
	var out []InvestigationRow
	var investigating []InvestigationRow
	for _, state := range guiNonTerminalStates {
		rows, err := s.investigations.ListInvestigations(ctx, InvestigationListQuery{
			State: state, Limit: guiDashboardListLimit,
		})
		if err != nil {
			continue // stav preskočený — úprimne parciálne
		}
		if state == "investigating" {
			investigating = rows
		}
		out = append(out, rows...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > guiDashboardListLimit {
		out = out[:guiDashboardListLimit]
	}
	return out, investigating
}

// guiVerdictRow — riadok verdict-first zoznamu prehľadu (UI-16 bod 4)
// verdict chip · veta (jednoriadková) · band · čas. Riadok je v šablóne
// `data-row` s odkazom na /investigations/{ID} — klik aj Enter (app.js
// openFocusedRow cez existujúci dispatcher, #290/#294) vedú na TOHO riadku.
// Band = D1 band klastra problému (VerdictBandProvider, jeden dotaz pre celý
// zoznam); nil seam / chyba / klaster bez členov ⇒ "" a šablóna vykreslí „—"
// (úprimná absencia, D3 — žiadna vymyslená band).
type guiVerdictRow struct {
	ID         string
	Verdict    string
	Sentence   string
	Band       string
	FinishedAt time.Time
}

// VerdictBandProvider — voliteľný čítací seam bandov verdiktných riadkov
// (UI-16 bod 4): pre investigation IDs vráti band klastra, na ktorom
// investigácia visí (investigation → problem_cluster_member → problem_instance,
// tá istá pBandCaseSQL klasifikácia ako zoznam problémov — žiadna druhá pravda,
// D1). nil seam, chyba čítania alebo chýbajúci kľúč ⇒ "" ⇒ šablóna „—".
type VerdictBandProvider interface {
	InvestigationBands(ctx context.Context, now time.Time, investigationIDs []string) (map[string]string, error)
}

// guiFillVerdictBands — doplní band k verdiktným riadkom z voliteľného seamu:
// jeden dotaz pre všetky riadky (žiadne N+1 na riadok). Chyba čítania alebo
// nulový seam ⇒ band ostáva "" a riadok úprimne ukáže „—" (D3, rovnaký režim
// ako nil signálový seam statusbandu).
func (s *Server) guiFillVerdictBands(ctx context.Context, rows []guiVerdictRow) {
	if s.verdictBands == nil || len(rows) == 0 {
		return
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	bands, err := s.verdictBands.InvestigationBands(ctx, s.now().UTC(), ids)
	if err != nil {
		return
	}
	for i := range rows {
		rows[i].Band = bands[rows[i].ID]
	}
}

// guiVerdictRows — prvých N (guiVerdictRowsLimit) dokončených investigácií ako
// verdict riadky; zoznam je už zoradený FinishedAt DESC v guiRecentlyFinished
// (žiadne druhé triedenie, 0 nových query).
func guiVerdictRows(rows []InvestigationRow) []guiVerdictRow {
	if len(rows) == 0 {
		return nil
	}
	out := make([]guiVerdictRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, guiVerdictRow{
			ID: r.ID, Verdict: r.RootCauseStatus, Sentence: guiVerdictSentence(r), FinishedAt: r.FinishedAt,
		})
		if len(out) == guiVerdictRowsLimit {
			break
		}
	}
	return out
}

// guiVerdictSentence — jednoriadková veta verdiktu z polí, ktoré seam nesie
// (plný text reportu je len v detaile investigácie): zastavenie > verifier
// verdikt > data-limited > klaster. Nikdy nevymýšľa text — poradie berie
// najkonkrétnejší dostupný fakt.
func guiVerdictSentence(r InvestigationRow) string {
	switch {
	case r.StallReason != "":
		return "paused: " + r.StallReason
	case r.VerifierVerdict != "":
		return "verifier: " + r.VerifierVerdict
	case r.DataLimited:
		return "data-limited — input data missing"
	default:
		return "cluster " + guiTrunc(r.ProblemClusterID, 20)
	}
}

// guiFirstRows — prvých n riadkov (legacy Recently finished karta ostáva na 5,
// kým verdict zoznam berie 10 z toho istého fetchu).
func guiFirstRows(rows []InvestigationRow, n int) []InvestigationRow {
	if len(rows) <= n {
		return rows
	}
	return rows[:n]
}

// guiRecentlyFinished — dokončené („recently finished", D7, §5.1)
// investigácie: ListInvestigations pre každý terminálny stav, zlúčené a
// triedené zostupne podľa FinishedAt (potom UUIDv7 ID ako tiebreak), cap
// guiRecentlyFinishedLimit. Stav, ktorého volanie zlyhá, sa preskočí (úprimne
// parciálne, mirror guiRunningInvestigations). Nil seam ⇒ nil.
//
// Terminálne stavy = kanonická množina {reported, failed, canceled, closed}
// (guiTerminalInvestigationStates): zhodná s investigate.State.Terminal() aj
// api stateTerminal (stream_mapper.go:93) rozšírená o closed, kde sa odvodzuje
// terminál na verdict (guiVerdictDisplay, gui_investigation.go:117). `reported`
// je prechodový stav — okamžitý housekeeping sweep po uložení reportu (<1.5 s,
// #140) ho prevedie na `closed`, takže reported nikdy nevydrží do čítania GUI;
// closed je reálne konečné stavisko dokončených investigations (frozen spec v2
// l.50 + state.go:96-101 prekryté #140). Bez closed by väčšina dokončených
// zostala neviditeľná (sedia v closed, nie reported). Okno „since" = now −
// guiRecentlyFinishedSinceDays (align so sparkline oknom, §5.1).
//
// Interpretácia: FinishedAt môže byť nulový (failed/canceled bez reportu) —
// triedenie je voči nemu bezpečné (nulový čas = najstarší) a zobrazenie ho
// nil-stráži (guiTime ⇒ „—", pitfall note).
func (s *Server) guiRecentlyFinished(ctx context.Context) []InvestigationRow {
	if s.investigations == nil {
		return nil
	}
	var out []InvestigationRow
	since := s.now().UTC().AddDate(0, 0, -guiRecentlyFinishedSinceDays)
	for _, state := range guiTerminalInvestigationStates {
		rows, err := s.investigations.ListInvestigations(ctx, InvestigationListQuery{
			State: state, Since: since, Limit: guiVerdictRowsLimit + 1,
		})
		if err != nil {
			continue // stav preskočený — úprimne parciálne
		}
		out = append(out, rows...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].FinishedAt.Equal(out[j].FinishedAt) {
			return out[i].FinishedAt.After(out[j].FinishedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > guiVerdictRowsLimit {
		out = out[:guiVerdictRowsLimit]
	}
	return out
}

// ----  (UI-16): statusband + systemState (dátová vrstva) ----------

// Prahy a stavy statusbandu. Prah čerstvosti je JEDNA laditeľná
// konštanta (decision record-001 bod 2, 30 min): NEZNÁMY = dáta staršie ako prah
// alebo žiadne dáta — nedostatok dát NIE JE OK. Ladenie je rozhodnutie majiteľa
// po review, preto konštanta, nie rozptýlené literály.
const (
	// systemStateFreshnessThreshold — vek najnovšej dátovej stopy, po ktorom je
	// stav NEZNÁMY („staršie ako prah" = striktne väčšie, rovnosť ešte prejde).
	systemStateFreshnessThreshold = 30 * time.Minute
	// systemStateExpiryWindow — KRITICKÉ pri najbližšej expirácii < 24 h.
	systemStateExpiryWindow = 24 * time.Hour
	// Stavy sú VERBATIM text #301 (test_71 ich hľadá v HTML).
	systemStateUnknown  = "UNKNOWN"
	systemStateCritical = "CRITICAL"
	systemStateAwaiting = "WAITING FOR DECISION"
	systemStateOK       = "OK"
)

// systemStateInputs — vstupy deterministického pravidla stavu.
// Všetko sú čísla/časy, ktoré payload už má — pravidlo je preto čistá funkcia
// testovateľná tabuľkou bez DB (AK TestSystemStateDeterministicRule).
type systemStateInputs struct {
	// HasData — existuje vôbec nejaký dátový riadok (false ⇒ NEZNÁMY).
	HasData bool
	// DataAge — vek najnovšej dátovej stopy (now − MAX(last_seen)).
	DataAge time.Duration
	// NearestExpiry — najbližšia expirácia pending fronty; nulová = žiadna TTL
	// položka (nepočíta sa ako KRITICKÉ).
	NearestExpiry time.Time
	// P1WithoutInvestigation — aktívne P1 bez akejkoľvek investigácie.
	P1WithoutInvestigation int
	// ReviewPending — pending body fronty revízie (rozhodnutie čaká na človeka).
	ReviewPending int64
	// Now — referencia pre expiračné okno (pitfall note: čas parametrom).
	Now time.Time
}

// systemState — deterministické pravidlo stavu systému (precedencia
// VERBATIM zo špecifikácie, žiadna vetva sa nesmie prehodiť):
//
//  1. NEZNÁMY — dáta staršie ako prah čerstvosti ALEBO žiadne dáta
//     (nedostatok dát ≠ OK);
//  2. KRITICKÉ — najbližšia expirácia < 24 h ALEBO P1 bez investigácie;
//  3. ČAKÁ NA ROZHODNUTIE — pending fronty > 0;
//  4. OK — inak.
func systemState(in systemStateInputs) string {
	if !in.HasData || in.DataAge > systemStateFreshnessThreshold {
		return systemStateUnknown
	}
	if !in.NearestExpiry.IsZero() && in.NearestExpiry.Sub(in.Now) < systemStateExpiryWindow {
		return systemStateCritical
	}
	if in.P1WithoutInvestigation > 0 {
		return systemStateCritical
	}
	if in.ReviewPending > 0 {
		return systemStateAwaiting
	}
	return systemStateOK
}

// guiSystemStateTooltip — vysvetlenie pravidla v tooltipe stavu (#301: „Go func
// + tooltip"): operátor musí vidieť PREČO je stav taký, aký je — vrátane prahu
// čerstvosti a poradia pravidiel. Poradie v texte = poradie precedencie.
func guiSystemStateTooltip() string {
	return fmt.Sprintf("System state (rule order): UNKNOWN = data older than %d min or no data (lack of data ≠ OK); "+
		"CRITICAL = nearest expiry < 24 h or P1 without an investigation; "+
		"WAITING FOR DECISION = review queue pending > 0; OK = otherwise.",
		int(systemStateFreshnessThreshold.Minutes()))
}

// DashboardSignals — api DTO signálov statusbandu (UI-16). Nulové
// hodnoty = prázdna populácia (pitfall note), „žiadne dáta" rozlišuje
// HasProblems. InvestigationStates seam nenesie do UI-16 — je to forward pole
// pre UI-17 funnel dneška (R6: ten istý snapshot, žiadna druhá transakcia).
type DashboardSignals struct {
	HasProblems            bool
	NewestLastSeen         time.Time
	NearestReviewExpiry    time.Time
	P1WithoutInvestigation int64
	TopService             string
	TopServiceCount        int64
	TopServiceCount24h     int64
	VerdictsToday          int64
	VerdictMix             map[string]int64
	InvestigationStates    map[string]int64
	// Funnel dneška (UI-17) — stage COUNT-y z TOHO ISTÉHO snapshotu
	// (R6): orbit_event dnes · problem_cluster dnes · problem_instance dnes ·
	// investigation dokončené dnes. Verdikty stage = VerdictsToday (súčet mixu
	// vzniká v tej istej transakcii, preto sa rovná konštrukciou).
	OrbitToday    int64
	ClustersToday int64
	ProblemsToday int64
	FinishedToday int64
}

// DashboardSignalsProvider — čítací seam signálov statusbandu.
// Implementuje ho čítací repozitár problémov v kompozičnom koreni (api nesmie
// importovať store, §4.5). nil seam ⇒ statusband NEZNÁMY (D3).
type DashboardSignalsProvider interface {
	DashboardSignals(ctx context.Context, now time.Time) (DashboardSignals, error)
}

// guiStatusbandData — payload statusbandu: sedem položiek
// (stav · review pending + najbližšia expirácia · nové/24h s trendom · AI krok ·
// najviac zasiahnutá služba s deltou 24 h · degradované deps · čerstvosť dát)
// + P-band počty a verdikty dnes pre KPI riadok 5. Žiadna business logika
// v šablóne — všetko derivuje server (tokens nižšie).
type guiStatusbandData struct {
	SystemState        string
	SystemStateTooltip string
	// Review pending — tá istá hodnota ako nav badge (guiNavCountsFrom):
	// jeden COUNT(*), žiadna druhá kópia počtu fronty (D3).
	ReviewPending      int64
	ReviewPendingKnown bool
	// NearestExpiry — najbližšia expirácia pending fronty (nulová = žiadna TTL).
	// NearestExpiryIn — jej vzdialenosť od „teraz" (relatívny token; absolútny
	// čas drží NearestExpiry, aby render nezávisel od hodín počas behu).
	NearestExpiry   time.Time
	NearestExpiryIn time.Duration
	// Nové/24h s trendom — z BandCounts D2 okien (P1 nové vs predchádzajúce).
	New24h  int
	Prev24h int
	// AI krok — bežiace investigácie (investigating-only, #172 seam) + posledný
	// dokončený verdict („posledná").
	RunningCount int
	LastVerdict  string
	// Najviac zasiahnutá služba (anchor type='svc' z P1+P2, D1) + 24h delta.
	TopService      string
	TopServiceCount int
	TopServiceDelta int
	// DegradedDeps — počet závislostí v stave degraded/down (health seam).
	DegradedDeps int
	// Čerstvosť dát — vek najnovšej dátovej stopy; DataKnown=false ⇒ „—".
	DataAge   time.Duration
	DataKnown bool
	// P-band počty pre KPI riadok 5 — TIE ISTÉ hodnoty ako BandCounts (UI-6),
	// žiadna druhá klasifikácia (D1).
	P1, P2, P3, P4, Total int
	// Verdikty dnes (+ mix) — COUNT reportov v DNES okne z R6 snapshotu.
	VerdictsToday int
	VerdictMix    map[string]int64
	// P1WithoutInvestigation — vstup pravidla KRITICKÉ (nesie sa pre testy
	// pravdivosti, v tokenoch sa nezobrazuje).
	P1WithoutInvestigation int
	// Tokens — hotové tokeny pre šablónu (text + horúci príznak). Plní ich
	// guiStatusband() z guiStatusbandTokens — šablóna neskladá text ani farbu
	// sama, takže budget Σ ≤ 12 čísel je merateľný na jednom mieste.
	Tokens []guiStatusbandToken
	// StateClass — stavová trieda rámu pásu (UI-21): sb-ok / sb-warn /
	// sb-crit podľa deterministického stavu systému (#301). Nemeni tokeny ani
	// text — trieda nesie LEN farbu rámu (prototyp v1.2: .statusband.sb-warn).
	StateClass string
}

// guiStatusbandToken — jeden token statusbandu: text + horúci príznak farby
// ("" neutrál, "critical" červená, "review" zlatá). AK #301: ≤ 2 horúce farby.
type guiStatusbandToken struct {
	Text string
	Hot  string
}

// guiStatusbandTokenViews — poskladá tokeny z JEDINÉHO zdroja textu
// (guiStatusbandTokens) a pridá horúci príznak: stav KRITICKÉ = červená,
// pending > 0 = zlatá; ostatných päť položiek ostáva neutrálnych.
func guiStatusbandTokenViews(d guiStatusbandData) []guiStatusbandToken {
	texts := guiStatusbandTokens(d)
	out := make([]guiStatusbandToken, 0, len(texts))
	for i, t := range texts {
		out = append(out, guiStatusbandToken{Text: t, Hot: guiStatusbandTokenHot(i, d)})
	}
	return out
}

// guiStatusbandTokenHot — horúca farba podľa poradia tokenu (#301): 0 = stav
// (červená len pri KRITICKÉ), 1 = review pending (zlatá len pri pending > 0).
func guiStatusbandTokenHot(i int, d guiStatusbandData) string {
	switch {
	case i == 0 && d.SystemState == systemStateCritical:
		return "critical"
	case i == 1 && d.ReviewPendingKnown && d.ReviewPending > 0:
		return "review"
	default:
		return ""
	}
}

// guiStatusbandTokens — JEDINÝ zdroj textu statusbandu: vracia sedem položiek
// v poradí #301. Šablóna ich len vykreslí, test počíta číselné tokeny na TOM
// ISTOM zozname (Σ ≤ 12, AK #301) — keby ich šablóna skladala sama, budget by
// nebol merateľný.
func guiStatusbandTokens(d guiStatusbandData) []string {
	state := d.SystemState
	if state == "" {
		state = systemStateUnknown
	}
	return []string{"state: " + state, guiStatusbandReviewToken(d), guiStatusbandNewToken(d),
		guiStatusbandAIToken(d), guiStatusbandServiceToken(d), guiStatusbandDepsToken(d), guiStatusbandFreshnessToken(d)}
}

// guiStatusbandReviewToken — „Review pending + najbližšia expirácia". Neznámy
// počet = „—" (nikdy falošná nula, D3); bez TTL položky = „bez TTL".
func guiStatusbandReviewToken(d guiStatusbandData) string {
	pending := "—"
	if d.ReviewPendingKnown {
		pending = strconv.FormatInt(d.ReviewPending, 10)
	}
	expiry := "no TTL"
	if !d.NearestExpiry.IsZero() {
		expiry = "nearest expiry " + guiStatusbandDuration(d.NearestExpiryIn)
	}
	return "Review " + pending + " · " + expiry
}

// guiStatusbandNewToken — nové/24 h s trendom (D2 okná P1 z BandCounts).
func guiStatusbandNewToken(d guiStatusbandData) string {
	return fmt.Sprintf("new %d / 24 h (prev. %d)", d.New24h, d.Prev24h)
}

// guiStatusbandAIToken — AI krok: koľko beží + posledná dokončená verdikt.
func guiStatusbandAIToken(d guiStatusbandData) string {
	last := "—"
	if d.LastVerdict != "" {
		last = d.LastVerdict
	}
	return fmt.Sprintf("AI: running %d · latest %s", d.RunningCount, last)
}

// guiStatusbandServiceToken — najviac zasiahnutá služba P1+P2 s 24h deltou;
// prázdna služba = „—" (úprimná absencia, žiadna vymyslená služba).
func guiStatusbandServiceToken(d guiStatusbandData) string {
	if d.TopService == "" {
		return "service —"
	}
	return fmt.Sprintf("service %s %d (+%d / 24 h)", d.TopService, d.TopServiceCount, d.TopServiceDelta)
}

// guiStatusbandDepsToken — degradované závislosti (health seam).
func guiStatusbandDepsToken(d guiStatusbandData) string {
	return fmt.Sprintf("degraded deps %d", d.DegradedDeps)
}

// guiStatusbandFreshnessToken — čerstvosť dát; neznáme dáta = „—".
func guiStatusbandFreshnessToken(d guiStatusbandData) string {
	if !d.DataKnown {
		return "data —"
	}
	return "data before " + guiStatusbandDuration(d.DataAge)
}

// guiStatusbandDuration — ľudský tvar trvania s JEDNÝM číslom (číselný budget
// AK #301): < 90 min ⇒ minúty, inak hodiny, ≥ 48 h ⇒ dni.
func guiStatusbandDuration(d time.Duration) string {
	switch {
	case d < 0:
		return "0 min"
	case d < 90*time.Minute:
		return strconv.Itoa(int(d.Minutes())) + " min"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + " h"
	default:
		return strconv.Itoa(int(d.Hours()/24)) + " d"
	}
}

// statusbandNumericTokenCount — počet číselných tokenov v texte statusbandu
// (AK #301: Σ ≤ 12). Token = súvislý beh ASCII číslic; „24 h" je jeden token.
func statusbandNumericTokenCount(tokens []string) int {
	n, inNumber := 0, false
	for _, tok := range tokens {
		for _, r := range tok {
			if r >= '0' && r <= '9' {
				if !inNumber {
					n++
					inNumber = true
				}
				continue
			}
			inNumber = false
		}
		inNumber = false // token hranica: číslo sa nesmie zlepiť cez položky
	}
	return n
}

// guiStatusband — zostaví statusband z už prítomného payloadu + signálového
// seamu (#301): P-bandy z BandCounts (D1, tá istá hodnota ako UI-6 KPI),
// review pending z fronty revízie (jeden COUNT), zvyšok zo signálového seamu.
// nil seam ⇒ DataKnown=false a P1WithoutInvestigation=0 ⇒ stav NEZNÁMY
// (nedostatok dát ≠ OK).
//
// Vracia AJ surový signál (#302/UI-17): funnel dneška kreslí stage COUNT-y
// z TOHO ISTÉHO snapshotu, takže dashboard otvorí práve jednu REPEATABLE READ
// transakciu (R6) — druhé čítanie by bolo druhé okno.
func (s *Server) guiStatusband(ctx context.Context, d *guiDashboardData) (guiStatusbandData, DashboardSignals, bool) {
	sb := guiStatusbandData{SystemStateTooltip: guiSystemStateTooltip(), DataKnown: false}
	now := s.now().UTC()
	if d.Bands != nil {
		sb.P1, sb.P2, sb.P3, sb.P4, sb.Total = d.Bands.P1, d.Bands.P2, d.Bands.P3, d.Bands.P4, d.Bands.Total
		sb.New24h, sb.Prev24h = d.Bands.P1New24h, d.Bands.P1Prev24h
	}
	nav := guiNavCountsFrom(ctx, s.reviewQueue)
	sb.ReviewPending, sb.ReviewPendingKnown = nav.ReviewPending, nav.ReviewKnown
	sb.RunningCount = len(d.Investigating)
	if len(d.RecentlyFinished) > 0 {
		sb.LastVerdict = d.RecentlyFinished[0].RootCauseStatus
	}
	sb.DegradedDeps = guiDegradedDeps(s.health)
	sig, known := s.dashboardSignalsSnapshot(ctx, now)
	guiStatusbandFillSignals(now, &sb, sig, known)
	sb.SystemState = systemState(systemStateInputs{
		HasData:                sb.DataKnown,
		DataAge:                sb.DataAge,
		NearestExpiry:          sb.NearestExpiry,
		P1WithoutInvestigation: sb.P1WithoutInvestigation,
		ReviewPending:          reviewPendingForRule(sb),
		Now:                    now,
	})
	sb.StateClass = guiStatusbandStateClass(sb.SystemState)
	// Tokeny pre šablónu až po stave — hot príznak prvého tokenu visí na ňom.
	sb.Tokens = guiStatusbandTokenViews(sb)
	return sb, sig, known
}

// guiStatusbandStateClass — mapovanie deterministického stavu (#301) na
// stavovú triedu rámu pásu (UI-21): OK → sb-ok, ČAKÁ NA ROZHODNUTIE
// → sb-warn, KRITICKÉ → sb-crit. NEZNÁMY stav triedu nemá — nevedomosť nemá
// farbu (D3: nedostatok dát sa nesmie tváriť ako OK ani ako kritický).
func guiStatusbandStateClass(state string) string {
	switch state {
	case systemStateOK:
		return "sb-ok"
	case systemStateAwaiting:
		return "sb-warn"
	case systemStateCritical:
		return "sb-crit"
	default:
		return ""
	}
}

// reviewPendingForRule — pravidlo ČAKÁ NA ROZHODNUTIE stojí na známom počte;
// neznámy počet (seam chýba) sa nesmie tváriť ako 0 pre pravidlo — ale ani ako
// pending > 0 (to by bol vymyslený stav). Preto 0 a stav rozhodne čerstvosť.
func reviewPendingForRule(sb guiStatusbandData) int64 {
	if !sb.ReviewPendingKnown {
		return 0
	}
	return sb.ReviewPending
}

// dashboardSignalsSnapshot — JEDINÉ čítanie signálového seamu prehľadu (R6):
// statusband aj funnel dneška (#302) z neho kreslia. nil seam alebo chyba
// čítania ⇒ known=false a volajúci kreslia úprimné „—" (D3), nikdy falošnú nulu.
func (s *Server) dashboardSignalsSnapshot(ctx context.Context, now time.Time) (DashboardSignals, bool) {
	if s.signals == nil {
		return DashboardSignals{}, false
	}
	sig, err := s.signals.DashboardSignals(ctx, now)
	if err != nil {
		return DashboardSignals{}, false
	}
	return sig, true
}

// guiStatusbandFillSignals — naplní signálové polia statusbandu zo snapshotu
// (neznámy snapshot ⇒ polia ostávajú nulové a DataKnown=false, D3).
func guiStatusbandFillSignals(now time.Time, sb *guiStatusbandData, sig DashboardSignals, known bool) {
	if !known {
		return
	}
	sb.DataKnown = sig.HasProblems
	if sig.HasProblems {
		sb.DataAge = now.Sub(sig.NewestLastSeen)
	}
	sb.NearestExpiry = sig.NearestReviewExpiry
	// NearestExpiryIn — relatívny token „najbližšia expirácia X" (#301 bod 2).
	// Bez tohto priradenia pole zostáva nulové a pás VŽDY tvrdí „0 min" (defekt
	// nájdený na živom stacku IMPL-3a: DB mala MIN(expires_at) +176 min, pás
	// písal 0 min; Go unit testy pole plnili ručne, takže dieru nevideli).
	if !sb.NearestExpiry.IsZero() {
		sb.NearestExpiryIn = sb.NearestExpiry.Sub(now)
	}
	sb.P1WithoutInvestigation = int(sig.P1WithoutInvestigation)
	sb.TopService = sig.TopService
	sb.TopServiceCount = int(sig.TopServiceCount)
	sb.TopServiceDelta = int(sig.TopServiceCount - sig.TopServiceCount24h)
	sb.VerdictsToday = int(sig.VerdictsToday)
	sb.VerdictMix = sig.VerdictMix
}

// guiDegradedDeps — počet závislostí v stave degraded/down (health seam).
// „unknown" sa nepočíta ako degradovaný — nevedomosť nie je výpadok (D3).
func guiDegradedDeps(h HealthStatusProvider) int {
	if h == nil {
		return 0
	}
	n := 0
	for _, dep := range h.HealthStatus().Deps {
		if dep.State == "degraded" || dep.State == "down" {
			n++
		}
	}
	return n
}

// ---- GET /problems — zoznam -------------------------------------------------

// handleGUIProblems — GET /problems (viewer+). Server-metóda (má seam). Viaže
// query parametre (zrkadlo parseProblemListQuery validáciu), volá ListProblems,
// podpisuje next-cursor a vykreslí pohľad aj pri prázdnom zozname. Neplatný
// band/since/limit/sort ⇒ HTML 400 stránka s Err (nie problem+json, GUI je
// HTML-first). Chyba seamu ⇒ degradované prázdne Rows (200).
func (s *Server) handleGUIProblems(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["problems"])
	if !ok {
		return
	}
	plq, filters, fp, perr := s.parseGUIProblemQuery(r)
	if perr != "" {
		data.Payload = guiProblemsData{Filters: filters, Err: perr}
		vr.renderStatus(w, "problems", http.StatusBadRequest, data)
		return
	}
	data.Payload = s.guiProblemsPayload(r.Context(), plq, filters, fp)
	// ?sel={id} (UI-9): výber z URL (hx-push-url z riadku) ⇒ zoznam sa
	// renderuje S OTVORENÝM panelom — F5/Back zachová filtre aj výber (P-2).
	// Neplatný/nekanonický {id} ⇒ panel zatvorený, zoznam sa renderuje ďalej.
	data.Panel = s.guiProblemPanelFor(r.Context(), data.Level, strings.TrimSpace(r.URL.Query().Get("sel")))
	vr.render(w, "problems", data)
}

// guiSegmentQuery — viazanie segmentových parametrov zoznamu problémov (issue
// #293): band je kanonické meno segment chipu, priority je legacy alias z P2
// formulára — prijmú sa obe, band má prednosť; prázdne okno padá na D2 default
// 7d. Vydelené z parseGUIProblemQuery, aby telo funkcie ostalo pod funlen
// limitom 50 riadkov (advisory gate, pipeline 5028/5029).
func guiSegmentQuery(q url.Values) (band, window string) {
	band = strings.TrimSpace(q.Get("band"))
	if band == "" {
		band = strings.TrimSpace(q.Get("priority"))
	}
	window = strings.TrimSpace(q.Get("time"))
	if window == "" {
		window = defaultProblemWindow // D2 default 7d
	}
	return band, window
}

// guiProblemPanelFor — bočný panel pre {id} (UI-9): stavba je TÁ ISTÁ
// cesta ako deep-link detail (guiProblemDetailPayload), takže panel na zozname
// a detail stránka nikdy neukazujú iné dáta. Prázdny/nekanonický {id} alebo
// neexistujúci problém ⇒ zatvorený panel (zoznam sa nesmie zľahnúť na zlom sel).
func (s *Server) guiProblemPanelFor(ctx context.Context, level int, id string) guiProblemPanelData {
	if id == "" || !isCanonicalUUIDText(id) {
		return guiProblemPanelData{}
	}
	detail, status := s.guiProblemDetailPayload(ctx, id)
	if status != http.StatusOK {
		return guiProblemPanelData{}
	}
	return guiProblemPanelData{Level: level, Detail: detail}
}

// parseGUIProblemQuery — viazanie + validácia query parametrov GET /problems
// (zrkadlo parseProblemListQuery: poradie limit → sort → band → since →
// cursor je súčasť kontraktu). Na rozdiel od API vracia HTML-first chybový
// text (Err) namiesto problem+json a surové filtre späť (echo-back). Vracia
// ProblemListQuery s Limit=limit+1 (sentinel) a odtlačok fp pre next-cursor.
func (s *Server) parseGUIProblemQuery(r *http.Request) (ProblemListQuery, guiProblemFilters, string, string) {
	q := r.URL.Query()
	band, window := guiSegmentQuery(q)
	f := guiProblemFilters{
		State: strings.TrimSpace(q.Get("state")), Flow: strings.TrimSpace(q.Get("flow")),
		EntityHost: strings.TrimSpace(q.Get("entity_host")), EntityIP: strings.TrimSpace(q.Get("entity_ip")),
		Band: band, Since: strings.TrimSpace(q.Get("since")),
		Sort: strings.TrimSpace(q.Get("sort")),
		Time: window, Review: q.Get("review") == "1",
	}
	limit := defaultReadLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := parseReadLimit(raw)
		if err != nil {
			return ProblemListQuery{}, f, "", "limit: " + err.Error()
		}
		limit, f.Limit = n, n
	}
	sortParam, err := ParseSort(defaultProblemSort, sortableProblemFields)
	if f.Sort != "" {
		sortParam, err = ParseSort(f.Sort, sortableProblemFields)
	}
	if err != nil {
		return ProblemListQuery{}, f, "", "sort: " + err.Error()
	}
	if f.Band != "" && !validProblemBand(f.Band) {
		return ProblemListQuery{}, f, "", fmt.Sprintf("unknown priority band %q", f.Band)
	}
	if !validProblemWindow(f.Time) {
		// Prefix „time:" je súčasť HTML-first chybového kontraktu (rovnaká
		// konvencia ako „since:" nižšie) — operátor vidí, ktorý parameter zlyhal.
		return ProblemListQuery{}, f, "", fmt.Sprintf("time: unknown time window %q (want dnes|24h|7d|all)", f.Time)
	}
	since, err := parseReadTimeParam(guiNormalizeSinceParam(f.Since), "since")
	if err != nil {
		return ProblemListQuery{}, f, "", "since: " + err.Error()
	}
	fp := problemsCursorFP(problemsCursorFPInput{
		State: f.State, Flow: f.Flow, EntityHost: f.EntityHost, EntityIP: f.EntityIP,
		Band: f.Band, Since: since, Sort: sortParam, TimeWindow: f.Time, ReviewOnly: f.Review,
	})
	rawCursor := strings.TrimSpace(q.Get("cursor"))
	after, err := s.bindGUIProblemCursor(rawCursor, fp, &f)
	if err != nil {
		return ProblemListQuery{}, f, "", "cursor: " + err.Error()
	}
	plq := ProblemListQuery{
		State: f.State, Flow: f.Flow, EntityHost: f.EntityHost, EntityIP: f.EntityIP,
		Band: f.Band, Since: since, Now: s.now().UTC(),
		TimeWindow: f.Time, ReviewOnly: f.Review,
		Ascending: !sortParam.Desc, Limit: limit + 1, After: after,
	}
	return plq, f, fp, ""
}

// bindGUIProblemCursor — cursor vetva parseGUIProblemQuery vydelená, aby telo
// parsera ostalo pod funlen limitom (rovnaký dôvod ako guiSegmentQuery).
// Dekóduje cursor proti fp filtra a až PO úspechu nastaví f.Cursor — poll URL
// wrappera #problems-list tak nesie potvrdený cursor ZOBRAZENEJ strany
// (15 s refresh = tá istá strana). Chybová vetva f.Cursor nechá
// prázdny, takže poll z neplatného cursora žiada prvú stranu (self-heal).
func (s *Server) bindGUIProblemCursor(raw, fp string, f *guiProblemFilters) (*ReadCursor, error) {
	after, err := s.decodeReadCursor(raw, fp)
	if err != nil {
		return nil, err
	}
	f.Cursor = raw
	return after, nil
}

// guiProblemsPayload — spoločný build zoznamu problémov pre plnú view
// (GET /problems) aj polling fragment (GET /partials/problems, P3
// S4) — jedna cesta, aby sa obe renderovali z tých istých dát. Rows: chyba
// seamu ⇒ nil (úprimná absencia, pohľad sa renderuje); chip počty + „zobrazených
// X z N" dopočíta guiProblemsChips (D3).
func (s *Server) guiProblemsPayload(ctx context.Context, plq ProblemListQuery,
	filters guiProblemFilters, fp string) guiProblemsData {
	payload := guiProblemsData{Filters: filters}
	if s.problems != nil {
		rows, err := s.problems.ListProblems(ctx, plq)
		if err == nil {
			page, hasMore := pageFromSentinel(rows, plq.Limit-1)
			payload.Rows = page
			lastPos := lastRowKeysetPosition(hasMore, page, func(row ProblemRow) string {
				return encodeKeysetPosition(row.FirstSeen, row.ID)
			})
			if next, ok := s.nextCursorPtr(hasMore, lastPos, fp); ok && next != nil {
				payload.NextCursor = *next
			}
		}
		// err != nil → Rows ostávajú nil (úprimná absencia), pohľad sa renderuje
	}
	s.guiProblemsChips(ctx, plq, &payload)
	return payload
}

// guiProblemsChips — pravdivé počty segment chipov a text „zobrazených X z N"
// (D3). Jeden grupovaný count dotaz na render (ChipCounts), žiadne
// N dotazov a žiadne len(rows) premietnuté do čísla (K-8). Chyba seamu ⇒ Chips
// nil (šablóna vykreslí „—", nie falošnú nulu).
func (s *Server) guiProblemsChips(ctx context.Context, plq ProblemListQuery, payload *guiProblemsData) {
	payload.Shown = len(payload.Rows)
	if s.problems == nil {
		return
	}
	c, err := s.problems.ChipCounts(ctx, plq.Now, plq.TimeWindow, plq.ReviewOnly)
	if err != nil {
		return
	}
	payload.Chips = &c
	payload.Total = guiProblemsSelectionTotal(c, plq)
	if payload.NextCursor != "" && payload.Total > payload.Shown {
		payload.More = payload.Total - payload.Shown
	}
}

// guiProblemsSelectionTotal — počet riadkov aktuálneho segmentu (N v „zobrazených
// X z N"): band > ⚑ > všetko. Band aj review počty nesú ten istý review filter,
// takže N sa vždy rovná počtu, ktorý by zoznam s tým istým filtrom vrátil.
func guiProblemsSelectionTotal(c ProblemChipCounts, plq ProblemListQuery) int {
	switch {
	case plq.Band == "P1":
		return c.P1
	case plq.Band == "P2":
		return c.P2
	case plq.Band == "P3":
		return c.P3
	case plq.Band == "P4":
		return c.P4
	case plq.ReviewOnly:
		return c.Review
	default:
		return c.Total
	}
}

// ---- GET /problems/{id} — detail --------------------------------------------

// handleGUIProblemDetail — GET /problems/{id} (viewer+). Server-metóda:
// kanonický UUID {id} (pathCanonicalID, 400 pri nekanonickom), GetProblem ⇒
// 404 HTML stránka ak neznámy, inak detail + korelačná kopa (problemClusters
// zrkadlo) + posledných N výskytov (anomalies.ListOccurrences DESC, zrkadlo
// handleProblemDetail). Nil anomalies seam ⇒ Occurrences nil (detail sa renderuje).
func (s *Server) handleGUIProblemDetail(w http.ResponseWriter, r *http.Request) {
	vr := s.guiViewRenderer
	data, ok := vr.guiGuard(w, r, guiViewMinRole["problems"])
	if !ok {
		return
	}
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return // 400 už zapísané (nekanonický UUID)
	}
	payload, status := s.guiProblemDetailPayload(r.Context(), id)
	if payload.RedirectTo != "" {
		http.Redirect(w, r, payload.RedirectTo, http.StatusFound)
		return
	}
	data.Payload = payload
	panel := guiProblemPanelData{Level: data.Level, Detail: payload}
	if guiIsHTMXRequest(r) {
		// Dual-mode (UI-9, pattern): htmx dostane LEN panel
		// (swap do #detail-panel), nie celú stránku. Status ostáva úprimný.
		vr.renderDetailPanelFragment(w, status, panel)
		return
	}
	data.Panel = panel
	vr.renderStatus(w, "problem_detail", status, data)
}

// guiProblemDetailPayload — jadro detailu (GetProblem) + sekundárne seamy
// (kopy, výskyty, ukotvenia). GetProblem chyba ⇒ 500, neznámy ⇒ 404 (HTML
// stránka s Err). Kopy/výskyty/ukotvenia sa pri chybe degradujú (úprimne
// parciálne), lebo sú to sekundárne časti detailu — jadro (Problem) už máme.
func (s *Server) guiProblemDetailPayload(ctx context.Context, id string) (guiProblemDetailData, int) {
	d := guiProblemDetailData{}
	if s.problems == nil {
		d.Err = "problem data unavailable"
		return d, http.StatusNotFound
	}
	row, found, err := s.problems.GetProblem(ctx, id)
	if err != nil {
		d.Err = "problem could not be read"
		return d, http.StatusInternalServerError
	}
	if !found {
		return s.guiProblemMissingPayload(ctx, id)
	}
	d.Problem = &row
	if a, aerr := decodeAnchors(row.Anchors); aerr == nil {
		d.Anchors = anchorsToDTO(a)
	}
	if clusters, cerr := s.problemClustersGUI(ctx, id); cerr == nil {
		d.Clusters = clusters
	} else {
		d.Err = firstGUIMsg(d.Err, "clusters could not be read")
	}
	if occ, oerr := s.guiProblemOccurrences(ctx, row.Fingerprint); oerr == nil {
		d.Occurrences = occ
	} else {
		d.Err = firstGUIMsg(d.Err, "occurrences could not be read")
	}
	// Investigations history (D5, §5.3): zoznam investigácií viazaných
	// na kôp problému (join cez cluster_id). Kôp je 0..1 (problemClustersGUI),
	// takže stačí prvá nájdená kopa. ListInvestigations{ProblemID} = GUI-path-only
	// (pattern), ten istý seam čo guiRecentlyFinished. Prázdne ⇒
	// sekcia „—", detail sa renderuje ďalej (nie 500).
	if len(d.Clusters) > 0 {
		d.Investigations = s.guiProblemInvestigations(ctx, d.Clusters[0].ID)
	}
	if len(d.Investigations) > 0 {
		last := d.Investigations[0]
		d.LastInvestigation = &last
		d.ReviewID = s.guiProblemPendingReviewID(ctx, d.Investigations)
	}
	return d, http.StatusOK
}

// guiProblemMissingPayload — vetva detailu, keď {id} nie je problem_instance
// breadcrumb /investigations/{id} linkuje /problems/{ProblemClusterID}
// (investigation_detail.html:76), ale tento route čítal LEN problem_instance ⇒
// každý cluster crumb končil 404. Fallback: {id} skúsime ako KÔP cez
// ClusterProblemIDs (= store ListMembers ORDER BY merged_at, problem_instance_id
// — deterministické poradie; žiadna nová „primary instance" sémantika) a
// presmerujeme na PRVÚ členskú inštanciu. Osirelá/zmazaná kopa aj neznáme ID ⇒
// úprimná 404 (žiadne tiché presmerovanie inam). Chyba čítania ⇒ 500 (nedá sa
// rozlíšiť neznáme od nedostupného ⇒ neklameme 404). Volajúci garantuje
// s.problems != nil (kontrola je v guiProblemDetailPayload pred GetProblem).
func (s *Server) guiProblemMissingPayload(ctx context.Context, id string) (guiProblemDetailData, int) {
	d := guiProblemDetailData{}
	members, err := s.problems.ClusterProblemIDs(ctx, id)
	if err != nil {
		d.Err = "problem could not be read"
		return d, http.StatusInternalServerError
	}
	if len(members) == 0 {
		d.Err = "problem not found"
		return d, http.StatusNotFound
	}
	d.RedirectTo = "/problems/" + members[0]
	return d, http.StatusFound
}

// guiProblemPendingReviewID — {review_id} pre ⚑ odkaz panela (UI-9)
// jediný existujúci čítací seam ReviewQueueControl.List (status pending) — žiadny
// nový endpoint ani nový store dotaz. Hľadá prvý pending bod, ktorý patrí niektorej
// z investigácií problému (ReviewQueueItem.InvestigationID). List je bounded
// (adaptérový limit), takže pri absencii zhody vráti "" — úprimná absencia;
// vymyslený review_id by poslal operátora na cudzí bod fronty.
func (s *Server) guiProblemPendingReviewID(ctx context.Context, invs []guiProblemInvestigationRow) string {
	if s.reviewQueue == nil || len(invs) == 0 {
		return ""
	}
	result, rerr := s.reviewQueue.List(ctx, ReviewQueueFilter{Status: reviewStatusPending})
	if rerr != nil {
		return ""
	}
	owned := make(map[string]struct{}, len(invs))
	for _, inv := range invs {
		owned[inv.ID] = struct{}{}
	}
	for _, item := range result.Items {
		if item.Status != reviewStatusPending {
			continue
		}
		if _, ok := owned[item.InvestigationID]; ok {
			return item.ID
		}
	}
	return ""
}

// guiProblemOccurrences — posledných N výskytov fingerprintu (anomalies seam,
// DESC — D4 „last occurrences"). Nil seam ⇒ prázdne (úprimná absencia, detail
// sa renderuje). Chyba ⇒ prázdne + chyba (degradované, nie 500).
func (s *Server) guiProblemOccurrences(ctx context.Context, fingerprint string) ([]occurrenceItemDTO, error) {
	if s.anomalies == nil {
		return nil, nil
	}
	rows, err := s.anomalies.ListOccurrences(ctx, fingerprint, OccurrenceListQuery{
		Limit: problemDetailLastOccurrences, Descending: true,
	})
	if err != nil {
		return nil, err
	}
	out := make([]occurrenceItemDTO, 0, len(rows))
	for _, o := range rows {
		out = append(out, toOccurrenceItemDTO(o))
	}
	return out, nil
}

// problemClustersGUI — kopy problému s veľkosťou a členmi (zrkadlo
// problemClusters z readhandlers.go, ale vracia guiClusterRow pre šablónu
// namiesto clusterDTO — N+1 zámerne, kôp je 0..1).
func (s *Server) problemClustersGUI(ctx context.Context, problemID string) ([]guiClusterRow, error) {
	rows, err := s.problems.ClustersForProblem(ctx, problemID, problemClusterLookupLimit)
	if err != nil {
		return nil, err
	}
	out := make([]guiClusterRow, 0, len(rows))
	for _, c := range rows {
		count, err := s.problems.ClusterMemberCount(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		members, err := s.problems.ClusterProblemIDs(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, guiClusterRow{ClusterRow: c, MemberCount: count, MemberIDs: members})
	}
	return out, nil
}

// ---- POST akcie: investigate + acknowledge (S4, mutujúce, editor+) ----------

// endpointGUIProblemInvestigate / endpointGUIProblemAcknowledge — auditové
// identifikátory GUI mutačných rout. Zámerne ODDELENÉ od api endpointov
// (endpointProblemInvestigate = "POST /api/v1/..."): GUI route sú MIMO /api/v1
// (F16), takže audit záznam musí niesť skutočnú GUI cestu, nie api-path (úprimný
// audit log, inak by hash/endpoint klamal že išlo o api volanie). Rovnaký dôvod
// ako endpointMuteRuleDelete ako PK (key, subject, endpoint).
const (
	endpointGUIProblemInvestigate    = "POST /problems/{id}/investigate"
	endpointGUIProblemAcknowledge    = "POST /problems/{id}/acknowledge"
	endpointGUIInvestigationFeedback = "POST /investigations/{id}/feedback"
	// (M7-fix P1): GUI povrch existujúceho cancel seamu. Rovnaký
	// dôvod ako endpointGUIInvestigationFeedback — reálna GUI cesta MIMO
	// /api/v1 (F16), takže audit záznam nesie ju, nie api-path
	// (endpointInvestigationCancel = "POST /api/v1/...").
	endpointGUIInvestigationCancel = "POST /investigations/{id}/cancel"
	// requirement config/admin GUI mutujúce route (GitLab #51, UC-13/14/15): všetky
	// MIMO /api/v1 (F16), takže audit záznam nesie skutočnú GUI cestu, nie
	// api-path (rovnaký úprimný dôvod ako endpointGUIProblem*).
	endpointGUIConfigPut        = "POST /config/{section}"
	endpointGUIConfigMuteCreate = "POST /config/mute-rules"
	endpointGUIConfigMuteDelete = "POST /config/mute-rules/{id}/delete"
	endpointGUIAdminRuntime     = "POST /admin/runtime"
	endpointGUIAdminMaintenance = "POST /admin/maintenance"
	endpointGUIAdminReprocess   = "POST /admin/reprocess"
	// review finding S5 review queue GUI mutujúce route (MIMO /api/v1, F16)
	// audit záznam nesie skutočnú GUI cestu, nie api-path (rovnaký úprimný
	// dôvod ako endpointGUIProblem*/endpointGUIAdmin*). UI-10 (LD3)
	// konsolidoval 4 akčné cesty (confirm/downgrade/reinvestigate/close) do
	// jednej /decide s akciou v tele a pridal /undo + /claim — audit tak vidí
	// JEDEN endpoint rozhodnutia (akcia je v payload hash-i tela).
	endpointGUIReviewQueueDecide = "POST /review-queue/{id}/decide"
	endpointGUIReviewQueueUndo   = "POST /review-queue/{id}/undo"
	endpointGUIReviewQueueClaim  = "POST /review-queue/{id}/claim"
	// review finding S6 quality GUI trigger (MIMO /api/v1, F16): audit
	// záznam nesie skutočnú GUI cestu, nie api-path (rovnaký úprimný dôvod
	// ako endpointGUIReviewQueue*/endpointGUIAdmin*).
	endpointGUIQualityArbitrationRun = "POST /quality/arbitration/run"
	// guiAckUnavailable — úprimný English banner pre nenasadený Acknowledge seam
	// (S1192: reťazec ×4, extrahovaný do konštanty).
	guiAckUnavailable = "acknowledge unavailable"
)

// endpointGUIDeadLetterRequeue — auditový identifikátor GUI DLQ requeue route
// (requirement S2, GitLab #176): MIMO /api/v1 (F16), takže audit záznam nesie
// skutočnú GUI cestu, nie api-path (rovnaký úprimný dôvod ako
// endpointGUIAdmin*).
const endpointGUIDeadLetterRequeue = "POST /admin/dead-letters/{id}/requeue"

// guiProtectAction — reťazec pre GUI mutujúce route (S2, D2): session (už
// namontované v routesGUI, vonkajšia vrstva) → audit → handler, kde guard
// (guiActionGuard) beží VNÚTRI handlera (rovnaký režim ako guiGuard, nie
// middleware). Zrkadlo protectMutating v tom, že audit je VNÚTRI (beží ako
// posledný pred handlerom; idempotency/ratelimit/auth sa NEaplikujú — browser
// formuláre nemajú Idempotency-Key a session identita nemá Bearer; D2 dokumentné,
// anti-redundancia ostáva na seam 429). Audit (s.auditEntry) berie session identitu
// cez IdentityFrom (audit.go:121-125, identity-source-agnostický). nil audit =
// middleware sa neaplikuje (seam-kultúra, open parita).
func (s *Server) guiProtectAction(h http.Handler, endpoint string) http.Handler {
	if s.audit != nil {
		h = s.auditEntry(h, endpoint)
	}
	return h
}

// handleGUIProblemInvestigate — POST /problems/{id}/investigate (editor+, S4).
// Server-metóda (má s.investigationActions seam). Reťaz: session→audit→
// guiActionGuard→handler. Volá TriggerInvestigation priamo (nie /api/v1, F16),
// mapuje *TriggerError na HTTP status + banner presne ako writeTriggerError
// (actions.go:222); úspech → 303 See Other späť na sanitizovaný referer,
// zlyhanie → vykreslí pôvodnú stránku (detail/list) s chýbajúcim bannerom a
// zrkadleným statusom. 200 nie je — cieľový stav je „investigácia beží" na
// existujúcom probléme (rovnaký dôvod ako api handler, actions.go:196).
func (s *Server) handleGUIProblemInvestigate(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	problemID, canonOK := pathCanonicalID(w, r)
	if !canonOK {
		return // 400 už zapísané (nekanonický UUID)
	}
	if s.investigationActions == nil {
		// Seam nenasadený: route by sa ani neregistrovala (routesGUI gating),
		// ale defensively — úprimná absencia schopnosti, nie 500.
		s.guiActionError(w, r, "investigation unavailable", func() {
			s.guiRenderActionFailure(w, r, data, problemID, http.StatusInternalServerError, "investigation unavailable")
		})
		return
	}
	_, terr := s.investigationActions.TriggerInvestigation(r.Context(), problemID)
	if terr != nil {
		// Anti-redundancy (429) nesie Retry-After (zrkadlo writeTriggerError,
		// actions.go:236) — úprimný HTTP signál pre klienta, nie len banner text.
		if terr.Kind == TriggerErrAntiRedundancy {
			w.Header().Set(retryAfterHeader, strconv.Itoa(guiClampRetryAfter(int(terr.RetryAfter.Seconds()))))
		}
		status, msg := guiTriggerBanner(problemID, terr)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderActionFailure(w, r, data, problemID, status, msg)
		})
		return
	}
	// Úspech → duálny režim (P3 S3): htmx (HX-Request: true) vráti
	// 200 success toast do #toast-stack (nie 303); ne-htmx fallback → 303 See
	// Other späť na sanitizovaný referer (zachovaný no-JS fallback).
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshProblems) // G1: po toast bubblujúci event → problems-list section (hx-trigger="refreshProblems from:body") znovu načíta /partials/problems (inline refresh row stavu)
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Investigation started"})
		return
	}
	http.Redirect(w, r, guiActionReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiActionReturnPath→guiSanitizeReferer garantuje same-origin vždy (výsledok vždy začína "/", len Path+RawQuery; cudzí host/ne-http schéma ⇒ konštanta "/problems", gui_data.go:604-630); taint false positive — analyzer nemodeluje interprocedurálny sanitizér (kultúra 97826f1)
}

// guiAckTTLHours — ttl_hours z formulára → hodnota pre Acknowledge (dual-mode
// guiActionError pri chybe; druhý návrat false ⇒ handler hneď return, banner už
// vykreslený). Prázdne ⇒ defaulta (problemAckCtl.DefaultTTLHours, mirror
// problemack.go:239); neplatné celé číslo ⇒ 400 ("ttl_hours %q is not an integer",
// mirror AckErrValidation). Explicitná nula ostáva validačná chyba (AckErrValidation,
// rieši Acknowledge seam).
func (s *Server) guiAckTTLHours(w http.ResponseWriter, r *http.Request, data guiViewData, problemID string, ttlRaw string) (int, bool) {
	if ttlRaw != "" {
		n, err := strconv.Atoi(ttlRaw)
		if err != nil {
			msg := fmt.Sprintf("ttl_hours %q is not an integer", ttlRaw)
			s.guiActionError(w, r, msg, func() {
				s.guiRenderActionFailure(w, r, data, problemID, http.StatusBadRequest, msg)
			})
			return 0, false
		}
		return n, true
	}
	// Prázdne ttl_hours = klient si nevyžiadal konkrétnu hodnotu → defaulta
	// (mirror problemack.go:239); explicitná nula ostáva validačná chyba (422).
	if s.problemAckCtl == nil {
		s.guiActionError(w, r, guiAckUnavailable, func() {
			s.guiRenderActionFailure(w, r, data, problemID, http.StatusInternalServerError, guiAckUnavailable)
		})
		return 0, false
	}
	return s.problemAckCtl.DefaultTTLHours(), true
}

// handleGUIProblemAcknowledge — POST /problems/{id}/acknowledge (editor+, S4).
// Server-metóda (má s.problemAckCtl seam). Číta form hodnoty kind/ttl_hours/note
// (browser formulár, nie JSON): prázdny kind → ackKindProblem (mirror handleProblemAck
// problemack.go:250), ttl_hours prázdne → DefaultTTLHours() (24, mirror :239-241),
// neplatné celé číslo → 400 (malformed, mirror AckErrValidation). Volá Acknowledge
// priamo, mapuje *AckError na HTTP status + banner presne ako writeProblemAckError
// (problemack.go:297); úspech → 303 späť, zlyhanie → render pôvodnej stránky.
func (s *Server) handleGUIProblemAcknowledge(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuard(w, r)
	if !ok {
		return
	}
	problemID, canonOK := pathCanonicalID(w, r)
	if !canonOK {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.guiActionError(w, r, "form could not be parsed", func() {
			s.guiRenderActionFailure(w, r, data, problemID, http.StatusBadRequest, "form could not be parsed")
		})
		return
	}
	kind := strings.TrimSpace(r.FormValue("kind"))
	if kind == "" {
		kind = ackKindProblem
	}
	note := strings.TrimSpace(r.FormValue("note"))
	ttlHours, ttlOK := s.guiAckTTLHours(w, r, data, problemID, strings.TrimSpace(r.FormValue("ttl_hours")))
	if !ttlOK {
		return
	}
	if s.problemAckCtl == nil {
		s.guiActionError(w, r, guiAckUnavailable, func() {
			s.guiRenderActionFailure(w, r, data, problemID, http.StatusInternalServerError, guiAckUnavailable)
		})
		return
	}
	_, aerr := s.problemAckCtl.Acknowledge(r.Context(), problemID, kind, note, ttlHours)
	if aerr != nil {
		status, msg := guiAckBanner(ackErrorAs(aerr))
		s.guiActionError(w, r, msg, func() {
			s.guiRenderActionFailure(w, r, data, problemID, status, msg)
		})
		return
	}
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast do
	// #toast-stack (nie 303); ne-htmx fallback → 303 See Other (zachovaný).
	if guiIsHTMXRequest(r) {
		guiHXTrigger(w, guiEventRefreshProblems) // G1: po toast bubblujúci event → problems-list section (hx-trigger="refreshProblems from:body") znovu načíta /partials/problems (inline refresh row stavu)
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Problem acknowledged"})
		return
	}
	http.Redirect(w, r, guiActionReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiActionReturnPath→guiSanitizeReferer garantuje same-origin vždy (výsledok vždy začína "/", len Path+RawQuery; cudzí host/ne-http schéma ⇒ konštanta "/problems", gui_data.go:604-630); taint false positive — analyzer nemodeluje interprocedurálny sanitizér (kultúra 97826f1)
}

// guiActionError — duálny režim chybovej odpovede pre mutujúce GUI akcie
// (P3 S3): HX-Request ⇒ 200 error toast (nie full-page re-render
// DEC-1: htmx 2.0.11 zahadzuje 4xx/5xx telá), ne-htmx ⇒ renderFailure (re-render
// pôvodnej view s ActionErr bannerom + zrkadlený status). renderFailure je closure
// konkrétneho render*-ActionFailure (config/admin/problem/investigation) a nesie si
// status aj msg konkrétnej akcie — tá istá decision-point logika pre všetky mutujúce
// akcie, líši sa len cieľová view; toast message = failure banner msg (identické).
// Jedna helper šetrí opakovanie a drží handler čitateľný (gocognit/funlen/nestif:
// jeden call namiesto if/else bloku).
func (s *Server) guiActionError(w http.ResponseWriter, r *http.Request, msg string, renderFailure func()) {
	if guiIsHTMXRequest(r) {
		s.guiViewRenderer.renderToast(w, guiToast{Type: "error", Message: msg})
		return
	}
	renderFailure()
}

// guiRenderActionFailure — zlyhanie akcie: vykreslí pôvodnú stránku späť
// (detail ak referer ukazuje na /problems/{id}, inak list) s chybovým bannerom
// (ActionErr) a zrkadleným HTTP statusom. Status sa NEpíše cez WriteHeader pred
// renderom inak — renderStatus ho nastaví (gui_views renderStatus). Payload sa
// pre detail znovu zostaví (guiProblemDetailPayload) aby stránka ukazovala problém
// aj banner; pre list stačí prázdny guiProblemsData + ActionErr.
func (s *Server) guiRenderActionFailure(w http.ResponseWriter, r *http.Request, data guiViewData, problemID string, status int, msg string) {
	if guiActionIsDetailPath(r) {
		payload, _ := s.guiProblemDetailPayload(r.Context(), problemID)
		payload.ActionErr = msg
		data.Payload = payload
		s.guiViewRenderer.renderStatus(w, "problem_detail", status, data)
		return
	}
	data.Payload = guiProblemsData{ActionErr: msg}
	s.guiViewRenderer.renderStatus(w, "problems", status, data)
}

// guiClampRetryAfter — dolný strop Retry-After hodnoty v sekundách
// (antiredundancyRetryAfterMin, zrkadlo writeTriggerError actions.go:236) pre
// anti-redundancy 429 odpoveď v handleGUIProblemInvestigate.
func guiClampRetryAfter(secs int) int {
	if secs < antiredundancyRetryAfterMin {
		return antiredundancyRetryAfterMin
	}
	return secs
}

// guiTriggerBanner — TriggerError → (HTTP status, banner text) pre GUI. Zrkadlo
// writeTriggerError (actions.go:222) ale namiesto problem+json vracia úprimý
// text do HTML banneru (English UI). Internal ⇒ 500 s všeobecným textom (detail
// sa neodhaľuje, mirror writeInternalError).
func guiTriggerBanner(problemID string, terr *TriggerError) (int, string) {
	switch terr.Kind {
	case TriggerErrProblemNotFound:
		return http.StatusNotFound, fmt.Sprintf("No problem with id %q to investigate.", problemID)
	case TriggerErrProblemMuted:
		return http.StatusConflict, fmt.Sprintf("Problem %q is muted; unmute it or wait for the mute window to expire before investigating.", problemID)
	case TriggerErrAntiRedundancy:
		secs := int(terr.RetryAfter.Seconds())
		if secs < antiredundancyRetryAfterMin {
			secs = antiredundancyRetryAfterMin
		}
		return http.StatusTooManyRequests, fmt.Sprintf("Equivalent investigation already running for problem %q; retry in ~%s.", problemID, guiHumanDur(float64(secs)))
	case TriggerErrInternal:
	default:
	}
	return http.StatusInternalServerError, "Investigation could not be started; try again later."
}

// guiAckBanner — AckError → (HTTP status, banner text) pre GUI. Zrkadlo
// writeProblemAckError (problemack.go:297) do úprimného HTML banneru (English UI).
// Internal/unknown ⇒ 500 s všeobecným textom (detail sa neodhaľuje).
func guiAckBanner(aerr *AckError) (int, string) {
	switch aerr.Kind {
	case AckErrProblemNotFound:
		return http.StatusNotFound, fmt.Sprintf("No problem with id %q to acknowledge.", aerr.Detail)
	case AckErrValidation:
		return http.StatusBadRequest, "Invalid acknowledge request: " + aerr.Detail
	case AckErrTTLTooLong:
		return http.StatusUnprocessableEntity, fmt.Sprintf("ttl_hours %d exceeds the server-enforced maximum %d h.", aerr.TTL, aerr.MaxTTL)
	case AckErrTTLNonPositive:
		return http.StatusUnprocessableEntity, fmt.Sprintf("ttl_hours %d must be at least 1 hour.", aerr.TTL)
	case AckErrConflict:
		return http.StatusConflict, "Problem is permanently muted by a mute-rule; unmute it or wait for the mute window to expire before acknowledging."
	case AckErrInternal:
	default:
	}
	return http.StatusInternalServerError, "Acknowledge could not be completed; try again later."
}

// guiFeedbackBanner — FeedbackError → (HTTP status, banner text) pre GUI
// feedback form (requirement S4). Zrkadlo guiAckBanner do úprimného HTML
// banneru (English UI): NotFound ⇒ 404, NotClosed ⇒ 409 (presne text frozen-spec
// D2), Validation ⇒ 400 (malformed telo) alebo 422 (rating mimo enumu, mirror
// writeFeedbackError, feedback.go:230), Internal ⇒ 500 s všeobecným textom
// (detail sa neodhaľuje). investigationID nesie identitu pre NotFound banner
// (zrkadlo guiTriggerBanner problemID).
func guiFeedbackBanner(investigationID string, ferr *FeedbackError) (int, string) {
	switch ferr.Kind {
	case FeedbackErrNotFound:
		return http.StatusNotFound, fmt.Sprintf("No investigation with id %q to give feedback on.", investigationID)
	case FeedbackErrNotClosed:
		return http.StatusConflict, "Investigation is still running; feedback can be given after it closes."
	case FeedbackErrValidation:
		if ferr.Field == "" {
			return http.StatusBadRequest, "Invalid feedback body; rating is required and must be one of confirmed, incorrect, partial."
		}
		return http.StatusUnprocessableEntity, "Rating is required and must be one of confirmed, incorrect, partial."
	case FeedbackErrInternal:
	default:
	}
	return http.StatusInternalServerError, "Feedback could not be recorded; try again later."
}

// guiActionReturnPath — cieľ po akcii: sanitizovaný referer (iba same-host
// relatívne cesty, ochrana proti open-redirect + javascript:), inak "/problems".
// Úspech → 303 na túto cestu (browser re-GETne stránku so sviežimi dátami).
func guiActionReturnPath(r *http.Request) string {
	if p := guiSanitizeReferer(r); p != "" {
		return p
	}
	return "/problems"
}

// guiInvestigationReturnPath — cieľ po GUI feedback akcii: sanitizovaný referer
// (iba same-host relatívne cesty, mirror guiActionReturnPath), inak cesta späť
// k tej istej investigácii ("/investigations/{id}"). Zámerne NIE "/investigations"
// — zoznam investigácií ako list-stránka neexistuje (routesGUI má len detail),
// takže úprimný fallback je známy {id} z route, nie neexistujúci zoznam. Volané
// len pri úspechu feedbacku (303 späť na detail stránku, mirror guiActionReturnPath).
func guiInvestigationReturnPath(r *http.Request, id string) string {
	if p := guiSanitizeReferer(r); p != "" {
		return p
	}
	return "/investigations/" + id
}

// guiActionIsDetailPath — true ak sanitizovaný referer ukazuje na detail
// (/problems/{id} — dva path segmenty), false ak na list (/problems). Neznámy/
// absurdný referer ⇒ list (konzervatívna defaulta).
func guiActionIsDetailPath(r *http.Request) bool {
	p := guiSanitizeReferer(r)
	if p == "" {
		return false
	}
	// /problems/{id} = po ostrihaní leading slash práve 2 segmenty; druhý neprázdny.
	seg := strings.Split(strings.TrimPrefix(p, "/"), "/")
	return len(seg) == 2 && seg[0] == "problems" && seg[1] != ""
}

// guiSanitizeReferer — Referer → bezpečná relatívna cesta späť (path + query).
// Iba same-host HTTP(S): cudzí host, nehttp schéma, prázdna cesta alebo chyba
// parsovania ⇒ "" (volajúci použije defaultu). Ochrana proti open-redirect
// (Location = cudzia URL) a javascript:/data: payloadom; berie sa výlučne Path a
// RawQuery (žiadny fragment ani schéma vo výsledku).
func guiSanitizeReferer(r *http.Request) string {
	ref := strings.TrimSpace(r.Referer())
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	if u.Host != "" && !strings.EqualFold(u.Host, r.Host) {
		return ""
	}
	path := u.Path
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if u.RawQuery != "" {
		return path + "?" + u.RawQuery
	}
	return path
}

// ---- pomocníci --------------------------------------------------------------

// firstGUIMsg — zreťazí úprimné parciálne dôvody (prvý dôvod ostane hlavný,
// ďalšie sa pripoja bodkou). Prázdny prvý ⇒ vráti druhý ako hlavný.
func firstGUIMsg(first, next string) string {
	if first == "" {
		return next
	}
	return first + "; " + next
}

// guiDashboardWindowDays / guiDashboardListLimit — konštanty read-view (days=14
// okno denných súhrnov pre dashboard sparkline + daily summary, D6; top-10
// limit pre P1/P2 listy aj bežiace investigácie). NOTE: GUI okno (14) sa líši
// od /api/v1 handleStats (statsWindowDefaultDays=14, request-param, max 30 —
// readhandlers.go:59-60); guiDashboardWindowDays nesmie ovplyvniť API cestu (M2/M5).
const (
	guiDashboardWindowDays = 14
	guiDashboardListLimit  = 10
	// guiRecentlyFinishedLimit — max počet riadkov „recently finished" karty
	// (D7, §5.1); §5.1 wireframe nešpecifikuje count, berieme 5 (step S7
	// guidance „~5"), menšie neznamená plnejší zoznam — karta je prehľad „čo sa
	// práve doriešilo", nie kompletná história.
	guiRecentlyFinishedLimit = 5
	// guiRecentlyFinishedSinceDays — „since" okno pre dokončené investigácie;
	// align so sparkline oknom (guiDashboardWindowDays=14, §5.1), aby
	// karta ukazovala to isté 14-dňové okno čo denné súhrny.
	guiRecentlyFinishedSinceDays = guiDashboardWindowDays
	// guiVerdictRowsLimit — zoznam „Najnovšie verdikty" (UI-16 bod 4)
	// presne 10 najnovších dokončených investigácií; vetva úmyselne 10 > 5
	// (Recently finished karta), preto jeden seam fetch obsluhuje obe sekcie.
	guiVerdictRowsLimit = 10
	// problemDetailInvestigationsLimit — max riadkov histórie investigácií v
	// problem detail (D5, §5.3). §5.3 nešpecifikuje count; store vyžaduje
	// kladný LIMIT (repo_readapi.go:427-429, 0 ⇒ prázdny výsledok), takže limit
	// je defensívny query bound (najnovších N, ORDER BY id DESC), nie UX orezanie
	// celej histórie problému.
	problemDetailInvestigationsLimit = 20
)

// guiTerminalInvestigationStates — terminálne stavy investigácie pre
// guiRecentlyFinished: {reported, failed, canceled, closed}. Kanonická množina
// = investigate.State.Terminal() (state.go:96) aj api stateTerminal
// (stream_mapper.go:93) rozšírená o `closed`. `reported` je prechodový stav —
// po uložení reportu ho okamžitý housekeeping sweep (<1.5 s, #140) prevedie na
// `closed`, takže reported nikdy nevydrží do čítania GUI; `closed` je reálne
// konečné stavisko dokončených investigations, nie housekeeping (frozen spec v2
// l.50 prekrytá #140). Bez `closed` bola sekcia Recently finished trvalo prázdna.
// Current-state dotaz (repo_readapi.go:426) vracia jeden riadok na investigáciu
// podľa stĺpca state, takže closed nepridáva duplicity (investigácia je reported
// ALEBO closed, nikdy nie obe). Poradie v reze je len pre iteráciu (výsledok sa
// rovná triedením podľa FinishedAt).
var guiTerminalInvestigationStates = []string{"reported", "failed", "canceled", "closed"}

// guiNonTerminalStates — neteeminálne stavy investigácie (bežiace): zoznam
// pre guiRunningInvestigations (antiredundancy.go:86-91,112 kanonické hodnoty
// {new,queued,investigating,verifying,stalled}; „new" vynechaný — čerstvo
// založená ešte „nebehá", do running berieme až queued+).
var guiNonTerminalStates = []string{"queued", "investigating", "verifying", "stalled"}

// guiFuncMap — helper funkcie pre GUI šablóny. Nastavuje sa PRED ParseFS v
// LoadTemplates (inak by template.New nemala funkcie). Žiadna business logika:
// len formátovanie na zobrazenie (čas, „—", skrátenie, skóre) + zostavenie URL
// pre odstránenie filter chipu (guiProblemFilterQuery, §5.2 × = remove one) a
// row-menu Mute… odkaz (guiProblemMuteURL, S3, DEC-3).
func guiFuncMap() template.FuncMap {
	return template.FuncMap{
		"guiTime":               guiTime,
		"guiTimeStr":            guiTimeStr,
		"guiTimeHTML":           guiTimeHTML,
		"guiTimeStrHTML":        guiTimeStrHTML,
		"guiDash":               guiDash,
		"guiScore":              guiScore,
		"guiTrunc":              guiTrunc,
		"guiTruncTail":          guiTruncTail,
		"guiHumanDur":           guiHumanDur,
		"guiAuditActionLabel":   guiAuditActionLabel,
		"guiInitials":           guiInitials,
		"guiProblemFilterQuery": guiProblemFilterQuery,
		"guiProblemMuteURL":     guiProblemMuteURL,
		// Poll URL wrappera #problems-list: vlastný hx-get nesie
		// kanonický query + cursor zobrazenej strany — žiadne dedenie hx-vals
		// z predka, žiadny auto-advance pri 15 s pollingu.
		"guiProblemsPollURL": guiProblemsPollURL,
		// Segment chipy (UI-8): prepne jeden segment (band/⚑/time)
		// a zachová ostatné filtre — čistý formátovač URL, žiadne IO.
		"guiSegmentURL": guiSegmentURL,
		// Riadok problémov (UI-7): anchors bunka + trend glyf.
		// Oba sú čisté formátovače (žiadne IO) — dáta nesie ProblemRow z
		// jedného list dotazu (N+1 na verdict je zakázané).
		"guiAnchorsCell":      guiAnchorsCell,
		"guiTrend":            guiTrend,
		"guiVerdictCauseText": guiVerdictCauseText,
		// M7 prezentačné komponenty (vlna F1) — čisté formátovače
		// žiadna DB/IO; konzumuje ich partials.html (blocky m7-*).
		"verdictBadge":       verdictBadge,
		"bandTag":            bandTag,
		"guiProblemPanelURL": guiProblemPanelURL,
		"invBadge":           invBadge,
		"ttlFmt":             ttlFmt,
		"ttlClass":           ttlClass,
		"reviewKindBadge":    reviewKindBadge,
		// healthGlyph (vlna F1) — glyf podľa stavu závislosti
		// nav_health.html ho renderuje VEDĽA textového názvu (farba nie je
		// jediný nositeľ stavu, WCAG 1.4.1).
		"healthGlyph": healthGlyph,
		// guiSectionData (UI-18) — obal sekčného payloadu do
		// guiViewData pre ZDIEĽANÉ partial bloky (configSections/muteRulesTable/
		// adminRuntime/adminMaintenance čítajú .Payload.* a $.Level z rootu).
		// Čistý obal bez IO — sekcie Správy a standalone /partials routy tak
		// kreslia z jedného zdroja (D4).
		"guiSectionData": guiSectionData,
	}
}

// guiNavCounts — počty pre navigáciu (UI-4, shell v1.2). Dnes jediný
// údaj: pravdivý pending počet fronty revízie. ReviewKnown odlišuje „fronta je
// prázdna" (0, true) od „seam nie je nasadený / čítanie zlyhalo" (0, false) —
// D3 zásada: layout pri neznámej hodnote badge VYNECHÁ, nevypíše falošnú nulu.
type guiNavCounts struct {
	ReviewPending int64
	ReviewKnown   bool
}

// guiNavCountsFrom — navigačné počty z čítacieho seamu fronty revízie. Jeden
// COUNT(*) na request (index review_queue_pending_idx, migrácia 000036), žiadny
// limit — guiDashboardListLimit-style capka sa do počtu NESMIE dostať (issue
// #289 Riziká/pasce, D3). Nil seam / chyba čítania ⇒ ReviewKnown=false.
func guiNavCountsFrom(ctx context.Context, rq ReviewQueueControl) guiNavCounts {
	if rq == nil {
		return guiNavCounts{}
	}
	n, rerr := rq.PendingCount(ctx)
	if rerr != nil {
		return guiNavCounts{}
	}
	return guiNavCounts{ReviewPending: n, ReviewKnown: true}
}

// healthGlyph — glyf podľa stavu závislosti (UI-4): ok ●, degraded
// ◐, down/unknown ○. Doménové stavy HealthDep.State sú ok|degraded|down|unknown
// (health.go) — neznáma hodnota padá na ○ (úprimná neistota, nie „ok").
func healthGlyph(state string) string {
	switch state {
	case "ok":
		return "●"
	case "degraded":
		return "◐"
	default:
		return "○"
	}
}

// guiTime — time.Time → "YYYY-MM-DD HH:MM UTC" (server-side, žiadny JS). Nulový
// čas ⇒ "—" (neposkórované/nezaznamenané).
func guiTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04") + " UTC"
}

// guiTimeStr — RFC 3339 reťazec (výskyty už prichádzajú server-side formátované
// ako rfc3339UTC) → "YYYY-MM-DD HH:MM UTC" pre konzistentný formát s listom.
// Prázdny/neplatný reťazec ⇒ "—"/pôvodný reťazec (žiadna falošná hodnota).
func guiTimeStr(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	return guiTime(t)
}

// guiTimeHTML — time.Time → <time datetime title>absolute</time> (relatívny čas
// pre app.js, §5/P3, progressive enhancement: bez JS ostane absolútny text).
// Nulový čas ⇒ "—" (presne ako guiTime). Pre platný čas:
//
//	<time datetime="2006-01-02T15:04:05Z" title="2006-01-02 15:04 UTC">2006-01-02 15:04 UTC</time>
//
// datetime = t.UTC().Format(time.RFC3339) — app.js upgradeTime cieli na
// time[datetime] (PIT/U-03: žiadny data-timestamp nie je potrebný, app.js číta
// datetime atribút); text aj title = presne guiTime(t) ("2006-01-02 15:04 UTC"),
// takže absolútny text zostáva nezmenený a no-JS fallback + existujúce testy
// (gui_views_test:121, gui_investigation_test:151) ostávajú zelené (Contains).
// Návrat je template.HTML (trusted HTML, D4): datetime/title/text sú derivované
// z time.Time (RFC3339 + formátovacia šablóna), NIE vstup riadený používateľom →
// žiadna injekcia; html/template by inak <time> značky escapeoval ako text.
func guiTimeHTML(t time.Time) template.HTML {
	if t.IsZero() {
		return template.HTML("—")
	}
	abs := guiTime(t) // "2006-01-02 15:04 UTC" (už UTC)
	datetime := t.UTC().Format(time.RFC3339)
	return template.HTML(fmt.Sprintf(`<time datetime=%q title=%q>%s</time>`, datetime, abs, abs))
}

// guiTimeStrHTML — RFC3339 reťazec → <time datetime title>absolute</time>
// (relatívny čas pre app.js, §5/P3), reťazcový náprotok guiTimeHTML. Prázdny ⇒
// "—"; neplatný ⇒ pôvodný reťazec ako plain text (escapovaný — mirror guiTimeStr
// fallback, ale s html/template.HTMLEscapeString proti HTML injekcii, keďže vstup
// môže pochádzať z audit-logu). Platný ⇒ rovnaký <time> tvar ako guiTimeHTML.
func guiTimeStrHTML(s string) template.HTML {
	if strings.TrimSpace(s) == "" {
		return template.HTML("—")
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return template.HTML(template.HTMLEscapeString(s))
	}
	return guiTimeHTML(t)
}

// guiDash — reťazec alebo "—" keď prázdny (severity, state bez hodnoty).
func guiDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// guiScore — *float64 → formátované na 2 desatinné, nil ⇒ "—" (priority_score
// NULL = neposkórované medianom).
func guiScore(p *float64) string {
	if p == nil {
		return "—"
	}
	return strconv.FormatFloat(*p, 'f', 2, 64)
}

// guiTrunc — skráti reťazec na najviac n rune + "…" (fingerprinty v tabuľke).
// n <= 0 alebo krátky reťazec ⇒ bezo zmeny.
func guiTrunc(s string, n int) string {
	runes := []rune(s)
	if n <= 0 || len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// guiTruncTail — skráti reťazec ELIDOVANÍM HLAVY (opačne než guiTrunc, ktorý
// eliduje chvost): ponechá posledných n rune a pred ne dá "…". G3
// ENDPOINT stĺpec audit-logu, kde záleží na KONCI cesty — napr.
// "…mute-rules/{id}/delete", aby akcia ostala viditeľná. n <= 0 alebo krátky
// reťazec ⇒ bezo zmeny (žiadna elipsa).
func guiTruncTail(s string, n int) string {
	runes := []rune(s)
	if n <= 0 || len(runes) <= n {
		return s
	}
	return "…" + string(runes[len(runes)-n:])
}

// guiHumanDur — sekundy (float64) → čitateľný formát dĺžky (G5/P9).
// Pravidlá: < 1s ⇒ "< 1s"; < 60 ⇒ "Xs"; < 3600 ⇒ "Xm Ys" (Ys vynechané keď 0,
// napr. "5m"); ≥ 3600 ⇒ "Xh Ym" (Ym vynechané keď 0, napr. "1h"). Desatinná časť
// sa zaokrúhli na celé sekundy (nezáporné vstupy: +0.5 a orez), zložené jednotky
// počítané celočíselným delením. Obyčajná funkcia — volaná z template funcMap AJ
// priamo z Go (guiTriggerBanner, P9), bez závislosti na šablóne.
func guiHumanDur(seconds float64) string {
	if seconds < 1 {
		return "< 1s"
	}
	r := int64(seconds + 0.5) // zaokrúhlenie na celé sekundy (vstupy ≥ 1)
	switch {
	case r < 60:
		return fmt.Sprintf("%ds", r)
	case r < 3600:
		m := r / 60
		if s := r % 60; s != 0 {
			return fmt.Sprintf("%dm %ds", m, s)
		}
		return fmt.Sprintf("%dm", m)
	default:
		h := r / 3600
		if m := (r % 3600) / 60; m != 0 {
			return fmt.Sprintf("%dh %dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
}

// ---- M7 prezentačné komponenty (vlna F1) -----------------------
//
// Jednotné serverové komponenty pre verdict chip, P-band tag, stav investigácie
// a TTL (§7.1 rev. 2). Prototyp v1.2 mal tri chyby, ktoré tieto helpery
// odstraňujú: (1) prázdny TTL renderoval prázdny reťazec namiesto „—",
// (2) preklep „SPÓRNÝ" v review badgi, (3) farba bola jediný nositeľ významu.
// Preto KAŽDÝ badge nesie glyf AJ text (AK #288 krok 4). Všetky funkcie sú čisté
// formátovače (0 DB/IO, D4) a vracajú template.HTML: texty sú konštanty, jediná
// dynamická časť je escapovaný fallback neznámej hodnoty. Klasické kódovanie
// doménových hodnôt: api si drží vlastné kópie konštánt (rovnaký režim ako
// reviewKind* v reviewqueue.go), aby neimportoval core/agentloop.

// guiVerdictGlyph — glyf verdiktu (AK #288: glyf je vždy prítomný).
var guiVerdictGlyph = map[string]string{
	"PROVEN":              "✓",
	"UNPROVEN":            "⚠",
	"UNRESOLVED":          "?",
	"POTENTIAL_CANDIDATE": "△",
	"ELIMINATED_ALL":      "✕",
	"NONE":                "—",
}

// guiVerdictClass — CSS trieda badge (app.css .badge.b-* z rev. 2 tokenov,
// NONE/ELIMINATED_ALL = neutrálna sivá (--tx2), nie farba chyby.
var guiVerdictClass = map[string]string{
	"PROVEN":              "b-proven",
	"UNPROVEN":            "b-unproven",
	"UNRESOLVED":          "b-unresolved",
	"POTENTIAL_CANDIDATE": "b-cand",
	"ELIMINATED_ALL":      "b-elim",
	"NONE":                "b-elim",
}

// guiVerdictNormalize — kanonická horná-case forma verdiktu; neznáma hodnota ⇒
// NONE (defenzívne: badge nikdy nie je prázdny — AK #288 „žiadny prázdny chip").
// Kanonické hodnoty = agentloop status konštanty (protocol.go:449-461).
func guiVerdictNormalize(v string) string {
	switch u := strings.ToUpper(strings.TrimSpace(v)); u {
	case "PROVEN", "UNPROVEN", "UNRESOLVED", "POTENTIAL_CANDIDATE", "ELIMINATED_ALL":
		return u
	default:
		return "NONE"
	}
}

// verdictBadge — verdict chip (krok 1): glyf + kanonický text +
// trieda b-*. Text = doménový názov verdiktu (PROVEN…), takže farba nie je
// jediný nosič významu.
func verdictBadge(v string) template.HTML {
	k := guiVerdictNormalize(v)
	return template.HTML(fmt.Sprintf(`<span class="badge %s" title="verdict %s">%s %s</span>`,
		guiVerdictClass[k], k, guiVerdictGlyph[k], k))
}

// bandTag — P-band tag (krok 1): text P1..P4 + trieda band-Pn.
// D1: UI zobrazuje len P1–P4 (žiadne „critical"). Neznámy/prázdny band ⇒ „—"
// bez badge (úprimná absencia, mirror guiDash).
func bandTag(b string) template.HTML {
	switch p := strings.ToUpper(strings.TrimSpace(b)); p {
	case "P1", "P2", "P3", "P4":
		return template.HTML(fmt.Sprintf(`<span class="band-tag band-%s" title="priority band %s">%s</span>`, p, p, p))
	default:
		return template.HTML("—")
	}
}

// guiInvCategory — stav investigácie → kategória badge (krok 1).
// Stavy z migrácie 000005: new|queued|investigating|verifying|reported|closed|
// stalled|failed|canceled. Mapovanie: running = new/queued/investigating/
// verifying/stalled (guiNonTerminalStates precedent — „new" je čerstvo založená,
// stalled ešte nie je terminálna); closed = closed + reported (reported je
// prechodový pred-closed stav, housekeeping sweep <1,5 s — #140); failed =
// failed + canceled (obe znamenajú „nedobehlo do reportu"); none = prázdny alebo
// neznámy stav (žiadna investigácia).
func guiInvCategory(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "new", "queued", "investigating", "verifying", "stalled":
		return "running"
	case "closed", "reported":
		return "closed"
	case "failed", "canceled":
		return "failed"
	default:
		return "none"
	}
}

// invBadge — badge stavu investigácie: glyf + text (farba nikdy nie je jediný
// nosič). Tooltip „uzavretá ≠ vyriešená" na closed: uzavretá investigácia nie je
// dôkaz, že problém je vyriešený — verdikt nesie root cause status, nie stav
// investigácie. Triedy zdieľajú .badge.b-* z rev. 2 (closed = neutrálna,
// failed = výstražná, running = informačná, none = najslabšia).
func invBadge(state string) template.HTML {
	switch guiInvCategory(state) {
	case "running":
		return template.HTML(`<span class="badge b-cand" title="investigation running">◐ running</span>`)
	case "closed":
		return template.HTML(`<span class="badge b-unresolved" title="closed ≠ resolved — closing the investigation is not proof the problem is resolved">▪ closed</span>`)
	case "failed":
		return template.HTML(`<span class="badge b-disputed" title="investigation failed (failed/canceled)">✕ failed</span>`)
	default:
		return template.HTML(`<span class="badge b-elim" title="no investigation">— none</span>`)
	}
}

// guiTTLData — vstup partialu m7-ttl: TTL potrebuje dve hodnoty (expirácia +
// druh bodu) a template nemá dict ani 2-arg volanie, preto struct. Polia musia
// byť exportované (template pristupuje cez .ExpiresAt/.Kind).
type guiTTLData struct {
	ExpiresAt *time.Time
	Kind      string
}

// ttlClass — trieda TTL chipu (krok 2): zvyšok < 4 h (vrátane už
// pretečenej expirácie) ⇒ ttl-p1, < 24 h ⇒ ttl-unproven, inak ttl-tx2. nil
// (bez expirácie) ⇒ ttl-tx2 (neutrálna — absencia nie je poplach).
func ttlClass(ttl *time.Time) string {
	if ttl == nil {
		return "ttl-tx2"
	}
	switch d := time.Until(*ttl); {
	case d < 4*time.Hour:
		return "ttl-p1"
	case d < 24*time.Hour:
		return "ttl-unproven"
	default:
		return "ttl-tx2"
	}
}

// ttlFmt — TTL chip (krok 2): nil ⇒ „—"; pretečené ⇒ „PRETEČENÉ —
// eskalácia 2-tier" (2-tier eskalačný prah); inak zvyšok času + absolútna
// expirácia v tooltipe. Voliteľný druh bodu (variadic, aby AK tvar
// ttlFmt(nil)=="—" ostal platný): unproven_finding nemá expiráciu — namiesto
// pomlčky sa vypíše „bez expirácie" (prototyp tu renderoval prázdny reťazec).
func ttlFmt(ttl *time.Time, kind ...string) template.HTML {
	if ttl == nil {
		if len(kind) > 0 && kind[0] == reviewKindUnprovenFinding {
			return template.HTML(`<span class="ttl ttl-tx2" title="finding without expiry (unproven_finding has no TTL)">no expiry</span>`)
		}
		return template.HTML("—")
	}
	d := time.Until(*ttl)
	if d < 0 {
		return template.HTML(`<span class="ttl ttl-p1" title="TTL expired — 2-tier escalation">OVERDUE — 2-tier escalation</span>`)
	}
	if d < time.Second {
		d = time.Second // guiHumanDur(<1) vracia „< 1s" = neplatný HTML text
	}
	return template.HTML(fmt.Sprintf(`<span class="ttl %s" title="expiry %s">in %s</span>`,
		ttlClass(ttl), guiTime(*ttl), guiHumanDur(d.Seconds())))
}

// reviewKindBadge — review bod fronty (krok 3): „⚠ SPORNÝ PROVEN"
// (disputed_proven) a „▲ CENNÝ NÁLEZ" (unproven_finding). Kanonicky „SPORNÝ" —
// prototyp mal preklep „SPÓRNÝ" (stráži TestPartialsNoSpornyTypo). Neznámy druh
// ⇒ escapovaný text (žiadny falošný badge, žiadna injekcia).
func reviewKindBadge(kind string) template.HTML {
	switch strings.TrimSpace(kind) {
	case reviewKindDisputedProven:
		return template.HTML(`<span class="badge b-disputed" title="disputed PROVEN — review decides on confirmation">⚠ DISPUTED PROVEN</span>`)
	case reviewKindUnprovenFinding:
		return template.HTML(`<span class="badge b-cand" title="valuable finding — UNPROVEN with surviving hypotheses">▲ VALUABLE FINDING</span>`)
	default:
		return template.HTML(template.HTMLEscapeString(kind))
	}
}

// guiAuditActionLabel — krátky informatívny popis MUTATION stĺpca audit-logu
// (G3) odvodený z endpointu + HTTP metódy. Známe /config a /admin
// route (routesGUIConfigAdmin, server.go) mapuje na čitateľné akcie; neznáme ⇒
// späť na HTTP metódu (POST/PUT/DELETE). Poradie caseov zámerne od
// najšpecifickejších (/delete, /config/mute-rules) po najvšeobecnejší
// (/config/{section}); {id} path-hodnoty sú v suffixe, takže
// /config/mute-rules/{id}/delete trafí HasSuffix("/delete") skôr než create.
func guiAuditActionLabel(endpoint, method string) string {
	switch {
	case strings.HasSuffix(endpoint, "/delete"):
		return "mute-delete"
	case strings.HasSuffix(endpoint, "/config/mute-rules"):
		return "mute-create"
	case endpoint == "/admin/runtime":
		return "runtime-update"
	case endpoint == "/admin/maintenance":
		return "maintenance-toggle"
	case endpoint == "/admin/reprocess":
		return "reprocess-schedule"
	case strings.HasPrefix(endpoint, "/config/"):
		return "config-save:" + strings.TrimPrefix(endpoint, "/config/")
	default:
		return method
	}
}

// guiInitials — iniciály pre user-avatar v navigácii (D1, §3.1 "chip s
// iniciálami"). Zdroj = identita (email); ak neobsahuje '@', berie celý reťazec.
// Lokálna časť sa delí na bežných oddeľovačoch (. _ - medzera) a zloží až 2
// veľké začiatočné písmená ("demo@example.com" ⇒ "D", "jane.doe@… ⇒ "JD").
// Prázdny vstup ⇒ "—" (konzervatívny fallback, mirror guiDash). Iba prezentačný
// formát — žiadna business logika (D4).
func guiInitials(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "—"
	}
	local := s
	if i := strings.IndexByte(local, '@'); i > 0 {
		local = local[:i]
	}
	parts := strings.FieldsFunc(local, func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == ' '
	})
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]))
		if b.Len() >= 2 {
			break
		}
	}
	return b.String()
}

// guiViewFromPath — identita aktuálnej view pre aktívny stav navigácie (D1,
// aria-current="page"). Odvodená od URL cesty (nie z levelu — dashboard/problems/
// investigation zdieľajú LevelViewer, preto level nestačí): "/" ⇒ "dashboard",
// "/problems…" ⇒ "problems", "/investigations…" ⇒ "investigation",
// "/sprava…" ⇒ "sprava" (konsolidovaná Správa), "/review-queue…" ⇒
// "reviewqueue", "/quality…" ⇒ "quality" (legacy — GET sa presmeruje skôr, než
// sa renderuje, ale identita ostáva pre staré odkazy), "/config" ⇒ "config",
// "/admin" ⇒ "admin" (legacy, rovnaký dôvod), inak "" (žiadny známy view — bez
// aktívneho stavu). Volaná v guiGuard (choke point všetkých GET view,
// gui_views.go), takže layout má .View pre všetky pohľady bez úpravy každého
// handlera zvlášť.
func guiViewFromPath(p string) string {
	p = strings.TrimSpace(p)
	switch {
	case p == "" || p == "/":
		return "dashboard"
	case strings.HasPrefix(p, "/problems"):
		return "problems"
	case strings.HasPrefix(p, "/review-queue"):
		return guiReviewQueueView
	case strings.HasPrefix(p, "/quality"):
		return guiQualityView
	case strings.HasPrefix(p, "/investigations"):
		return "investigation"
	case strings.HasPrefix(p, "/sprava"):
		return guiSpravaView
	case p == "/api-access":
		// variant 1: aria-current pre nav odkaz API access.
		return guiAPIAccessView
	case p == "/config":
		return "config"
	case p == "/admin":
		return "admin"
	default:
		return ""
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #49 S2/4: GUI mutujúce route — handleGUIProblemInvestigate/handleGUIProblemAcknowledge (POST /problems/{id}/…, editor+), guiActionGuard (unauth→302 /login, below-LevelEditor→403 required_role), guiProtectAction session→audit→guard reťaz, endpointGUIProblemInvestigate/endpointGUIProblemAcknowledge audit identifikátory mimo /api/v1, TriggerError/AckError mapovanie na HTTP status + HTML banner (404/409/422/429/500 zrkadlo API handlerov), 303 See Other úspech, sanitizovaný referer (open-redirect ochrana), guiProblemsData/guiProblemDetailData ActionErr pole, Retry-After pri 429))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #49: gosec G710 suppression — sanitized same-origin redirect, #nosec na oboch http.Redirect call sites handleGUIProblemInvestigate/handleGUIProblemAcknowledge, gui_data.go:451+512; model v zadaní `litellm/glm-5.3-flash` bol nepresný → použité skutočné `litellm/ornith-1.5` podľa AGENTS.md AI-Marking + existujúcej EOF konvencie)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #50 S4/5: GUI feedback route — endpointGUIInvestigationFeedback const ("POST /investigations/{id}/feedback", mimo /api/v1, mirror endpointGUIProblem*); guiFeedbackBanner FeedbackError→HTTP status+úprimný English banner (NotFound→404, NotClosed→409 "still running", Validation→400/422, Internal→500); guiInvestigationReturnPath sanitizovaný referer fallback k "/investigations/{id}" nie k neexistujúcemu zoznamu)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #51: config/admin GUI views — S1–S6: endpoint konštanty endpointGUIConfigPut/endpointGUIConfigMuteCreate/endpointGUIConfigMuteDelete/endpointGUIAdminRuntime/endpointGUIAdminMaintenance/endpointGUIAdminReprocess (audit-ID pre GUI mutujúce route, mimo /api/v1 F16, mirror endpointGUIProblem*))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2: nav aktívny stav + user dropdown (D1) — guiViewFromPath (URL cesta → identita view pre aria-current, choke point guiGuard) + guiInitials helper (iniciály z emailu pre user-avatar, §3.1) pridané do guiFuncMap; prezentačné formáty, žiadna business logika D4)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S1: GUI téma (D3) — nový Server-metóda handleGUIThemeToggle (POST /theme, session-auth viewer+, guiGuard(LevelViewer)); téma cookie čítanie (themeCookieName) + default "dark" + form parse "dark"/"light"; Set-Cookie (Path=/, MaxAge ~1rok, SameSite Lax, nie HttpOnly) + 303 See Other na guiActionReturnPath (mutačný pattern, FCT-2026-0924-003, #nosec G710 sanitizovaný referer))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S3: health chip (D2, F-803) — nový Server-metóda handleGINavHealthPartial (GET /partials/nav-health, session-auth viewer+ via guiGuard(LevelViewer)); vykreslí nav_health.html block "navHealthChip" z data.HealthChip (HealthStatusProvider.HealthStatus = ten istý seam čo /admin, 0 nových query M2); nil seam ⇒ úprimná neprítomnosť (guiHealthChipFrom, pitfall note))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S5: KPI strip (D5, §5.1) — guiDashboardData.KPI []guiKPICard pole + guiKPICard struct (Value/Label/Href/Alert) + guiDashboardKPI Server-metóda (P1 active=len(ActiveP1) s Alert pri count>0 → červený border, P2 active=len(ActiveP2), Queue depth=Stats.Queue.Depth (int64, nil Stats ⇒ "—"), Running inv=len(RunningInvests) cap-aware "10+" pri guiDashboardListLimit, Outbox=HealthChip.PendingCount); všetky karty kliky: P-band→/problems?state=active&priority=Pn, Queue/Running→/problems?state=active, Outbox→/admin#outbox; 0 nových query M2, nil-safe (pitfall note), handleGUIDashboard populate z data.HealthChip.PendingCount)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S6: sparkline (D6, §5.1) — guiDashboardWindowDays 7→14 (GUI dashboard okno; /api/v1 handleStats zostáva statsWindowDefaultDays=14 nezmenený, M2/M5); širšie okno = denná summary tabuľka AJ nový sparkline renderujú tých istých 14 dní z.Stats.Days, 0 nových query (fetch zostáva fetchStatsInput/buildStatsResponse); e2e UC-08 "2026-09-09" ostáva posledný deň okna ⇒ assertion nedotknutá)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S7: recently finished karta (D7, §5.1) — guiDashboardData.RecentlyFinished []InvestigationRow pole + Server-metóda guiRecentlyFinished (ListInvestigations per terminálny stav {reported,failed,canceled} = guiTerminalInvestigationStates, since = now−guiRecentlyFinishedSinceDays (align sparkline okno), zlúčené + triedené FinishedAt DESC potom ID, cap guiRecentlyFinishedLimit=5; nil seam ⇒ nil, zlyhanie stavu ⇒ preskočený (úprimne parciálne, mirror guiRunningInvestigations); guiDashboardPayload populate; 0 nových query M2 (ten istý ListInvestigations seam); §5.1 nešpecifikuje count ⇒ 5 per step guidance; relatívny čas = §4.4 P3 (JS) ⇒ absolútny guiTime fallback; deviation: task frozen-spec U6 píše {closed,failed,canceled} ale codebase Terminal=state.go:96/stream_mapper.go:93 = {reported,failed,canceled}, closed=housekeeping nie terminál ⇒ query closed by vynechal väčšinu dokončených (sedia v reported kde je verdikt))
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D2/S2 (MR-2 stacked, branch feat/128-gui-p2-screens, rebased on feat/128-gui-p2-fix → new base ba92f49): GUI-path-only helperY pre problems list filtre §5.2/A8 — guiProblemFilterQuery (url-encoded query aktívnych filtrov, omit=odstránenie chipu, cursor reset) + guiNormalizeSinceParam (browser datetime-local bez zóny → RFC 3339 UTC, inak 400 z parseReadTimeParam; GUI-path-only, 0 bytes v readhandlers/readapi/store); parseGUIProblemQuery viaže since cez guiNormalizeSinceParam)
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D3/S3 (MR-2 stacked, branch feat/128-gui-p2-screens, base ba92f49): GUI-path-only helper guiProblemMuteURL — row-menu/detail „Mute…" odkaz na vytvorenie mute-pravidla v /config/mute-rules (DEC-3, MIMO /api/v1) s predvyplneným service/flow z ukotvení problému (anchor type svc/service/flow); guiFuncMap registrácia; 0 bytes readapi/store, English UI, nil-safe)
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D5/S4 (MR-2 stacked, branch feat/128-gui-p2-screens, base ba92f49): Investigations history v problem detail (§5.3) — guiProblemDetailData.Investigations []guiProblemInvestigationRow pole + guiProblemInvestigationRow struct + guiProblemInvestigationRowFrom/guiProblemInvestigations Server-metódy (ListInvestigations{ProblemID: clusterID} z prvej kopy problému, ten istý seam čo guiRecentlyFinished, GUI-path-only 0 bytes readapi/store/core, problemDetailInvestigationsLimit=20 defensívny query bound keďže store Limit<=0⇒nil); guiProblemDetailPayload populate; done-semantika cez guiInvestigationVerdict (S1 guiInvestigationDone), running⇒"Pending"; nil-safe (pitfall note), degradácia na „—")
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S3: P4b guiVerdictCauseText registrovaný v guiFuncMap (Root cause dd dedup, funkcia z gui_investigation.go); tá istá template.FuncMap schéma ako ostatné gui* helpery)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement S1: KPI karta „Running inv" → „Running investigations" — Value = count(state=investigating) z nového guiDashboardData.Investigating poľa (capture v guiRunningInvestigations loope, 0 nových query M2, cap-aware „10+" pri ≥ guiDashboardListLimit), Tooltip „state=investigating"; guiRunningInvestigations vracia dvojicu (všetky neterminálne, investigating-only); zoznamová sekcia #running-investigations nezmenená = všetky neterminálne stavy; readapi/store/interface nedotknuté, GUI-path-only)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S2: endpointGUIDeadLetterRequeue = "POST /admin/dead-letters/{id}/requeue" — audit-ID GUI mutačnej route mimo /api/v1 (F16), mirror endpointGUIAdmin*)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: guiViewFromPath „/quality…" → guiQualityView (aria-current) + endpointGUIQualityArbitrationRun audit identifikátor GUI triggera MIMO /api/v1)

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (UI-10 M1a: audit identifikátory GUI fronty — endpointGUIReviewQueueDecide/Undo/Claim nahradzujú 4 pôvodné akčné endpointy (LD3: jeden endpoint rozhodnutia, akcia je v hash-i tela), aby audit stopa niesla skutočnú GUI cestu MIMO /api/v1)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (endpointGUIInvestigationCancel = "POST /investigations/{id}/cancel" — audit identifikátor GUI cancel route MIMO /api/v1, mirror endpointGUIInvestigationFeedback)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN sweep — display konštanty preložené podľa záväzného glossára; komentáre, interné non-UI errory, routy a #311 EN konštanty nedotknuté)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (EN baseline — problemWindowTodayLabel „Today" + guiFunnelStage.WindowLabel (wire problemWindowToday/„dnes" a data-window atribút ZACHOVANÉ), verdict chip tooltip „verdict", trend tooltip „prev. 24h"; komentáre, routy, testidy nedotknuté)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (UI-21: guiStatusbandData.StateClass + guiStatusbandStateClass — deterministický stav (#301) → trieda rámu pásu sb-ok/sb-warn/sb-crit; NEZNÁMY stav triedu nemá (D3). Tokeny ani text statusbandu sa nemenia — mení sa len farba rámu podľa prototypu v1.2)

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (variant 1: guiViewFromPath case "/api-access" → guiAPIAccessView pre aria-current nav odkaz; žiadna iná zmena mapovania)
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
