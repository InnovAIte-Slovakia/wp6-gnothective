// GET/PUT /api/v1/config/{triage,models,notifications} — čítanie a zápis
// konfiguračných sekcií (L1–L5 triage, paleta modelov, notifikačné pravidlá)
// (requirement frozen-spec S5, F-601 scope item 5, §4.5 —
// vrstva 2, rola editor+).
//
// Vrstenie (§4.5): api NESMIE importovať store ani core. Seam
// ConfigControl je preto deklarovaný TU (konzument) s vlastnou, api-lokálnou
// chybovou slovnej zásobou (ConfigError) — implementáciu aj mapovanie doménových
// chýb nasadí kompozičný koreň cmd/gnothective adaptérom (S7) nad
// store.ConfigRepository (000026). Rovnaký režim ako FlowAckControl/
// MuteRuleControl/InvestigationActions: api drží kontraktnú mapu HTTP statusov,
// jazyk chýb store jazyka ostáva mimo balíka.
//
// Kontrakt (frozen-spec D4, openapi.go:826-966):
//   - GET: 200 {section, config:{...}, updated_by, updated_at}; chýbajúci riadok
//     NIE je 404 — config nie je zdrojový route (404 primitív len pre zdroje),
//     preto GET vracia prázdny objekt {} (efektívna defaulta, v1 GET never 404s);
//     chyba perzistencie 500.
//   - PUT: 200 {section, config:{...}, updated_by, updated_at} (PUT auto-create,
//     vracia uložený dokument + metu); telo POVINNÉ a MUSÍ byť neprázdny JSON
//     objekt → inak 400; oversize telo > strop → 422; konflikt stavu → 409;
//     chyba perzistencie 500. Neznáme top-level kľúče sa NEODMIETAJU (v1 ukladá
//     overlay dokument verbatim — dokumentovaná limitácia, hot-apply triage/model
//     parametrov do bežiaceho enginu mimo existujúcich seams je MIMO rozsahu,
//     frozen-spec CANNOT).
//
// Section je kanonické meno z chi URL parametra {section}; handler overí whitelist
// 3 sekcií (triage|models|notifications) — neznáma hodnota = 404 (rovnaký výsledok
// ako nezaregistrovaná cesta, lebo config nemá 404 primitív pre zdroje).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// ConfigSection — kanonická enumerácia konfiguračných sekcií (api-lokálny reťazec;
// S7 adaptér ho mapuje na store section string). Hodnoty sú exaktne mená ciest
// aj store CHECK enumerácie 000026 (triage|models|notifications).
type ConfigSection string

const (
	// ConfigSectionTriage — L1–L5 parametre triage (routing, penalty weights,
	// recurrence okno).
	ConfigSectionTriage ConfigSection = "triage"
	// ConfigSectionModels — paleta modelov, role sub-agentov, budgety,
	// reasoning-effort.
	ConfigSectionModels ConfigSection = "models"
	// ConfigSectionNotifications — two-tier notifikačné pravidlá a recipienti.
	ConfigSectionNotifications ConfigSection = "notifications"
)

// configSections — whitelist platných sekcií (API validácia, configSectionParam).
// Mapa (nie slice) = O(1) príslušnosť; poradie na zápis route rieši chi route
// pattern {section}, nie poradie v tomto zozname.
var configSections = map[ConfigSection]bool{
	ConfigSectionTriage:        true,
	ConfigSectionModels:        true,
	ConfigSectionNotifications: true,
}

// ConfigMeta — meta dáta uloženého konfiguračného dokumentu (kto + čas
// poslednej zmeny). Parallela k 000026 (updated_by, updated_at) a k audit_log
// subject/email: prázdny UpdatedBy = systémový/zápis bez overenej identity
// (rovnaký fallback ako anonymousSubject, nie chýbajúca hodnota).
type ConfigMeta struct {
	UpdatedBy string
	UpdatedAt time.Time
}

// ConfigControl — čítací+mutačný seam pre GET/PUT konfiguračných sekcií
// (requirement S5, frozen-spec). Deklarovaný konzumentom (api); adaptér v
// cmd/gnothective do neho obalí store.ConfigRepository (000026 Get/Put) +
// mapovanie doménových chýb. Návratové chyby sú api-lokálne (ConfigError), nie
// store sentinely — api tým nepozná jazyk chýb balíka store (§4.5).
type ConfigControl interface {
	// Get — prečítaj uložený overlay dokument sekcie. Úspech = (doc, meta, nil):
	// doc je surový jsonb dokument verbatim (prázdny objekt {} keď sekcia nemá
	// uložený riadok). Chyba = *ConfigError: KindConfigNotFound (riadook nemá
	// → handler odpovie 200 s {}, nie 404), KindConfigInternal (500).
	Get(ctx context.Context, section ConfigSection) (json.RawMessage, ConfigMeta, error)
	// Put — prepíš overlay dokument sekcie (UPSERT, auto-create). Úspech =
	// (uložený doc, meta, nil). Chyba = *ConfigError: KindConfigValidation
	// (400, malformed/empty telo — rieši už handler), KindConfigTooLarge (422,
	// oversize), KindConfigConflict (409, ak adaptér odmietne konflikt),
	// KindConfigInternal (500).
	Put(ctx context.Context, section ConfigSection, doc json.RawMessage, updatedBy string) (json.RawMessage, ConfigMeta, error)
}

// WithConfigControl — nasadí ConfigControl seam a ZAREGISTRUJE GET + PUT
// api/v1/config/{triage,models,notifications} (requirement S5). Bez nasadenia sa
// route NEREGISTRUJÚ (404, seam-kultúra server.go:259 — rovnaká ako flows/metrics
// a ostatné seam-y): endpoint, ktorý by len predierkoval neprítomnú schopnosť,
// by klamal operátora.
func WithConfigControl(ctl ConfigControl) ServerOption {
	return func(s *Server) { s.configControl = ctl }
}

// ConfigErrorKind — druh zlyhania ConfigControl (discriminator, S2/S3 štýl ako
// TriggerErrorKind/AckErrorKind).
type ConfigErrorKind int

const (
	// ConfigErrNotFound — GET sekcie nemá uložený riadok. NA ROZDIEL od zdrojových
	// route NIE je 404: config nie je zdroj (404 primitív len pre zdroje), preto
	// handler odpovie 200 s prázdnym {} (efektívna defaulta, v1 GET never 404s).
	ConfigErrNotFound ConfigErrorKind = iota
	// ConfigErrValidation — neplatné telo (malformed JSON, prázdne telo, nie
	// objekt → 400). Rovnaký 400 ako ack/validation cesta.
	ConfigErrValidation
	// ConfigErrTooLarge — telo presahuje strop configBodyLimit (→ 422, openapi
	// config PUT deklaruje 422, nie 413 — na rozdiel od auditEntry:413 je 422
	// v kontrakte tejto cesty, frozen-spec "413 or 422 per precedent").
	ConfigErrTooLarge
	// ConfigErrConflict — konflikt so stavom (→ 409, openapi Conflict). PUT
	// auto-create, takže dnes sa nepoužíva; kind ostáva pre budúce concurrency
	// guardy (rovnako ako protectMutating want parameter ostáva pre admin mutácie).
	ConfigErrConflict
	// ConfigErrInternal — chyba perzistencie/seamu, detail sa neodhaľuje (→ 500).
	ConfigErrInternal
)

// ConfigError — api-lokálny nosič zlyhania ConfigControl (jedna slovná zásoba
// pre handler aj cmd adaptér). Detail nesie ľudskú hlášku (malformed telo,
// oversize limit); platí pre všetky Kind okrem NotFound/Internal kde je fixný.
type ConfigError struct {
	Kind   ConfigErrorKind
	Detail string
}

// NewConfigNotFound — constructor pre GET-absent (→ 200 s {}).
func NewConfigNotFound() *ConfigError { return &ConfigError{Kind: ConfigErrNotFound} }

// NewConfigValidation — constructor pre 400 (malformed/empty/non-object telo).
func NewConfigValidation(detail string) *ConfigError {
	return &ConfigError{Kind: ConfigErrValidation, Detail: detail}
}

// NewConfigTooLarge — constructor pre 422 (oversize telo).
func NewConfigTooLarge(limit int) *ConfigError {
	return &ConfigError{Kind: ConfigErrTooLarge,
		Detail: fmt.Sprintf("config body exceeds the %d byte limit", limit)}
}

// NewConfigConflict — constructor pre 409 (konflikt stavu).
func NewConfigConflict() *ConfigError { return &ConfigError{Kind: ConfigErrConflict} }

// NewConfigInternal — constructor pre 500 (chyba perzistencie, detail skrytý).
func NewConfigInternal() *ConfigError { return &ConfigError{Kind: ConfigErrInternal} }

// Error — *ConfigError implementuje error (ConfigControl vracia error, nie
// *ConfigError; handler mapuje podľa Kind cez errors.As, nie podľa textu, rovnako
// ako ackErrorAs problemack.go:51). Rečový text je len pre logging priamej chyby.
func (e *ConfigError) Error() string {
	return fmt.Sprintf("config %d: %s", e.Kind, e.Detail)
}

// configErrorAs — zosúladí adaptér `error` (ConfigControl vracia error) na
// api-lokálnu *ConfigError. Nezhoda = internal (500, detail skrytý, fail-closed):
// adapter S7 môže vrátiť zabalenú chybu, ale handler musí dostať kontraktnú mapu
// statusov. errors.As, nie porovnanie textu (flowack.go:255, problemack.go:51).
func configErrorAs(err error) *ConfigError {
	var ce *ConfigError
	if errors.As(err, &ce) {
		return ce
	}
	return NewConfigInternal()
}

// configBodyLimit — strop tela mutujúceho config endpointu. Rovnaký ako
// ackBodyLimit/muteRuleBodyLimit (4 KiB, audit.go:83-84 — najväčší existujúci
// strop mutujúceho tela v balíku); config overlay dokument je malý, väčší strop
// by bol memory-amplifikácia bez dôvodu (ten istý ISS-1 dôvod ako auditEntry
// pre-read, audit.go:98). MaxBytesReader precedent mirrorovaný verbatim.
const configBodyLimit = 4 << 10 // 4 KiB

// configDTO — 200 telo GET aj PUT ({section, config:{...}, updated_by,
// updated_at}). config je uložený overlay dokument verbatim vložený ako JSON
// (json.RawMessage, nie string) — nikdy null (configDocOrEmpty garantuje {}).
// updated_at je RFC 3339 UTC (rfc3339UTC, flows.go:209); nulový čas (GET-absent
// meta zero) = "" (rfc3339UTC vracia prázdny reťazec pre zero čas, nie
// omitempty — pole je vždy prítomné, prázdne = žiadny uložený čas).
type configDTO struct {
	Section   string          `json:"section"`
	Config    json.RawMessage `json:"config"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt string          `json:"updated_at"`
}

// handleConfigGet — GET /api/v1/config/{section} (editor+, frozen-spec S5).
// section z chi URL parametra {section}; neznáma sekcia = 404 (configSectionParam).
// GET nikdy ne404kuje na chýbajúcom riadku: KindConfigNotFound → 200 s {}
// (configSectionParam už overil whitelist, takže section ∈ {triage,models,
// notifications}; 404 rieši IBA neznámy názov, nie chýbajúci údaj).
func (s *Server) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	section, ok := configSectionParam(w, r)
	if !ok {
		return
	}
	doc, meta, err := s.configControl.Get(r.Context(), section)
	if err != nil {
		if !writeConfigError(w, configErrorAs(err), section) {
			writeInternalError(w, "config get")
		}
		return
	}
	writeJSON(w, http.StatusOK, configDTO{
		Section:   string(section),
		Config:    configDocOrEmpty(doc),
		UpdatedBy: meta.UpdatedBy,
		UpdatedAt: rfc3339UTC(meta.UpdatedAt),
	})
}

// handleConfigPut — PUT /api/v1/config/{section} (editor+, frozen-spec S5).
// Telo POVINNÉ (na rozdiel od flow-ack optional tela): PUT bez tela nemá čo
// prepísať → 400. decodeConfigBody overí neprázdny JSON objekt (400) a veľkosť
// ≤ configBodyLimit (422); neznáme kľúče sa NEODMIETAJU (overlay verbatim).
// updatedBy = subject overenej identity (IdentityFrom, audit.go:124 vzor),
// prázdny pri nemontovanom authenticatore (systémový zápis, anonymous fallback).
func (s *Server) handleConfigPut(w http.ResponseWriter, r *http.Request) {
	section, ok := configSectionParam(w, r)
	if !ok {
		return
	}
	doc, cerr := decodeConfigBody(w, r)
	if cerr != nil {
		if !writeConfigError(w, cerr, section) {
			writeInternalError(w, "config put")
		}
		return
	}
	id := IdentityFrom(r.Context())
	updatedBy := strings.TrimSpace(id.Subject)
	stored, meta, err := s.configControl.Put(r.Context(), section, doc, updatedBy)
	if err != nil {
		if !writeConfigError(w, configErrorAs(err), section) {
			writeInternalError(w, "config put")
		}
		return
	}
	writeJSON(w, http.StatusOK, configDTO{
		Section:   string(section),
		Config:    configDocOrEmpty(stored),
		UpdatedBy: meta.UpdatedBy,
		UpdatedAt: rfc3339UTC(meta.UpdatedAt),
	})
}

// configSectionParam — prečítaj a over {section} z chi URL parametra proti
// whitelistu 3 sekcií. Neznáma/prázdna hodnota → 404: config nemá 404 primitív
// pre zdroje, ale neznámy názov sekcie je routing-level chyba (cesta
// /api/v1/config/{section} je registrovaná, no konkrétna sekcia nie je platná),
// preto 404 (rovnaký výsledok ako chi 404 za nezaregistrovanú konkrétnu sekciu).
func configSectionParam(w http.ResponseWriter, r *http.Request) (ConfigSection, bool) {
	raw := strings.TrimSpace(chi.URLParam(r, "section"))
	section := ConfigSection(raw)
	if !configSections[section] {
		writeProblem(w, http.StatusNotFound, "config section not found",
			fmt.Sprintf("unknown configuration section %q", raw),
			[]fieldError{{Field: "section", Hint: "one of triage, models, notifications"}})
		return section, false
	}
	return section, true
}

// decodeConfigBody — POVINNÉ telo PUT-u + syntaktická validácia. Na rozdiel od
// decodeOptionalJSON (flowack.go:227, telo voliteľné, DisallowUnknownFields) je
// telo POVINNÉ (PUT bez tela = 400) a neznáme kľúče sa NEODMIETAJU (overlay
// verbatim, documented limitation). Overí SA IBA tvar: neprázdny JSON objekt
// (400 malformed/empty) a veľkosť ≤ configBodyLimit (422 oversize).
func decodeConfigBody(w http.ResponseWriter, r *http.Request) (json.RawMessage, *ConfigError) {
	// MaxBytesReader(w, …): w posiela aby server po prekročení stropu uzavrel
	// spojenie (flowack.go:231, audit.go:98 precedent).
	limited := http.MaxBytesReader(w, r.Body, configBodyLimit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		// *http.MaxBytesError = oversize → 422 (v kontrakte config PUT, openapi
		// deklaruje 422). Ostatné chyby čítania (prerušené spojenie) = 400
		// malformed — rovnaké rozdelenie ako auditEntry, len iný status (422 tu).
		if mbe, ok := err.(*http.MaxBytesError); ok {
			return nil, NewConfigTooLarge(int(mbe.Limit))
		}
		return nil, NewConfigValidation(fmt.Sprintf("body could not be read (max %d bytes): %s", configBodyLimit, err))
	}
	text := bytes.TrimSpace(raw)
	if len(text) == 0 {
		return nil, NewConfigValidation("body must be a non-empty JSON object")
	}
	// Tvar: MUSÍ to byť objekt (prvý neprázdny znak '{') — pole či skalár zamietame
	// (config je objekt, nie pole). well-formednosť jedného dokumentu overí decoder
	// (dec.More() odhalí druhý dokument / trailing garbage). Neznáme kľúče sa
	// zachovávajú (žiaden DisallowUnknownFields) — overlay sa ukladá verbatim.
	if text[0] != '{' {
		return nil, NewConfigValidation("body must be a JSON object, not array or scalar")
	}
	dec := json.NewDecoder(bytes.NewReader(text))
	var doc json.RawMessage
	if err := dec.Decode(&doc); err != nil {
		return nil, NewConfigValidation("body must be a valid JSON object: " + err.Error())
	}
	if dec.More() {
		return nil, NewConfigValidation("body must contain exactly one JSON object")
	}
	return doc, nil
}

// configDocOrEmpty — raw dokument alebo {} keď seam vrátil prázdny/nil doc
// (GET chýbajúceho riadku, alebo Put s prázdnym). Holý json.RawMessage nil by
// sa serializoval ako null, nie {} — config pole musí byť vždy objekt (never
// null), inak by klient ťažko rozlíšil „prázdna konfigurácia" od chyby.
func configDocOrEmpty(doc json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(doc)) == 0 {
		return json.RawMessage("{}")
	}
	return doc
}

// writeConfigError — mapovanie ConfigError na HTTP (frozen-spec S5,
// openapi.go:826-966). Identita sedí v Kind (api-lokálny typ, nie core sentinel),
// nie v texte — rovnaký dôvod ako writeProblemAckError (problemack.go:297).
// Vráti true keď chybu spotrebovalo; false pre neznámy Kind (→ writeInternalError).
func writeConfigError(w http.ResponseWriter, cerr *ConfigError, section ConfigSection) bool {
	switch cerr.Kind {
	case ConfigErrNotFound:
		// v1 GET never 404s: chýbajúci riadok = prázdny overlay {} (efektívna
		// defaulta, nie 404 — config nie je zdrojový route). Rovnaký tvar ako
		// úspešný GET s prázdnym dokumentom.
		writeJSON(w, http.StatusOK, configDTO{Section: string(section), Config: json.RawMessage("{}")})
		return true
	case ConfigErrValidation:
		writeProblem(w, http.StatusBadRequest, "invalid body", cerr.Detail,
			[]fieldError{{Field: "body", Hint: "non-empty JSON object"}})
		return true
	case ConfigErrTooLarge:
		writeProblem(w, http.StatusUnprocessableEntity, "body too large", cerr.Detail,
			[]fieldError{{Field: "body", Hint: fmt.Sprintf("config body must be ≤ %d bytes", configBodyLimit)}})
		return true
	case ConfigErrConflict:
		writeProblem(w, http.StatusConflict, "config conflict",
			fmt.Sprintf("configuration for section %q is in conflict", section),
			[]fieldError{{Field: "section", Hint: "configuration is in conflict — retry after reading current value"}})
		return true
	case ConfigErrInternal:
		writeInternalError(w, "config")
		return true
	}
	return false
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
