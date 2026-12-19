// Health probe + fallback walk (requirement #28, deliverables 3+4; §2.3b 3c
// §2.3b:172). Doplnok k LiteLLMClient (llm_client.go):
//
//   - Probe(ctx, model): raw completion "2+2" (max_tokens=8), healthy iff
//     odpoveď obsahuje "4" (garbage/empty/non-2xx/timeout → unhealthy).
//   - CompleteWithFallback(ctx, models, req, onSwitch): prejde reťaz
//     [primary, fallback, …]; timeout/garbage-output/HTTP chyba → ďalší model;
//     každý prepín volá onSwitch(from, to, reason) (S2b: fallback_used). Celý
//     reťazec vyčerpaný → ErrLLMUnavailable (existujúci sentinel → zachováva
//     llm_unavailable klasifikáciu, requirement DEP-04 recovery).
//   - requirement eskalácia (completeWithEscalation): finish_reason=length AND garbage
//     content → re-try toho istého modelu s +2048 tok (max 2×), potom honest
//     error → ďalší člen; per-model generation config wins over req; tokeny
//     všetkých pokusov sa kumulujú (budget integrita).
//   - requirement AK1 (#79) truncation eskalácia: output ktorý VYZERÁ na odrezaný JSON
//     (parse zlyhá AND (canonical "unexpected end of JSON input" OR nevybalansované
//     zátvorky) AND nie je non-JSON-garbage) → re-try toho istého modelu s +2048
//     tok (max 2×) namiesto ErrProtocolError; po vyčerpaní honest error (walk).
//     Budget eskalácií je SPOLOČNÝ pre všetky triedy (maxEscalations=2 na člena).
//   - empty-stop eskalácia: finish_reason=stop AND content prázdny
//     (reasoning_content zahodený na fallback path) → re-try TOHTO modelu s tým
//     istým max_tokens (nie +2048), ten istý spoločný budget. Garbled non-empty
//     garbage ostáva walk (nie eskalácia). Finálna klasifikácia nezmenená: aj po
//     retry prázdny → garbage → walk → ErrLLMUnavailable (žiadny tichý success).
//
// Garbage pravidlo: content prázdny OR žiadny alfanumerický rune (rozbitý
// deployment: HTTP 200 + bezvýznamový output). Reťazec je pure []string —
// agentloop ho dostane z cmd wiring (žiadny modelconfig import tu; pitfall note
// rešpektovaný, agentloop→modelconfig je jedno-smerný a táto metóda ho ani
// nepotrebuje).
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// probeTimeout — horná hranica health sondy. Kratší ako per-call LLM timeout,
// lebo sonda je triviálna požiadavka; rezerva pre pomalší proxy.
//
// probeMaxTokens (v1.2 = 256) už nie je lokálna konštanta: max_tokens sondy je
// per-model override (modelconfig.ProbeOverrideFor; neznámy model →
// modelconfig.probeMaxTokensDefault = 256, frozen spec v1.2 D7). Single-source
// je modelconfig, aby override matica + v1.2 default boli na jednom mieste (v1.3).
const probeTimeout = 20 * time.Second

// FallbackRecorder — zaznamená fallback prepiny (requirement: fallback_used + dôvod)
// tam, kde agentloop NEmá priamy prístup do investigate event store (pure
// executor, event-seq vlastní Manager). cmd adaptér (investigate_adapters.go)
// napojí rozhranie na investigate logger/event; agentloop len volá RecordFallback
// (žiadny import investigate — one-way seam, pitfall note).
//
// review finding (#218 nález 4/AK-4): záznam nesie aj agent_role (req.Role v mieste
// volania — lead/search/analyze/verify) — perzistentný tvar
// investigation.fallback_used {agent_role,from,to,reason,ts}[]
// potrebuje rolu na rozlíšenie, ktorý agent model prepol.
type FallbackRecorder interface {
	RecordFallback(ctx context.Context, role, from, to, reason string)
}

// escalatingCompleter — voliteľná schopnosť LLM klienta (S2, AK-85-2)
// vykonať JEDEN model s truncation eskaláciou (finish_reason=length+garbage alebo
// odrezaný JSON → re-try +2048 tok, max 2×). Implementuje ju LiteLLMClient
// (CompleteWithEscalation nižšie). chatWithSlot empty-chain vetvu tak dostane
// IDENTICKÚ eskaláciu ako reťazová cesta (completeWithEscalation), bez zmeny
// LLMClient rozhrania (fakeLLM/m3 skriptované stuby implementujú len 2 metódy —
// type-assertion ich necháva bez eskalácie, behavior-preserving pre testy).
type escalatingCompleter interface {
	CompleteWithEscalation(ctx context.Context, model string, req LLMRequest) (LLMResponse, error)
	// EscalatingModel — model identity pre config-wins (req.Model → klient default),
	// aby chatWithSlot vrátil ten istý usedModel, aký požiadavku reálne obslúžil.
	EscalatingModel(req LLMRequest) string
}

// Probe — health sonda modelu (§2.3b 3c, frozen spec v1.2 D7 + v1.3
// per-model minimum): raw completion "2+2", max_tokens + reasoning_effort z
// modelconfig.ProbeOverrideFor(model) (per-model override; neznámy model → v1.2
// default 256 bez knobu), serialized na wire. healthy iff HTTP 200 AND
// finish_reason ∈ {stop, length} AND (content OR reasoning_content obsahuje "4"
// OR finish_reason=length A concat(reasoning+content) neprázdny + alfanumerický
// rune = sane-but-truncated). predicate UNCHANGED od v1.2 (garbage pravidlo
// zachované). non-2xx/timeout/transport/malformed/empty/no-choices/garbage →
// chyba (unhealthy → endpoint skipped). model prázdny → c.model. Použitie: cmd
// injikuje do Options.LLMHealthProbe (requirement gate). Žiadny enable_thinking na
// žiadnom modeli (glm CoT leak zakázaný; na ostatných neefektívny per 09-11).
func (c *LiteLLMClient) Probe(ctx context.Context, model string) error {
	if strings.TrimSpace(model) == "" {
		model = c.model
	}
	// Per-model probe minimum (frozen-spec v1.3, živá matica + 3× stabilita
	// 09-11): najmenší spoľahlivý max_tokens + reasoning_effort knob. Neznámy
	// model → v1.2 default (mt=256, bez knobu). predicate zostáva v1.2.
	ov := modelconfig.ProbeOverrideFor(model)
	callCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// 2+2 sonda: jedna user správa, žiadny system prompt; max_tokens + effort z
	// per-model override (v1.3), serialized na wire.
	body, err := marshalCompletionRequest(model, LLMRequest{
		Messages:        []ChatMessage{{Role: roleUser, Content: "2+2"}},
		MaxTokens:       ov.MaxTokens,
		ReasoningEffort: ov.ReasoningEffort,
	})
	if err != nil {
		return fmt.Errorf("%w: build probe body: %v", ErrProtocolError, err)
	}
	raw, err := c.doCompletionRequest(callCtx, body)
	if err != nil {
		return err // non-2xx/timeout/transport → unhealthy (už wrapLLM)
	}
	var out chatCompletionResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("%w: probe malformed body: %v", ErrProtocolError, err)
	}
	if len(out.Choices) == 0 {
		return fmt.Errorf("%w: probe response has no choices", ErrProtocolError)
	}
	ch := out.Choices[0]
	if !probeHealthyV12(ch.Message.Content, ch.Message.ReasoningContent, ch.FinishReason) {
		return fmt.Errorf("%w: probe response unhealthy (finish_reason=%q, content=%q, reasoning=%q)",
			ErrProtocolError, ch.FinishReason, ch.Message.Content, ch.Message.ReasoningContent)
	}
	return nil
}

// probeHealthyV12 — health sonda per frozen spec v1.2 (D7): healthy iff
// finish_reason ∈ {stop, length} A (content OR reasoning_content obsahuje "4"
// OR (finish_reason=length AND concat(reasoning+content) je neprázdny + má
// alfanumerický rune = sane-but-truncated reasoning, deployment funkčný)).
// finish_reason je top-level AND podmienka (v1.2): neznámy finish_reason →
// unhealthy aj keď content má "4". Garbage pravidlo zachované: finish_reason=stop
// + žiadny alfanumerický rune (HTTP 200 + "!!!" garbage) → unhealthy → endpoint
// skipped. Prázdny/žiadny alnum → unhealthy.
func probeHealthyV12(content, reasoning, finishReason string) bool {
	fr := strings.TrimSpace(strings.ToLower(finishReason))
	if fr != "stop" && fr != "length" {
		return false // finish_reason mimo {stop,length} → unhealthy (v1.2 AND)
	}
	concat := reasoning + content
	if strings.Contains(concat, "4") {
		return true
	}
	// finish_reason=length: truncated reasoning bez "4" → stále healthy ak je
	// concat neprázdny + má aspoň jeden alfanumerický rune (sane-but-truncated).
	if fr == "length" {
		for _, r := range concat {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return true
			}
		}
	}
	return false
}

// CompleteWithFallback — prejde models reťaz v poradí [primary, fallback, …].
// Pre každý model Complete (+ requirement eskalácia: finish_reason=length AND garbage
// content → re-try toho istého modelu s +2048 tok, max 2 eskalácie, potom honest
// error → ďalší člen); inak timeout/garbage-output/HTTP/transport chyba → ďalší
// model + onSwitch(from, to, reason) (ak non-nil) + c.log.Warn. Rovnaký model sa
// neskúša dvakrát za sebou (primary==fallback guard — quorum kolíziu deteguje S4
// inde). REŤAZEC JE VYČERPANÝ, KEĎ VŠETKY ČLENY ZLYHALI AKÝMKOĽVEK DÔVODOM
// (timeout/garbage/HTTP/transport/escalation-exhaustion) — nie len keď hard-failnú:
// reťazec samých garbage-outputov sa tiež vyčerpá na ErrLLMUnavailable (každý
// garbage = dôvod na switch, po poslednom člene niet kam prepnúť → exhaustion).
// Posledná chyba je wrapLLM (errors.Is ErrLLMUnavailable), čím ostáva klasifikácia
// llm_unavailable intact (requirement).
//
// Per-model generation config (modelconfig.GenerationConfigFor) vyhráva nad
// req.MaxTokens/ReasoningEffort keď prítomný (config wins; palette matica);
// neznámy model → req passthrough (behavior-preserving). TokensIn/TokensOut všetkých
// pokusov (prvý + eskalácie, aj neúspešné) sa kumulujú do vráteného LLMResponse
// (budget integrita — guard ich už minula, treba ich započítať celé).
//
// W1 (#79): tri honest-error return-site v completeWithEscalation (garbage
// prvý pokus, garbage eskalácia, vyčerpaný eskalation budget) emitujú WARN do
// job logu s METADATA dôvodom walku. Model nie je v scope tých return-site-ov
// (helper dostáva model ako parameter) → walk-level WARN na konci reťaze nesie
// aj neúspešný model: caller ho číta z lastTried (nie fabricované).
//
// Návrat: (resp, usedModel, err). usedModel = model ktorý uspel; pri chybe "".
func (c *LiteLLMClient) CompleteWithFallback(ctx context.Context, models []string, req LLMRequest, onSwitch func(from, to, reason string)) (LLMResponse, string, error) {
	// Failsafe D4: prázdny apiKey → ErrLLMUnavailable bez HTTP callu (ako Complete).
	if c.apiKey == "" {
		return LLMResponse{}, "", wrapLLM(fmt.Errorf("%w: api key not configured", ErrLLMUnavailable))
	}
	if len(models) == 0 {
		// Nil/empty models — normalizácia na JEDNOČLENNÝ reťazec [c.model]
		// (S2, AK-85-2). POZOR na scope: toto je fallback pre
		// NE-eskalovateľných klientov (napr. fakeLLM/m3 stuby v testoch) alebo
		// prehliadnutú časť kódu — eskalovateľní klienti (LiteLLMClient) sem
		// NECHODIA. chatWithSlot empty-chain vetva pri LiteLLMClient type-assertne
		// escalatingCompleter a volá priamo CompleteWithEscalation (loop.go:527),
		// NIE túto metódu. Pred #85 tá vetva volala bare Complete — odrezaný
		// output šel bez re-try do parse/repair → ErrProtocolError (#1972
		// mechanizmus). Ak sem predsa prázdny reťazec dorazí, [c.model] pokračuje
		// tou ISTOU member-loop cestou ako klasický reťaz, takže eskalácia,
		// kumulácia tokenov AJ identita chyby (wrapLLM(lastErr) →
		// ErrLLMUnavailable) sedia s reťazovou cestou. usedModel = c.model
		// (Complete-ova default cesta; chatWithSlot request Model neposiela).
		// Zvyšok metódy je nezmenený (behavior-preserving pre neprázdne reťaze
		// aj pre prázdny-reťazec valid-response prípad).
		models = []string{c.model}
	}
	var (
		lastTried  string // posledný skúšaný model (dedup primary==fallback)
		lastReason string // dôvod jeho zlyhania (pre onSwitch "from→to")
		lastErr    error
		cumIn      int // kumulatívne TokensIn všetkých pokusov (budget integrita)
		cumOut     int // kumulatívne TokensOut všetkých pokusov
		// review finding (AK-1/AK-5, D4): bounded diagnostika posledného
		// zlyhaného člena — ide do chain-walk ("llm_fallback") aj chain-exhaust
		// ("llm_fallback_exhausted") WARN: empty-output class, finish_reason,
		// raw usage tokeny + reasoning (H1/H3 signál).
		lastDiag fallbackDiag
	)
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		if lastTried != "" && model == lastTried {
			continue // primary==fallback: ten istý model už skúšaný (neopakovať)
		}
		// Prepín z predchádzajúceho skúšaného modelu na tento (S2b: from→to).
		if lastTried != "" {
			c.recordFallback(onSwitch, lastTried, model, lastReason, emptyOutputRole(req.Role), lastDiag)
		}
		resp, err := c.completeWithEscalation(ctx, model, req)
		// Tokeny tohto člena (prvý pokus + eskalácie) sa pripočítajú k budget účtu
		// bez ohľadu na výsledok (minuté tokeny sa započítajú celé, aj pri walk).
		cumIn += resp.TokensIn
		cumOut += resp.TokensOut
		if err != nil {
			lastTried, lastReason, lastErr = model, fallbackReason(err), err
			lastDiag = c.chainFailureDiag(ctx, req, model, resp, lastReason)
			continue
		}
		// Úspech: vráť content + kumulatívne tokeny celej doterajšej prechádzky.
		resp.TokensIn, resp.TokensOut = cumIn, cumOut
		return resp, model, nil
	}
	if lastErr != nil {
		// Reťazec vyčerpaný VŠETKÝMI dôvodmi (timeout/garbage/HTTP/transport/
		// eskalácia) → koncový sentinel ErrLLMUnavailable: aj garbage-output
		// posledného člena sa tak klasifikuje ako llm_unavailable (rotten
		// deployment = LLM down → stall + DEP-04 auto-restart, frozen spec AK),
		// nie ako protocol_error.
		//
		// W1 (#79) ZÁBER: bez tohto WARN je vyčerpanie reťaze v job logu nevidno
		// (Info-level LLM klient filtrácia) — len metadata, žiadny content/kľúč.
		c.log.Warn("llm_fallback_exhausted", map[string]any{
			"models_tried": len(models), "last_model": lastTried,
			"last_reason": lastReason, "err": lastErr.Error(),
			// review finding (AK-1/AK-5, D4): class + finish_reason + raw
			// usage tokeny posledného člena; prázdny reasoning = H3 quirk, dlhý
			// reasoning = H1 starvation.
			"class": lastDiag.class, "role": emptyOutputRole(req.Role),
			"finish_reason":     lastDiag.finishReason,
			"completion_tokens": lastDiag.completionTokens,
			"reasoning_tokens":  lastDiag.reasoningTokens,
			"reasoning_prefix":  lastDiag.reasoningPrefix, "reasoning_len": lastDiag.reasoningBytes,
		})
		return LLMResponse{}, "", wrapLLM(lastErr)
	}
	return LLMResponse{}, "", ErrLLMUnavailable
}

// chainFailureDiag — spoločné účtovníctvo ZLYHANÉHO člena reťaze (vytiahnuté
// z CompleteWithFallback, sonar S3776/funlen): transportná trieda
// (timeout/5xx/conn reset) na walk site → metrika class="E-transport" s modelom
// člena, ktorý zlyhal (review finding AK-5, D2). Empty-output triedy
// (E-stop/E-length) sa merajú na klasifikačnom choke pointe
// (escalateWithConfig), nie tu. Vracia bounded diagnostiku pre walk/exhaust
// WARN nižšie; resp je chybová vetva (0 tokenov — účtovanie sa nemení, D4).
func (c *LiteLLMClient) chainFailureDiag(ctx context.Context, req LLMRequest, model string, resp LLMResponse, reason string) fallbackDiag {
	class := ""
	if isTransportReason(reason) {
		class = EmptyOutputClassTransport
		c.recordLLMEmptyOutput(ctx, req, model, class)
	}
	return fallbackDiag{
		class:            class,
		finishReason:     resp.FinishReason,
		completionTokens: resp.CompletionTokens,
		reasoningTokens:  resp.ReasoningTokens,
		reasoningPrefix:  resp.ReasoningPrefix,
		reasoningBytes:   resp.ReasoningBytes,
	}
}

// maxEscalations — maximálny počet eskalácií na člen reťaze (requirement #29, F-307
// max 2×). Po vyčerpaní → honest error → walk na ďalší člen.
const maxEscalations = 2

// escalationTokenStep — prírastok max_tokens na jednu eskaláciu (+2048 tok,
// requirement: finish_reason=length truncate → viac priestoru na odpoveď).
const escalationTokenStep = 2048

// garbageOutputReason — stabilná časť honest-error hlášky a WARN metadata
// pre garbage output (non-JSON obsah bez length). Opakuje sa na štyroch
// miestach (dva honest-error sites + ich WARN last_reason) a navyše v
// klasifikácii walku (escalationReason, lowercased substring); konštanta
// drží jednu pravdu pre obe strany — keď sa text zmení, musí sa zmeniť
// v hláške AJ v matcheri, inak by sa walk prestal klasifikovať (sonar S1192, #89).
const garbageOutputReason = "garbage output"

// completeWithEscalation — jeden člen reťaze: Complete + requirements eskalácia.
// Per-model generation config (modelconfig.GenerationConfigFor) vyhráva nad
// req.MaxTokens/ReasoningEffort keď prítomný (config wins); neznámy model → req
// passthrough (behavior-preserving). Eskalácia (re-try TOHTO modelu s
// MaxTokens+2048, max 2×) beží pre DVE triedy obsahu:
//
//  1. length+garbage (requirement): finish_reason=length AND content bez alfanumerického
//     rune (truncate reasoning bez zmysluplného outputu).
//  2. truncated JSON (requirement AK1): content ktorý vyzerá ako odrezaný JSON — parse
//     zlyhá AND (canonical JSON error text "unexpected end of JSON input" OR
//     nevybalansované zátvorky). Toto je lepšia alternatíva k okamžitému
//     ErrProtocolError: odrezaná odpoveď sa re-try s väčším tokenovým rozpočtom
//     (živý pád: investigation stall protocol_error celý 20-min budget, MR !25
//     job 8452).
//  3. empty-stop (NERETRYABLE od review finding): finish_reason=stop
//     AND content prázdny — model práve zastavil (nie truncate); reasoning_content
//     je na fallback path zahodený (llm_client.go:135-140), takže content vyzerá
//     ako garbage. Deterministický formátový defekt (ten istý seed aj max_tokens =
//     ten istý prázdny výstup) → žiadny re-try, honest error → okamžitý walk.
//     Garbled non-empty garbage (HTTP 200 + "!!!") NIE je táto trieda → okamžitý
//     walk.
//
// Non-JSON-garbage BEZ finish_reason=length (rozbitý deployment, HTTP 200 +
// bezvýznamový output) → honest garbage error → okamžitý fallback-walk (nie je to
// truncate, eskalácia by nepomohla). Sane content (aj keď finish_reason=length,
// a validný JSON s type-errorom) → úspech hneď (type-error rieši repair path
// downstream, NIE eskalácia).
//
// Budget je SPOLOČNÝ pre obe triedy: najviac maxEscalations=2 re-try pokusov na
// člena (per response), vrátane zmiešaných odpovedí (garbage+length → truncated
// JSON). Po vyčerpaní → honest error s dôvodom poslednej triedy (walk na ďalší
// člen, rovnaký režim ako ostatné chyby); downstream správanie po vyčerpaní
// ostáva nezmenené.
//
// Návrat: resp (úspešný pokus s kumulívnymi tokenmi člena, inak LLMResponse{}) +
// err. TokensIn/TokensOut v resp už zahŕňajú prvý pokus + všetky eskalácie tohto
// člena (budget integrita); caller pripočítava ďalej cez CompleteWithFallback.
func (c *LiteLLMClient) completeWithEscalation(ctx context.Context, model string, req LLMRequest) (LLMResponse, error) {
	// Reťazová cesta: config-wins (známy model → matica) sa aplikuje AŽ tu, v
	// spoločnom jadre (escalateWithConfig), ktoré ho aplikuje pred PRVÝM aj pred
	// KAŽDÝM eskalovaným pokusom — nie pred volaním. Preto sa tu request len
	// označí modelom (žiadne predbežné applyGenerationConfig).
	return c.escalateWithConfig(ctx, c.requestForModel(model, req), model)
}

// applyGenerationConfig — per-model generation config wins (S1 AK-85-3)
// známy model → MaxTokens/ReasoningEffort z matice (config wins); Temperature/Seed
// len keď ich request nenastavil (request override je legitímny seam; matica seed
// drží nil). Neznámy model → req passthrough (behavior-preserving). Spoločné pre
// reťazovú cestu (completeWithEscalation) AJ single-model cestu (#85/S2 — bez
// tohto by empty-chain eskalácia neaplikovala maticu a napr. +2048 by vychádzalo
// z default 4096 namiesto glm 16384, čo by NEBOLA parita s reťazou).
func (c *LiteLLMClient) applyGenerationConfig(attempt *LLMRequest, model string) {
	cfg, ok := modelconfig.GenerationConfigFor(model)
	if !ok {
		return
	}
	// Issue #330 (AC4): env knob GNOT_MAX_LLM_TOKENS je pre modely PRÍTOMNÉ v
	// generation-config matici INERTNÝ — riadok nižšie prepíše req.MaxTokens
	// hodnotou z matice (deepseek-v4.1-flash → 4096; glm-5.3 → 16384), takže
	// env strop sa na wire neprejaví. Env hodnota platí len pre modely mimo
	// matice (passthrough vetva vyššie). Root cause #330 NIE JE max_tokens:
	// post-deploy audit nameral nulový wire efekt zmeny env hodnoty.
	attempt.MaxTokens = cfg.MaxTokens
	attempt.ReasoningEffort = cfg.ReasoningEffort
	if attempt.Temperature == nil && cfg.Temperature != nil {
		attempt.Temperature = cfg.Temperature
	}
	if attempt.Seed == nil && cfg.Seed != nil {
		attempt.Seed = cfg.Seed
	}
}

// escalatingModel — model identity pre escalation config-wins. Mirroruje
// Complete: req.Model ak nastavený, inak default klienta (c.model). Potrebné pre
// single-model cestu (chatWithSlot empty-chain req.Model často "" → inak by
// config-wins neaplikoval maticu a parita s reťazou by neplatila).
func (c *LiteLLMClient) escalatingModel(req LLMRequest) string {
	if m := strings.TrimSpace(req.Model); m != "" {
		return m
	}
	return c.model
}

// EscalatingModel — exportovaný model identity seam pre agentloop (S2)
// chatWithSlot potrebuje ten istý model, aký CompleteWithEscalation použije na
// config-wins (req.Model → c.model fallback), aby usedModel v outcome sedel s
// reálnym modelom požiadavky. Tenký wrapper nad escalatingModel.
func (c *LiteLLMClient) EscalatingModel(req LLMRequest) string { return c.escalatingModel(req) }

// CompleteWithEscalation — JEDEN model s truncation eskaláciou (S2
// AK-85-2; escalatingCompleter). Zrkadlí reťazovú cestu (completeWithEscalation):
// aplikuje per-model config wins + spoločnú escalation slučku, takže
// chatWithSlot empty-chain cesta má IDENTICKÚ eskaláciu ako chain cesta.
// Návrat: resp s kumulatívnymi tokenmi (prvý pokus + eskalácie) alebo honest/
// transportná chyba (rovnaké typy ako completeWithEscalation).
func (c *LiteLLMClient) CompleteWithEscalation(ctx context.Context, model string, req LLMRequest) (LLMResponse, error) {
	// Single-model cesta (#85/S2): config-wins sa aplikuje explicitne EŠTE PRED
	// vstupom do spoločného jadra — telo sa tak zámerne líši od reťazovej cesty
	// (S4144: dve verejné vstupné brány, jedna zdieľaná eskalácia). Bez tohto
	// predbežného kroku by first-attempt max_tokens vychádzal z requestu, nie z
	// matice (parita AK-85-2 je overená llm_escalation_parity_test.go).
	attempt := c.requestForModel(model, req)
	c.applyGenerationConfig(&attempt, model)
	return c.escalateWithConfig(ctx, attempt, model)
}

// requestForModel — request jedného člena eskalácie: kópia s nastaveným modelom.
// Obsahovo malý, ale zámerne pomenovaný seam — drží na jednom mieste fakt, že
// request sa pre každú cestu kopíruje (nikdy sa nemutuje volajúci req), pričom
// config-wins je oddelený krok (applyGenerationConfig) s odlišnou precedenciou
// medzi reťazovou a single-model cestou.
func (c *LiteLLMClient) requestForModel(model string, req LLMRequest) LLMRequest {
	attempt := req
	attempt.Model = model
	return attempt
}

// escalateWithConfig — spoločné jadro truncation eskalácie (requirement length+garbage
// requirement truncated JSON), zdieľané reťazovou (completeWithEscalation) AJ
// single-model (#85/S2 CompleteWithEscalation) cestou. attempt už nesie per-model
// config + Model; model je len pre log/HONEST-ERROR identitu. Slučka:
//
//  1. prvý Complete; transportná/HTTP chyba → vráť (walk/caller decision).
//  2. klasifikuj: sane/valid/type-error → úspech (repair downstream); non-JSON
//     garbage bez length → honest garbage error (walk).
//  3. eskalovateľné → re-try TOHTO modelu, max maxEscalations=2; úspech →
//     kumulované tokeny; garbage-bez-length → honest garbage error. Token krok
//     length/truncated +2048 (viac priestoru). empty-stop sa od
//     review finding NEretry-uje — deterministický formátový defekt → hneď
//     honest error → walk na fallback model.
//  4. budget vyčerpaný → honest error s dôvodom poslednej triedy (reason hon. text).
//
// Tokeny všetkých pokusov kumulované (budget integrita). Log/error sites sú
// IDENTICKÉ pre obe cesty (pitfall note llm_fallback_exhausted na oboch
// úrovniach; texty honest erroru nezmenené → žiadny regresný drift walk dôvodov).
func (c *LiteLLMClient) escalateWithConfig(ctx context.Context, attempt LLMRequest, model string) (LLMResponse, error) {
	// Config-wins nad PRVÝM pokusom: známy model → matica (palette) vyhrá nad
	// requestom; neznámy model → request passthrough (behavior-preserving). Tu a
	// nie u volajúceho, aby obe verejné escalation brány (reťazová
	// completeWithEscalation AJ single-model CompleteWithEscalation) dostali
	// maticu na wire bez ohľadu na to, ktorá z nich predbežne aplikovala config.
	// (Pre reťazovú cestu je to druhá aplikácia — idempotentná —, takže
	// MaxTokens/ReasoningEffort sedia s pôvodným správaním presne; testy
	// llm_t307_test.go:208 a llm_escalation_parity_test.go to zamykajú.)
	c.applyGenerationConfig(&attempt, model)
	// requirement (AK-1/AK-3): structured-outputs obálka na JEDNOM
	// choke pointe — attach pre SO model, suppress + metrika pre model bez
	// podpory; knob OFF → obálka sa nikdy neposiela.
	applySOEnvelope(ctx, &attempt, model)

	resp, err := c.Complete(ctx, attempt)
	cumIn, cumOut := resp.TokensIn, resp.TokensOut
	if err != nil {
		return LLMResponse{}, err
	}
	// review finding (D4-fix, choke point #1): E-stop recovery — ak content
	// prázdny + finish_reason=stop a CELÝ tool_call je v reasoning_content,
	// reasoning sa povýši do Content EŠTE PRED klasifikáciou (žiadny
	// empty-output event, žiadny walk). Neparsujúci reasoning nemení nič.
	resp = c.promoteStopEmptyToolCall(model, attempt.Role, resp)
	// review finding (AK-1): posledná odpoveď člena nesie bounded reasoning
	// diagnostiku pre empty-stop/exhaust WARN nižšie (plná hodnota sa sem nikdy
	// nedostane — bound je aplikovaný na parse site, llm_client.go).
	lastResp := resp
	reason, escalate, cerr := c.classifyFirstAttempt(ctx, attempt, resp, model)
	if cerr != nil {
		return LLMResponse{}, cerr
	}
	if !escalate {
		resp.TokensIn, resp.TokensOut = cumIn, cumOut
		return resp, nil
	}
	// Eskalácia: re-try toho istého modelu (max maxEscalations) — LEN pre
	// length/truncated triedy (+escalationTokenStep = viac priestoru).
	//
	// review finding: empty-stop (escStopEmpty) je DETERMINISTICKÝ
	// formátový defekt, nie transient stav — #110 predpokladal transienciu, živý
	// beh ju vyvrátil (deepseek-v4.1-flash vracia content="" + finish_reason=stop
	// opakovane; ten istý seed aj max_tokens → bajt-identická odpoveď, takže
	// re-try len páli cenu — "3× cena" z issue). Preto je empty-stop NERETRYABLE:
	// loop condition ho vylúči pred 1. aj počas eskalácie → honest error nižšie →
	// walk na fallback model už po PRVOM prázdnom výstupe (AK-2).
	esc := attempt
	for step := 0; step < maxEscalations && reason != escStopEmpty; step++ {
		esc.MaxTokens += escalationTokenStep
		eresp, eerr := c.Complete(ctx, esc)
		if eerr != nil {
			return LLMResponse{}, eerr // transport/HTTP/protocol → walk (ako iná chyba)
		}
		lastResp = eresp // #219: exhaust WARN nesie diagnostiku POSLEDNÉHO pokusu
		cumIn += eresp.TokensIn
		cumOut += eresp.TokensOut
		// review finding (D4-fix, choke point #2): tá istá E-stop recovery aj
		// na re-klasifikácii v eskalácii — povýšenie MUSÍ prebehnúť pred
		// escalationReason/recordEmptyOutputClass nižšie (inak by sa prázdny
		// content s tool_callom v reasoningu klasifikoval ako E-stop a walkol).
		eresp = c.promoteStopEmptyToolCall(model, attempt.Role, eresp)
		ereason, eok := escalationReason(eresp)
		// review finding (AK-3/AK-5): aj re-klasifikácia počas eskalácie je
		// empty-output event (prázdny stop alebo prázdny length output) — meria
		// sa raz za pokus s bounded class labelom.
		c.recordEmptyOutputClass(ctx, esc, model, eresp)
		if !eok {
			if isGarbage(eresp.Content) {
				// Garbage ale už nie length → ďalšia eskalácia nemá zmysel → walk
				// (behavior-preserving requirement; WARN metadata v shared helperi).
				return LLMResponse{}, c.garbageEscalationError(model, emptyOutputRole(attempt.Role), eresp)
			}
			// Eskalácia uspela (sane content; vrátane validného JSON s type-errorom
			// → repair path downstream) → úspech s kumulívnymi tokenmi.
			eresp.TokensIn, eresp.TokensOut = cumIn, cumOut
			return eresp, nil
		}
		reason = ereason // posledná trieda rozhoduje o honest error texte
		// Stále eskalovateľné (length+garbage alebo ďalej odrezané) → pokračuj
		// ďalšou eskaláciou (až do max; budget je spoločný pre obe triedy).
	}
	// Max eskalácií vyčerpaných → honest error (walk ďalej) s dôvodom poslednej
	// eskalovanej triedy. W1 (#79) ZÁBER: honest error site → WARN metadata.
	//
	// review finding (AK-1): SEM končí S1 empty-stop short-circuit (loop sa
	// vôbec nespustí / sa preruší) — preto MUSÍ niesť reasoning diagnostiku:
	// prázdny reasoning + prázdny content = H3 provider quirk, DLHÝ reasoning =
	// H1 starvation (model premýšľal celý budget). Pred #219 tu stálo "content
	// nedostupný v tomto scope"; reasoning_content je od F4a surfacovaný bounded
	// (LLMResponse.ReasoningPrefix/ReasoningBytes, bound na parse site).
	// finish_reason v metadátach drží stop/length identity posledného pokusu.
	return c.escalateExhausted(model, reason, lastResp, emptyOutputRole(attempt.Role))
}

// escalateExhausted — honest-error zakončenie eskalácie (review finding F4a)
// WARN s bounded reasoning diagnostikou + diagnostický resp (0 tokenov) pre
// chain-level logy. Vytiahnuté z escalateWithConfig (funlen; behavior-preserving).
// D4 (#219 AK-5): WARN nesie aj empty-output class, finish_reason a raw usage
// tokeny (completion/reasoning) — prázdny výstup je tak v job logu plne
// klasifikovateľný bez DB.
func (c *LiteLLMClient) escalateExhausted(model string, reason escalationClass, lastResp LLMResponse, role string) (LLMResponse, error) {
	class, _ := emptyOutputClass(lastResp)
	c.log.Warn("llm_fallback_exhausted", map[string]any{
		"last_model": model, "last_reason": reason.honestError(),
		"class": class, "role": role,
		"finish_reason":     lastResp.FinishReason,
		"completion_tokens": lastResp.CompletionTokens,
		"reasoning_tokens":  lastResp.ReasoningTokens,
		"reasoning_prefix":  lastResp.ReasoningPrefix, "reasoning_len": lastResp.ReasoningBytes,
	})
	// Návrat nesie LEN diagnostiku (tokeny zostávajú 0 — účtovanie error-vetvy sa
	// nemení), aby chain-level WARN v CompleteWithFallback mal diagnostiku k dispozícii.
	return LLMResponse{
		FinishReason:     lastResp.FinishReason,
		CompletionTokens: lastResp.CompletionTokens,
		ReasoningTokens:  lastResp.ReasoningTokens,
		ReasoningPrefix:  lastResp.ReasoningPrefix,
		ReasoningBytes:   lastResp.ReasoningBytes,
	}, fmt.Errorf("%w: %s", ErrProtocolError, reason.honestError())
}

// promoteStopEmptyToolCall — E-stop recovery (review finding, D4-fix; owner
// note 9237: „možno stačí čítať reasoning ako obsah pri tool-call odpovedi").
// Provider quirk (deepseek-v4.1-flash): content="" + finish_reason=stop, ale
// CELÁ odpoveď (tool_call) je v reasoning_content. Ak reasoning PARSuje ako
// validný tool_call EXISTUJÚCIM parserom (parseModelResponseExt — ten istý,
// ktorý parsuje resp.Content v loop-e), text sa povýši do Content a odpoveď ide
// normálnou non-empty cestou: ŽIADNY empty-output event (metrika E-stop
// neklesne falošne — klesne reálne), ŽIADNY fallback walk, ŽIADNA eskalácia.
// Reasoning, ktorý neparsuje (próza/scratchpad/prázdno), správanie NEMENÍ —
// ostáva E-stop → honest error → walk (AK-2). finish_reason=length sa NIKDY
// nepovyšuje (E-length cesta z C1 ostáva nedotknutá). Volaný na OBoch
// klasifikačných choke pointoch escalateWithConfig (prvý pokus člena +
// re-klasifikácia v eskalácii) PRED empty-output klasifikáciou.
//
// Severity WARN (nie INFO): povýšenie maskuje provider quirk, owner musí vidieť
// frekvenciu; WARN je repo konvencia pre tieto LLM signály (Info-level LLM
// klient filtrácia — viď W1 komentár pri llm_fallback_exhausted). Plná reasoning
// hodnota sa NIKDY neloguje: map nesie výlučne bounded ReasoningPrefix /
// ReasoningBytes (H1/H3 diagnostika zostáva čitateľná).
func (c *LiteLLMClient) promoteStopEmptyToolCall(model, role string, resp LLMResponse) LLMResponse {
	// AK-7 A/B (review finding S4): baseline rameno harnessu vypína promotion
	// cez WithEStopPromotionDisabled — bez tohto guardu by obe ramená merali
	// ten istý (post-fix) build. Produkčný default = promotion aktívna.
	if c.estopPromotionDisabled {
		return resp
	}
	if resp.FinishReason != "stop" || strings.TrimSpace(resp.Content) != "" || strings.TrimSpace(resp.Reasoning) == "" {
		return resp
	}
	parsed, _, _, err := parseModelResponseExt(resp.Reasoning)
	if err != nil || parsed == nil {
		return resp
	}
	if parsed.Action != ActionToolCall {
		return resp // próza/scratchpad alebo iná akcia → žiadna zmena
	}
	resp.Content = resp.Reasoning
	c.log.Warn("llm_empty_output_promoted", map[string]any{
		"model": model, "role": emptyOutputRole(role),
		"class": EmptyOutputClassStop, "promoted": true,
		"finish_reason":     resp.FinishReason,
		"completion_tokens": resp.CompletionTokens,
		"reasoning_tokens":  resp.ReasoningTokens,
		"reasoning_len":     resp.ReasoningBytes,
		"reasoning_prefix":  resp.ReasoningPrefix,
	})
	return resp
}

// classifyFirstAttempt — klasifikácia PRVÉHO pokusu člena (vytiahnuté z
// escalateWithConfig, funlen): eskalovateľná trieda → (class, true, nil); sane
// content → (0, false, nil) = úspech (tokeny dopočíta caller); non-JSON garbage
// bez length → honest garbage error. Empty-output klasifikácia (E-stop/E-length)
// tu zároveň emituje metriku (review finding, AK-3/AK-5) — jediný choke point
// žiadna duplicita.
func (c *LiteLLMClient) classifyFirstAttempt(ctx context.Context, attempt LLMRequest, resp LLMResponse, model string) (escalationClass, bool, error) {
	reason, ok := escalationReason(resp)
	// review finding (AK-3/AK-5): prázdny výstup (E-stop aj prázdny E-length)
	// → +1 do gnothective_llm_empty_output_total{model,role,class} (nil seam =
	// no-op). E-stop je NEretryable → +1 = práve jeden event; E-length ide
	// existujúcou eskaláciou (flow nezmenený).
	c.recordEmptyOutputClass(ctx, attempt, model, resp)
	if ok {
		return reason, true, nil
	}
	if isGarbage(resp.Content) {
		// Non-JSON-garbage bez length → honest garbage error (behavior-preserving
		// requirement: garbage content bez length = walk, nie úspech).
		return 0, false, c.garbageEscalationError(model, emptyOutputRole(attempt.Role), resp)
	}
	// Sane content (vrátane validného JSON s type-errorom → repair downstream)
	// → úspech (finish_reason ľubovoľný, vrátane length so zmysluplným outputom).
	return 0, false, nil
}

// garbageEscalationError — honest garbage error + WARN metadata na JEDNOM mieste
// (prvý pokus aj re-klasifikácia v eskalation slučke; vytiahnuté z
// escalateWithConfig, funlen, behavior-preserving). W1 (#79) ZÁBER: raw_prefix =
// vzorka 400 znakov (rovnaká ako protocol_parse_failed); content je v scope,
// API kľúč nikdy. Garbage bez length = walk (ďalšia eskalácia nemá zmysel).
// D4 (#219 AK-5): WARN nesie aj role + raw usage tokeny (finish_reason už bol).
func (c *LiteLLMClient) garbageEscalationError(model, role string, resp LLMResponse) error {
	c.log.Warn("llm_fallback_exhausted", map[string]any{
		"last_model": model, "last_reason": garbageOutputReason,
		"role": role, "finish_reason": resp.FinishReason,
		"completion_tokens": resp.CompletionTokens, "reasoning_tokens": resp.ReasoningTokens,
		"raw_prefix": truncateChars(resp.Content, 400),
	})
	return fmt.Errorf("%w: "+garbageOutputReason+" (finish_reason=%q)", ErrProtocolError, resp.FinishReason)
}

// applySOEnvelope — requirement (AK-1/AK-3) rozhodnutie o structured-
// outputs obálke na JEDNOM choke pointe: escalateWithConfig ho zdieľajú obe
// verejné escalation brány (reťazová completeWithEscalation aj single-model
// CompleteWithEscalation). Semantika:
//
//   - knob GNOT_SO_ENVELOPE OFF → ResponseFormat = nil (obálka sa NIKDY
//     neposiela; potlačenie sa NEpočíta — globálne vypnutý knob je
//     rozhodnutie operátora, nie potlačenie modelu).
//   - knob ON + model podporuje structured outputs (modelconfig) → pripoj
//     celú wire hodnotu (soEnvelopeWirePayload; schema bajt-exaktná).
//   - knob ON + model bez SO podpory → ResponseFormat = nil + metrický
//     záznam potlačenia (recorder cestuje s requestom; nil → no-op).
//
// Volaný raz per člena pred prvým Complete; eskalované re-try (esc := attempt)
// dedia verdikt toho istého modelu, takže potlačenie sa nepočíta viacnásobne.
// Health sonda (Probe) sem nechodí — vlastné telo → SO-free by construction.
func applySOEnvelope(ctx context.Context, attempt *LLMRequest, model string) {
	if !SOEnvelopeEnabled() {
		attempt.ResponseFormat = nil
		return
	}
	if modelconfig.SupportsStructuredOutputs(model) {
		attempt.ResponseFormat = soEnvelopeWirePayload
		return
	}
	attempt.ResponseFormat = nil
	if attempt.soEnvRec != nil {
		attempt.soEnvRec.RecordSOEnvelopeDisabled(ctx)
	}
}

// escalationClass — trieda dôvodu eskalácie (requirement length+garbage vs requirement
// truncated JSON). Vlastní honest-error text po vyčerpaní budgetu.
type escalationClass uint8

const (
	// escLengthGarbage — finish_reason=length + garbage content (requirement).
	escLengthGarbage escalationClass = iota
	// escTruncatedJSON — output vyzerá ako odrezaný JSON (requirement AK1).
	escTruncatedJSON
	// escStopEmpty — finish_reason=stop + prázdny content: reasoning
	// model emitol všetko do reasoning_content (na fallback path ho Complete
	// zahadzuje, llm_client.go:135-140) → content vyzerá ako garbage, hoci model
	// práve zastavil (nie truncate). review finding: NERETRYABLE — žiadna
	// re-invokácia toho istého modelu (ten istý seed aj max_tokens = deterministicky
	// ten istý prázdny výstup); honest error → okamžitý walk na fallback model.
	// Garbled non-empty garbage (HTTP 200 + "!!!") ostáva (0,false) → okamžitý walk.
	escStopEmpty
)

// honestError — text honest erroru pre walk (zachováva pôvodný requirement text pre
// length+garbage; truncated JSON má vlastný diagnostický text).
func (k escalationClass) honestError() string {
	switch k {
	case escTruncatedJSON:
		return fmt.Sprintf("truncated JSON output po %d eskaláciách (+%d tok)", maxEscalations, escalationTokenStep)
	case escStopEmpty:
		// review finding: empty-stop sa NEretry-uje → text nesie okamžitý
		// fallback, nie počet eskalácií (staré "po 2 eskaláciách" klamalo).
		return "empty output (finish_reason=stop) — okamžitý fallback bez eskalácie"
	}
	return fmt.Sprintf("reasoning truncated (finish_reason=length) po %d eskaláciách (+%d tok)", maxEscalations, escalationTokenStep)
}

// escalationReason — rozhodne, či odpoveď patrí do eskalácie a prečo. ok=false
// znamená "úspěch" na úrovni tohto classifyeru: sane content, validný JSON
// (vrátane type-erroru → repair downstream), alebo non-JSON-garbage (walk
// downstream). Poradie: garbage+length (requirement, lacná kontrola bez parsovania)
// PRED JSON truncation klasifikáciou (parse JSON-a je drahší).
func escalationReason(resp LLMResponse) (escalationClass, bool) {
	if isGarbage(resp.Content) {
		if resp.FinishReason == "length" {
			return escLengthGarbage, true
		}
		// finish_reason=stop + prázdny content → model práve zastavil
		// (nie truncate): empty output (reasoning_content zahodený na fallback
		// path, llm_client.go:135-140). review finding: klasifikácia ostáva
		// (dôvod walku + metrika), ale trieda je NERETRYABLE — escalateWithConfig
		// ju vylúči z escalation slučky → okamžitý fallback. Garbled non-empty
		// garbage (HTTP 200 + "!!!") ostáva (0,false) → walk (nie je to empty).
		if resp.FinishReason == "stop" && strings.TrimSpace(resp.Content) == "" {
			return escStopEmpty, true
		}
		return 0, false
	}
	if isTruncatedJSON(resp.Content) {
		return escTruncatedJSON, true
	}
	return 0, false
}

// isTruncatedJSON — pure predikát (requirement AK1): output VYZERÁ na odrezaný JSON.
// Rozhoduje sa dvoma nezávislými signálmi (hedge proti driftu error stringu
// medzi Go verziami; frozen spec F1):
//
//  1. canonical error text `unexpected end of JSON input` (encoding/json pri
//     odrezanom vstupe), alebo
//  2. nevybalansované zátvorky (unbalancedJSON — reuse S1 helpera, žiadna
//     duplicita; striktne širší signál ako (1)).
//
// Oba sú GATED na parse success: validný JSON (napr. s type-errorom) → false →
// repair path downstream ostáva nedotknutá. Volaný je LEN na content s aspoň
// jedným alfanumerickým rune — klasifikácia v escalationReason je za isGarbage
// checkom, takže prázdny/punctuation obsah sem nikdy nedorazí.
func isTruncatedJSON(content string) bool {
	trimmed := strings.TrimSpace(content)
	var probe ModelResponse
	err := json.Unmarshal([]byte(trimmed), &probe)
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "unexpected end of JSON input") || unbalancedJSON(trimmed)
}

// recordFallback — spoločná logika prepínu: c.log.Warn + onSwitch callback.
// Posledný skúšaný model sa stáva "from" pre ďalší krok reťaze. ctx NIE je
// parameter (ani log.Warn ani onSwitch ho nepoužívajú — unparam, žiadny unused).
// fallbackDiag (review finding, AK-1/AK-5, D4) nesie bounded diagnostiku
// zlyhaného "from" člena (empty-output class, finish_reason, raw usage tokeny,
// reasoning H1/H3 signál); onSwitch callback ju NEdostáva — mení sa len WARN
// metadata, prepínacia sémantika zostáva nezmenená.
func (c *LiteLLMClient) recordFallback(onSwitch func(from, to, reason string), from, to, reason, role string, diag fallbackDiag) {
	c.log.Warn("llm_fallback", map[string]any{
		"from": from, "to": to, "reason": reason, "role": role,
		"class":             diag.class,
		"finish_reason":     diag.finishReason,
		"completion_tokens": diag.completionTokens,
		"reasoning_tokens":  diag.reasoningTokens,
		"reasoning_prefix":  diag.reasoningPrefix,
		"reasoning_len":     diag.reasoningBytes,
	})
	if onSwitch != nil {
		onSwitch(from, to, reason)
	}
}

// fallbackDiag — bounded diagnostika posledného zlyhaného člena reťaze pre
// chain-level WARN mapy (review finding, D4). Drží empty-output class
// finish_reason, raw usage tokeny a bounded reasoning (H1/H3). Žiadny content
// okrem existujúcich bounded vzoriek, žiadny API kľúč.
type fallbackDiag struct {
	class            string
	finishReason     string
	completionTokens int
	reasoningTokens  int
	reasoningPrefix  string
	reasoningBytes   int
}

// emptyOutputClass — bounded 3-triedna taxonómia prázdneho výstupu
// review finding, D1/AK-5): content prázdny (vrátane whitespace-only) + finish_reason
// stop → E-stop (ANY reasoning_content — owner literál reasoning_content="" je
// v rozpore so všetkými repro 9237/9359/10267); finish_reason length → E-length
// (reasoning_tokens>0 je observovaný signature, nesie sa v logoch D4, ale
// NEgatuje klasifikáciu — provideri bez completion_tokens_details by inak
// vypadli z merania). E-transport sa klasifikuje na walk site z fallbackReason
// (isTransportReason), nie z odpovede.
func emptyOutputClass(resp LLMResponse) (string, bool) {
	if strings.TrimSpace(resp.Content) != "" {
		return "", false
	}
	switch resp.FinishReason {
	case "stop":
		return EmptyOutputClassStop, true
	case "length":
		return EmptyOutputClassLength, true
	}
	return "", false
}

// isTransportReason — transportná trieda dôvodu walku (fallbackReason slovník:
// timeout / http error / transport error) → class E-transport na walk site.
func isTransportReason(reason string) bool {
	switch reason {
	case "timeout", "http error", "transport error":
		return true
	}
	return false
}

// fallbackReason — dôvod prepínu z chyby Complete (timeout/garbage/HTTP/
// transport). Derivovaný z typizovanej chyby + reťazca (status code).
//
// Pozn.: doCompletionRequest balí transport/status chyby cez %v (nie %w), takže
// errors.Is(context.DeadlineExceeded) NEmusí prejsť — fallback na substring
// "deadline"/"timeout" z chybového reťazca http klienta (robustné voči %v).
func fallbackReason(err error) string {
	if err == nil {
		return "unknown"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "deadline") || strings.Contains(msg, "timeout") ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return "timeout"
	case strings.Contains(msg, "status "):
		return "http error"
	case errors.Is(err, ErrProtocolError):
		if strings.Contains(msg, "no choices") || strings.Contains(msg, garbageOutputReason) {
			return garbageOutputReason
		}
		// requirement AK1: vyčerpaná truncation eskalácia → konkrétny dôvod walku
		// (nie generic "protocol error"), aby job log rozoznal odrezaný output.
		// POZOR: msg je lowercased (vyššie) → substring musí byť lowercase.
		if strings.Contains(msg, "truncated json output") {
			return "truncated json"
		}
		// #219: stop+empty honest error (bez re-try od #219) → "empty
		// output" (nie generic "protocol error"), aby job log rozoznal prázdny
		// output od iného garbage.
		if strings.Contains(msg, "empty output") {
			return "empty output"
		}
		return "protocol error"
	default:
		return "transport error"
	}
}

// isGarbage — content prázdny OR žiadny alfanumerický rune (rozbitý deployment:
// HTTP 200 + bezvýznamový output). Prázdny reťazec = garbage.
func isGarbage(content string) bool {
	for _, r := range content {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding: fallback po 1. prázdnom výstupe — escStopEmpty NERETRYABLE v escalateWithConfig, honest-error text bez "po 2 eskaláciách"; ostatné triedy retry nezmenené).
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4a: bounded reasoning diagnostika v logoch — escalateWithConfig exhaust/empty-stop WARN + chain-walk/chain-exhaust WARN nesú reasoning_prefix+reasoning_len; diagnostický resp v error-vetve má 0 tokenov, účtovanie nezmenené).
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4b: empty-stop klasifikácia → recordLLMEmptyOutput na choke pointe escalateWithConfig (prvý pokus + re-klasifikácia v slučke) — gnothective_llm_empty_output_total{model,role}).
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding AK-5/D1/D2/D4: 3-triedna taxonómia prázdnych výstupov — emptyOutputClass E-stop/E-length (+ emptyOutputRole/isTransportReason), E-transport na walk site, class v recordFallback/chain-exhaust WARN; D4 footprint finish_reason+completion_tokens+reasoning_tokens+role v llm_fallback/llm_fallback_exhausted mapách; eskalation flow a AK-2 sémantika NEZMENENÉ).
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D4-fix: E-stop recovery — promoteStopEmptyToolCall povýši validný tool_call z reasoning_content do Content na oboch klasifikačných choke pointoch escalateWithConfig; WARN llm_empty_output_promoted s bounded reasoning poliami; fallback/eskalačná sémantika a length cesta NEZMENENÉ).
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S4: guard c.estopPromotionDisabled na začiatku promoteStopEmptyToolCall — AK-7 A/B baseline rameno meria presne pre-fix E-stop správanie; produkčný default promotion aktívna, žiadna zmena fallback/eskalačnej sémantiky).
// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
