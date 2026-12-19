// Healthz F-803 adaptér (requirement S3, D5/D6) — kompozičný koreň.
//
// api balík deklaruje seam api.HealthStatusProvider (api/health.go); tento
// adaptér ho plní z reálnych zdrojov: deps.Registry.Snapshot (agregát
// závislostí) + store.OutboxRepository (hĺbka fronty doručenia). Vrstvenie
// §4.5: api nesmie importovať core/deps ani store — most je TU.
//
// LIVENESS (nemenné): provider NIKDY nehlási chybu ako zlyhanie — /healthz
// odpovedá 200, kým proces žije. Chyba čítania, na rozdiel od gauge, hĺbku
// NEDRŽÍ: číselné polia agregátu sú vtedy nula (liveness sa nesmie zmeniť na
// chybu) a signál nesie WARN z outbox workera. Poslednú známu hodnotu drží
// gauge gnothective_outbox_depth (outboxDepthProvider), nie táto odpoveď.
package main

import (
	"context"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/deps"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// healthStatusAdapter — deps.Registry + outbox repo → api.HealthStatusProvider.
// Obe závislosti sú nil-safe: chýbajúca registry/repo = prázdne pole, nie pád
// (liveness sonda nesmie spadnúť pre nezmontovaný agregát).
type healthStatusAdapter struct {
	reg    *deps.Registry
	outbox store.OutboxRepository
	// report — review finding S-M2 (AK-2): signál perzistencie reportov
	// (report_persistence). Interný stav, nie pingovaná závislosť: riadok sa
	// pridáva za deps registry. nil = signál sa nemontuje (minimal binárka /
	// testy) → starý tvar agregátu.
	report *reportPersistenceSignal
	// now — kotva času pre oldest_pending_seconds (rovnaká vstupná kotva ako
	// store OldestPendingSeconds; nil = time.Now). Injektovateľné pre testy.
	now func() time.Time
}

// HealthStatus — agregát pre /healthz (F-803 + D5/D6). Deps riadky v poradí
// montáže (Snapshot poradie drží). Hĺbka/oldest sa čítajú best-effort: chyba
// čítania → nuly (liveness sa nesmie zmeniť na 5xx kvôli outboxu; gauge
// medzitým drží poslednú hodnotu, takže operátor vidí signál v metrike).
func (a healthStatusAdapter) HealthStatus() api.HealthStatus {
	out := api.HealthStatus{}
	if a.reg != nil {
		// Jedna časová kotva pre celý snapshot: dôvod eskalácie aj
		// oldest_pending_seconds tak hovoria o tom istom okamihu (D4,
		// review finding).
		now := a.nowOrNow()
		for _, st := range a.reg.Snapshot() {
			out.Deps = append(out.Deps, api.HealthDep{Name: st.Name, State: st.State.String()})
			// Prvý eskalovaný výpadok vyhráva (poradie montáže je
			// deterministické) — odpoveď nesie JEDEN dôvod, nie zoznam;
			// viac trvajúcich výpadkov je pre operátora detail v deps mapе
			// a v logoch, kým banner potrebuje vetu.
			if out.Reason == "" {
				out.Reason = st.DegradationReason(now)
			}
		}
	}
	// review finding S-M2: report_persistence je POSLEDNÝ riadok agregátu
	// (za deps registry) a NIE JE pingovaná závislosť — stav drží signál z
	// reportSinkAdapter.Save. Pridáva sa aj bez outboxu (guard nižšie), lebo
	// tichá strata reportov nesmie zmiznúť spolu s DB poľami.
	if a.report != nil {
		out.Deps = append(out.Deps, api.HealthDep{Name: reportPersistenceDepName, State: a.report.State()})
	}
	if a.outbox == nil {
		return out
	}
	ctx := context.Background()
	if depth, err := a.outbox.OutboxDepth(ctx); err == nil {
		out.OutboxDepth = depth
		out.PendingCount = depth
	}
	if secs, err := a.outbox.OldestPendingSeconds(ctx, a.nowOrNow()); err == nil {
		out.OldestPendingSeconds = secs
	}
	// D6 (review finding): počet dead-letter riadkov — terminal zlyhania
	// ktoré musia byť viditeľné v /healthz aj v admin karte. Best-effort
	// rovnakou disciplínou ako hĺbka: chyba čítania ⇒ 0, liveness ostáva 200
	// (sonda nesmie zlyhať na nedostupnom čítaní, signál nesie WARN workera).
	if dead, err := a.outbox.OutboxDeadLetterCount(ctx); err == nil {
		out.DeadLetterCount = dead
	}
	return out
}

// nowOrNow — zdroj času (nil-safe).
func (a healthStatusAdapter) nowOrNow() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// compile-time dôkaz: adaptér splňuje seam (api nesmie importovať deps, ale
// cmd smie importovať api aj deps — most je overený tu).
var _ api.HealthStatusProvider = healthStatusAdapter{}

// readinessAdapter — deps.Registry → api.ReadinessProvider (kompozičný koreň,
// requirement). Deleguje na deps.Registry.Ready (DEP-06): false LEN pri
// fatal-down (DB), true inak (unknown/degradácia = pripravený, Q-202).
// Nil registry = pripravený: minimálna binárka / testy bez závislostí nemajú
// čo kontrolovať, teda gate neuzatvárajú (nil-seam parity — v api vrstve je to
// iný prípad, tam nevieme-readiness = 503, lebo seam nie je nasadený vôbec).
type readinessAdapter struct {
	reg *deps.Registry
}

func (a readinessAdapter) Ready() bool {
	if a.reg == nil {
		return true
	}
	return a.reg.Ready()
}

// compile-time dôkaz: readiness most splňuje api seam (cmd smie importovať api
// aj deps; api si ich nepripúšťa, §4.5).
var _ api.ReadinessProvider = readinessAdapter{}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #40, D-1: package comment zosúladený s reálnym správaním — chyba čítania → nuly + WARN, poslednú hodnotu drží gauge)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S5 D6/AK-2: healthStatusAdapter číta OutboxDeadLetterCount best-effort — chyba ⇒ 0, liveness ostáva 200; dead-letter počet ide do /healthz agregátu a admin karty)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
