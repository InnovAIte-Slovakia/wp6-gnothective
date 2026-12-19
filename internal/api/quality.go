// GET /api/v1/quality/arbitration + POST /api/v1/quality/arbitration/run —
// čítanie posledného behu slepej arbitráže a manuálny trigger
// review finding S4: AK-1 read surface, AK-2 API trigger, AK-4 audit stopa).
//
// Vrstenie (§4.5): api NESMIE importovať store ani qualityreplay.
// Seamy sú preto deklarované TU (konzument) s api-lokálnou chybovou slovnou
// zásobou (sentinely nižšie) — implementáciu nasadzuje kompozičný koreň
// cmd/gnothective adaptérom (S5) nad store.ArbitrationRepository + arbitrážnou
// pipeline. Rovnaký režim ako ReviewQueueControl/MuteRuleReader.
//
// Kontrakt (frozen-spec S4):
//   - GET — viewer+; voliteľný filter corpus_digest (SHA-256 hex; prázdny =
//     najnovší beh bez ohľadu na korpus). 200 nesie DECODED jsonb polia
//     (counts objekt, entries pole, spot_check pole — nie escapovaný reťazec),
//     entries_count a vložený run blok (running/started_at/started_by/
//     last_error), aby klient videl stav triggera bez druhého volania (AK-2).
//   - POST run — editor+; telo VOLITEĽNÉ {model, scope} (prázdne = defaulty
//     adaptéra: GNOT_ARBITER_MODEL + scope proven); úspech = 200
//     {status:"accepted", model, corpus_digest} (reprocess precedens: sync
//     prijatie, beh pokračuje v adaptéri); 409 ak beh už beží (druhý beh by
//     prepísal meranie — jednorazovosť), 503 ak korpus nie je dostupný
//     (chýbajúci/nečitateľný GNOT_QUALITY_CORPUS_DIR).
//   - POST ide protectMutating reťazcom (auth → ratelimit → idem → audit →
//     handler), takže každý trigger má audit_log stopu kto/kedy/endpoint
//     (EU AI Act Art. 14, AK-4); „prečo" nesie actor + model + scope.
//   - nil seam ⇒ 404 problem+json: route ostáva namontovaná (na rozdiel od
//     unregistered-route kultúry read seamov), lebo čítanie aj trigger sú
//     JEDNA schopnosť a klient sa má z 404 dozvedieť, ako ju zapnúť.
//   - chyby RFC 9457: 400 validácia (corpus_digest tvar, scope, model, telo),
//     404 žiadny beh / nenamontovaný seam, 409 beh beží, 503 korpus
//     nedostupný, 500 interná chyba (detail skrytý).
package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// qualityArbitrationCorpusDigestLen — dĺžka SHA-256 hex digestu korpusu
// (qualityreplay Corpus.Digest = sha256 nad manifest riadkami, hex = 64 znakov).
// Filter sa validuje, aby preklep nevyzeral ako „žiadny beh" (400 s hintom).
const qualityArbitrationCorpusDigestLen = 64

// qualityArbitrationModelMax — strop dĺžky mena arbitra (model je krátky
// identifikátor, nie próza; rovnaká disciplína ako reviewQueueNoteMax).
const qualityArbitrationModelMax = 200

// qualityArbitrationScope* — api-lokálne kópie doménových hodnôt scope
// (qualityreplay.ArbitrateScope: proven = 100 % PROVEN investigácií, all =
// navyše non-PROVEN; jediná cesta k missed_proven_ids). api ich drží vlastné,
// aby neimportoval qualityreplay (§4.5).
const (
	qualityArbitrationScopeProven = "proven"
	qualityArbitrationScopeAll    = "all"
)

// qualityArbitrationContext — jednotný „what" pre writeInternalError (sonar
// S1192: rovnaký literál na viacerých miestach).
const qualityArbitrationContext = "quality arbitration"

// qualityArbitrationBodyHint — ukážkové telo pre fieldError.Hint (jedna pravda
// pre 400 malformed aj validation vetvu).
const qualityArbitrationBodyHint = `{"model": "arbiter-model", "scope": "proven|all"}`

// Sentinel chyby seamov (api-lokálne; adaptér v cmd na ne mapuje store/core
// chyby — rovnaký režim ako ErrMuteRuleNotFound, §4.5).
var (
	// ErrQualityArbitrationNotFound — pre požadovaný korpus (alebo vôbec) nie
	// je uložený žiadny beh arbitráže → 404. Adaptér mapuje store.ErrNotFound.
	ErrQualityArbitrationNotFound = errors.New("quality: arbitration run not found")
	// ErrQualityArbitrationRunning — beh už prebieha → 409 (druhý beh by
	// prepísal meranie; jednorazovosť ako review rozhodnutie).
	ErrQualityArbitrationRunning = errors.New("quality: arbitration already running")
	// ErrQualityArbitrationCorpusUnavailable — korpus sa nedá prečítať
	// (chýbajúci GNOT_QUALITY_CORPUS_DIR, nečiterný manifest) → 503.
	ErrQualityArbitrationCorpusUnavailable = errors.New("quality: corpus unavailable")
)

// QualityArbitrationInfo — jeden beh arbitráže v api jazyku (bez store typov;
// zrkadlí arbitration riadok 000037 + entries 000042). Counts, SpotCheck a
// Entries sú jsonb bajty, ktoré api NEDEKÓDUJE na doménové typy (store ich
// tiež neinterpretuje) — DTO ich emituje verbatim, takže konzument vidí reálne
// pole/objekt, nie escapovaný reťazec (precedent reviewqueue.go Survivors).
type QualityArbitrationInfo struct {
	ID              int64
	CreatedAt       time.Time
	CorpusDigest    string
	Scope           string
	Model           string
	SchemaVersion   int32
	M1a             float64
	M1b             float64
	M8              float64
	FalseProvenIDs  []string
	MissedProvenIDs []string
	Counts          json.RawMessage // jsonb verbatim (ArbitrationCounts snapshot)
	ParseErrors     int32
	BlindnessNote   string
	SpotCheck       json.RawMessage // jsonb verbatim (vzorka + ľudské verdikty)
	Entries         json.RawMessage // jsonb verbatim (per-investigation entries)
	Actor           string
	Note            string
}

// QualityArbitrationRunStatus — stav triggera (AK-2): beží? kedy/kto ho
// spustil? posledná chyba behu? Api ho vkladá do GET odpovede, aby klient
// nevidel „accepted" bez následného stavu.
type QualityArbitrationRunStatus struct {
	Running   bool
	StartedAt *time.Time
	StartedBy string
	LastError string
}

// QualityArbitrationRunInput — vstup triggera. Prázdne Model/Scope = defaulty
// adaptéra (config GNOT_ARBITER_MODEL, scope proven); Actor = overená identita
// volajúceho (audit stopa, AK-4, nikdy prázdny — handler dosadí anonymous).
type QualityArbitrationRunInput struct {
	Model string
	Scope string
	Actor string
}

// QualityArbitrationAccepted — výsledok prijatia behu (200 accepted; beh
// pokračuje v adaptéri — reprocess precedens admin.go:363-397).
type QualityArbitrationAccepted struct {
	Status       string
	Model        string
	CorpusDigest string
}

// QualityArbitrationReadProvider — čítací seam (AK-1): najnovší beh + stav
// triggera. Deklarovaný konzumentom; cmd adaptér ho plní nad
// store.ArbitrationRepository. Latest s prázdnym corpusDigest = najnovší beh
// bez filtra, inak najnovší beh daného korpusu (ErrQualityArbitrationNotFound).
type QualityArbitrationReadProvider interface {
	Latest(ctx context.Context, corpusDigest string) (QualityArbitrationInfo, error)
	RunStatus() QualityArbitrationRunStatus
}

// QualityArbitrationRunProvider — mutačný seam (AK-2): spustenie behu.
// Synchronné prijatie (200 accepted) + asynchrónny beh vlastní adaptér;
// súbežný beh = ErrQualityArbitrationRunning, nedostupný korpus =
// ErrQualityArbitrationCorpusUnavailable.
type QualityArbitrationRunProvider interface {
	StartRun(ctx context.Context, in QualityArbitrationRunInput) (QualityArbitrationAccepted, error)
}

// WithQualityArbitrationRead — nasadí čítací seam na GET
// api/v1/quality/arbitration (review finding S4, AK-1). Bez nasadenia
// handler vráti 404 problem+json (route ostáva namontovaná — úprimná
// neprítomnosť schopnosti s hintom, viď hlavička súboru).
func WithQualityArbitrationRead(p QualityArbitrationReadProvider) ServerOption {
	return func(s *Server) { s.qualityArbitration = p }
}

// WithQualityArbitrationRunner — nasadí mutačný seam na POST
// api/v1/quality/arbitration/run (review finding S4, AK-2). Bez nasadenia
// handler vráti 404 problem+json (rovnaký režim ako čítací seam).
func WithQualityArbitrationRunner(p QualityArbitrationRunProvider) ServerOption {
	return func(s *Server) { s.qualityArbitrationRunner = p }
}

// qualityArbitrationRunStatusDTO — run blok vo formáte API. started_at je null,
// kým beh nikdy nebežal (úprimná absencia, nie vymyslený čas).
type qualityArbitrationRunStatusDTO struct {
	Running   bool    `json:"running"`
	StartedAt *string `json:"started_at"`
	StartedBy string  `json:"started_by"`
	LastError string  `json:"last_error"`
}

// qualityArbitrationInfoDTO — telo GET /api/v1/quality/arbitration. Zrkadlí
// arbitration riadok + run blok + entries_count. false_proven_ids /
// missed_proven_ids sú VŽDY pole (stĺpce NOT NULL DEFAULT '{}'), counts VŽDY
// objekt, entries/spot_check VŽDY pole — prázdna hodnota je [], nie null.
type qualityArbitrationInfoDTO struct {
	ID              int64                          `json:"id"`
	CreatedAt       string                         `json:"created_at"`
	CorpusDigest    string                         `json:"corpus_digest"`
	Scope           string                         `json:"scope"`
	Model           string                         `json:"model"`
	SchemaVersion   int32                          `json:"schema_version"`
	M1a             float64                        `json:"m1a"`
	M1b             float64                        `json:"m1b"`
	M8              float64                        `json:"m8"`
	FalseProvenIDs  []string                       `json:"false_proven_ids"`
	MissedProvenIDs []string                       `json:"missed_proven_ids"`
	Counts          json.RawMessage                `json:"counts"`
	ParseErrors     int32                          `json:"parse_errors"`
	BlindnessNote   string                         `json:"blindness_note"`
	SpotCheck       json.RawMessage                `json:"spot_check"`
	Entries         json.RawMessage                `json:"entries"`
	EntriesCount    int                            `json:"entries_count"`
	Actor           string                         `json:"actor"`
	Note            string                         `json:"note"`
	Run             qualityArbitrationRunStatusDTO `json:"run"`
}

// qualityArbitrationRunRequest — telo POST run (VOLITEĽNÉ). Neznáme polia sa
// ODMIETAJÚ (decodeOptionalJSON) — tichý preklep by znamenal beh s iným
// modelom/rozsahom, než operátor zamýšľal.
type qualityArbitrationRunRequest struct {
	Model string `json:"model"`
	Scope string `json:"scope"`
}

// qualityArbitrationAcceptedDTO — 200 telo POST run (reprocess precedens:
// {status:"accepted", …}).
type qualityArbitrationAcceptedDTO struct {
	Status       string `json:"status"`
	Model        string `json:"model"`
	CorpusDigest string `json:"corpus_digest"`
}

// handleQualityArbitrationLatest — GET /api/v1/quality/arbitration (viewer+).
func (s *Server) handleQualityArbitrationLatest(w http.ResponseWriter, r *http.Request) {
	if s.qualityArbitration == nil {
		writeQualityArbitrationUnavailable(w)
		return
	}
	digest, ok := qualityCorpusDigestParam(w, r.URL.Query().Get("corpus_digest"))
	if !ok {
		return
	}
	info, err := s.qualityArbitration.Latest(r.Context(), digest)
	if err != nil {
		writeQualityArbitrationReadError(w, err)
		return
	}
	dto, ok := toQualityArbitrationDTO(info, s.qualityArbitration.RunStatus())
	if !ok {
		// jsonb stĺpce sú NOT NULL a Postgres ich validuje pri zápise; neplatný
		// tvar tu znamená porušenú DB konvenciu → hlasná 500, nie tichý null.
		writeInternalError(w, qualityArbitrationContext)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleQualityArbitrationRun — POST /api/v1/quality/arbitration/run (editor+).
func (s *Server) handleQualityArbitrationRun(w http.ResponseWriter, r *http.Request) {
	if s.qualityArbitrationRunner == nil {
		writeQualityArbitrationUnavailable(w)
		return
	}
	req, ok := decodeQualityArbitrationRunBody(w, r)
	if !ok {
		return
	}
	model := strings.TrimSpace(req.Model)
	if len(model) > qualityArbitrationModelMax {
		writeProblem(w, http.StatusBadRequest, "invalid model",
			fmt.Sprintf("model is %d characters; the limit is %d", len(model), qualityArbitrationModelMax),
			[]fieldError{{Field: "model", Hint: fmt.Sprintf("max %d characters", qualityArbitrationModelMax)}})
		return
	}
	scope := strings.TrimSpace(req.Scope)
	if scope != "" && scope != qualityArbitrationScopeProven && scope != qualityArbitrationScopeAll {
		writeProblem(w, http.StatusBadRequest, "invalid scope",
			fmt.Sprintf("scope %q is not one of %s", scope,
				strings.Join([]string{qualityArbitrationScopeProven, qualityArbitrationScopeAll}, ", ")),
			[]fieldError{{Field: "scope", Hint: qualityArbitrationScopeProven + " | " + qualityArbitrationScopeAll}})
		return
	}
	// actor = overený OIDC subject (IdentityFrom precedent, audit.go). Prázdny
	// subject = nemontovaný authenticator (open parita) → fallback anonymous,
	// rovnaký ako audit stopa (žiadne tiché prázdne „kto").
	actor := actorFromRequest(r)
	if actor == "" {
		actor = anonymousSubject
	}
	accepted, err := s.qualityArbitrationRunner.StartRun(r.Context(), QualityArbitrationRunInput{
		Model: model, Scope: scope, Actor: actor,
	})
	if err != nil {
		writeQualityArbitrationRunError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, qualityArbitrationAcceptedDTO(accepted))
}

// qualityCorpusDigestParam — validácia query filtra corpus_digest. Prázdna
// hodnota = bez filtra; inak SHA-256 hex (64 znakov, normalizovaný na malé
// písmená — Corpus.Digest ich generuje malé). Neplatný tvar = 400 s hintom,
// nie tichý 404 (preklep by vyzeral ako „žiadny beh").
func qualityCorpusDigestParam(w http.ResponseWriter, raw string) (string, bool) {
	digest := strings.ToLower(strings.TrimSpace(raw))
	if digest == "" {
		return "", true
	}
	if len(digest) != qualityArbitrationCorpusDigestLen {
		writeProblem(w, http.StatusBadRequest, "invalid corpus_digest",
			fmt.Sprintf("corpus_digest must be a %d-character SHA-256 hex digest, got %d characters",
				qualityArbitrationCorpusDigestLen, len(digest)),
			[]fieldError{{Field: "corpus_digest", Hint: "SHA-256 hex of the corpus manifest (qualityreplay Corpus.Digest)"}})
		return "", false
	}
	if _, err := hex.DecodeString(digest); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid corpus_digest",
			"corpus_digest must be hexadecimal (SHA-256 of the corpus manifest)",
			[]fieldError{{Field: "corpus_digest", Hint: "SHA-256 hex of the corpus manifest (qualityreplay Corpus.Digest)"}})
		return "", false
	}
	return digest, true
}

// decodeQualityArbitrationRunBody — telo triggera (VOLITEĽNÉ; prázdne =
// defaulty adaptéra). Neznáme polia sa ODMIETAJÚ (decodeOptionalJSON) —
// rovnaký dôvod ako decodeReviewQueueActionBody.
func decodeQualityArbitrationRunBody(w http.ResponseWriter, r *http.Request) (qualityArbitrationRunRequest, bool) {
	var req qualityArbitrationRunRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: qualityArbitrationBodyHint}})
		return req, false
	}
	return req, true
}

// toQualityArbitrationDTO — seam výsledok → JSON obálka. Vracia ok=false, keď
// jsonb stĺpec nie je platný JSON správneho tvaru (counts objekt, entries /
// spot_check pole) — handler to mapuje na 500 (porušená DB konvencia).
func toQualityArbitrationDTO(info QualityArbitrationInfo, status QualityArbitrationRunStatus) (qualityArbitrationInfoDTO, bool) {
	counts, ok := qualityJSONObject(info.Counts)
	if !ok {
		return qualityArbitrationInfoDTO{}, false
	}
	entries, entryCount, ok := qualityJSONArray(info.Entries)
	if !ok {
		return qualityArbitrationInfoDTO{}, false
	}
	spotCheck, _, ok := qualityJSONArray(info.SpotCheck)
	if !ok {
		return qualityArbitrationInfoDTO{}, false
	}
	return qualityArbitrationInfoDTO{
		ID:              info.ID,
		CreatedAt:       rfc3339UTC(info.CreatedAt),
		CorpusDigest:    info.CorpusDigest,
		Scope:           info.Scope,
		Model:           info.Model,
		SchemaVersion:   info.SchemaVersion,
		M1a:             info.M1a,
		M1b:             info.M1b,
		M8:              info.M8,
		FalseProvenIDs:  nonNilStrings(info.FalseProvenIDs),
		MissedProvenIDs: nonNilStrings(info.MissedProvenIDs),
		Counts:          counts,
		ParseErrors:     info.ParseErrors,
		BlindnessNote:   info.BlindnessNote,
		SpotCheck:       spotCheck,
		Entries:         entries,
		EntriesCount:    entryCount,
		Actor:           info.Actor,
		Note:            info.Note,
		Run: qualityArbitrationRunStatusDTO{
			Running:   status.Running,
			StartedAt: optTimeString(status.StartedAt),
			StartedBy: status.StartedBy,
			LastError: status.LastError,
		},
	}, true
}

// qualityJSONObject — jsonb bajty → objekt pre JSON výstup. Prázdne/`null` =
// {} (stĺpec counts je NOT NULL DEFAULT '{}'); neplatný JSON alebo iný tvar
// (napr. pole) = ok=false.
func qualityJSONObject(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return json.RawMessage("{}"), true
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, false
	}
	if probe == nil {
		return json.RawMessage("{}"), true
	}
	return raw, true
}

// qualityJSONArray — jsonb bajty → pole pre JSON výstup + počet položiek.
// Prázdne/`null` = [] s počtom 0 (stĺpce entries/spot_check sú NOT NULL
// DEFAULT '[]'); neplatný JSON alebo iný tvar = ok=false.
func qualityJSONArray(raw json.RawMessage) (json.RawMessage, int, bool) {
	if len(raw) == 0 {
		return json.RawMessage("[]"), 0, true
	}
	var probe []json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, 0, false
	}
	if probe == nil {
		return json.RawMessage("[]"), 0, true
	}
	return raw, len(probe), true
}

// nonNilStrings — nil slice → prázdne pole. false_proven_ids/missed_proven_ids
// sú text[] NOT NULL DEFAULT '{}', takže null v odpovedi by klamal o tvare.
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// writeQualityArbitrationUnavailable — nil seam → 404 problem+json s hintom,
// ako schopnosť zapnúť (úprimná neprítomnosť, žiadna falošne funkčná route).
func writeQualityArbitrationUnavailable(w http.ResponseWriter) {
	writeProblem(w, http.StatusNotFound, "quality arbitration unavailable",
		"this server has no arbitration seam mounted; the endpoint reports absence instead of faking a run",
		[]fieldError{{Field: "seam", Hint: "wire the cmd/gnothective adapter (WithQualityArbitrationRead / WithQualityArbitrationRunner)"}})
}

// writeQualityArbitrationReadError — mapovanie čítacích chýb seamu na HTTP
// (RFC 9457). Identita chyby sedí v sentineli, nie v texte.
func writeQualityArbitrationReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrQualityArbitrationNotFound) {
		writeProblem(w, http.StatusNotFound, "arbitration run not found",
			"no arbitration run is stored for the requested corpus (empty corpus_digest = latest run)",
			[]fieldError{{Field: "corpus_digest", Hint: "POST /api/v1/quality/arbitration/run or run the arbitrate CLI first"}})
		return
	}
	writeInternalError(w, qualityArbitrationContext)
}

// writeQualityArbitrationRunError — mapovanie trigger chýb seamu na HTTP
// (RFC 9457). 409 beh beží (jednorazovosť), 503 korpus nedostupný (env hint),
// ostatné 500 bez detailu.
func writeQualityArbitrationRunError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrQualityArbitrationRunning):
		writeProblem(w, http.StatusConflict, "arbitration already running",
			"a blind arbitration run is already in progress; a second concurrent run would overwrite the measurement",
			[]fieldError{{Field: "run", Hint: "poll GET /api/v1/quality/arbitration until run.running is false"}})
	case errors.Is(err, ErrQualityArbitrationCorpusUnavailable):
		writeProblem(w, http.StatusServiceUnavailable, "quality corpus unavailable",
			"the quality corpus is not readable, so arbitration cannot start",
			[]fieldError{{Field: "corpus", Hint: "check GNOT_QUALITY_CORPUS_DIR on the server (frozen corpus manifest must exist)"}})
	default:
		writeInternalError(w, qualityArbitrationContext)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
