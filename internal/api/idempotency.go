// Idempotency-Key middleware (S8, requirement
// §2 E-15).
//
// Čo to rieši: mutačný POST, ktorý sa klientovi nevráti (timeout, stratené
// spojenie), a klient nevie, či mutácia prebehla. Bez Idempotency-Key je
// opätovný pokus druhou mutáciou. S kľúčom je druhý pokus odmietnutý 409
// skôr, než sa mutácia zopakuje — presne to je dôvod, prečo claim predchádza
// spracovanie (claim-before-process), a nie až zápis po ňom.
//
// Semantika tohto rámu (frozen-spec S8, resolúcia po Phase 2):
//   - hlavička je VOLITEĽNÁ („akceptujú"): bez nej sa požiadavka
//     spracuje normálne, middleware sa jej nestavia do cesty;
//   - E-15 uchováva response_hash, NIE celé telo: replay celej odpovede
//     preto patrí až requirement, kde sa uloží telo. Zámorne ani neposkytujeme
//     falošný „replay" postavený nad hash — z hashu sa telo nedá zrekonštruovať
//     a tváriť inak by bolo klamlivé (pravidlo žiadnej ilúzie);
//   - duplikát počas spracovania (response_hash NULL, neexpirovaný) → 409;
//   - duplikát po dokončení (hash nastavený, v 24 h okne) → 409 s iným hintom,
//     čo je poctivá odpoveď na „vykonané, odpoveď už nemáme uloženú";
//   - expirovaný kľúč → nový claim uspeje (upsert/refresh), okno je 24 h.
//
// Vrstvenie (§4.5): api NESMIE importovať store. Seam je definovaný
// TU (konzumentom) a implementáciu nasadí kompozičný koreň — rovnaký režim ako
// FlowInventory/FlowAckControl v flows.go a flowack.go.
//
// Bez seamu sa middleware neaplikuje: seam je nil a route sa
// registruje bez neho (zdokumentované v decision record — idempotencia je
// voliteľná hlavička, preto endpointy ostávajú registrované aj bez perzistencie
// dedup okna).
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"net/http"
	"strings"
	"time"
)

const (
	// idempotencyKeyHeader — kanonický názov hlavičky.
	idempotencyKeyHeader = "Idempotency-Key"

	// idempotencyWindow — dedup okno (+ E-15 TTL 24 h).
	// Nie je to ladenie: je to hodnota napísaná v norme.
	idempotencyWindow = 24 * time.Hour

	// anonymousSubject — subjekt do requirement. E-15 má subject NOT NULL (PK
	// (key, subject)), teda „neviem, kto to je" nie je platná hodnota;
	// konštanta hovorí pravdu — identita sa tu neoveruje (auth je requirement).
	anonymousSubject = "anonymous"
)

// Endpoint-identifikátory chránených mutácií. Patrí do claimu preto, lebo
// klient si môže ponechať ten istý kľúč pre dva rôzne endpointy; E-15 má PK
// (key, subject), takže by sa tvárili ako duplikát. Registrácia to rieši
// tak, že každý claim nesie endpoint — a duplikát nad iným endpointom padne na
// 409 (kľúč je spotrebovaný), čo je jediné pravdivé správanie bez rozšírenia
// schémy.
const (
	endpointFlowAcknowledge = "POST /api/v1/flows/{name}/acknowledge"
	endpointFlowRearm       = "POST /api/v1/flows/{name}/rearm"
	endpointMuteRuleCreate  = "POST /api/v1/config/mute-rules"
	// endpointMuteRuleDelete — mutujúci mute-rule DELETE (requirement S2 pridal auth
	// + rate limit reťazec aj na túto route; idempotency endpoint-identifikátor
	// ako PK (key, subject, endpoint) —).
	endpointMuteRuleDelete = "DELETE /api/v1/config/mute-rules/{id}"
	// endpointProblemInvestigate / endpointInvestigationCancel — mutujúce route
	// operátorských akcií investigácie (requirement S2): idempotency
	// endpoint-identifikátor ako PK (key, subject, endpoint), rovnaký dôvod ako
	// mute-rule DELETE. Klient si môže ponechať ten istý kľúč pre
	// dva endpointy; identifikátor rozlíši claim.
	endpointProblemInvestigate  = "POST /api/v1/problems/{id}/investigate"
	endpointInvestigationCancel = "POST /api/v1/investigations/{id}/cancel"
	// endpointInvestigationFeedback — mutujúca route ľudského feedbacku na
	// uzavretú investigáciu (requirement S1): idempotency endpoint-
	// identifikátor ako PK (key, subject, endpoint), rovnaký dôvod ako cancel
	// Zmluva má Idempotency-Key (openapi.go:710).
	endpointInvestigationFeedback = "POST /api/v1/investigations/{id}/feedback"
	// endpointProblemAcknowledge / endpointAcknowledgeDelete — mutujúce route
	// utlmenia problému a re-armu acku (requirement S3): idempotency
	// endpoint-identifikátor ako PK (key, subject, endpoint). Acknowledge má v
	// zmluve Idempotency-Key (openapi.go:775); DELETE ack kľúč nemá (openapi.go:808)
	// — identifikátor rozlíši claim, middleware ostáva inertný keď klient kľúč
	// neposiela (rovnaký dôvod ako mute-rule DELETE).
	endpointProblemAcknowledge = "POST /api/v1/problems/{id}/acknowledge"
	endpointAcknowledgeDelete  = "DELETE /api/v1/acknowledgements/{id}"
	// endpointConfigPut — mutujúci config PUT (requirement S5): PUT
	// /api/v1/config/{triage,models,notifications} (jedna cesta, {section} = chi
	// URL parameter). Idempotency endpoint-identifikátor ako PK (key, subject,
	// endpoint); zmluva Idempotency-Key nemá (openapi.go:849), middleware ostáva
	// inertný keď klient kľúč neposiela (rovnaký dôvod ako ack DELETE).
	// endpointClusterSplit — mutujúce rozdelenie klastra (requirement S1)
	// POST /api/v1/clusters/{id}/split. Idempotency endpoint-identifikátor ako
	// PK (key, subject, endpoint); zmluva Idempotency-Key nemá (openapi deklaruje,
	// S2) — identifikátor rozlíši claim, middleware ostáva inertný keď klient
	// kľúč neposiela (rovnaký dôvod ako config PUT).
	endpointClusterSplit = "POST /api/v1/clusters/{id}/split"
	endpointConfigPut    = "PUT /api/v1/config/{section}"
	// endpointReviewQueue* — akčné POSTy fronty revízie (review finding S4
	// S-R2/S-R3): confirm/downgrade/reinvestigate/close. Idempotency
	// endpoint-identifikátor ako PK (key, subject, endpoint) — klient si môže
	// ponechať ten istý kľúč pre dve akcie, identifikátor claim rozlíši
	// (rovnaký dôvod ako investigate/cancel). Zároveň sú to
	// audit_log endpointy (protectMutating → auditEntry), takže stopa AK-5
	// menuje presnú akciu, nie spoločnú cestu.
	endpointReviewQueueConfirm       = "POST /api/v1/review-queue/{id}/confirm"
	endpointReviewQueueDowngrade     = "POST /api/v1/review-queue/{id}/downgrade"
	endpointReviewQueueReinvestigate = "POST /api/v1/review-queue/{id}/reinvestigate"
	endpointReviewQueueClose         = "POST /api/v1/review-queue/{id}/close"
	// endpointQualityArbitrationRun — mutujúci trigger slepej arbitráže
	// (review finding S4, AK-2): idempotency endpoint-identifikátor ako PK
	// (key, subject, endpoint) — klient môže poslať ten istý kľúč na akciu
	// review fronty, identifikátor claim rozlíši (rovnaký dôvod ako
	// investigate/cancel). Zároveň je to audit_log endpoint
	// (protectMutating → auditEntry), takže stopa AK-4 menuje presnú akciu.
	endpointQualityArbitrationRun = "POST /api/v1/quality/arbitration/run"
	// endpointAdminRuntimePut / endpointAdminReprocess / endpointAdminMaintenance —
	// mutujúce admin route (requirement S6): idempotency endpoint-identifikátor
	// ako PK (key, subject, endpoint). Reprocess aj maintenance majú v zmluve
	// Idempotency-Key (openapi.go:1095/1135); runtime PUT kľúč v zmluve NEmá
	// (openapi.go:1064) — identifikátor rozlíši claim, middleware ostáva inertný
	// keď klient kľúč neposiela (rovnaký dôvod ako config PUT).
	endpointAdminRuntimePut  = "PUT /api/v1/admin/runtime"
	endpointAdminReprocess   = "POST /api/v1/admin/reprocess"
	endpointAdminMaintenance = "POST /api/v1/admin/maintenance"
)

// ClaimStatus — výsledok pokusu o claim. Tri stavy sú celé E-15: získaný,
// rozpracovaný, dokončený.
type ClaimStatus uint8

const (
	// ClaimClaimed — claim sme získali MY (nový kľúč alebo expirovaný).
	ClaimClaimed ClaimStatus = iota + 1
	// ClaimPending — niekto (alebo predchádzajúci pokus) ho drží aktívne.
	ClaimPending
	// ClaimCompleted — kľúč je obslúžený, response_hash uložený.
	ClaimCompleted
)

// ClaimResult — odpoveď seamu na claim. ResponseHash je prázdny pre Claimed a
// Pending; naplnený len pre Completed (replay-prístup plánuje requirement).
type ClaimResult struct {
	Status       ClaimStatus
	ResponseHash string
}

// IdempotencyStore — úzky seam dedup okna, deklarovaný konzumentom (api).
// Implementáciu dodáva kompozičný koreň nad store repo funkciou nad E-15.
//
// ctx je prvý parameter rovnako ako vo vrstve store: claim je DB zásah a musí
// rešpektovať zrušenie požiadavky.
type IdempotencyStore interface {
	Claim(ctx context.Context, key, subject, endpoint string, ttl time.Duration) (ClaimResult, error)
	Complete(ctx context.Context, key, subject, responseHash string) error
}

// WithIdempotencyStore — nasadí dedup okno pre mutačné POST route (S8).
// Bez nasadenia sa middleware neaplikuje: endpointy ostávajú registrované
// (Idempotency-Key je voliteľná hlavička — absencia dedup okna nie je dôvod
// endpointy stiahnuť). Rozhodnutie je zdokumentované v decision record.
func WithIdempotencyStore(store IdempotencyStore) ServerOption {
	return func(s *Server) { s.idem = store }
}

// idempotent — obal mutačného handlera claim-before-mutáciou.
//
// Rebríček rozhodnutí je poradie, ktoré musí ostať: (1) bez hlavičky →
// priechod, (2) claim → chyba seamu = 503 (kultúra flowack.go:261 — nedostupná
// perzistencia nie je 500, príčina je na strane služby a klient má skúsiť
// znova), (3) duplikát = 409 pred akoukoľvek mutáciou, (4) claim → handler →
// Complete.
func (s *Server) idempotent(next http.Handler, endpoint string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get(idempotencyKeyHeader))
		if key == "" {
			// hlavička je VOLITEĽNÁ. Bez nej je to bežná
			// mutácia — tváriť dedup tam, kde si klient nevyžiadal, by bolo
			// odmietanie legitímnych požiadaviek.
			next.ServeHTTP(w, r)
			return
		}

		subject := identityFromRequest(r)
		res, err := s.idem.Claim(r.Context(), key, subject, endpoint, idempotencyWindow)
		if err != nil {
			writeProblem(w, http.StatusServiceUnavailable, "idempotency store unavailable", err.Error(), nil)
			return
		}
		switch res.Status {
		case ClaimPending:
			writeProblem(w, http.StatusConflict, "idempotency key conflict",
				"another request with this "+idempotencyKeyHeader+" is still being processed",
				[]fieldError{{Field: idempotencyKeyHeader, Hint: "request with this " + idempotencyKeyHeader + " is already in progress"}})
			return
		case ClaimCompleted:
			// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-2: servirvaný 409 hint zbavený internej referencie decision record; obsah hlášky nezmenený).
			writeProblem(w, http.StatusConflict, "idempotency key conflict",
				"this "+idempotencyKeyHeader+" was already processed within the 24 h dedup window",
				[]fieldError{{Field: idempotencyKeyHeader, Hint: "claim completed — replay of the original response body requires storing bodies in E-15 (extension beyond response_hash); no task owns this yet"}})
			return
		}

		rec := &statusHashingWriter{ResponseWriter: w, status: http.StatusOK, hash: sha256.New()}
		next.ServeHTTP(rec, r)

		// Complete po odpovedi: hlavičky aj telo sú na drôte, teda status už
		// zmeniť nevieme. Chybu seamu zámerne neskrývame ani ju netvárime inak
		// — nedá sa reportovať, klient už dostal výsledok mutácie. Dôsledok je
		// pravdivý: claim ostane PENDING do expirácie, teda opakovaný pokus
		// dostane 409 „in progress" a NIE druhú mutáciu. Pre odpojeného
		// klienta, ktorého mutácia aj tak prebehla, je to správnejšie ako
		// uvoľniť kľúč a dovoliť druhý zásah (api nemá logger — kultúra
		// flowack.go: chyby sa mapujú na HTTP, nie logujú; tu HTTP nie je).
		if rec.status < http.StatusInternalServerError {
			_ = s.idem.Complete(r.Context(), key, subject, hex.EncodeToString(rec.hash.Sum(nil)))
		}
	})
}

// statusHashingWriter — ResponseWriter, ktorý počítá SHA-256 z vyslaného tela
// a pamätá si status. Telo sa NEBUFFERUJE: mutácie vracajú malé DTO, ale
// buffer by bol tichý diff pamäti pre budúce väčšie odpovede; hash sa počíta
// prúdom a nič sa ním nestráca.
//
// Flusher/Hijer sa neposúvajú: JSON handler ich nepoužíva a sľubovať ich by
// znamenalo klamnú kompatibilitu (ak ich bude potreba, pridá sa explicitne).
type statusHashingWriter struct {
	http.ResponseWriter
	status int
	hash   hash.Hash
}

func (w *statusHashingWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusHashingWriter) Write(b []byte) (int, error) {
	_, _ = w.hash.Write(b)
	return w.ResponseWriter.Write(b)
}

// identityFromRequest — skutočný subject z overenej identity požiadavky
// (requirement OIDC/RBAC middleware, identityKey v auth.go), fallback anonymousSubject
// keď authenticator nemontovaný (nil-auth parita, frozen-spec: nesadiť = open).
// E-15 vyžaduje NOT NULL a PK (key, subject) je bez subjektu bezvýznamné:
// tentýž kľúč od dvoch operátorov MUSÍ byť dve operácie. Mint aj Consume
// stream-lístka idú cez tú istú hodnotu, takže lístok viaže konkrétného diváka
// (F-604: po nasadení authenticatoru je subject reálny claim, nie konštanta).
func identityFromRequest(r *http.Request) string {
	if sub := strings.TrimSpace(IdentityFrom(r.Context()).Subject); sub != "" {
		return sub
	}
	return anonymousSubject
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L2: endpointMuteRuleCreate identita pre idempotency middleware mute-rule POST route)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #45 S3: identityFromRequest → reálny subject z overenej identity (IdentityFrom), fallback anonymousSubject; subjectKey odstránený)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S1: endpointClusterSplit konštanta pre rozdelenie klastra — POST /api/v1/clusters/{id}/split, idempotency endpoint-identifikátor ako PK (key, subject, endpoint))

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
