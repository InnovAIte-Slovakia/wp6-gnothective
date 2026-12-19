// GET /api/v1/flows + GET /api/v1/flows/{name} — pasívny inventár CONDITION
// flowov (requirement F-202).
//
// Vrstvenie (§4.5): api NESMIE importovať triage. Inventár prichádza
// cez FlowInventory seam (úzky podpis deklarovaný konzumentom — rovnaký režim
// ako ConcurrencySlider v triage/supervisor.go); implementáciu nasadí
// kompozičný koreň cmd/gnothective (triage.StateTracker ju splňa bez
// adaptéra).
//
// Kontrakt dokumentu (§2.7.2 — viaže každý detail tu)
//   - obálka zoznamu {items[], next_cursor, total_estimate}
//   - kursorová paginácia ?limit=50&cursor=..., limit max 200; offset
//     zámerne nie — feed sa mutuje
//   - filtre: category, muted
//   - časy RFC 3339, vždy UTC
//   - navigácia _links.self/next v každom zozname
//   - chyby RFC 9457 application/problem+json, validačné chyby s errors[]
//     (popis poľa + hint → agent sa opraví sám bez ľudského zásahu)
//
// Kurzor: kľúčová (keyset) paginácia nad MENOM flowu (lowercase kanonický
// tvar), kódovanie base64url a HMAC-SHA256 PODPIS (cursormac.go).
// viaže kurzor na filter + sort + pozíciu — podpis to dokáže a odtlačok (fp)
// to vynúti: kurzor vyslaný pre iný filter/sort sa odmietne s 400 a hintom na
// restart stránkovania. Pôvodný predpoklad requirement („HMAC-podpis je až requirement")
// bol zrušený resolúciou K1 (+), preto je podpis
// súčasťou tejto úlohy a nie nasledujúcej.
//
// Filter `muted` je PLATNÝ od requirement: hodnotu dodáva
// FlowAckReader (E-10 ack stav), nie inventár. V requirement bol v kontrakte
// sempre false — pole ostalo od začiatku, aby si konzument zvykol na tvar,
// ktorý sa už nemení.
//
// Zoznam je ZJEDNOTENÝ: inventár ∪ utlmené flowy. Utlmený flow, ktorý
// inventár ešte nevidí (čerstvo spustený proces, E-10 ale ack má), MUSÍ
// zostať viditeľný — inak by reštart stratil mut z pohľadu operátora
// práve vtedy, keď ho najviac potrebuje skontrolovať
// „Viditeľnosť: GET /api/flows (stav, event count, last_seen, last_recheck)").
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Konštanty kontraktu (— limit default 50, max 200).
const (
	defaultFlowsLimit = 50
	maxFlowsLimit     = 200
)

// sortableFlowFields — jediné pole, ktoré inventár vie zoradiť (S7). Nie je to
// lenivosť: inventár je read-model usporiadaný podľa mena a zoradiť ho podľa
// objemu/eventov by znamenalo inú kľúčovú pozíciu, než pozná keyset. Deklarácia
// je zároveň whitelist — čitateľný odkaz v hinte 400 odpovede.
var sortableFlowFields = []string{"name"}

// FlowInventory — čítací seam na inventár flowov. Implementuje ho
// triage.StateTracker (v kompozičnom koreni); api pozná len tento podpis.
type FlowInventory interface {
	ListFlows() []domain.FlowRecord
	FlowByName(name string) (domain.FlowRecord, bool)
}

// WithFlowInventory — nasadí inventár na GET /api/v1/flows (requirement).
//
// Bez nasadenia sa route NEREGISTRUJE (404), rovnako ako pri /metrics
// (server.go:52): poctivejšia je otvorená neprítomnosť pred endpointom,
// ktorý tvára funkčný inventár.
func WithFlowInventory(inv FlowInventory) ServerOption {
	return func(s *Server) { s.flows = inv }
}

// flowItemDTO — jeden riadok inventára vo formáte API.
type flowItemDTO struct {
	Name            string            `json:"name"`
	FlowType        string            `json:"flow_type,omitempty"`
	Category        string            `json:"category,omitempty"`
	State           string            `json:"state"`
	Muted           bool              `json:"muted"`
	Events          int               `json:"events"`
	FirstSeen       string            `json:"first_seen,omitempty"`
	LastSeen        string            `json:"last_seen,omitempty"`
	LastFingerprint string            `json:"last_fingerprint,omitempty"`
	Trend           []json.RawMessage `json:"trend"`
	// --- Ack stav (requirement) ---
	// AckState: active|acknowledged_noise; vynechané = stroj o flowe nevie
	// nič (pozor, NIE to isté ako active — to je vedomý verdikt).
	AckState       string `json:"ack_state,omitempty"`
	AckExpiresAt   string `json:"ack_expires_at,omitempty"`
	AckLastRecheck string `json:"last_recheck,omitempty"`
	AckReason      string `json:"ack_reason,omitempty"`
	AckNote        string `json:"ack_note,omitempty"`
	// AckEvents — eventy UTLMENÉHO flowu spočítané od acknowledge
	// (dokaz „mute nič nestráca", F-203).
	AckEvents int64    `json:"ack_events_while_muted,omitempty"`
	Links     selfLink `json:"_links"`
}

// mergedFlow — inventárny záznam so zlúčeným ack stavom (requirement).
//
// Dôvod zlúčenia v api (nie v core): StateTracker a FlowAck sú dve nezávislé
// časti core (inventár ≠ mute rozhodovanie, vs §4.3)
// zdieľaný typ by ich zviazal. Read-model sa stretáva až na kontrakte.
type mergedFlow struct {
	rec domain.FlowRecord
	ack *domain.FlowAckRecord
}

// muted — efektívny mute (inventár sám mute nevidí, vedomé rozhodnutie drží
// FlowAck; OR je defensívne kvôli budúcim zdrojom mute stavu).
func (m mergedFlow) muted() bool {
	return m.rec.Muted || (m.ack != nil && m.ack.State == domain.FlowAckNoise)
}

// mergeFlows — inventár + ack stavy (requirement), utriedené podľa mena ASC
// (poradie je súčasť kontraktu kvôli stabilite keyset paginácie).
//
// Unia, nie prienik: utlmený flow, ktorý inventár ešte nevidí (čerstvý
// proces, E-10 ale ack má), MUSÍ zostať viditeľný — inak by reštart mut
// stratil z pohľadu operátora práve vtedy, keď ho treba skontrolovať
// („Výstupy: GET /api/flows (stav, event count, last_seen
// last_recheck, signature drift)").
//
// Miera mena: normalizované (lowercase) na oboch stranách — inventár aj
// ack používajú normalizované kľúče (l1.go), zobrazené meno berieme z
// inventára, ak ho poznáme.
func (s *Server) mergeFlows() []mergedFlow {
	all := s.flows.ListFlows()

	// Ack stavy NARAZ (jeden ListFlowAcks call) a nie po jednom: volanie
	// seamu v slučke by bolo N+1 nad zámkom stroja; zoznam je malý
	// (utlmených flowov je desiatky, §1.2).
	var acks map[string]domain.FlowAckRecord
	if s.flowAcks != nil {
		list := s.flowAcks.ListFlowAcks()
		acks = make(map[string]domain.FlowAckRecord, len(list))
		for _, a := range list {
			acks[strings.ToLower(a.Flow)] = a
		}
	}

	out := make([]mergedFlow, 0, len(all)+len(acks))
	seen := make(map[string]bool, len(all))
	for _, rec := range all {
		key := strings.ToLower(rec.Name)
		seen[key] = true
		m := mergedFlow{rec: rec}
		if a, ok := acks[key]; ok {
			cp := a
			m.ack = &cp
		}
		out = append(out, m)
	}
	for key, a := range acks {
		if seen[key] {
			continue
		}
		cp := a
		rec := domain.FlowRecord{
			Name:  a.Flow,
			Muted: a.State == domain.FlowAckNoise,
			// OFF je pravdivý verdikt a nie odhad: inventárne pravidlo
			// znie „žiadne pozorovanie → OFF" (stateAt, statetracker.go),
			// a inventár tu žiadne pozorovanie nemá.
			State: domain.FlowOff,
		}
		out = append(out, mergedFlow{rec: rec, ack: &cp})
	}
	// Utriedenie je deterministické aj pri zhodnej lowercase miere mena
	// (veľkosť písmen sa nesmie stať zdrojom neistého poradia).
	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].rec.Name), strings.ToLower(out[j].rec.Name)
		if li != lj {
			return li < lj
		}
		return out[i].rec.Name < out[j].rec.Name
	})
	return out
}

type selfLink struct {
	Self string `json:"self"`
}

// flowListEnvelope — obálka zoznamu podľa.
type flowListEnvelope struct {
	Items         []flowItemDTO `json:"items"`
	NextCursor    *string       `json:"next_cursor"`
	TotalEstimate int           `json:"total_estimate"`
	Links         listLinks     `json:"_links"`
}

type listLinks struct {
	Self string  `json:"self"`
	Next *string `json:"next,omitempty"`
}

// rfc3339UTC — čas RFC 3339 v UTC (§2.7.2); nulový čas = pole vynechať.
func rfc3339UTC(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func flowSelfLink(name string) string { return "/api/v1/flows/" + name }

// toFlowItem — doménový záznam (+ ack stav) → DTO. Trend je always non-nil
// ([] nie null): konzument iteruje bez kontroly na null (LLM-friendly
// konvencia §2.7.2).
func toFlowItem(m mergedFlow) flowItemDTO {
	r := m.rec
	trend := r.Trend
	if trend == nil {
		trend = []json.RawMessage{}
	}
	dto := flowItemDTO{
		Name:            r.Name,
		FlowType:        string(r.FlowType),
		Category:        r.Category,
		State:           string(r.State),
		Muted:           m.muted(),
		Events:          r.Events,
		FirstSeen:       rfc3339UTC(r.FirstSeen),
		LastSeen:        rfc3339UTC(r.LastSeen),
		LastFingerprint: r.LastFingerprint,
		Trend:           trend,
		Links:           selfLink{Self: flowSelfLink(r.Name)},
	}
	if m.ack == nil {
		return dto
	}
	dto.AckState = string(m.ack.State)
	dto.AckExpiresAt = rfc3339UTC(m.ack.ExpiresAt)
	dto.AckLastRecheck = rfc3339UTC(m.ack.LastRecheck)
	dto.AckReason = m.ack.LastReason
	dto.AckNote = m.ack.Note
	dto.AckEvents = m.ack.EventsWhileMuted
	return dto
}

// handleFlowsList — GET /api/v1/flows (inventár, filter category + muted,
// zoradenie ?sort=, keyset stránkovanie podpísaným kurzorom).
//
// Parsovanie query je extrahované do parseFlowListQuery (advisory funlen);
// poradie prác je kontrakt: guard → validácia (limit, muted, sort, cursor) →
// prezor → podpis next_cursor.
func (s *Server) handleFlowsList(w http.ResponseWriter, r *http.Request) {
	// Kurzorový endpoint bez signing kľúča = 500 SKÔR, než sa počítajú filtre:
	// odpovedať prvou stranou bez next_cursor by bolo tichá degradácia
	// (agent by stratil stránkovanie a nevedel o tom). LOUD, nie unsigned.
	if !s.cursorGuard(w) {
		return
	}
	q, ok := s.parseFlowListQuery(w, r)
	if !ok {
		return // problémová odpoveď už zapísaná parserom
	}

	all := s.mergeFlows() // inventár ∪ ack stavy, utriedené podľa mena ASC

	// Filter + keyset stránkovanie — čistý prezor bez HTTP, samostatne
	// testovateľný (buildFlowPage).
	items, total, lastKey := buildFlowPage(all, q.limit, q.category, q.mutedOnly, q.after, q.sortParam)

	// next_cursor sa podpisuje z tej istej pozície + toho istého odtlačku, z
	// akého sme stránkovali — inak by druhá strana odmietla prvú.
	var next *string
	if lastKey != "" {
		tok, cErr := s.encodeCursor(lastKey, q.fp)
		if cErr != nil {
			writeCursorError(w, cErr)
			return
		}
		next = &tok
	}

	env := flowListEnvelope{
		Items:         items,
		NextCursor:    next,
		TotalEstimate: total,
		Links:         listLinks{Self: "/api/v1/flows" + selfQuery(r), Next: next},
	}
	// ETag (requirement D9): snapshot hash — inventár nemá updated_at, jediný
	// pravdivý validátor je hash stavu, ktorý odpoveď naozaj obsahuje
	// (odtlačok filter+sort + serializovaná strana). Telo ostáva
	// byte-identické s predchádzajúcou verziou (functest/probes_test.go).
	etag := flowsSnapshotETag("flows-list", q.fp, env)
	if etagNotModified(w, r, etag) {
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK, env)
}

// flowsSnapshotETag — ETag nad snapshotom odpovede (requirement D9/D13
// decision record). Inventár flowov nemá žiadne updated_at (doména žije
// v pamäti, bez stĺpca zmeny), preto jediný pravdivý validátor je hash
// toho, čo odpoveď naozaj posiela: odtlačok filter+sort (fp — pre detail
// kanonické meno flowu) + serializované telo. Kto pošle If-None-Match,
// dostane 304 práve vtedy, keď by inak dostal byte-identické telo.
//
// Vetva s chybou marshalu je konštrukčne nedosiahnuteľná (DTO obsahuje
// len JSON-safe skaláry a reťazce); ak by predsa nastala, tag nesmie
// tváriť snapshot — vráti sa koreň bez tela, teda hodnota odlišná od
// každej minulej úspešnej (žiadne falošné 304 na zmenené telo).
func flowsSnapshotETag(scope, fp string, payload any) string {
	body, err := json.Marshal(payload)
	if err != nil {
		return computeETag(scope, fp)
	}
	return computeETag(scope, fp, string(body))
}

// flowListQuery — parsed a overené query parametre GET /api/v1/flows.
type flowListQuery struct {
	limit     int
	category  string
	mutedOnly *bool
	sortParam SortParam
	fp        string // odtlačok filter+sort, na ktorý viaže kurzor
	after     string // keyset pozícia z kurzora ("" = od začiatku)
}

// parseFlowListQuery — parsovanie a validácia query parametrov. Chyba =
// RFC 9457 odpoveď je už zapísaná tu a ok=false (handler len vráti):
// poradie validácií je súčasť kontraktu (limit → muted → sort → kurzor),
// testy pinujú, ktorá problémová odpoveď vyhráva pri viac chybách naraz.
func (s *Server) parseFlowListQuery(w http.ResponseWriter, r *http.Request) (flowListQuery, bool) {
	q := r.URL.Query()

	limit, err := parseFlowsLimit(q.Get("limit"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid limit", err.Error(),
			[]fieldError{{Field: "limit", Hint: "integer 1..200, default 50"}})
		return flowListQuery{}, false
	}
	mutedOnly, err := parseMutedFilter(q.Get("muted"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid muted", err.Error(),
			[]fieldError{{Field: "muted", Hint: "true or false"}})
		return flowListQuery{}, false
	}
	// Sort sa parsuje SKÔR, než sa skladá odtlačok kurzora: zoradenie je
	// súčasť toho, na čo kurzor viaže. Obrátene by kurzor
	// nesil o stave, ktorý ešte ani neplatí.
	sortParam, err := ParseSort(q.Get("sort"), sortableFlowFields)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid sort", err.Error(),
			[]fieldError{{Field: "sort", Hint: SortHint(sortableFlowFields)}})
		return flowListQuery{}, false
	}
	category := strings.TrimSpace(q.Get("category"))
	fp := flowsCursorFP(category, mutedOnly, sortParam)

	after, err := s.decodeCursor(q.Get("cursor"), fp)
	if err != nil {
		writeCursorError(w, err)
		return flowListQuery{}, false
	}
	return flowListQuery{
		limit:     limit,
		category:  category,
		mutedOnly: mutedOnly,
		sortParam: sortParam,
		fp:        fp,
		after:     after,
	}, true
}

// flowsCursorFP — kanonický odtlačok filter+sort stavu (kurzor
// viaže filter + sort + pozíciu). Kanonizácia je súčasťou kontraktu, nie
// detail:
//   - category sa zakladá lowercase, lebo filter je EqualFold — „Prometheus" a
//     „prometheus" je tá istá množina a kurzor medzi nimi MUSÍ prejsť;
//   - absentný filter = prázdna hodnota (nie „null", nie vynechaný kľúč), aby
//     sa „bez filtra" a „filter=" nezmiešali s filtrom s hodnotou "";
//   - sort sa zakladá v kanonickej forme (name / -name), takže implicitná
//     defaulta a explicitný ?sort=name dávajú TEN ISTÝ odtlačok.
func flowsCursorFP(category string, mutedOnly *bool, sortParam SortParam) string {
	muted := ""
	if mutedOnly != nil {
		muted = strconv.FormatBool(*mutedOnly)
	}
	return "category=" + strings.ToLower(category) + "|muted=" + muted + "|sort=" + sortParam.Canonical()
}

// writeCursorError — mapovanie chyby kurzora na RFC 9457 (S6). Dve podoby,
// jedna HTTP trieda (400): cudzí filter/sort dostane iný hint, lebo oprava je
// iná (restart na strane 1) než pri poškodenom alebo nepodpísanom tokene.
// Chýbajúci kľúč nie je chyba konzumenta → 500 (cursorGuard).
func writeCursorError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCursorKeyMissing):
		writeCursorKeyMissing(w)
	case errors.Is(err, errCursorScope):
		writeProblem(w, http.StatusBadRequest, "invalid cursor", err.Error(),
			[]fieldError{{Field: "cursor", Hint: "filters/sort changed — restart paging from page 1"}})
	default:
		writeProblem(w, http.StatusBadRequest, "invalid cursor", err.Error(),
			[]fieldError{{Field: "cursor", Hint: "opaque next_cursor from a previous response — cursor is signed, tampering or truncating it is detected"}})
	}
}

// buildFlowPage — filter (category + muted), zoradenie a keyset stránkovanie
// inventára. Čistý prezor cez mergedFlow[] bez akejkoľvek HTTP práce, preto
// samostatne testovateľný. Vracia items (najviac limit), odhad total a
// kľúčovú pozíciu posledného vráteného záznamu (`last`); prázdne `last`
// znamená „žiadna ďalšia strana" — práve na to reaguje handler nepodpísaním
// next_cursor (pravdivý koniec stránkovania, žiadny nekonečný cyklus).
//
// Vstup `all` MUSÍ byť utriedený podľa mena ASC (mergeFlows to drží): zostupné
// zoradenie sa realizuje PRECHODOM ZACHOVÁKU, nie triedením — výsledok je
// deterministický obrat tej istej komparácie (case-insensitive + bytový
// tie-break) a kopírovanie/sortovanie navyše tu nie je čo hľadať.
func buildFlowPage(all []mergedFlow, limit int, category string, mutedOnly *bool, after string,
	sortParam SortParam) (items []flowItemDTO, total int, last string) {
	asc := !sortParam.Desc
	items = make([]flowItemDTO, 0, min(len(all), limit))

	for i := range all {
		m := all[i]
		if !asc {
			m = all[len(all)-1-i]
		}
		if !flowRowMatches(m, category, mutedOnly, after, asc) {
			continue
		}
		total++
		if len(items) < limit {
			items = append(items, toFlowItem(m))
		}
	}
	// next_cursor len vtedy, ak za posledným vráteným záznamom ešte niečo
	// je (total > limit). Klamavý next_cursor nad poslednou stránkou by nechal
	// agenta točiť nekonečný cyklus — jeho neprítomnosť je pravdivejšia.
	if len(items) == limit && total > limit {
		last = strings.ToLower(items[len(items)-1].Name)
	}
	return items, total, last
}

// flowRowMatches — filter jedného riadku: category, muted a keyset hranica.
// Čistá funkcia riadku + parametrov (nepozná pozíciu v zachováku), extrahovaná
// z buildFlowPage (advisory gocognit) bez zmeny správania.
//
// keyset: za kurzorom pokračuje prvý záznam s MENOM > kurzor (asc)
// resp. < kurzor (desc). Porovnávajú sa kanonické mená (lowercase),
// aby hranica nezávisela od veľkosti písmen v menách (L1 normalizuje
// rovnako) — platí pre oba smery, len sa obráti relatívny význam.
func flowRowMatches(m mergedFlow, category string, mutedOnly *bool, after string, asc bool) bool {
	if category != "" && !strings.EqualFold(m.rec.Category, category) {
		return false
	}
	if mutedOnly != nil && m.muted() != *mutedOnly {
		return false
	}
	if after != "" {
		pos := strings.ToLower(m.rec.Name)
		if asc && pos <= after {
			return false
		}
		if !asc && pos >= after {
			return false
		}
	}
	return true
}

// handleFlowDetail — GET /api/v1/flows/{name} (profil flowu).
//
// Profil Observability-úrovne (dený objem, ack stav, last_recheck) rastie
// nad inventár: ack stav a posledná revalidácia sú výstupy
// FlowAcknowledgementu (requirement), inventár ich nevie.
//
// 404 platí pre flow, o ktorom NEVIETIC NIČ: inventár ho nepozná A ack
// stroju o ňom nič nehovorí. Utlmený flow bez inventárneho záznamu
// (čerstvý proces) je 200 — mut je faktum v E-10 a operátor si ho má
// vypýtať (rovnaká unia ako v zozname).
func (s *Server) handleFlowDetail(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(chi.URLParam(r, "name"))
	if name == "" {
		writeProblem(w, http.StatusBadRequest, "invalid flow name", "name must not be empty",
			[]fieldError{{Field: "name", Hint: "canonical flow name, e.g. prometheus_node_health"}})
		return
	}
	m := mergedFlow{}
	rec, ok := s.flows.FlowByName(name)
	if ok {
		m.rec = rec
	}
	if s.flowAcks != nil {
		if ack, acked := s.flowAcks.FlowAckByName(name); acked {
			cp := ack
			m.ack = &cp
		}
	}
	if !ok && m.ack == nil {
		writeProblem(w, http.StatusNotFound, "flow not found",
			fmt.Sprintf("no flow %q in the inventory", name), nil)
		return
	}
	if !ok {
		// Ack-only záznam: doplníme rovnakú interpretáciu ako pri zozname
		// („žiadne pozorovanie → OFF", stateAt v statetracker.go).
		m.rec = domain.FlowRecord{
			Name:  m.ack.Flow,
			Muted: m.ack.State == domain.FlowAckNoise,
			State: domain.FlowOff,
		}
	}
	// ETag (requirement D9): snapshot hash detailu — validátor pokryje meno
	// (fp), stav, muted, počty aj časy; 304 skratkuje polling bez tela.
	item := toFlowItem(m)
	etag := flowsSnapshotETag("flow-detail", name, item)
	if etagNotModified(w, r, etag) {
		return
	}
	setETag(w, etag)
	writeJSON(w, http.StatusOK, item)
}

// parseFlowsLimit — ?limit= (1..200, default 50). Absent =
// defaulta; explicitná hodnota mimo rozsah = validačná chyba, nie tichá
// defaulta (fail-fast kultúra requirement: explicitný zámer operátora/agenda
// sa nesmie ignorovať).
func parseFlowsLimit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultFlowsLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("limit must be an integer, got %q", raw)
	}
	if n < 1 || n > maxFlowsLimit {
		return 0, fmt.Errorf("limit must be 1..%d, got %d", maxFlowsLimit, n)
	}
	return n, nil
}

// parseMutedFilter — nil = bez filtra; inak požadovaná hodnota.
func parseMutedFilter(raw string) (*bool, error) {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case "":
		return nil, nil
	case "true", "1":
		v := true
		return &v, nil
	case "false", "0":
		v := false
		return &v, nil
	default:
		return nil, fmt.Errorf("muted must be true or false, got %q", raw)
	}
}

// selfQuery — ?… pre _links.self bez `cursor`: self odkazuje na kolekciu
// (tú istú filtráciu), nie na tú istú stránku.
func selfQuery(r *http.Request) string {
	q := r.URL.Query()
	if len(q) == 0 {
		return ""
	}
	q.Del("cursor")
	if enc := q.Encode(); enc != "" {
		return "?" + enc
	}
	return ""
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
