// Dependency registry adaptér (requirement) — kompozičný koreň.
//
// Vrstvenie §4.5: core/deps nepozná config, store, pgx ani
// telemetriu. Tento súbor drží jediné MONTÁŽNE vedomosti (mapping, nie
// logiku; rovnaký režim ako problemQueue/capacity.go a lokiPullStore):
//  1. tabuľku závislostí (meno, typ, endpoint zo §4.3, perióda z
//     GNOT_DEPS_*, kritickosť z degradáčnej matice §2.10)
//  2. DB pinger = REUSE existujúceho pgxpool.Pool (žiadny druhý pool,
//     žiadne DSN v registry — pravidlo sekretov),
//  3. meter adaptér gnothective_deps_state (§2.8 labely dep/state).
//
// Kritickosť nie je metrický label: kontrakt §2.8 definuje
// gnothective_deps_state{dep,state} bounded a pridať label = zmena
// kontraktu (cardinality + dashboard queries). kritickosť žije v stavovom
// modeli (Registry.Ready rozhoduje readiness len pre fatal) a spotrebuje ju
// budúcí /healthz (F-803) a GUI badge (requirementx) priamo zo Snapshotu.
//
// Konštanty mien (db|loki|llm|keycloak) a kritickostí sú KĽÚČE matice
// §2.10 (570–582): mení ich len zmena dokumentu, nie konfigurácia.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/deps"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// dbPoolPinger — deps.Pinger nad poolom, čo už slúži store workerom.
//
// Dôvod adaptéra (nie priamy pool): deps core nesmie importovať pgx
// (§4.5). Ping je levný a riadi sa deadline kontextom, ktorý
// dodáva deps.Run (ProbeTimeout, §2.10 pravidlo 2). Chyba z pgx nesie
// hostiteľa/user/db, NIKDY heslo — DSN sa do logu nedostáva ani v tejto
// vetve (AGENTS.md §Git/Issues).
type dbPoolPinger struct {
	pool *pgxpool.Pool
}

func (p dbPoolPinger) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

// Dôkaz kompilácie: seam splňuje adaptér AJ pool priamo ((*pgxpool.Pool)
// (nil) dokazuje zhodu metodovej sady bez inštancie — keby niekto montoval
// pool bez adaptéra, test ostáva platný).
var (
	_ deps.Pinger = dbPoolPinger{}
	_ deps.Pinger = (*pgxpool.Pool)(nil)
)

// smtpPinger — deps.Pinger nad SMTP transportom (requirement, M4b delivery
// §2.10 „smtp"). Prečo adaptér a nie HTTPPinger: smtp probe NIE JE
// HTTP GET (deps.Type.needsEndpoint ho z tohto dôvodu vynecháva) ani pgx pool —
// jediný čestný cieľ je transport, ktorý správy naozaj odosiela.
//
// Pinger drží namontovaný transport (kompozičný koreň, newDepsRegistry) a
// Ping = transport.Check(ctx): dial+EHLO+Quit relayu. Výsledok vracia VERNÉ
// (nil = relay odpovedá, chyba = nedostupný) a nič neloguje — logovanie rieši
// pingOnce/runner (rovnaký režim ako HTTPPinger a dbPoolPinger). Stav závislosti
// je po montáži `unknown` (ešte nemeraný), nie „vymyslený ok" ani „predčasný
// down" — prvý reálny ping ho posunie na ok/down podľa odpovede relayu.
//
// Prečo konkrétny *SmtpTransport a nie DeliverySeam: pinger potrebuje Check
// (sonda), nie Deliver (doručenie) — DeliverySeam má len Deliver, preto drží
// konkrétny transport, ktorý obe metódy má (rovnaký objekt ako doručovací
// transport workera v main.go).
type smtpPinger struct {
	transport *notify.SmtpTransport
}

func (p smtpPinger) Ping(ctx context.Context) error { return p.transport.Check(ctx) }

// Dôkaz kompilácie: smtp pinger splňuje seam (typová zhoda sa overuje tu,
// hodnota až v testoch).
var _ deps.Pinger = smtpPinger{}

// depsSpecTable — montážna tabuľka normalizovaných závislostí. Kritickosť
// = stĺpec „Kritickosť" matice §2.10; endpoint = zdroj §4.3 (nie
// samostatná GNOT premenná — jeden zdroj pravdy pre jednu hodnotu).
//
// db: Endpoint zámerne nevyplnený — DSN je sekret; registry nesmie niesť
// pripúšťacie údaje, health check ide cez pool (dbPoolPinger).
func depsSpecTable(cfg config.Config) []deps.Spec {
	return []deps.Spec{
		{
			Name:        "db",
			Type:        deps.TypeDB,
			Endpoint:    "",
			Interval:    cfg.DepsDBInterval,
			Criticality: deps.CriticalityFatal, // jediná hard dependency (F-803)
		},
		{
			Name:        "loki",
			Type:        deps.TypeLoki,
			Endpoint:    cfg.LokiBaseURL,
			Interval:    cfg.DepsLokiInterval,
			Criticality: deps.CriticalityHigh,
		},
		{
			Name:        "llm",
			Type:        deps.TypeLLM,
			Endpoint:    cfg.LiteLLMBaseURL,
			Interval:    cfg.DepsLLMInterval,
			Criticality: deps.CriticalityHigh,
		},
		{
			Name:        "keycloak",
			Type:        deps.TypeKeycloak,
			Endpoint:    cfg.OIDCIssuer, // realm root už v ceste issueru
			Interval:    cfg.DepsKeycloakInterval,
			Criticality: deps.CriticalityHigh, // auth degradácia = HIGH (matica)
		},
		{
			// smtp (requirement, D3; §2.10 „smtp"): NOTIFIKAČNÝ
			// transport outboxu. Endpoint je PRÁZDNY zámerne — probe NIE JE
			// HTTP GET (needsEndpoint výnimka v deps.Type); implementáciu
			// dodáva transport-backed pinger v newDepsRegistry.
			//
			// Kritickosť medium: výpadok SMTP NESMIE zastaviť službu ani
			// ohroziť verdict (pravidlo 3 „SMTP nikdy nie je
			// kritická cesta") — notifikácia sa odloží do fronty a dohorí
			// po zotavení (DEP-01). Readiness preto na smtp NIKDY nepadá
			// (padá len fatal DB, F-803).
			Name:        "smtp",
			Type:        deps.TypeSMTP,
			Endpoint:    "",
			Interval:    cfg.DepsLLMInterval, // 60 s rytmus non-DB sond (§2.10)
			Criticality: deps.CriticalityMedium,
			// D4 (review finding): prah trvania výpadku pre dôvod
			// eskalácie („smtp unreachable >5m (od …)"). Hodnota je
			// operátorská (GNOT_SMTP_DEGRADED_AFTER), preto ide z configu;
			// ostatné závislosti prah nemajú (0 = nesleduje sa).
			DegradedAfter: cfg.SmtpDegradedAfter,
		},
	}
}

// newDepsRegistry — registry z konfigurácie + poolu. HTTP pingery viaže
// deps.HTTPPinger (cestu diktuje Typ, nie volajúci). Chyba je fatálna pri
// štarte v kultúre requirements: monitor, čo pinguje zlú cestu, by klamal
// health (falošné ok je horšie ako žiadne ok).
func newDepsRegistry(cfg config.Config, pool *pgxpool.Pool, logger *slog.Logger) (*deps.Registry, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if pool == nil {
		// Wiring chyba (nie prevádzkový stav): db ping na nil pooli by panicol
		// až po prvom ticku — fail-fast platí tam, kde sa dá chyba ešte ohlásiť.
		return nil, fmt.Errorf("cmd: deps: chýba DB pool (db závislosť ho vyžaduje)")
	}
	specs := filterDisabledDeps(depsSpecTable(cfg), cfg.DepsDisabled, logger)

	units := make([]deps.Unit, 0, len(specs))
	for _, s := range specs {
		var pinger deps.Pinger = dbPoolPinger{pool: pool}
		switch s.Type {
		case deps.TypeDB:
			// pgx pool.Ping — reuse existujúceho poolu.
		case deps.TypeSMTP:
			// Transport-backed sonda (M4b): pinger dostane skutočný SMTP
			// transport zmontovaný z §4.3 configu (ten istý relay ako doručací
			// transport workera v main.go). Konštrukcia je fail-fast — chybná
			// montáž by klamala health, preto sa vracia ako chyba (requirements).
			// D5: tá istá montáž ako doručovací transport v main.go —
			// health sonda musí vidieť TEN istý relay, allowlist aj TLS meno, inak
			// by /readyz klamal o stave doručovania.
			smtpTransport, smtpErr := notify.NewSmtpTransport(notify.SmtpConfig{
				Host:           cfg.SmtpHost,
				Port:           cfg.SmtpPort,
				From:           cfg.SmtpFrom,
				StartTLS:       cfg.SmtpStartTLS,
				AllowedDomains: cfg.SmtpAllowedDomains,
				TLSServerName:  cfg.SmtpTLSServerName,
			})
			if smtpErr != nil {
				return nil, fmt.Errorf("cmd: deps smtp: %w", smtpErr)
			}
			pinger = smtpPinger{transport: smtpTransport}
		default:
			hp, err := deps.HTTPPinger(s.Type, s.Endpoint, nil)
			if err != nil {
				return nil, fmt.Errorf("cmd: deps %s: %w", s.Name, err)
			}
			pinger = hp
		}
		units = append(units, deps.Unit{Spec: s, Pinger: pinger})
	}
	return deps.NewRegistry(units)
}

// filterDisabledDeps — GNOT_DEPS_DISABLED (vypínač zoznamu, F-801
// „konfigurovateľný zoznam"). Mená sa porovnávajú case-insensitive (názvy
// sú bounded lowercase, veľké písmená v zadaní nie sú chyba); nespárované
// mená sa logujú WARN — preklep vo vypínači inak znamená, že závislosť
// ďalej pinguje a operátor si myslí opak.
func filterDisabledDeps(specs []deps.Spec, disabled []string, logger *slog.Logger) []deps.Spec {
	if len(disabled) == 0 {
		return specs
	}
	want := make(map[string]bool, len(disabled))
	for _, d := range disabled {
		want[strings.ToLower(strings.TrimSpace(d))] = true
	}
	kept := make([]deps.Spec, 0, len(specs))
	for _, s := range specs {
		if want[strings.ToLower(s.Name)] {
			logger.Info("deps: závislosť vypnutá (GNOT_DEPS_DISABLED)",
				"dep", s.Name, "criticality", string(s.Criticality))
			delete(want, strings.ToLower(s.Name))
			continue
		}
		kept = append(kept, s)
	}
	for name := range want {
		logger.Warn("deps: GNOT_DEPS_DISABLED obsahuje neznáme meno závislosti — nič nebolo vypnuté",
			"dep", name)
	}
	return kept
}

// registerDepsStateGauge — gnothective_deps_state (kontraktové meno
// telemetry.MetricDepsState, §2.8).
//
// Hodnota = deps.State.Code(): ok=0, degraded=1, down=2, unknown=3
// (mapping zdokumentovaný v deps/deps.go — rastie so závažnosťou,
// unknown nad down, lebo „žiadny dôkaz" je pre dashboard horší než zlý).
// Labely {dep,state} presne podľa kontraktu §2.8 (bounded); kritickosť
// vedome NIE JE label — zdokumentované v hlavičke súboru.
//
// Zlyhanie je fatálne (rovnaká kultúra ako business metriky a
// queue_depth): metrický kontrakt je súčasť identifikovateľnosti
// prevádzky, ticho bez gauge by klamal degradáciu.
func registerDepsStateGauge(meter metric.Meter, reg *deps.Registry) error {
	if _, err := telemetry.RegisterGauge(meter, telemetry.MetricDepsState,
		"State of tracked dependencies: 0=ok, 1=degraded, 2=down, 3=unknown",
		func(context.Context) ([]telemetry.GaugeSample, error) {
			snap := reg.Snapshot()
			samples := make([]telemetry.GaugeSample, 0, len(snap))
			for _, st := range snap {
				samples = append(samples, telemetry.GaugeSample{
					Value: st.State.Code(),
					Attrs: []attribute.KeyValue{
						attribute.String("dep", st.Name),
						attribute.String("state", st.State.String()),
					},
				})
			}
			return samples, nil
		}); err != nil {
		return fmt.Errorf("cmd: gauge %s: %w", telemetry.MetricDepsState, err)
	}
	return nil
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S5: smtpPinger drží reálny SMTP transport — Ping = transport.Check(ctx); newDepsRegistry montuje transport z configu fail-fast; odstránený ErrTransportNotMounted stub)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
