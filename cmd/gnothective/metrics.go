// Metrický transport (requirement) — kompozičný koreň.
//
// Vrstvenie §4.5: balík internal/telemetry definuje MENÁ a TYPY
// inštrumentov (kontrakt §2.8) a zostáva bez Prometheus knižníc; voľba
// transportu je montážne rozhodnutie, preto je tu — rovnaký režim ako
// deps/capacity adaptéry (mapping a wiring, nie logika).
//
// Registry je VLASTNÁ (prometheus.NewRegistry()), nie DefaultRegisterer:
// /metrics tak neobsahuje go_* / process_* kolekcie výchozej registry,
// export je deterministický a identita série pramení len z nášho resource.
package main

import (
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// metricTransport — dve strany TEJ ISTEJ registry: reader (OTel inštrumenty
// → registry, nasadá do MeterProvider cez telemetry.WithMetricReader) a
// handler (registry → Prometheus textový tvar na /metrics). Musia pochádzať
// z jedného páru: inak by handler naservíroval prázdnu registry, zatiaľ čo
// MeterProvider zbiera inštrumenty do inej.
type metricTransport struct {
	// reader — *otelprom.Exporter je zároveň sdkmetric.Reader (kumulatívny
	// ManualReader), preto ide priamo do existujúceho seamu WithMetricReader.
	reader sdkmetric.Reader
	// handler — obsluha GET /metrics (promhttp nad tou istou registry).
	handler http.Handler
}

// newMetricTransport — postavi Prometheus exporter, registry a /metrics handler.
//
// Rozhodnutia sú viazané research_facts/2026-09-06-003.md (overené nad
// modul-cache, žiadna odvodená API):
//
//   - WithTranslationStrategy(UnderscoreEscapingWithSuffixes) je PINNUTÉ
//     vedome: výchozia hodnota tejto voľby závisí od NameValidationScheme
//     prostredia (utf8 → NoUTF8EscapingWithSuffixes), čo by zmenilo mená
//     sérií — teda §2.8 kontrakt — bez akejkoľvek zmeny tohto kódu.
//   - WithResourceAsConstantLabels: výchozie správanie exportéra nedáva
//     resource atribúty na série (identita by bola len v target_info),
//     takže opt-in je povinný, aby každá séria niesla
//     project / service_namespace / service_name / deployment_environment_name
//     (§2.8 Identity labels). Filter berie OTel kľúče (bodkový tvar),
//     podčiarknik robí translator — preto ServiceNamespaceKey, nie reťazec.
//     Allowlist je úmyselne úzky (4 kľúče): K8s workload atribúty a
//     service.instance.id na každej sérii by zdvihli kardinalitu, v
//     target_info sú dostupné tiež.
//   - scope info ponechané (WithoutScopeInfo sa NEVOLÁ): labely
//     otel_scope_name / otel_scope_version rozhodnú, ktorá inštrumentácia
//     sériu vytvorila (náš meter vs. otelhttp), a to stojí za ne.
//   - target_info ponechané (WithoutTargetInfo sa NEVOLÁ): tam žije
//     service.version a K8s workload atribúty, ktoré na série zámerne
//     nedostávame.
//   - WithoutUnits / WithoutCounterSuffixes / WithNamespace sa NESMÚ použiť:
//     zbúrali by presné mená §2.8 (prípony _total / _seconds, prefix
//     gnothective_ je už v samotných menách).
func newMetricTransport() (*metricTransport, error) {
	reg := prometheus.NewRegistry()
	exp, err := otelprom.New(
		otelprom.WithRegisterer(reg),
		otelprom.WithTranslationStrategy(otlptranslator.UnderscoreEscapingWithSuffixes),
		otelprom.WithResourceAsConstantLabels(attribute.NewAllowKeysFilter(
			telemetry.AttrKeyProject,
			semconv.ServiceNamespaceKey,
			semconv.ServiceNameKey,
			semconv.DeploymentEnvironmentNameKey,
		)),
	)
	if err != nil {
		return nil, fmt.Errorf("cmd: prometheus metric reader: %w", err)
	}
	return &metricTransport{
		reader:  exp,
		handler: promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
	}, nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
