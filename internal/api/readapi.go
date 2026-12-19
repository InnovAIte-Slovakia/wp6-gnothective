// Seam rozhrania, query typy a response DTO pre requirement read API
// D1–D8/D11/D12; §2.7.1 vrstva 1, konvencie §2.7.2).
//
// Vrstvenie (§4.5): api NESMIE importovať store. Konzument (api)
// tu deklaruje ÚZKE čítacie seam-y a implementáciu nasadí kompozičný koreň
// cmd/gnothective/main.go adaptérom nad store repo — rovnaký režim ako
// IdempotencyStore (idempotency.go) a FlowInventory (flows.go). S1 dodal
// store prístupy (repo_readapi.go, repo_stats.go); S3 ich tu naviaže.
//
// ID cez seam lezia ako KANONICKÝ TEXT (lowercase UUID string), nie pgtype:
// pgtype je závislosť store a cez seam netekkne (rovnako Time namiesto
// pgtype.Timestamptz — nulový čas = SQL NULL, konvencia rfc3339UTC).
//
// D13 väzby (ETag): tieto typy nesú presne tie polia, ktoré D13 menuje ako
// vstup validátora (E-01 row, E-02 last_seen, E-04 state hash, E-10 row,
// stats obsah) — S3 ich zloží do computeETag (etag.go).
//
// D4 „naposledy zaznamenané výskyty": S1 nemal DESC variant
// (hlásené ako obmedzenie), S3 ho doplnil do store (OccurrenceQuery.
// Descending, povolený delta krok) — OccurrenceListQuery.Descending ho
// prenáša; detail problému (D4) berie najnovších N DESC, list výskytov
// (D5) ostáva ASC keyset.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Konštanty obálky (— limit default 50, max 200). Flows majú
// vlastné konštanty (byte-compat D9); read endpointy zdieľajú tieto.
const (
	defaultReadLimit = 50
	maxReadLimit     = 200
)

// Hinty validácie query parametrov (RFC 9457 errors[].hint). Tie isté texty
// opakuje viac endpointov (D1/D2/D3/D4/D5) — jedna konštanta drží hint
// jednotný; zmena textu je tak zmena na jednom mieste (sonar S1192, #89).
const (
	// hintLimitRange — hint k ?limit= (defaultReadLimit/maxReadLimit).
	hintLimitRange = "integer 1..200, default 50"
	// hintRFC3339UTC — hint k časovým parametrom ?since=/?until=.
	hintRFC3339UTC = "RFC 3339 UTC, e.g. 2026-09-09T12:00:00Z"

	// fpSepSince / fpSepSort — oddeľovače v kanonickom odtlačku kurzora
	// (fpTime + sortParam.Canonical() za každým filtrom, sort.go). Tvar fp je
	// súčasťou kontraktu (rovnaký filter ⇒ rovnaký odtlačok); konštanta
	// zabraňuje tomu, aby sa jeden z oddeľovačov v niektorom endpointe
	// preklepol (sonar S1192, #89).
	fpSepSince = "|since="
	fpSepSort  = "|sort="
)

// sortable* — whitelisty zoraditeľných polí per endpoint (sort.go). Súčasťou
// kontraktu je aj DEFAULT: store poradia sú pevné (anomalies ts DESC,
// problems first_seen DESC —, investigations id DESC, acks
// expires_at ASC), takže handler pri prázdnom ?sort= zloží kanonickú defaultu
// a až tú posiela do fp helperov (ParseSort defaulta je ASC — nesmie sa tu
// slepo použiť na fields s DESC poradím).
var (
	sortableAnomalyFields         = []string{"ts"}
	sortableProblemFields         = []string{"first_seen_at"}
	sortableInvestigationFields   = []string{"id"}
	sortableAcknowledgementFields = []string{"expires_at"}
)

// default sort hodnoty (kanonický SortParam tvar) pre store-fixed poradia —
// handler ich použije, keď ?sort= absentný. Zhodujú sa s kľúčenmi, po ktorých
// stránkuje store (inak by fp viazal na inú pozíciu, než sa stránkuje).
const (
	defaultAnomalySort         = "-ts"
	defaultProblemSort         = "-first_seen_at"
	defaultInvestigationSort   = "-id"
	defaultAcknowledgementSort = "expires_at"
)

// validProblemBand — P-band filter (D3). Hodnoty zrkadlia triage.BandP1..P4
// (l4.go) a store validáciu (repo_readapi.go pBands) — zrkadlový zoznam je
// zámerný (api nesmie importovať core/triage ani store, §4.5); mení sa
// spolu s nimi.
var validProblemBands = []string{"P1", "P2", "P3", "P4"}

func validProblemBand(band string) bool {
	for _, b := range validProblemBands {
		if b == band {
			return true
		}
	}
	return false
}

// D2 časové okná zoznamu problémov (UI-8) — hodnoty `?time=` a
// súčasť URL kontraktu segment chipov (chip-time-dnes/24h/7d/all). Prázdne
// okno = bez časového filtra pre volajúcich, ktorí ho neriešia (spätná
// kompatibilita). Hranicu okna počíta SQL v zóne GNOT_TIMEZONE (default
// UTC —, D2).
const (
	problemWindowToday = "dnes"
	problemWindow24h   = "24h"
	problemWindow7d    = "7d"
	problemWindowAll   = "all"
	// defaultProblemWindow — default zoznamu (D2): 7 dní.
	defaultProblemWindow = problemWindow7d
)

// validProblemWindow — D2 okná sú uzavretý zoznam; neznáme okno = 400 (tichá
// defaulta by vrátila iný rozsah, než operátor klikol).
func validProblemWindow(window string) bool {
	switch window {
	case problemWindowToday, problemWindow24h, problemWindow7d, problemWindowAll:
		return true
	}
	return false
}

// validAcknowledgementKind — E-10 kind (store models.go: „flow|problem").
var validAcknowledgementKinds = []string{"flow", "problem"}

func validAcknowledgementKind(kind string) bool {
	for _, k := range validAcknowledgementKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// ---- kľúčová pozícia -------------------------------------------------------

// ReadCursor — dekódovaná kľúčová pozícia na strane api (preklad HMAC tokenu
// na pozíciu robí decodeCursor; tu leží len výsledok pre seam). Ts nulový =
// pozícia iba po ID (investigations: kľúčen je samotné UUIDv7 id).
type ReadCursor struct {
	Ts time.Time
	ID string
}

// cursorPositionSep — oddeľovač dvojice (ts,id) v `last` reťazci kurzora.
// Voliteľný: reťazec bez neho je id-only pozícia (investigations).
const cursorPositionSep = "|"

// encodeKeysetPosition — (ts,id) → kanonický `last` reťazec kurzora. Ts nulový
// = id-only formát. Kanonizáciu robí VOLAJÚCI (cursormac.go:41 — tu platí
// rovnako): formát je jediný, aby encode/decode nemohli rozísť.
func encodeKeysetPosition(ts time.Time, id string) string {
	if ts.IsZero() {
		return id
	}
	return ts.UTC().Format(time.RFC3339Nano) + cursorPositionSep + id
}

// decodeKeysetPosition — `last` reťazec → (ts,id). Dvojica sa PARSE-uje prísne
// (RFC 3339/Nano); poškodený formát = chyba, nie tichá defaulta od začiatku
// (rovnaká kultúra ako decodeCursor — tichý reset by vrátil duplikáty 1. strany).
func decodeKeysetPosition(last string) (time.Time, string, error) {
	if last == "" {
		return time.Time{}, "", fmt.Errorf("api: empty cursor position")
	}
	i := strings.IndexByte(last, cursorPositionSep[0])
	if i < 0 {
		return time.Time{}, last, nil // id-only pozícia (investigations)
	}
	ts, err := time.Parse(time.RFC3339Nano, last[:i])
	if err != nil {
		return time.Time{}, "", fmt.Errorf("api: cursor position timestamp: %w", err)
	}
	id := last[i+1:]
	if id == "" {
		return time.Time{}, "", fmt.Errorf("api: cursor position id must not be empty")
	}
	return ts, id, nil
}

// ---- obálka zoznamu ---------------------------------------------------------

// listEnvelope — obálka {items[], next_cursor, total_estimate, _links{self,next}}
// (flows.go má vlastnú nestypovú verziu — D9 byte-compat).
//
// total_estimate pre DB-backed listy je SKUTOČNÝ odhad, nie klam: pri skrátenej
// stránke je to dolný odhad (limit+1 sentinel), pri konečnej presný počet.
// Presne preto sa pole volá estimate — flows poznávajú presný počet (in-memory
// read-model), DB listy nie (žiadny COUNT nad filter bez novej store metódy —
// S1 to vedome nepridal).
type listEnvelope[T any] struct {
	Items         []T       `json:"items"`
	NextCursor    *string   `json:"next_cursor"`
	TotalEstimate int       `json:"total_estimate"`
	Links         listLinks `json:"_links"`
}

// newListEnvelope — stavia obálku s always-non-nil items ([] nie null —
// LLM-friendly konvencia §2.7.2, konzument iteruje bez null kontroly).
func newListEnvelope[T any](items []T, total int, next *string, self string) listEnvelope[T] {
	if items == nil {
		items = []T{}
	}
	return listEnvelope[T]{
		Items:         items,
		NextCursor:    next,
		TotalEstimate: total,
		Links:         listLinks{Self: self, Next: next},
	}
}

// parseReadLimit — ?limit= pre read endpointy (1..200, default 50).
// Explicitná hodnota mimo rozsahu = validačná chyba, nie tichá defaulta
// (rovnaké pravidlo ako parseFlowsLimit — fail-fast requirement).
func parseReadLimit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultReadLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("limit must be an integer, got %q", raw)
	}
	if n < 1 || n > maxReadLimit {
		return 0, fmt.Errorf("limit must be 1..%d, got %d", maxReadLimit, n)
	}
	return n, nil
}

// ---- odtlačky kurzora (fp) --------------------------------------------------
//
// Kanonický tvar „k=v|k=v|sort=…" (flowsCursorFP, flows.go:362). Pravidlá
// kanonizácie NIE SU dekorácia — fp viaže výsledkovú množinu
//   - flow sa zakladá lowercase, lebo store filtruje lower(flow)=lower($1)
//     (tá istá množina);
//   - level/state/band/verdict sa zakladajú AS-IS, lebo store porovnáva
//     presne („HIGH" je INÁ množina než „high" — fp to musí rozlíšiť);
//   - UUID sa zakladá lowercase (kanonický text UUID je lowercase);
//   - čas cez RFC 3339 UTC (nano) — viacero zápisov toho istého okamihu
//     (+02:00 vs Z) musí dať TENTO ISTÝ odtlačok.

func fpTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// anomaliesCursorFP — D1: flow/level/since/until + sort
// service/entity filtre OUT — orchestrator, S1 hlavička repo_readapi.go).
func anomaliesCursorFP(flow, level string, since, until time.Time, sortParam SortParam) string {
	return "flow=" + strings.ToLower(strings.TrimSpace(flow)) +
		"|level=" + strings.TrimSpace(level) +
		fpSepSince + fpTime(since) +
		"|until=" + fpTime(until) +
		fpSepSort + sortParam.Canonical()
}

// problemsCursorFPInput — vstup odtlačku kurzora zoznamu problémov (D3): práve
// tie hodnoty, ktoré menia výsledkovú množinu. Zbalené do structu zámerne —
// po rozšírení o D2 okno a ⚑ filter by ich bolo deväť pozičných
// parametrov, čo je nečitateľné a sonar go:S107 (max 7) na novom kóde padá
// (new_violations > 0 = červený quality gate, pipeline 5028/5029).
type problemsCursorFPInput struct {
	State      string
	Flow       string
	EntityHost string
	EntityIP   string
	Band       string
	Since      time.Time
	Sort       SortParam
	TimeWindow string
	ReviewOnly bool
}

// problemsCursorFP — D3: state/flow/entity_host/entity_ip/band/since + sort
// + D2 okno a ⚑ filter (kurzor z 24h okna nesmie
// ticho stránkovať v 7d okne). Now nie je súčasťou fp: (percentilové okno sa
// pohybuje s hodinami; kurzor by inam padal pri každom ticku — filter sa tým
// nemení); okno aj review sú naopak stabilné LABELY, takže do odtlačku patria.
func problemsCursorFP(in problemsCursorFPInput) string {
	return "state=" + strings.TrimSpace(in.State) +
		"|flow=" + strings.ToLower(strings.TrimSpace(in.Flow)) +
		"|host=" + strings.TrimSpace(in.EntityHost) +
		"|ip=" + strings.TrimSpace(in.EntityIP) +
		"|band=" + strings.TrimSpace(in.Band) +
		fpSepSince + fpTime(in.Since) +
		"|window=" + strings.TrimSpace(in.TimeWindow) +
		"|review=" + strconv.FormatBool(in.ReviewOnly) +
		fpSepSort + in.Sort.Canonical()
}

// investigationsCursorFP — D6: state/verdict/problem_id/since
// sort je fixný -id (store ORDER BY i.id DESC, UUIDv7).
func investigationsCursorFP(state, verdict, problemID string, since time.Time) string {
	return "state=" + strings.TrimSpace(state) +
		"|verdict=" + strings.TrimSpace(verdict) +
		"|problem=" + strings.ToLower(strings.TrimSpace(problemID)) +
		fpSepSince + fpTime(since) +
		"|sort=-id"
}

// acknowledgementsCursorFP — D11: kind/expires_before; sort je
// fixný expires_at ASC (store ListActive ORDER BY expires_at, id).
func acknowledgementsCursorFP(kind string, expiresBefore time.Time) string {
	return "kind=" + strings.TrimSpace(kind) +
		"|expires_before=" + fpTime(expiresBefore) +
		fpSepSort + defaultAcknowledgementSort
}

// occurrencesCursorFP — D5: fingerprint je súčasťou cesty, no fp ho MUSÍ
// niesť: kurzor z výskytov problému A nesmie prejsť na problém B
// (scope-mismatch = 400 s hintom na restart, nie tichá zmena množiny).
func occurrencesCursorFP(fingerprint string) string {
	return "fingerprint=" + strings.TrimSpace(fingerprint) + "|sort=ts"
}

// ---- E-01 anomalies ----------------------------------------------------------

// AnomalyListQuery — filter+paginácia GET /api/v1/anomalies.
// Nulové hodnoty = filter vypnutý (pitfall note: nulová cesta je platný
// stav, nie len „defaulta niečoho"). Limit už clamped parseReadLimit.
type AnomalyListQuery struct {
	Flow  string
	Level string
	Since time.Time
	Until time.Time
	Limit int
	After *ReadCursor // nil = prvá strana
}

// AnomalyRow — riadok E-01 cez seam (ID kanonický text; Level prázdny =
// SQL NULL, Severity null pre event bez nálezu).
type AnomalyRow struct {
	ID          string
	Ts          time.Time
	Flow        string
	FlowType    string
	Source      string
	Level       string
	Fingerprint string
	Truncated   bool
	Raw         json.RawMessage
}

// AnomalyReadProvider — čítací seam E-01 (D1/D2/D5). Get* vracajú
// (row, found, err): store ErrNoRows sa mapuje na found=false, NIE na chybu
// (404 je platná odpoveď, nie porucha služby).
type AnomalyReadProvider interface {
	ListAnomalies(ctx context.Context, q AnomalyListQuery) ([]AnomalyRow, error)
	GetAnomaly(ctx context.Context, id string) (AnomalyRow, bool, error)
	// ListOccurrences — výskytová kronika fingerprintu (D5 + D4 detail).
	// Poradie: ts ASC, id ASC (S1 kontrakt) alebo Descending=reversed
	// (OccurrenceListQuery.Descending — D4 „last occurrences", docs:381).
	ListOccurrences(ctx context.Context, fingerprint string, q OccurrenceListQuery) ([]AnomalyRow, error)
}

// OccurrenceListQuery — paginácia výskytov (fingerprint je parameter metódy).
// Descending=true = najnovších N (D4 detail), false = kronologicky (D5 list);
// nulová hodnota je D5 cesta — pitfall note.
type OccurrenceListQuery struct {
	Limit      int
	After      *ReadCursor
	Descending bool
}

type anomalyDTO struct {
	ID          string   `json:"id"`
	Ts          string   `json:"ts"`
	Flow        string   `json:"flow"`
	FlowType    string   `json:"flow_type,omitempty"`
	Source      string   `json:"source,omitempty"`
	Level       string   `json:"level,omitempty"`
	Fingerprint string   `json:"fingerprint"`
	Truncated   bool     `json:"truncated,omitempty"`
	Links       selfLink `json:"_links"`
}

// anomalyDetailDTO — D2: celý záznam (raw verbatim) + odvodený odkaz na
// problém cez fingerprint. ProblemID prázdny = fingerprint zatiaľ nemá
// problém (pole aj odkaz sa vynechajú — neprázdny "" odkaz by bol klam).
type anomalyDetailDTO struct {
	ID          string             `json:"id"`
	Ts          string             `json:"ts"`
	Flow        string             `json:"flow"`
	FlowType    string             `json:"flow_type,omitempty"`
	Source      string             `json:"source,omitempty"`
	Level       string             `json:"level,omitempty"`
	Fingerprint string             `json:"fingerprint"`
	Truncated   bool               `json:"truncated,omitempty"`
	Raw         json.RawMessage    `json:"raw,omitempty"`
	ProblemID   string             `json:"problem_id,omitempty"`
	Links       anomalyDetailLinks `json:"_links"`
}

type anomalyDetailLinks struct {
	Self    string `json:"self"`
	Problem string `json:"problem,omitempty"`
}

// occurrenceItemDTO — D5 riadok: „anomaly IDs + timestamps".
type occurrenceItemDTO struct {
	ID          string   `json:"id"`
	Ts          string   `json:"ts"`
	Fingerprint string   `json:"fingerprint"`
	Links       selfLink `json:"_links"`
}

func anomalySelfLink(id string) string { return "/api/v1/anomalies/" + id }
func problemSelfLink(id string) string { return "/api/v1/problems/" + id }

// problemOccurrencesLink — jediný staviteľ URL výskytovej kroniky (review finding F4
// cesta + voliteľný query reťazec (`?…` z selfQuery, cursor už
// vynechaný). Handlery si cestu neskladajú inline — dva nezávislé staviteľe
// by sa mohli rozísť (link bez filtračných parametrov = iná kolekcia).
func problemOccurrencesLink(id, query string) string {
	return "/api/v1/problems/" + id + "/occurrences" + query
}
func investigationSelfLink(id string) string { return "/api/v1/investigations/" + id }
func investigationReportLink(id string) string {
	return "/api/v1/investigations/" + id + "/report"
}

func toAnomalyDTO(r AnomalyRow) anomalyDTO {
	return anomalyDTO{
		ID: r.ID, Ts: rfc3339UTC(r.Ts), Flow: r.Flow, FlowType: r.FlowType,
		Source: r.Source, Level: r.Level, Fingerprint: r.Fingerprint,
		Truncated: r.Truncated,
		Links:     selfLink{Self: anomalySelfLink(r.ID)},
	}
}

func toAnomalyDetailDTO(r AnomalyRow, problemID string) anomalyDetailDTO {
	d := anomalyDetailDTO{
		ID: r.ID, Ts: rfc3339UTC(r.Ts), Flow: r.Flow, FlowType: r.FlowType,
		Source: r.Source, Level: r.Level, Fingerprint: r.Fingerprint,
		Truncated: r.Truncated,
		Raw:       r.Raw,
		Links:     anomalyDetailLinks{Self: anomalySelfLink(r.ID)},
	}
	if problemID != "" {
		d.ProblemID = problemID
		d.Links.Problem = problemSelfLink(problemID)
	}
	return d
}

func toOccurrenceItemDTO(r AnomalyRow) occurrenceItemDTO {
	return occurrenceItemDTO{
		ID: r.ID, Ts: rfc3339UTC(r.Ts), Fingerprint: r.Fingerprint,
		Links: selfLink{Self: anomalySelfLink(r.ID)},
	}
}

// ---- E-02/E-03 problems ------------------------------------------------------

// ProblemListQuery — filter+paginácia GET /api/v1/problems.
// Now je explicitné „teraz" pre percentilové P-band okno (pitfall note
// čas chodí cez parameter, nie cez time.Now uvnútri seamu — test.injectuje).
// Ascending=false = default store DESC (first_seen DESC, id DESC).
type ProblemListQuery struct {
	State      string
	Flow       string
	EntityHost string
	EntityIP   string
	Band       string // P1..P4; validuje handler pred volaním (400 s hintom)
	Since      time.Time
	Now        time.Time
	// TimeWindow — D2 okno nad last_seen: dnes|24h|7d|all; prázdne
	// = bez filtra (volajúci, ktorý okno nerieši — spätná kompatibilita).
	TimeWindow string
	// ReviewOnly — iba problémy s pending review bodom (⚑ chip).
	ReviewOnly bool
	Ascending  bool
	Limit      int
	After      *ReadCursor
}

// ProblemRow — riadok E-02 cez seam. Severity prázdny = NULL (neposkórované
// median ešte neexistuje); PriorityScore nil = NULL; Anchors = jsonb verbatim
// (doménová transformácia na []domain.Anchor patrí api vrstve — decodeAnchors).
type ProblemRow struct {
	ID              string
	Fingerprint     string
	FirstSeen       time.Time
	LastSeen        time.Time
	RecurrenceCount int
	Severity        string
	State           string
	Anchors         json.RawMessage
	PriorityScore   *float64
	LastChange      time.Time

	// Verdict-first polia zoznamu (UI-7). Nulová hodnota = neznáme
	// (pitfall note konvencia): prázdny Band ⇒ šablóna vykreslí „—", prázdny
	// Verdict/InvestigationState ⇒ „—" / „— inv" (riadok bez investigácie).
	// Plní ich výhradne store list dotaz (jeden LATERAL join — žiadne per-riadok
	// dotazy, N+1 na verdict je zakázané).
	Band               string
	Verdict            string // root_cause_status poslednej investigácie
	InvestigationState string // state poslednej investigácie
	HasPendingReview   bool   // pending bod fronty revízie (⚑ v riadku)
	Occ24h             int    // výskyty za 24 h (trend)
	OccPrev24h         int    // výskyty za predchádzajúcich 24 h (trend)
}

// ClusterRow — riadok E-03 korelačnej kopy (D4 detail).
type ClusterRow struct {
	ID            string
	Category      string
	SharedAnchors json.RawMessage
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// BandCounts — pravdivé počty P-bandov pre KPI (D1/D3): každé
// číslo je COUNT(*) nad TOU ISTOU D1 klasifikáciou ako zoznam (žiadny LIMIT —
// zákaz vzoru len(list) pri guiDashboardListLimit=10). P1New24h / P1Prev24h sú
// dve po sebe idúce 24h okná nad last_seen (D2). Nulová hodnota = prázdna
// populácia, nie chyba (pitfall note konvencia).
type BandCounts struct {
	P1, P2, P3, P4 int
	Total          int
	P1New24h       int
	P1Prev24h      int
}

// ProblemChipCounts — pravdivé počty segment chipov zoznamu problémov (D3,
// bandy P1..P4, VŠETKO (Total) a počet pending review bodov
// (Review, ⚑). Každé číslo je COUNT(*) nad predikátom zoznamu v AKTUÁLNOM D2
// okne — nikdy počet riadkov ukážky (zakázaný vzor K-8).
type ProblemChipCounts struct {
	P1, P2, P3, P4 int
	Total          int
	Review         int
}

// ProblemReadProvider — čítací seam E-02 + E-03 (D2 link / D3 / D4).
// GetProblemByFingerprint je D2 „odkaz na odvodený problém": fingerprint =
// identita problému (store GetByFingerprint).
type ProblemReadProvider interface {
	ListProblems(ctx context.Context, q ProblemListQuery) ([]ProblemRow, error)
	// BandCounts — COUNT(*) per P-band (D1) + D2 24h okná P1, jedným dotazom
	// nad percentilovým CTE („teraz" ide cez parameter — pitfall note).
	BandCounts(ctx context.Context, now time.Time) (BandCounts, error)
	// ChipCounts — pravdivé počty segment chipov (D1 bandy, VŠETKO, ⚑) v D2
	// časovom okne (D3): jeden grupovaný count dotaz, žiadny LIMIT
	// zoznamu sa do počtu nepremieta (K-8).
	ChipCounts(ctx context.Context, now time.Time, timeWindow string, reviewOnly bool) (ProblemChipCounts, error)
	GetProblem(ctx context.Context, id string) (ProblemRow, bool, error)
	GetProblemByFingerprint(ctx context.Context, fingerprint string) (ProblemRow, bool, error)
	// ClustersForProblem — kopy, v ktorých je problém (store
	// ListClustersForInstance; zvyčajne 0..1, limit obrubuje aj merge históriu).
	ClustersForProblem(ctx context.Context, problemID string, limit int) ([]ClusterRow, error)
	// ClusterMemberCount — veľkosť kopy (store MemberCount).
	ClusterMemberCount(ctx context.Context, clusterID string) (int64, error)
	// ClusterProblemIDs — členovia kopy (store ListMembers — iba ID problémov;
	// D4 potrebuje „korelačný klaster", nie celé problémy).
	ClusterProblemIDs(ctx context.Context, clusterID string) ([]string, error)
}

// anchorDTO — kotva ukotvenia (domain.Anchor bez JSON tagov sa neseriale
// priamo: kontrakt chce snake_case, nie Go PascalCase).
type anchorDTO struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type problemDTO struct {
	ID              string      `json:"id"`
	Fingerprint     string      `json:"fingerprint"`
	State           string      `json:"state"`
	Severity        string      `json:"severity,omitempty"`
	FirstSeen       string      `json:"first_seen"`
	LastSeen        string      `json:"last_seen"`
	RecurrenceCount int         `json:"recurrence_count"`
	PriorityScore   *float64    `json:"priority_score"`
	Anchors         []anchorDTO `json:"anchors"`
	LastChange      string      `json:"last_change,omitempty"`
	Links           selfLink    `json:"_links"`
}

// clusterDTO — kopa v detaile problému. Own members/member_count: kopa je
// unit of investigation (F-406), konzument bez tohto pole nevie, či ide o
// osamotený problém alebo zhluk.
type clusterDTO struct {
	ID               string      `json:"id"`
	Category         string      `json:"category,omitempty"`
	MemberCount      int64       `json:"member_count"`
	MemberProblemIDs []string    `json:"member_problem_ids"`
	SharedAnchors    []anchorDTO `json:"shared_anchors"`
}

// problemDetailDTO — D4: detail + korelačná kopa + výskytová kronika
// (posledné N výskytov — rozsah N a smer rieši handler, hlavička súboru).
type problemDetailDTO struct {
	problemDTO
	Clusters        []clusterDTO        `json:"clusters"`
	LastOccurrences []occurrenceItemDTO `json:"last_occurrences"`
}

// decodeAnchors — jsonb anchors verbatim → []domain.Anchor (doménová
// transformácia api vrstvy, nie store). Odolnosť na pitfall note
// null/absentná jsonb dekoduje na „null" bajty, nie nil — obe znamenajú
// prázdnu množinu, nikdy to nie je chyba.
func decodeAnchors(raw json.RawMessage) ([]domain.Anchor, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []domain.Anchor{}, nil
	}
	var out []domain.Anchor
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("api: decode anchors: %w", err)
	}
	if out == nil {
		out = []domain.Anchor{}
	}
	return out, nil
}

func anchorsToDTO(as []domain.Anchor) []anchorDTO {
	out := make([]anchorDTO, 0, len(as))
	for _, a := range as {
		out = append(out, anchorDTO{Type: a.Type, Value: a.Value})
	}
	return out
}

func toProblemDTO(r ProblemRow) (problemDTO, error) {
	anchors, err := decodeAnchors(r.Anchors)
	if err != nil {
		return problemDTO{}, err
	}
	return problemDTO{
		ID: r.ID, Fingerprint: r.Fingerprint, State: r.State, Severity: r.Severity,
		FirstSeen: rfc3339UTC(r.FirstSeen), LastSeen: rfc3339UTC(r.LastSeen),
		RecurrenceCount: r.RecurrenceCount, PriorityScore: r.PriorityScore,
		Anchors: anchorsToDTO(anchors), LastChange: rfc3339UTC(r.LastChange),
		Links: selfLink{Self: problemSelfLink(r.ID)},
	}, nil
}

func toClusterDTO(r ClusterRow, memberCount int64, memberIDs []string) (clusterDTO, error) {
	anchors, err := decodeAnchors(r.SharedAnchors)
	if err != nil {
		return clusterDTO{}, err
	}
	if memberIDs == nil {
		memberIDs = []string{}
	}
	return clusterDTO{
		ID: r.ID, Category: r.Category, MemberCount: memberCount,
		MemberProblemIDs: memberIDs, SharedAnchors: anchorsToDTO(anchors),
	}, nil
}

// toProblemDetailDTO — D4 skladá detail z už prevedených kusov (volajúci
// držal seam volania; transformácia nepredpokladá, že ich sama nerobí).
func toProblemDetailDTO(base problemDTO, clusters []clusterDTO, occurrences []AnomalyRow) problemDetailDTO {
	if clusters == nil {
		clusters = []clusterDTO{}
	}
	occs := make([]occurrenceItemDTO, 0, len(occurrences))
	for _, o := range occurrences {
		occs = append(occs, toOccurrenceItemDTO(o))
	}
	return problemDetailDTO{problemDTO: base, Clusters: clusters, LastOccurrences: occs}
}

// ---- E-04..E-07 investigations ----------------------------------------------

// InvestigationListQuery — filter+paginácia GET /api/v1/investigations
// AfterID = kľúčen iba id (UUIDv7, store ORDER BY i.id DESC)
// prázdne = prvá strana.
type InvestigationListQuery struct {
	State     string
	Verdict   string // root_cause_status z E-07 join (store kanonické hodnoty)
	ProblemID string // = problem_cluster_id (F-406: unit of investigation je kopa)
	Since     time.Time
	Limit     int
	AfterID   string
}

// InvestigationRow — E-04 riadok; RootCauseStatus/VerifierVerdict z E-07
// LEFT JOIN (prázdne = zatiaľ bez reportu/verdiktu).
type InvestigationRow struct {
	ID               string
	ProblemClusterID string
	State            string
	Attempt          int
	StartedAt        time.Time
	FinishedAt       time.Time
	AgentModel       string
	VerifierModel    string
	FallbackUsed     json.RawMessage
	StallReason      string
	Budget           json.RawMessage
	BudgetUsed       json.RawMessage
	TokenCost        int64
	RootCauseStatus  string
	VerifierVerdict  string
	// DataLimited — príznak „UNRESOLVED kvôli nedostupným dátam" z E-07
	// reportu (000031, requirement); riadok bez reportu = false
	// (store join COALESCE). Absencia flagu = false — NIKDY sa neinferuje
	// z prítomnosti sources (legacy tvar sources bez flagu; v1.1 generátor
	// ho už negeneruje); sources nesie len
	// report.json (document), cez seam sa neprenášajú.
	DataLimited bool
}

// HypothesisRow — E-06 riadok cez seam (EvidenceIDs kanonické texty UUID).
// EliminatedBy/QuotedEvidence (UI-14) sú forenzné polia eliminácie
// evidence IDs, ktoré elimináciu podopierajú (000038, uuid[]), a snippety, ktoré
// citation gate odmietol (000032, jsonb pole textov). Detail ich potrebuje pre
// protidôkaz vyradenej hypotézy; ostatné cesty ich ignorujú.
type HypothesisRow struct {
	ID             string
	Ord            int
	Text           string
	Status         string // PROVEN|ELIMINATED|UNRESOLVED|ACTIVE|REJECTED_CLAIM (000034 CHECK)
	EvidenceIDs    []string
	Reason         string
	EliminatedBy   []string
	QuotedEvidence []string
}

// EvidenceRow — E-05 riadok cez seam. RawResult je verbatim nástrojový
// výstup (256 KB strop DS-08): DTO ho líši len na detail, nie v zozname.
type EvidenceRow struct {
	ID         string
	Tool       string
	Query      string
	Ts         time.Time
	ResultHash string
	RawResult  json.RawMessage
}

// MemoryRow — investigation_memory riadok cez seam (000044, review finding
// AK-7): modelom zapísaný fakt behu + dôkazy, o ktoré sa opiera. EvidenceIDs sú
// kanonické texty UUID (≥1 vynútené write pathom aj DB CHECK — štruktúrovaný
// zdroj, žiadny voľný text); FullBacked = P3 predikát „všetky uvedené dôkazy sú
// plné" (complete=true alebo full_loaded_at NOT NULL) počítaný v read vrstve.
type MemoryRow struct {
	Turn        int
	Fact        string
	EvidenceIDs []string
	FullBacked  bool
	CreatedAt   time.Time
}

// ReportRow — E-07 riadok cez seam (D7 verdict + D8 report). Document je
// jsonb verbatim (štruktúra patrí producerovi reportu, api ju nepretláča).
type ReportRow struct {
	ID              string
	InvestigationID string
	RootCauseStatus string
	Confidence      *float64
	Markdown        string
	Document        json.RawMessage
	VerifierVerdict string
	QuorumDegraded  bool
	CreatedAt       time.Time
}

// InvestigationReadProvider — čítací seam E-04+E-05+E-06+E-07 (D6/D7/D8) +
// investigation_memory (000044, review finding AK-7).
type InvestigationReadProvider interface {
	ListInvestigations(ctx context.Context, q InvestigationListQuery) ([]InvestigationRow, error)
	GetInvestigation(ctx context.Context, id string) (InvestigationRow, bool, error)
	ListHypotheses(ctx context.Context, investigationID string) ([]HypothesisRow, error)
	ListEvidence(ctx context.Context, investigationID string) ([]EvidenceRow, error)
	// ListInvestigationMemory — pamäť behu v poradí zápisu (turn ASC); read-only
	// pre GUI (AK-7), nikdy nevstupuje do gate ani verdict cesty.
	ListInvestigationMemory(ctx context.Context, investigationID string) ([]MemoryRow, error)
	GetReport(ctx context.Context, investigationID string) (ReportRow, bool, error)
}

type investigationLinks struct {
	Self   string `json:"self"`
	Report string `json:"report"`
}

type investigationDTO struct {
	ID               string             `json:"id"`
	ProblemClusterID string             `json:"problem_cluster_id"`
	State            string             `json:"state"`
	Attempt          int                `json:"attempt"`
	RootCauseStatus  string             `json:"root_cause_status,omitempty"`
	VerifierVerdict  string             `json:"verifier_verdict,omitempty"`
	DataLimited      bool               `json:"data_limited,omitempty"`
	StallReason      string             `json:"stall_reason,omitempty"`
	TokenCost        int64              `json:"token_cost"`
	StartedAt        string             `json:"started_at,omitempty"`
	FinishedAt       string             `json:"finished_at,omitempty"`
	Links            investigationLinks `json:"_links"`
}

type hypothesisDTO struct {
	ID          string   `json:"id"`
	Ord         int      `json:"ord"`
	Text        string   `json:"text"`
	Status      string   `json:"status"`
	EvidenceIDs []string `json:"evidence_ids"`
	Reason      string   `json:"reason,omitempty"`
}

type evidenceDTO struct {
	ID         string          `json:"id"`
	Tool       string          `json:"tool"`
	Query      string          `json:"query,omitempty"`
	Ts         string          `json:"ts"`
	ResultHash string          `json:"result_hash,omitempty"`
	RawResult  json.RawMessage `json:"raw_result,omitempty"`
}

// investigationCostDTO — D7 „náklady": budget/budget_used/fallback sú jsonb
// verbatim (štruktúru definuje L5 budgeting, nie API kontrakt).
type investigationCostDTO struct {
	TokenCost    int64           `json:"token_cost"`
	Budget       json.RawMessage `json:"budget,omitempty"`
	BudgetUsed   json.RawMessage `json:"budget_used,omitempty"`
	FallbackUsed json.RawMessage `json:"fallback_used,omitempty"`
}

// investigationDetailDTO — D7: stav + hypotézy (E-06) + dôkazy (E-05) +
// náklady + stall_reason; polling kontrakt (30 s / ×2 / 40 min, §2.7.3)
// číta primárne tento detail + ETag.
type investigationDetailDTO struct {
	ID               string               `json:"id"`
	ProblemClusterID string               `json:"problem_cluster_id"`
	State            string               `json:"state"`
	Attempt          int                  `json:"attempt"`
	AgentModel       string               `json:"agent_model,omitempty"`
	VerifierModel    string               `json:"verifier_model,omitempty"`
	DataLimited      bool                 `json:"data_limited,omitempty"`
	StallReason      string               `json:"stall_reason,omitempty"`
	StartedAt        string               `json:"started_at,omitempty"`
	FinishedAt       string               `json:"finished_at,omitempty"`
	Cost             investigationCostDTO `json:"cost"`
	Hypotheses       []hypothesisDTO      `json:"hypotheses"`
	Evidence         []evidenceDTO        `json:"evidence"`
	Links            investigationLinks   `json:"_links"`
}

// reportDTO — D8 application/json flavor. text/markdown flavor je Markdown
// pole ako samostatné telo (handler, Content negotiation) — tu sa neopakuje,
// duplikovať md v json flavore by bol druhý zdroj pravdy.
type reportDTO struct {
	ID              string          `json:"id"`
	InvestigationID string          `json:"investigation_id"`
	RootCauseStatus string          `json:"root_cause_status"`
	Confidence      *float64        `json:"confidence"`
	VerifierVerdict string          `json:"verifier_verdict,omitempty"`
	QuorumDegraded  bool            `json:"quorum_degraded"`
	Document        json.RawMessage `json:"document,omitempty"`
	CreatedAt       string          `json:"created_at"`
	Links           selfLink        `json:"_links"`
}

func toInvestigationDTO(r InvestigationRow) investigationDTO {
	return investigationDTO{
		ID: r.ID, ProblemClusterID: r.ProblemClusterID, State: r.State,
		Attempt: r.Attempt, RootCauseStatus: r.RootCauseStatus,
		VerifierVerdict: r.VerifierVerdict, DataLimited: r.DataLimited,
		StallReason: r.StallReason, TokenCost: r.TokenCost,
		StartedAt: rfc3339UTC(r.StartedAt), FinishedAt: rfc3339UTC(r.FinishedAt),
		Links: investigationLinks{
			Self: investigationSelfLink(r.ID), Report: investigationReportLink(r.ID),
		},
	}
}

func toInvestigationDetailDTO(r InvestigationRow, hyps []HypothesisRow, evs []EvidenceRow) investigationDetailDTO {
	hdtos := make([]hypothesisDTO, 0, len(hyps))
	for _, h := range hyps {
		ids := h.EvidenceIDs
		if ids == nil {
			ids = []string{}
		}
		hdtos = append(hdtos, hypothesisDTO{
			ID: h.ID, Ord: h.Ord, Text: h.Text, Status: h.Status,
			EvidenceIDs: ids, Reason: h.Reason,
		})
	}
	edtos := make([]evidenceDTO, 0, len(evs))
	for _, e := range evs {
		edtos = append(edtos, evidenceDTO{
			ID: e.ID, Tool: e.Tool, Query: e.Query, Ts: rfc3339UTC(e.Ts),
			ResultHash: e.ResultHash, RawResult: e.RawResult,
		})
	}
	return investigationDetailDTO{
		ID: r.ID, ProblemClusterID: r.ProblemClusterID, State: r.State,
		Attempt: r.Attempt, AgentModel: r.AgentModel, VerifierModel: r.VerifierModel,
		DataLimited: r.DataLimited, StallReason: r.StallReason,
		StartedAt: rfc3339UTC(r.StartedAt), FinishedAt: rfc3339UTC(r.FinishedAt),
		Cost: investigationCostDTO{
			TokenCost: r.TokenCost, Budget: r.Budget,
			BudgetUsed: r.BudgetUsed, FallbackUsed: r.FallbackUsed,
		},
		Hypotheses: hdtos, Evidence: edtos,
		Links: investigationLinks{
			Self: investigationSelfLink(r.ID), Report: investigationReportLink(r.ID),
		},
	}
}

func toReportDTO(r ReportRow) reportDTO {
	return reportDTO{
		ID: r.ID, InvestigationID: r.InvestigationID,
		RootCauseStatus: r.RootCauseStatus, Confidence: r.Confidence,
		VerifierVerdict: r.VerifierVerdict, QuorumDegraded: r.QuorumDegraded,
		Document: r.Document, CreatedAt: rfc3339UTC(r.CreatedAt),
		Links: selfLink{Self: investigationReportLink(r.InvestigationID)},
	}
}

// ---- E-10 acknowledgements ---------------------------------------------------

// AcknowledgementListQuery — filter+paginácia GET /api/v1/acknowledgements
// (CANONICAL name — rozhodnutie frozen-spec). Keyset (expires_at,id)
// ASC = store ListActive poradie.
type AcknowledgementListQuery struct {
	Kind          string    // flow|problem; validuje handler (400 s hintom)
	ExpiresBefore time.Time // nulový = bez hornej hranice
	Limit         int
	After         *ReadCursor
}

// AckRow — riadok E-10 cez seam.
type AckRow struct {
	ID        string
	Kind      string
	Target    string
	TTLHours  int
	Note      string
	CreatedBy string
	ExpiresAt time.Time
}

// AcknowledgementReadProvider — čítací seam E-10 (D11).
type AcknowledgementReadProvider interface {
	ListAcknowledgements(ctx context.Context, q AcknowledgementListQuery) ([]AckRow, error)
}

// ackDTO — bez _links: GET na jednotlivý ack neexistuje (DELETE je vrstva 2,
// requirementx); odkazovať na neregistrovanú cestu by bol klam (flows.go precedent).
type ackDTO struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Target    string `json:"target"`
	TTLHours  int    `json:"ttl_hours"`
	Note      string `json:"note,omitempty"`
	CreatedBy string `json:"created_by,omitempty"`
	ExpiresAt string `json:"expires_at"`
}

func toAckDTO(r AckRow) ackDTO {
	return ackDTO{
		ID: r.ID, Kind: r.Kind, Target: r.Target, TTLHours: r.TTLHours,
		Note: r.Note, CreatedBy: r.CreatedBy, ExpiresAt: rfc3339UTC(r.ExpiresAt),
	}
}

// ---- stats (D12/C1) -----------------------------------------------------------

// VerdictDayRow — agregát E-07 per deň (api kópia store typu — seam nepretína
// hranicu s pgx typmi; StoreVerdictDayRow mapuje adaptér).
type VerdictDayRow struct {
	Day             time.Time
	RootCauseStatus string
	VerifierVerdict string // "" = report bez verdiktu overovača
	Reports         int64
}

// TokenCostDayRow — agregát E-04 per deň (deň = finished_at).
type TokenCostDayRow struct {
	Day            time.Time
	Investigations int64
	TokenCost      int64
}

// CapacityRow — L5 kapacitný read-model (+ C1): slider
// priepustnosť, príchodová rýchlosť, ETA dohnania. BacklogETA nulový =
// „dohnanie nedohraditeľné/nerastie" — pole sa vynechá, falošné ETA je
// horší klam než pravdivá absencia (triage.CatchUpETA rovnaká doktrína).
type CapacityRow struct {
	MaxConcurrent      int
	ThroughputPerHour  float64
	ArrivalRatePerHour float64
	BacklogETA         time.Time
}

// StatsReadProvider — seam D12: kombinuje CountCreatedBetween/CountQueue
// (ProblemRepository), StatsReader agregáty a L5 kapacitný read-model
// (triage/capacity.go + supervisor.go — api ich nesmie importovať, adaptér áno).
type StatsReadProvider interface {
	NewProblemCount(ctx context.Context, from, to time.Time) (int64, error)
	QueueDepth(ctx context.Context) (int64, error)
	// QueueSplit — hĺbka fronty rozdelená na clusterovateľné vs ghost inštancie
	// (CR-135-2, dashboard queue-depth split). Clusterable = ≥1 typed
	// host/ip/k8s kotva; Ghost = bez typovanej kotvy. Súčet = QueueDepth.
	QueueSplit(ctx context.Context) (QueueSplit, error)
	VerdictStatsByDay(ctx context.Context, from, to time.Time) ([]VerdictDayRow, error)
	TokenCostByDay(ctx context.Context, from, to time.Time) ([]TokenCostDayRow, error)
	Capacity(ctx context.Context) (CapacityRow, error)
}

// QueueSplit — rozdelenie hĺbky fronty pre D12 (CR-135-2).
// Clusterable = inštancie s ≥1 typovanou host/ip/k8s kotvou (L3 korelovateľné);
// Ghost = bez typovanej kotvy. Platí Clusterable+Ghost = QueueDepth; obe polia
// sú vždy prítomné (nie nil) — súčet dáva operátorovi overiť konzistenciu.
type QueueSplit struct {
	Clusterable int64
	Ghost       int64
}

// statsResponse — D12 JSON schema, AUTHORED tu (frozen-spec: design decision
// grounded in enumerated prose fields + C1).
type statsResponse struct {
	WindowFrom string        `json:"window_from"`
	WindowTo   string        `json:"window_to"`
	Days       []statsDayDTO `json:"days"`
	Queue      statsQueueDTO `json:"queue"`
}

type statsDayDTO struct {
	Day                    string                 `json:"day"` // YYYY-MM-DD (UTC)
	NewProblems            int64                  `json:"new_problems"`
	Verdicts               []statsVerdictGroupDTO `json:"verdicts"`
	Verifier               statsVerifierDTO       `json:"verifier"`
	InvestigationsFinished int64                  `json:"investigations_finished"`
	TokenCost              int64                  `json:"token_cost"`
}

type statsVerdictGroupDTO struct {
	RootCauseStatus string `json:"root_cause_status"`
	VerifierVerdict string `json:"verifier_verdict,omitempty"`
	Reports         int64  `json:"reports"`
}

// statsVerifierDTO — C1 „verifier pass-rate". PASS_VALUE je OPEN: verifier
// verdict domain (aké hodnoty znamenajú „pass") ešte NEMÁ producer v repo —
// PassRate preto ostáva nil, kým nie sú pass hodnoty dodané cez
// statsInput.PassVerdicts (žiadne vymyslené enum hodnoty: hard rule Unknown).
// Distribúcia + coverage sú pravdivé aj bez toho.
type statsVerifierDTO struct {
	ReportsTotal    int64    `json:"reports_total"`
	ReportsVerified int64    `json:"reports_verified"`
	ReportsPassed   int64    `json:"reports_passed"`
	PassRate        *float64 `json:"pass_rate,omitempty"`
}

type statsQueueDTO struct {
	Depth              int64   `json:"depth"`
	Clusterable        int64   `json:"clusterable"` // queue split: ≥1 typed host/ip/k8s kotva
	Ghost              int64   `json:"ghost"`       // queue split: bez typovanej kotvy; Clusterable+Ghost=Depth
	ConcurrencyLimit   int     `json:"concurrency_limit"`
	ThroughputPerHour  float64 `json:"throughput_per_hour"`
	ArrivalRatePerHour float64 `json:"arrival_rate_per_hour"`
	BacklogETA         string  `json:"backlog_eta,omitempty"`
}

// statsInput — vstupy buildStatsResponse. NewProblemsByDay kľúč = YYYY-MM-DD
// (handler plní per-day — seam pozná len count per window; volanie N× je
// cenovo znesiteľné, okno je max 30 dní). PassVerdicts = množina hodnôt
// verifier_verdict, ktoré znamenajú „pass" (nil = pass-rate neautorizované
// doménou → pole vynechať).
type statsInput struct {
	From             time.Time
	To               time.Time
	NewProblemsByDay map[string]int64
	Verdicts         []VerdictDayRow
	TokenCosts       []TokenCostDayRow
	QueueDepth       int64
	QueueSplit       QueueSplit
	Capacity         CapacityRow
	PassVerdicts     []string
}

// statsDayLayout — deň ako kalendárny deň UTC (store date_trunc('day', … AT
// TIME ZONE 'UTC') — tá istá dlaždica na oboch stranách).
const statsDayLayout = "2006-01-02"

func statsDayKey(t time.Time) string { return t.UTC().Format(statsDayLayout) }

// buildStatsResponse — čistá agregácia (žiadny clock, žiadne seam volania —
// determinizmus testov, pitfall note). Dni sú zjednotená unia kľúčov zo
// všetkých troch zdrojov (nové problémy / verdicty / token cost) a triedené
// lexikograficky = chronologicky (ISO dátum).
func buildStatsResponse(in statsInput) statsResponse {
	passSet := make(map[string]bool, len(in.PassVerdicts))
	for _, p := range in.PassVerdicts {
		passSet[p] = true
	}
	days := aggregateStatsDays(in, passSet)

	keys := make([]string, 0, len(days))
	for k := range days {
		keys = append(keys, k)
	}
	sortStrings(keys)

	resp := statsResponse{
		WindowFrom: rfc3339UTC(in.From),
		WindowTo:   rfc3339UTC(in.To),
		Days:       make([]statsDayDTO, 0, len(keys)),
		Queue: statsQueueDTO{
			Depth:              in.QueueDepth,
			Clusterable:        in.QueueSplit.Clusterable,
			Ghost:              in.QueueSplit.Ghost,
			ConcurrencyLimit:   in.Capacity.MaxConcurrent,
			ThroughputPerHour:  in.Capacity.ThroughputPerHour,
			ArrivalRatePerHour: in.Capacity.ArrivalRatePerHour,
			BacklogETA:         rfc3339UTC(in.Capacity.BacklogETA),
		},
	}
	for _, k := range keys {
		d := *days[k]
		if len(in.PassVerdicts) > 0 && d.Verifier.ReportsTotal > 0 {
			rate := float64(d.Verifier.ReportsPassed) / float64(d.Verifier.ReportsTotal)
			d.Verifier.PassRate = &rate
		}
		resp.Days = append(resp.Days, d)
	}
	return resp
}

// aggregateStatsDays — zjednotenie dní zo všetkých troch zdrojov (nové
// problémy / verdicty / token cost) do dlaždíc. Čistá funkcia (advisory
// funlen extrakcia z buildStatsResponse bez zmeny správania): ZDROJE SA
// SPRACÚVAVUJÚ V TOM ISTOM PORADÍ ako pred extrakciou — NewProblemsByDay,
// potom Verdicts (skupiny + verifier agregáty), potom TokenCosts (prepíšu
// finished/cost dlaždice) — poradie zdrojov je súčasť výsledku.
func aggregateStatsDays(in statsInput, passSet map[string]bool) map[string]*statsDayDTO {
	days := make(map[string]*statsDayDTO)
	day := func(key string) *statsDayDTO {
		d, ok := days[key]
		if !ok {
			d = &statsDayDTO{Day: key, Verdicts: []statsVerdictGroupDTO{}}
			days[key] = d
		}
		return d
	}

	for key, n := range in.NewProblemsByDay {
		day(key).NewProblems = n
	}
	for _, v := range in.Verdicts {
		d := day(statsDayKey(v.Day))
		d.Verdicts = append(d.Verdicts, statsVerdictGroupDTO{
			RootCauseStatus: v.RootCauseStatus,
			VerifierVerdict: v.VerifierVerdict,
			Reports:         v.Reports,
		})
		d.Verifier.ReportsTotal += v.Reports
		if v.VerifierVerdict != "" {
			d.Verifier.ReportsVerified += v.Reports
			if passSet[v.VerifierVerdict] {
				d.Verifier.ReportsPassed += v.Reports
			}
		}
	}
	for _, t := range in.TokenCosts {
		d := day(statsDayKey(t.Day))
		d.InvestigationsFinished = t.Investigations
		d.TokenCost = t.TokenCost
	}
	return days
}

// sortStrings — porovnanie malých kľúčových množín bez importu sort (dni ≤ 30,
// triedenie je súčasťou kontraktu a nemieša sa tu do inej závislosti).
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
