// Read API handery — GET vrstva 1 (requirement §2.7.1, D1–D8/
// D11/D12). Štruktúra každého handlera je tá istá ako handleFlowsList
// (flows.go — miera kontraktu limit/cursor/fp):
//
//  1. cursorGuard — kurzorová route bez podpisového kľúča odpovie 500 SKÔR,
//     než sa počítajú filtre (žiadna tichá degradácia stránkovania);
//  2. validácia parametrov v poradí limit → filter → sort → kurzor
//     (poradie je kontrakt: pri viac chybách naraz vyhráva skoršia,
//     testy pinujú rovnakú prioritu ako flows);
//  3. seam volanie s limit+1 sentinelom → odhalenie ďalšej strany bez COUNT;
//  4. ETag (D13): validátor sa skladá z kanonických častí per typ zdroja
//     (mapping v hlavičke súboru + decision record) a If-None-Match sa
//     hodnotí SKÔR, než sa stava obálka — 304 je úspora pre polling
//     kontrakt (§2.7.3b), nie dekorácia
//  5. obálka {items, next_cursor, total_estimate, _links} (newListEnvelope),
//     next_cursor sa podpisuje z tej istej pozície + odtlačku.
//
// Vrstvenie: handery siahajú len na seam rozhrania (readapi.go) — store
// nepozná; implementácie nasadí kompozičný koreň (cmd/gnothective).
// Chyba seamu = 500 s pravdivým titulkom bez interných detailov
// (InternalError v OpenAPI: „odpoveď neodhaľuje interné detaily").
//
// ETag per D13 (feed mapping, decision record)
//   - anomalies: nemenný riadok E-01 (id+ts; obsah riadku sa už nemení),
//   - problems: E-02 last_seen,
//   - investigations: E-04 state hash (state+attempt+finished_at+
//     stall_reason+token_cost) — presne to, čo sa pri pollingu mení,
//   - report: obsah reportu (E-07 riadok je po zápise nemenný),
//   - acknowledgements: E-10 riadok + expires_at,
//   - stats: hash odpovede (obsah),
//   - flows: snapshot hash (flows.go).
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// Konštanty detailov (rozsahy, ktoré kontrakt nedefinuje menovite —
// zdokumentované vo voľbách S3: decision record).
const (
	// problemDetailLastOccurrences — koľko najnovších výskytov ide do
	// detailu problému („naposledy zaznamenané výskyty").
	problemDetailLastOccurrences = 10
	// problemClusterLookupLimit — hornej závere k zobrazením kôp v detailu
	// (E-03: problém je zvyčajne v 0..1 kope; závera chráni pred
	// degenerovanou merge-históriou, nie pred bežným provozom).
	problemClusterLookupLimit = 8
	// statsWindowDefaultDays / statsWindowMaxDays — okno denných súhrnov
	// (C1 „per day"; S1 agregáty dlaždicujú po dňoch, okno viazané na
	// zdokumentovaný strop statsInput „max 30 dní").
	statsWindowDefaultDays = 14
	statsWindowMaxDays     = 30
)

// writeValidationProblem — 400 RFC 9457 s errors[] hintom poľa (konvencia
// §2.7.2: „agent sa opraví sám"). Detail preberá dôvod z parseru.
func writeValidationProblem(w http.ResponseWriter, field, reason, hint string) {
	writeProblem(w, http.StatusBadRequest, "invalid "+field, reason,
		[]fieldError{{Field: field, Hint: hint}})
}

// writeInternalError — jediné miesto 500 pre read API. Dôvod seamu sa
// NAVONOK neprepisuje (OpenAPI InternalError: neodhaľuje interné detaily);
// what menuje operáciu, nie jej vstup.
func writeInternalError(w http.ResponseWriter, what string) {
	writeProblem(w, http.StatusInternalServerError, "internal error",
		"the "+what+" could not be read; retry later", nil)
}

// isCanonicalUUIDText — kanonický 8-4-4-4-12 tvar, lowercase hex. Cesty aj
// problem_id filter používajú tento tvar (UUIDv7 id); uppercase alebo
// iný formát = 400, nie tichá normalizácia (krátky kanonický text je
// jazyk seamu — readapi.go).
func isCanonicalUUIDText(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if c < '0' || c > 'f' || c > '9' && c < 'a' {
				return false
			}
		}
	}
	return true
}

// pathCanonicalID — UUID parameter cesty `id` + 400 pri nekanonickej hodnote.
func pathCanonicalID(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := strings.TrimSpace(chi.URLParam(r, "id"))
	if !isCanonicalUUIDText(raw) {
		writeValidationProblem(w, "id",
			fmt.Sprintf("%q is not a canonical lowercase UUID", raw),
			"canonical lowercase UUID, e.g. 019a5f47-1d2e-7a4c-9f60-3b1c0d9e2f77 (UUIDv7)")
		return "", false
	}
	return raw, true
}

// parseReadTimeParam — RFC 3339 časový parameter (prázdny = nulový čas =
// filter vypnutý, platný stav pitfall note). RFC3339Nano parser je
// nadmnožina: prijíma aj bežné RFC 3339 s celo-sekundovou presnosťou.
func parseReadTimeParam(raw, name string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be RFC 3339 UTC, got %q", name, raw)
	}
	return t.UTC(), nil
}

// parseSinceUntil — dvojica since/ununtil časového filtra (anomalies D1).
// Helper nesie obe polia naraz, lebo okno je vždy spoločné: chyba v jednom
// vráti jeden problém s jedným menom (jednoduchší kontrakt pre agenta).
func parseSinceUntil(q map[string][]string, sinceKey, untilKey string) (time.Time, time.Time, error) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	since, err := parseReadTimeParam(get(sinceKey), sinceKey)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	until, err := parseReadTimeParam(get(untilKey), untilKey)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return since, until, nil
}

// decodeReadCursor — podpísaný token → kľúčová pozícia seamu. Prázdny
// token = prvá strana (nil, nie chyba). Signature/scope chyba prechádza
// na writeCursorError (400 s rozdeleným hintom); poškodená POZÍCIA vo
// vnútri platne podpísaného tokenu je naša encode/decode chyba — mapuje
// sa na tú istú triedu 400 (nie 500: konzument s ňou naloží rovnako,
// restartom stránkovania).
func (s *Server) decodeReadCursor(raw, fp string) (*ReadCursor, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	last, err := s.decodeCursor(raw, fp)
	if err != nil {
		return nil, err
	}
	ts, id, err := decodeKeysetPosition(last)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadCursor, err)
	}
	return &ReadCursor{Ts: ts, ID: id}, nil
}

// pageFromSentinel — limit+1 sentinel: seam vrátil o riadok viac, než je
// strana → ďalšia strana existuje. Pravdivý koniec stránkovania je bez
// next_cursor (klamlivý kurzor nad poslednou stranou = nekonečný cyklus
// agenta; flows.go buildFlowPage rovnaká doktrína).
func pageFromSentinel[T any](rows []T, limit int) (page []T, hasMore bool) {
	if len(rows) > limit {
		return rows[:limit], true
	}
	return rows, false
}

// listTotalEstimate — odhad celku zo strany (S2 readapi.go: pri skrátenej
// strane dolný odhad sentinelom, pri konečnej presný počet).
func listTotalEstimate(pageLen int, hasMore bool) int {
	if hasMore {
		return pageLen + 1
	}
	return pageLen
}

// nextCursorPtr — podpísaný next_cursor z pozície posledného riadku.
// hasMore=false vracia (nil, true): pravdivý koniec bez podpisu.
func (s *Server) nextCursorPtr(hasMore bool, lastPos, fp string) (*string, bool) {
	if !hasMore {
		return nil, true
	}
	tok, err := s.encodeCursor(lastPos, fp)
	if err != nil {
		return nil, false
	}
	return &tok, true
}

// rowTimeETagParts — D13 feed pre nemenné E-01 riadky: (id, ts) stačí —
// obsah E-01 sa zápisom už nemení (append-only), žiadny updated_at.
func rowTimeETagParts(rows []AnomalyRow) []string {
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, r.ID+"|"+rfc3339UTC(r.Ts))
	}
	return parts
}

// pageItems — mapa strany na DTO (extrahované z list handlerov pre advisory
// funlen): rovnaká alokácia ako predtým — poradie zachované, kapacita strany,
// konvertuje sa KAŽDÝ riadok (žiadny filter). Konvertor je čistá funkcia
// (bez chyby) — preto tu nie je žiadna error vetva.
func pageItems[T, U any](page []T, convert func(T) U) []U {
	out := make([]U, 0, len(page))
	for _, row := range page {
		out = append(out, convert(row))
	}
	return out
}

// lastRowKeysetPosition — kľúčenová pozícia posledného riadku strany pre
// next_cursor. hasMore=false vráti "" bez siahnutia na stranu (pravdivý
// koniec sa nepodpisuje — tá istá doktrína ako v nextCursorPtr). Extrahované
// z list handlerov (advisory funlen); position dostáva presne ten istý riadok
// ako pred extrakciou.
func lastRowKeysetPosition[T any](hasMore bool, page []T, position func(T) string) string {
	if !hasMore {
		return ""
	}
	return position(page[len(page)-1])
}

// ---- D1: GET /api/v1/anomalies ------------------------------------------------

// handleAnomaliesList — filtre flow/level/since/until.
// Filtre `service`/`entity` z radu REDUCOVANÉ (rozhodnutie
// orchestrátora): E-01 nemá ich stĺpec (migration 000001 header —
// affected_service zámerne vynechaný, audit 2026-09-05 autoritatívny
// source = rodina zdroja, nie afektovaná služba). Zdokumentované v
// openapiSpec info.description + decision record; nie tichá redukcia.
func (s *Server) handleAnomaliesList(w http.ResponseWriter, r *http.Request) {
	if !s.cursorGuard(w) {
		return
	}
	q, ok := s.parseAnomaliesListQuery(w, r)
	if !ok {
		return // problémová odpoveď už zapísaná parserom
	}

	rows, err := s.anomalies.ListAnomalies(r.Context(), AnomalyListQuery{
		Flow: q.flow, Level: q.level, Since: q.since, Until: q.until,
		Limit: q.limit + 1, After: q.after,
	})
	if err != nil {
		writeInternalError(w, "anomalies list")
		return
	}
	page, hasMore := pageFromSentinel(rows, q.limit)

	etag := computeETag(append([]string{"anomalies", q.fp}, rowTimeETagParts(page)...)...)
	if etagNotModified(w, r, etag) {
		return
	}

	items := pageItems(page, toAnomalyDTO)
	lastPos := lastRowKeysetPosition(hasMore, page, func(row AnomalyRow) string {
		return encodeKeysetPosition(row.Ts, row.ID)
	})
	next, ok := s.nextCursorPtr(hasMore, lastPos, q.fp)
	if !ok {
		writeInternalError(w, "anomalies next cursor encode")
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK,
		newListEnvelope(items, listTotalEstimate(len(page), hasMore), next,
			"/api/v1/anomalies"+selfQuery(r)))
}

// anomaliesListQuery — parsenuté a overené query parametre GET /api/v1/anomalies.
type anomaliesListQuery struct {
	limit int
	flow  string
	level string
	since time.Time
	until time.Time
	fp    string // odtlačok filter+sort, na ktorý viaže kurzor
	after *ReadCursor
}

// parseAnomaliesListQuery — parsovanie a validácia query parametrov. Chyba =
// RFC 9457 odpoveď je už zapísaná tu a ok=false (handler len vráti): poradie
// validácií je súčasť kontraktu (limit → since/until → sort default →
// kurzor), testy pinujú, ktorá problémová odpoveď vyhráva pri viac chybách
// naraz (rovnaká konvencia ako parseFlowListQuery).
func (s *Server) parseAnomaliesListQuery(w http.ResponseWriter, r *http.Request) (anomaliesListQuery, bool) {
	q := r.URL.Query()
	limit, err := parseReadLimit(q.Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), hintLimitRange)
		return anomaliesListQuery{}, false
	}
	flow := strings.TrimSpace(q.Get("flow"))
	level := strings.TrimSpace(q.Get("level"))
	since, until, err := parseSinceUntil(q, "since", "until")
	if err != nil {
		writeValidationProblem(w, "since/until", err.Error(),
			hintRFC3339UTC)
		return anomaliesListQuery{}, false
	}
	// Sort parameter nie je pre túto operáciu deklarovaný (OpenAPI):
	// store poradie je fixné ts DESC, id DESC — defaulta ide priamo do fp.
	sortParam, err := ParseSort(defaultAnomalySort, sortableAnomalyFields)
	if err != nil {
		writeInternalError(w, "anomaly sort default") // montážna chyba, nie vstup
		return anomaliesListQuery{}, false
	}
	fp := anomaliesCursorFP(flow, level, since, until, sortParam)
	after, err := s.decodeReadCursor(q.Get("cursor"), fp)
	if err != nil {
		writeCursorError(w, err)
		return anomaliesListQuery{}, false
	}
	return anomaliesListQuery{
		limit: limit, flow: flow, level: level,
		since: since, until: until, fp: fp, after: after,
	}, true
}

// ---- D2: GET /api/v1/anomalies/{id} -------------------------------------------

// handleAnomalyDetail — celý záznam (raw verbatim) + odvodený odkaz na
// problém cez fingerprint. Fingerprint bez problému = pole
// sa vynechá (prázdny odkaz by bol klam — readapi.go). Problem seam
// absentný => odkaz sa nevyhledáva (anomaly route je registrovaná
// nezávisle; nepritomnost odkazu je pravdivá, nie skrácená).
func (s *Server) handleAnomalyDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return
	}
	row, found, err := s.anomalies.GetAnomaly(r.Context(), id)
	if err != nil {
		writeInternalError(w, "anomaly detail")
		return
	}
	if !found {
		writeProblem(w, http.StatusNotFound, "anomaly not found",
			fmt.Sprintf("no anomaly %q", id), nil)
		return
	}

	var problemID string
	if s.problems != nil {
		p, pFound, pErr := s.problems.GetProblemByFingerprint(r.Context(), row.Fingerprint)
		if pErr != nil {
			writeInternalError(w, "anomaly derived problem")
			return
		}
		if pFound {
			problemID = p.ID
		}
	}

	// D13 feed: E-01 riadok je po zápise nemenný; problemID je ODVODENÝ
	// stav, ktorý sa objavi až neskôr — musí byť v ňom, inak by 304
	// zamrzlo detail bez odkazu aj po vytvorení problému.
	etag := computeETag("anomaly", row.ID, rfc3339UTC(row.Ts), row.Fingerprint,
		string(row.Raw), problemID)
	if etagNotModified(w, r, etag) {
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK, toAnomalyDetailDTO(row, problemID))
}

// ---- D3: GET /api/v1/problems --------------------------------------------------

// handleProblemsList — filtre priority(P-band)/state/flow/entity_host/
// entity_ip/since, sort=-first_seen_at default. P-band je
// derivát priority_score (percentilové okno + záchranná váha severity —
// store derivácia, decision record); filter `priority` prijíma P1..P4
// presnou hodnotou (žiadna tolerantná normalizácia: store porovnáva
// presne a fp to musí rozlíšiť).
func (s *Server) handleProblemsList(w http.ResponseWriter, r *http.Request) {
	if !s.cursorGuard(w) {
		return
	}
	q, ok := s.parseProblemListQuery(w, r)
	if !ok {
		return // problémová odpoveď už zapísaná parserom
	}

	rows, err := s.problems.ListProblems(r.Context(), ProblemListQuery{
		State: q.state, Flow: q.flow, EntityHost: q.entityHost, EntityIP: q.entityIP,
		Band: q.band, Since: q.since, Now: s.now().UTC(),
		Ascending: !q.sortParam.Desc, Limit: q.limit + 1, After: q.after,
	})
	if err != nil {
		writeInternalError(w, "problems list")
		return
	}
	page, hasMore := pageFromSentinel(rows, q.limit)

	parts := make([]string, 0, len(page))
	for _, row := range page {
		parts = append(parts, row.ID+"|"+rfc3339UTC(row.LastSeen))
	}
	etag := computeETag(append([]string{"problems", q.fp}, parts...)...)
	if etagNotModified(w, r, etag) {
		return
	}

	items := make([]problemDTO, 0, len(page))
	for _, row := range page {
		dto, cErr := toProblemDTO(row)
		if cErr != nil {
			writeInternalError(w, "problems anchors decode")
			return
		}
		items = append(items, dto)
	}
	lastPos := lastRowKeysetPosition(hasMore, page, func(row ProblemRow) string {
		return encodeKeysetPosition(row.FirstSeen, row.ID)
	})
	next, ok := s.nextCursorPtr(hasMore, lastPos, q.fp)
	if !ok {
		writeInternalError(w, "problems next cursor encode")
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK,
		newListEnvelope(items, listTotalEstimate(len(page), hasMore), next,
			"/api/v1/problems"+selfQuery(r)))
}

// problemListQuery — parsenuté a overené query parametre GET /api/v1/problems.
type problemListQuery struct {
	limit      int
	sortParam  SortParam
	band       string
	state      string
	flow       string
	entityHost string
	entityIP   string
	since      time.Time
	fp         string // odtlačok filter+sort, na ktorý viaže kurzor
	after      *ReadCursor
}

// parseProblemListQuery — parsovanie a validácia query parametrov. Chyba =
// RFC 9457 odpoveď je už zapísaná tu a ok=false (handler len vráti): poradie
// validácií je súčasť kontraktu (limit → sort → P-band → since → kurzor),
// testy pinujú, ktorá problémová odpoveď vyhráva pri viac chybách naraz.
// Band sa validuje PRESNE (žiadna normalizácia — store porovnáva presne).
func (s *Server) parseProblemListQuery(w http.ResponseWriter, r *http.Request) (problemListQuery, bool) {
	q := r.URL.Query()
	limit, err := parseReadLimit(q.Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), hintLimitRange)
		return problemListQuery{}, false
	}
	sortParam, err := ParseSort(defaultProblemSort, sortableProblemFields)
	if raw := strings.TrimSpace(q.Get("sort")); raw != "" {
		sortParam, err = ParseSort(raw, sortableProblemFields)
	}
	if err != nil {
		writeValidationProblem(w, "sort", err.Error(), SortHint(sortableProblemFields))
		return problemListQuery{}, false
	}
	band := strings.TrimSpace(q.Get("priority"))
	if band != "" && !validProblemBand(band) {
		writeValidationProblem(w, "priority",
			fmt.Sprintf("unknown priority band %q", band), "one of P1, P2, P3, P4 (exact case)")
		return problemListQuery{}, false
	}
	state := strings.TrimSpace(q.Get("state"))
	flow := strings.TrimSpace(q.Get("flow"))
	entityHost := strings.TrimSpace(q.Get("entity_host"))
	entityIP := strings.TrimSpace(q.Get("entity_ip"))
	since, err := parseReadTimeParam(q.Get("since"), "since")
	if err != nil {
		writeValidationProblem(w, "since", err.Error(), hintRFC3339UTC)
		return problemListQuery{}, false
	}

	// API kontrakt GET /api/v1/problems (D3) okno ani ⚑ filter nemá — tie sú
	// vec GUI segment chipov, preto prázdne okno = bez časového
	// filtra (predošlé správanie endpointu sa nemení).
	fp := problemsCursorFP(problemsCursorFPInput{
		State: state, Flow: flow, EntityHost: entityHost, EntityIP: entityIP,
		Band: band, Since: since, Sort: sortParam,
	})
	after, err := s.decodeReadCursor(q.Get("cursor"), fp)
	if err != nil {
		writeCursorError(w, err)
		return problemListQuery{}, false
	}
	return problemListQuery{
		limit: limit, sortParam: sortParam, band: band, state: state,
		flow: flow, entityHost: entityHost, entityIP: entityIP,
		since: since, fp: fp, after: after,
	}, true
}

// ---- D4: GET /api/v1/problems/{id} ---------------------------------------------

// handleProblemDetail — detail + korelačná kopa (E-03) + posledných N
// výskytov (N=problemDetailLastOccurrences, DESC — store
// delta povolená krokom S3). ETag feed je E-02 last_seen (D13): kopa aj
// výskyty sa môžu meniť aj bez pohybu last_seen — delta okno je
// dôsledok D13 mappingu, nie chyba (zdokumentované v decision record).
func (s *Server) handleProblemDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return
	}
	row, found, err := s.problems.GetProblem(r.Context(), id)
	if err != nil {
		writeInternalError(w, "problem detail")
		return
	}
	if !found {
		writeProblem(w, http.StatusNotFound, "problem not found",
			fmt.Sprintf("no problem %q", id), nil)
		return
	}
	// D13 feed: E-02 last_seen. If-None-Match sa hodnotí skôr než sa
	// načítajú kopy a výskyty — 304 je pre polling zadarmo.
	etag := computeETag("problem", row.ID, rfc3339UTC(row.LastSeen))
	if etagNotModified(w, r, etag) {
		return
	}

	base, err := toProblemDTO(row)
	if err != nil {
		writeInternalError(w, "problem anchors decode")
		return
	}
	clusters, err := s.problemClusters(r.Context(), row.ID)
	if err != nil {
		writeInternalError(w, "problem clusters")
		return
	}
	var occRows []AnomalyRow
	if s.anomalies != nil {
		occRows, err = s.anomalies.ListOccurrences(r.Context(), row.Fingerprint,
			OccurrenceListQuery{Limit: problemDetailLastOccurrences, Descending: true})
		if err != nil {
			writeInternalError(w, "problem last occurrences")
			return
		}
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK, toProblemDetailDTO(base, clusters, occRows))
}

// problemClusters — kopy problému s veľkosťou a členmi (D4 „korelačný
// klaster"). N+1 nad kópiami je zámerne: kôp je 0..1 (limit 8 je
// závera, nie optimalizácia), hromadná verzia by pridala store metódu
// navyše za cenu, ktorú S1/S3 nedovoľujú.
func (s *Server) problemClusters(ctx context.Context, problemID string) ([]clusterDTO, error) {
	rows, err := s.problems.ClustersForProblem(ctx, problemID, problemClusterLookupLimit)
	if err != nil {
		return nil, err
	}
	out := make([]clusterDTO, 0, len(rows))
	for _, c := range rows {
		count, err := s.problems.ClusterMemberCount(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		members, err := s.problems.ClusterProblemIDs(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		dto, err := toClusterDTO(c, count, members)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	return out, nil
}

// ---- D5: GET /api/v1/problems/{id}/occurrences ---------------------------------

// handleProblemOccurrences — výskytový zoznam (anomaly IDs + timestamps,
// keyset (ts,id) ASC. Existencia problému overená skôr než
// sa siahne na E-01 (404 pre neznámy id, nie prázdna kronika);
// fingerprint sa berie z problému — kurzor viaže na neho (fp), cudzí
// kurzor = 400 scope-mismatch.
func (s *Server) handleProblemOccurrences(w http.ResponseWriter, r *http.Request) {
	// || je zámerné short-circuit poradie: najprv kľúč (500 pred výpočtom
	// filtrov), potom wiring seamu — tá istá postupnosť rozhodnutí.
	if !s.cursorGuard(w) || !s.occurrencesSeamReady(w) {
		return
	}
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return
	}
	problem, found, err := s.problems.GetProblem(r.Context(), id)
	if err != nil {
		writeInternalError(w, "problem lookup for occurrences")
		return
	}
	if !found {
		writeProblem(w, http.StatusNotFound, "problem not found",
			fmt.Sprintf("no problem %q", id), nil)
		return
	}

	q, ok := s.parseOccurrencesPageQuery(w, r, problem.Fingerprint)
	if !ok {
		return // problémová odpoveď už zapísaná parserom
	}

	rows, err := s.anomalies.ListOccurrences(r.Context(), problem.Fingerprint,
		OccurrenceListQuery{Limit: q.limit + 1, After: q.after})
	if err != nil {
		writeInternalError(w, "problem occurrences")
		return
	}
	page, hasMore := pageFromSentinel(rows, q.limit)

	etag := computeETag(append([]string{"occurrences", q.fp}, rowTimeETagParts(page)...)...)
	if etagNotModified(w, r, etag) {
		return
	}

	items := pageItems(page, toOccurrenceItemDTO)
	lastPos := lastRowKeysetPosition(hasMore, page, func(row AnomalyRow) string { return encodeKeysetPosition(row.Ts, row.ID) })
	next, ok := s.nextCursorPtr(hasMore, lastPos, q.fp)
	if !ok {
		writeInternalError(w, "occurrences next cursor encode")
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK,
		newListEnvelope(items, listTotalEstimate(len(page), hasMore), next,
			problemOccurrencesLink(id, selfQuery(r))))
}

// occurrencesPageQuery — parsený limit+kurzor pre D5 list.
type occurrencesPageQuery struct {
	limit int
	fp    string // odtlačok viazaný na fingerprint problému
	after *ReadCursor
}

// parseOccurrencesPageQuery — parsovanie limitu a kurzora (advisory funlen
// extrakcia). Volá sa SKÔR, než sa siahne na E-01, a až PO 404 overení
// problému — poradie rozhodnutí (id → problém → limit → kurzor) je
// kontrakt. fp viaže na fingerprint: cudzí kurzor = 400 scope-mismatch.
func (s *Server) parseOccurrencesPageQuery(w http.ResponseWriter, r *http.Request, fingerprint string) (occurrencesPageQuery, bool) {
	q := r.URL.Query()
	limit, err := parseReadLimit(q.Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), hintLimitRange)
		return occurrencesPageQuery{}, false
	}
	fp := occurrencesCursorFP(fingerprint)
	after, err := s.decodeReadCursor(q.Get("cursor"), fp)
	if err != nil {
		writeCursorError(w, err)
		return occurrencesPageQuery{}, false
	}
	return occurrencesPageQuery{limit: limit, fp: fp, after: after}, true
}

// occurrencesSeamReady — wiring guard E-01 seamu (advisory funlen extrakcia
// z handleProblemOccurrences, hláška aj poradie zachované). Cesta patrí
// problému, riadky číta E-01 seam: wiring bez neho je nedokončená montáž —
// hlasné 500, nie tichá 404 (kultúra cursorGuard). V produkcii nastáva
// nemožne: oba seam-y stavia ten istý store.NewRepos.
func (s *Server) occurrencesSeamReady(w http.ResponseWriter) bool {
	if s.anomalies == nil {
		writeInternalError(w, "occurrences seam (anomaly reader not wired)")
		return false
	}
	return true
}

// ---- D6: GET /api/v1/investigations ---------------------------------------------

// handleInvestigationsList — filtre state/verdict/problem_id/since
// Verdict filter siaha na E-07 join (store: kľúčen je
// IBA id, join 1:1 poradie nemení — determinizmus testovaný S1).
// problem_id = problem_cluster_id (F-406: unit of investigation je kopa).
func (s *Server) handleInvestigationsList(w http.ResponseWriter, r *http.Request) {
	if !s.cursorGuard(w) {
		return
	}
	q, ok := s.parseInvestigationsListQuery(w, r)
	if !ok {
		return // problémová odpoveď už zapísaná parserom
	}

	rows, err := s.investigations.ListInvestigations(r.Context(), InvestigationListQuery{
		State: q.state, Verdict: q.verdict, ProblemID: q.problemID,
		Since: q.since, Limit: q.limit + 1, AfterID: q.afterID,
	})
	if err != nil {
		writeInternalError(w, "investigations list")
		return
	}
	page, hasMore := pageFromSentinel(rows, q.limit)

	parts := make([]string, 0, len(page))
	for _, row := range page {
		parts = append(parts, investigationETagParts(row)...)
	}
	etag := computeETag(append([]string{"investigations", q.fp}, parts...)...)
	if etagNotModified(w, r, etag) {
		return
	}

	items := pageItems(page, toInvestigationDTO)
	lastPos := lastRowKeysetPosition(hasMore, page, func(row InvestigationRow) string {
		return encodeKeysetPosition(time.Time{}, row.ID)
	})
	next, ok := s.nextCursorPtr(hasMore, lastPos, q.fp)
	if !ok {
		writeInternalError(w, "investigations next cursor encode")
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK,
		newListEnvelope(items, listTotalEstimate(len(page), hasMore), next,
			"/api/v1/investigations"+selfQuery(r)))
}

// investigationsListQuery — parsenuté a overené query parametre GET
// /api/v1/investigations.
type investigationsListQuery struct {
	limit     int
	state     string
	verdict   string
	problemID string
	since     time.Time
	fp        string // odtlačok s fixným sort=-id (store poradie)
	afterID   string // kľúčen z kurzora ("" = od začiatku)
}

// parseInvestigationsListQuery — parsovanie a validácia query parametrov.
// Chyba = RFC 9457 odpoveď je už zapísaná tu a ok=false: poradie validácií je
// kontrakt (limit → problem_id UUID → since → kurzor), testy pinujú prioritu
// pri viac chybách naraz.
func (s *Server) parseInvestigationsListQuery(w http.ResponseWriter, r *http.Request) (investigationsListQuery, bool) {
	q := r.URL.Query()
	limit, err := parseReadLimit(q.Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), hintLimitRange)
		return investigationsListQuery{}, false
	}
	state := strings.TrimSpace(q.Get("state"))
	verdict := strings.TrimSpace(q.Get("verdict"))
	problemID := strings.TrimSpace(q.Get("problem_id"))
	if problemID != "" && !isCanonicalUUIDText(problemID) {
		writeValidationProblem(w, "problem_id",
			fmt.Sprintf("%q is not a canonical lowercase UUID", problemID),
			"canonical lowercase UUID of the problem cluster (F-406)")
		return investigationsListQuery{}, false
	}
	since, err := parseReadTimeParam(q.Get("since"), "since")
	if err != nil {
		writeValidationProblem(w, "since", err.Error(), hintRFC3339UTC)
		return investigationsListQuery{}, false
	}

	// Sort nie je deklarovaný: store poradie je fixné -id (UUIDv7 je
	// chronologické); odtlačok nesie sort=-id fixne.
	fp := investigationsCursorFP(state, verdict, problemID, since)
	after, err := s.decodeReadCursor(q.Get("cursor"), fp)
	if err != nil {
		writeCursorError(w, err)
		return investigationsListQuery{}, false
	}
	var afterID string
	if after != nil {
		afterID = after.ID // kľúčen je iba id (ts nulový — readapi.go)
	}
	return investigationsListQuery{
		limit: limit, state: state, verdict: verdict, problemID: problemID,
		since: since, fp: fp, afterID: afterID,
	}, true
}

// investigationETagParts — D13 state hash: (state, attempt, finished_at,
// stall_reason, token_cost). Presne tieto polia sa vyšetrovaním menia;
// hypotézy/dôkazy do validátora NEPATRÍA — prírastok dôkazu nesmie
// pollerovi tváriť zmenu stavu (§2.7.3b).
func investigationETagParts(r InvestigationRow) []string {
	return []string{
		r.ID, r.State, strconv.Itoa(r.Attempt),
		rfc3339UTC(r.FinishedAt), r.StallReason, strconv.FormatInt(r.TokenCost, 10),
	}
}

// ---- D7: GET /api/v1/investigations/{id} ----------------------------------------

// handleInvestigationDetail — stav + hypotézy (E-06) + dôkazy (E-05) +
// náklady + stall_reason. Toto je polling endpoint (§2.7.3b
// 30 s, ETag/304 backoff ×2, max 40 min): 304 sa vybaví BEZ čítania
// hypotéz/dôkazov — feed je state hash, ktorý poznáme z E-04 riadku.
// stall_reason je v odpovedi prítomný (retry kontrakt: agent MUSÍ čítať
// stall_reason pred retry — dokumentovaný v OpenAPI description).
func (s *Server) handleInvestigationDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return
	}
	row, found, err := s.investigations.GetInvestigation(r.Context(), id)
	if err != nil {
		writeInternalError(w, "investigation detail")
		return
	}
	if !found {
		writeProblem(w, http.StatusNotFound, "investigation not found",
			fmt.Sprintf("no investigation %q", id), nil)
		return
	}
	etag := computeETag(append([]string{"investigation"}, investigationETagParts(row)...)...)
	if etagNotModified(w, r, etag) {
		return
	}

	hyps, err := s.investigations.ListHypotheses(r.Context(), id)
	if err != nil {
		writeInternalError(w, "investigation hypotheses")
		return
	}
	evs, err := s.investigations.ListEvidence(r.Context(), id)
	if err != nil {
		writeInternalError(w, "investigation evidence")
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK, toInvestigationDetailDTO(row, hyps, evs))
}

// ---- D8: GET /api/v1/investigations/{id}/report ----------------------------------

// negotiateReportFormat — content negotiation D8 („markdown aj
// JSON"). Pravidlá: Accept absentný alebo "*/*" → JSON; application/json
// (aj application/*) → JSON; text/markdown (aj text/*) → markdown; ak
// Accept zmes oboch → JSON vyhráva (štruktúrovaný konzument je default, človek
// si markdown vyberá explicitne); iná hodnota → 406. q-hodnoty sa
// neinterpretujú: dva formáty, dvojnásobná logika by bola predčasná
// (a nekonsenzuálna voči zvyšku kontraktu, kde negotiation inde nie je).
func negotiateReportFormat(accept string) (markdown bool, ok bool) {
	if strings.TrimSpace(accept) == "" {
		return false, true
	}
	sawMarkdown, sawJSON, sawKnown := false, false, false
	for _, part := range strings.Split(accept, ",") {
		mt := strings.ToLower(strings.TrimSpace(strings.SplitN(part, ";", 2)[0]))
		switch mt {
		case "*/*", "application/json", "application/*":
			sawJSON, sawKnown = true, true
		case "text/markdown", "text/*":
			sawMarkdown, sawKnown = true, true
		}
	}
	if !sawKnown {
		return false, false
	}
	return sawMarkdown && !sawJSON, true
}

// handleInvestigationReport — finálny report (E-07). Poradie rozhodnutí:
// 400 (id) → 406 (Accept, jeszcze pred DB) → 404 (investigácia neexistuje)
// → 409 (report zatiaľ nie je — stavový konflikt, Conflict komponent
// OpenAPI: „Konflikt so stavom prostriedku"; 404 je pre neznámu
// investigáciu, 409 pre existujúcu bez reportu) → 304/200.
// Voľba 409 nie je výmysel: operácia deklaruje 404 AJ 409 a jediná
// stavová konfrontácia, ktorú GET na report môže mať, je „ešte nie je".
func (s *Server) handleInvestigationReport(w http.ResponseWriter, r *http.Request) {
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return
	}
	markdown, ok := negotiateReportFormat(r.Header.Get("Accept"))
	if !ok {
		writeProblem(w, http.StatusNotAcceptable, "unsupported Accept",
			fmt.Sprintf("Accept %q matches neither application/json nor text/markdown",
				r.Header.Get("Accept")),
			[]fieldError{{Field: "Accept", Hint: "application/json or text/markdown"}})
		return
	}

	inv, found, err := s.investigations.GetInvestigation(r.Context(), id)
	if err != nil {
		writeInternalError(w, "investigation lookup for report")
		return
	}
	if !found {
		writeProblem(w, http.StatusNotFound, "investigation not found",
			fmt.Sprintf("no investigation %q", id), nil)
		return
	}
	report, found, err := s.investigations.GetReport(r.Context(), id)
	if err != nil {
		writeInternalError(w, "investigation report")
		return
	}
	if !found {
		// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-2: servirvaný 409 detail zbavený internej referencie §2.7.3b; poll hint nezmenený).
		writeProblem(w, http.StatusConflict, "report not available yet",
			fmt.Sprintf("investigation %q is in state %q and has no report yet; poll GET %s until state reported",
				id, inv.State, investigationSelfLink(id)), nil)
		return
	}

	// E-07 riadok je po zápise nemenný → obsahový hash je pravdivý
	// validátor (D13 „stats/obsah" režim; ETag nezahŕňa Investigáciu,
	// len report).
	etag := computeETag("report", report.ID, report.RootCauseStatus,
		report.VerifierVerdict, rfc3339UTC(report.CreatedAt),
		report.Markdown, string(report.Document))
	if etagNotModified(w, r, etag) {
		return
	}
	setETag(w, etag)
	if markdown {
		w.Header().Set("Content-Type", "text/markdown")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(report.Markdown))
		return
	}
	writeJSON(w, http.StatusOK, toReportDTO(report))
}

// ---- D11: GET /api/v1/acknowledgements ------------------------------------------

// handleAcknowledgementsList — aktívne acky a muty (CANONICAL
// name — frozen-spec rozhodnutie). Filtre kind, expires_before; kľúčen
// (expires_at,id) ASC (store ListActive poradie). Položky nemajú _links:
// GET na jednotlivý ack neexistuje (readapi.go ackDTO — odkaz na
// neregistrovanú cestu by bol klam).
func (s *Server) handleAcknowledgementsList(w http.ResponseWriter, r *http.Request) {
	if !s.cursorGuard(w) {
		return
	}
	q, ok := s.parseAcknowledgementsListQuery(w, r)
	if !ok {
		return // problémová odpoveď už zapísaná parserom
	}

	rows, err := s.acks.ListAcknowledgements(r.Context(), AcknowledgementListQuery{
		Kind: q.kind, ExpiresBefore: q.expiresBefore, Limit: q.limit + 1, After: q.after,
	})
	if err != nil {
		writeInternalError(w, "acknowledgements list")
		return
	}
	page, hasMore := pageFromSentinel(rows, q.limit)

	parts := make([]string, 0, len(page))
	for _, row := range page {
		parts = append(parts, row.ID+"|"+rfc3339UTC(row.ExpiresAt)+"|"+row.Kind+"|"+row.Target)
	}
	etag := computeETag(append([]string{"acks", q.fp}, parts...)...)
	if etagNotModified(w, r, etag) {
		return
	}

	items := pageItems(page, toAckDTO)
	lastPos := lastRowKeysetPosition(hasMore, page, func(row AckRow) string {
		return encodeKeysetPosition(row.ExpiresAt, row.ID)
	})
	next, ok := s.nextCursorPtr(hasMore, lastPos, q.fp)
	if !ok {
		writeInternalError(w, "acks next cursor encode")
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK,
		newListEnvelope(items, listTotalEstimate(len(page), hasMore), next,
			"/api/v1/acknowledgements"+selfQuery(r)))
}

// acknowledgementsListQuery — parsenuté a overené query parametre GET
// /api/v1/acknowledgements.
type acknowledgementsListQuery struct {
	limit         int
	kind          string
	expiresBefore time.Time
	fp            string // odtlačok s fixným default sort (store ORDER BY expires_at, id)
	after         *ReadCursor
}

// parseAcknowledgementsListQuery — parsovanie a validácia query parametrov.
// Chyba = RFC 9457 odpoveď je už zapísaná tu a ok=false: poradie validácií je
// kontrakt (limit → kind → expires_before → kurzor), testy pinujú prioritu
// pri viac chybách naraz.
func (s *Server) parseAcknowledgementsListQuery(w http.ResponseWriter, r *http.Request) (acknowledgementsListQuery, bool) {
	q := r.URL.Query()
	limit, err := parseReadLimit(q.Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), hintLimitRange)
		return acknowledgementsListQuery{}, false
	}
	kind := strings.TrimSpace(q.Get("kind"))
	if kind != "" && !validAcknowledgementKind(kind) {
		writeValidationProblem(w, "kind",
			fmt.Sprintf("unknown acknowledgement kind %q", kind),
			"one of flow, problem")
		return acknowledgementsListQuery{}, false
	}
	expiresBefore, err := parseReadTimeParam(q.Get("expires_before"), "expires_before")
	if err != nil {
		writeValidationProblem(w, "expires_before", err.Error(),
			"RFC 3339 UTC, e.g. 2026-09-16T00:00:00Z")
		return acknowledgementsListQuery{}, false
	}

	// Sort nie je deklarovaný: store ORDER BY expires_at, id (ListActive);
	// odtlačok nesie default sort fixne.
	fp := acknowledgementsCursorFP(kind, expiresBefore)
	after, err := s.decodeReadCursor(q.Get("cursor"), fp)
	if err != nil {
		writeCursorError(w, err)
		return acknowledgementsListQuery{}, false
	}
	return acknowledgementsListQuery{
		limit: limit, kind: kind, expiresBefore: expiresBefore, fp: fp, after: after,
	}, true
}

// ---- D12: GET /api/v1/stats --------------------------------------------------------

// parseStatsDays — ?days= okno súhrnov (default 14, max 30; s1 agregáty
// dlaždicujú po dňoch, statsInput zdokumentovaný strop 30). Explicitná
// hodnota mimo rozsahu = 400 (fail-fast konvencia limitu).
func parseStatsDays(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return statsWindowDefaultDays, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("days must be an integer, got %q", raw)
	}
	if n < 1 || n > statsWindowMaxDays {
		return 0, fmt.Errorf("days must be 1..%d, got %d", statsWindowMaxDays, n)
	}
	return n, nil
}

// handleStats — denné súhrny (+ C1): nové problémy/deň
// verdicty/deň + verifier coverage, token cost/deň, queue depth,
// concurrency slider, throughput, backlog ETA. pass_rate je nil-able:
// množina pass-hôdnot verifier_verdict nemá v repo produsera (verdict
// doména je otvorený text E-07) — field sa vynecháva, kým ju
// kompozičný koreň nedodá (žiadne vymyslené enum hodnoty; decision record).
// ETag = obsahový hash odpovede (D13 „stats obsah"); okno je viazané na
// s.now(), nie na čas dotazu do DB — deterministicke okná pre testy.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	days, err := parseStatsDays(r.URL.Query().Get("days"))
	if err != nil {
		writeValidationProblem(w, "days", err.Error(),
			fmt.Sprintf("integer 1..%d, default %d", statsWindowMaxDays, statsWindowDefaultDays))
		return
	}

	ctx := r.Context()
	today := s.now().UTC()
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	from := today.AddDate(0, 0, -(days - 1))
	to := today.AddDate(0, 0, 1) // polootvorené [from, to) — dlaždica FingerprintStats

	in, what, err := s.fetchStatsInput(ctx, from, to, days)
	if err != nil {
		writeInternalError(w, what)
		return
	}

	resp := buildStatsResponse(in)

	body, err := json.Marshal(resp)
	if err != nil {
		writeInternalError(w, "stats encode")
		return
	}
	etag := computeETag("stats", string(body))
	if etagNotModified(w, r, etag) {
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK, resp)
}

// fetchStatsInput — zber D12 vstupov zo seam-ov (advisory funlen extrakcia z
// handleStats). Navratuje aj `what` menujúce OPERÁCIU presne podľa pôvodných
// 500 titulkov (writeInternalError ich posiela na drôt — otváracím testom
// kotvým znenie, preto extrakcia NESMIE chybové vetvy zjednotiť): err=nil ⇒
// what="", err!=nil ⇒ what je operácia, ktorá zlyhala. Poradie seam volaní je
// zhodné s predextrakčnou verziou.
func (s *Server) fetchStatsInput(ctx context.Context, from, to time.Time, days int) (statsInput, string, error) {
	newProblems, err := s.newProblemsByDay(ctx, from, days)
	if err != nil {
		return statsInput{}, "stats new problems", err
	}
	verdicts, err := s.stats.VerdictStatsByDay(ctx, from, to)
	if err != nil {
		return statsInput{}, "stats verdicts", err
	}
	costs, err := s.stats.TokenCostByDay(ctx, from, to)
	if err != nil {
		return statsInput{}, "stats token costs", err
	}
	depth, err := s.stats.QueueDepth(ctx)
	if err != nil {
		return statsInput{}, "stats queue depth", err
	}
	split, err := s.stats.QueueSplit(ctx)
	if err != nil {
		return statsInput{}, "stats queue split", err
	}
	capacity, err := s.stats.Capacity(ctx)
	if err != nil {
		return statsInput{}, "stats capacity", err
	}
	return statsInput{
		From:             from,
		To:               to,
		NewProblemsByDay: newProblems,
		Verdicts:         verdicts,
		TokenCosts:       costs,
		QueueDepth:       depth,
		QueueSplit:       split,
		Capacity:         capacity,
	}, "", nil
}

// newProblemsByDay — CountCreatedBetween per deň okna (seam pozná len
// count per window; ≤ 30 volaní, cena znesiteľná — readapi.go statsInput
// komentár). Kľúč = YYYY-MM-DD UTC (statsDayKey).
func (s *Server) newProblemsByDay(ctx context.Context, from time.Time, days int) (map[string]int64, error) {
	out := make(map[string]int64, days)
	for d := 0; d < days; d++ {
		start := from.AddDate(0, 0, d)
		n, err := s.stats.NewProblemCount(ctx, start, start.AddDate(0, 0, 1))
		if err != nil {
			return nil, err
		}
		out[statsDayKey(start)] = n
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
