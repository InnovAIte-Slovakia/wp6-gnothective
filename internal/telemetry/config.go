// Package telemetry — vlastná OTEL telemetria služby gnothective
// (§2.8, F-701/F-702, requirement).
//
// Záväzný kontrakt štandardu je externý `ashlin/panoptus ·
// docs/TELEMETRY_STANDARDS.md` (rev. 2026-09-02); jeho gnothective časť je
// normatívne prepísaná v §2.8 — tento balík implementuje §2.8 a
// nič mimo neho (externý repozitár sa neťahá — research_facts U5: nie je
// v this repozitári, implementácia striktne z §2.8).
//
// Čo balík garantuje (kontrakt, nie implikácia):
//   - identita resource nastavená RAZ pri štarte (§2.8 Identita) — 6 povinných
//     atribútov + K8s workload atribúty, legacy labels zakázané
//   - log delivery: štruktúrovaný JSON do stdout (in-cluster) alebo Loki push
//     profil (local-dev) — DVA PROFILY, MIEŠANIE ZAKÁZANÉ, validované pri Init
//   - povinné JSON polia každého logu + traceId/spanId pri aktívnom spane
//   - W3C traceparent+tracestate propagácia inbound aj outbound + prenos
//     trace kontextu do background workerov
//   - parent-based always-on sampling (aj v prod)
//   - low-cardinality span mená + redakcia dotazov (db.query.summary)
//   - metrické mená business metrík s prefixom gnothective_, histogramy
//
// Layering (§4.5): telemetria je infraštruktúrny balík, nesmie
// importovať core ani api. Identitu preto dostáva ako hodnoty (string),
// nie ako domain typy — mapping robí cmd wiring.
package telemetry

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Premenné prostredia (mená, nikdy hodnoty) — §4.3.
const (
	// EnvOTLPEndpoint — kľúč štandardu OTEL, hodnota podľa profilu:
	// in-cluster http://tempo...example.com:4318, local-dev
	// https://tempo.example.com/v1/traces (§4.3, §2.8 Traces).
	EnvOTLPEndpoint = "OTEL_EXPORTER_OTLP_ENDPOINT"

	// EnvProject / EnvServiceNamespace / EnvServiceName — identita (§4.3).
	EnvProject          = "GNOT_TEL_PROJECT"
	EnvServiceNamespace = "GNOT_TEL_SERVICE_NAMESPACE"
	EnvServiceName      = "GNOT_TEL_SERVICE_NAME"

	// EnvDeployEnv — presne jedna hodnota z {dev,staging,prod,local-dev};
	// validácia pri štarte (§2.8 Identita).
	EnvDeployEnv = "GNOT_DEPLOY_ENV"

	// EnvBaggageAllowlist — čiarkou oddelený allowlist baggage kľúčov.
	// Povinnosť §2.8 Traces: "Baggage allowlist len bounded non-sensitive
	// kontext, strip na trust boundary". Defaul = prázdny (deny-all).
	EnvBaggageAllowlist = "GNOT_TEL_BAGGAGE_ALLOWLIST"

	// --- K8s downward API (identita + workload atribúty, §2.8) ---.
	EnvPodName        = "POD_NAME"
	EnvPodUID         = "POD_UID"
	EnvPodNamespace   = "POD_NAMESPACE"
	EnvContainerName  = "POD_CONTAINER_NAME"
	EnvDeploymentName = "POD_DEPLOYMENT_NAME"
)

// Defaulty identity (§4.3 — hodnoty, nie voľné parametre).
const (
	DefaultProject          = "ashlin"
	DefaultServiceNamespace = "gnothective"
	DefaultServiceName      = "gnothective-backend"
)

// DeployEnv — množina povolených hodnôt deployment.environment.name (§2.8).
const (
	DeployDev      = "dev"
	DeployStaging  = "staging"
	DeployProd     = "prod"
	DeployLocalDev = "local-dev"
)

// LogProfile — profil doručenia logov (§2.8 Log delivery). Miešanie je
// zakázané; profil je derivovaný z GNOT_DEPLOY_ENV, nie je voliteľný.
type LogProfile string

const (
	// LogProfileStdout — in-cluster: JSON na stdout, zbiera Fluentd DaemonSet.
	LogProfileStdout LogProfile = "stdout"
	// LogProfileLokiPush — local-dev: Loki push + OTLP HTTPS.
	LogProfileLokiPush LogProfile = "loki-push"
)

// K8s — workload atribúty z downward API (§2.8 "K8s workload atribúty
// zachované"). Prázdne hodnoty sa do resource nedostanú (na to je test).
type K8s struct {
	NamespaceName  string
	PodName        string
	PodUID         string
	ContainerName  string
	DeploymentName string
}

// OnCluster — true, ak prostredie vyzerá ako K8s (aspoň pod name).
func (k K8s) OnCluster() bool {
	return k.PodName != "" || k.PodUID != ""
}

// Config — vstup bootstrapu. Imerzivný (žiadny globálny stav): volajúci
// (cmd/gnothective) ho naplní z env a z build-info, potom Init.
type Config struct {
	Project          string
	ServiceNamespace string
	ServiceName      string
	// ServiceVersion — LEN zdroj: ldflags build-info (§2.8 "ldflags build info
	// — povinné pole štandardu"). Vedomie: env ho nenahradzuje, aby nemohlo
	// dôjsť k driftu medzi verziou binárky a verziou identity.
	ServiceVersion string
	DeployEnv      string
	// InstanceID — prázdne ⇒ odvodené (pod-uid.<container> alebo hostname@pid).
	InstanceID string
	// OTLPEndpoint — prázdne ⇒ export vypnutý, identita v logoch zostáva.
	OTLPEndpoint     string
	BaggageAllowlist []string
	K8s              K8s
}

// ConfigFromEnv — konfig z procesového prostredia (§4.3). Bez validácie;
// povinná kontrola je Init → Config.Validate (štartovacia validácia §2.8).
//
// ServiceVersion SEM nevzniká z env — jediný zdroj je ldflags build-info
// (var internal/core/domain.ServiceVersion, .gitlab-ci.yml:296-304);
// cmd ho priradí až po zavolaní tejto funkcie.
func ConfigFromEnv() Config {
	return configFromEnv(os.Getenv, osHostname(), osGetpid())
}

// configFromEnv — vnútorná verzia s injectnuteľným getenv/hostname/pid
// (deterministické testy identity bez manipulácie OS prostredia).
func configFromEnv(getenv func(string) string, hostname string, pid int) Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{
		Project:          firstNonEmpty(getenv(EnvProject), DefaultProject),
		ServiceNamespace: firstNonEmpty(getenv(EnvServiceNamespace), DefaultServiceNamespace),
		ServiceName:      firstNonEmpty(getenv(EnvServiceName), DefaultServiceName),
		DeployEnv:        strings.TrimSpace(getenv(EnvDeployEnv)),
		OTLPEndpoint:     strings.TrimSpace(getenv(EnvOTLPEndpoint)),
		BaggageAllowlist: splitList(getenv(EnvBaggageAllowlist)),
		K8s: K8s{
			NamespaceName:  getenv(EnvPodNamespace),
			PodName:        getenv(EnvPodName),
			PodUID:         getenv(EnvPodUID),
			ContainerName:  getenv(EnvContainerName),
			DeploymentName: getenv(EnvDeploymentName),
		},
	}
	cfg.InstanceID = resolveInstanceID(cfg.K8s, hostname, pid)
	return cfg
}

// Profile — profil doručenia logu derivovaný z deployment environmentu.
// Voliteľný nie je: §2.8 viaže profil na prostredie (miešanie zakázané).
func (c Config) Profile() LogProfile {
	if c.DeployEnv == DeployLocalDev {
		return LogProfileLokiPush
	}
	return LogProfileStdout
}

// TracesExportEnabled — OTLP exportér sa postaví len pri nastavenej
// endpointe. Bez endpointu beží SDK so zachovanou identitou (JSON logy
// ostávajú), žiadny fallback na iný profil (miešanie zakázané).
func (c Config) TracesExportEnabled() bool { return c.OTLPEndpoint != "" }

// Validate — štartovacia validácia (§2.8). Zlyhanie = fatná chyba pri štarte,
// nie warning: identita a prostredie sa nedajú opraviť za behu.
func (c Config) Validate() error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}

	add(requiredField("project", c.Project, EnvProject))
	add(requiredField("service.namespace", c.ServiceNamespace, EnvServiceNamespace))
	add(requiredField("service.name", c.ServiceName, EnvServiceName))
	// service.version je povinné pole štandardu — bez neho nie je identita
	// dohľadateľná v Tempu (AK requirement SearchTags).
	add(requiredField("service.version", c.ServiceVersion, "ldflags -X domain.ServiceVersion"))

	if !validDeployEnv(c.DeployEnv) {
		add(fmt.Errorf("%s: hodnota %q nie je v množine {dev,staging,prod,local-dev} (§2.8 presne jedna hodnota)",
			EnvDeployEnv, c.DeployEnv))
	} else if c.Profile() == LogProfileLokiPush && c.OTLPEndpoint != "" {
		// Miešanie profilov: local-dev = Loki push + OTLP HTTPS verejné Tempo.
		// in-cluster collector (http://) v local-dev = mix profilov → fatálne.
		u, err := url.Parse(c.OTLPEndpoint)
		switch {
		case err != nil:
			add(fmt.Errorf("%s: neplatná URL %q: %w", EnvOTLPEndpoint, c.OTLPEndpoint, err))
		case u.Scheme != "https":
			add(fmt.Errorf("%s: profil local-dev vyžaduje HTTPS OTLP endpoint (§2.8 miešanie profilov zakázané), got %q",
				EnvOTLPEndpoint, c.OTLPEndpoint))
		}
	}

	if c.OTLPEndpoint != "" {
		// otlptracehttp.WithEndpointURL parse error len loguje — preto musíme
		// overiť URL sami, inak by zlá hodnota potichu vyprázdnila endpoint.
		u, err := url.Parse(c.OTLPEndpoint)
		switch {
		case err != nil:
			add(fmt.Errorf("%s: neplatná URL %q: %w", EnvOTLPEndpoint, c.OTLPEndpoint, err))
		case u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
			add(fmt.Errorf("%s: endpoint %q musí byť absolútna http/https URL s hostom", EnvOTLPEndpoint, c.OTLPEndpoint))
		}
	}

	if strings.TrimSpace(c.InstanceID) == "" {
		add(errors.New("service.instance.id: neodvodená identita inštancie (pod-uid × container ani hostname@pid)"))
	}

	return errors.Join(errs...)
}

// validDeployEnv — presne jedna hodnota z množiny, Case-sensitive (dev ≠ DEV).
func validDeployEnv(v string) bool {
	switch v {
	case DeployDev, DeployStaging, DeployProd, DeployLocalDev:
		return true
	default:
		return false
	}
}

func requiredField(key, value, source string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("chýba povinný atribút %s (zdroj: %s) — §2.8 identita", key, source)
	}
	return nil
}

// resolveInstanceID — service.instance.id = <pod-uid>.<container-name>
// (K8s downward API), mimo K8s hostname@pid (§2.8).
func resolveInstanceID(k K8s, hostname string, pid int) string {
	if k.PodUID != "" && k.ContainerName != "" {
		return k.PodUID + "." + k.ContainerName
	}
	if hostname == "" {
		hostname = "unknown-host"
	}
	if pid <= 0 {
		pid = os.Getpid()
	}
	return fmt.Sprintf("%s@%d", hostname, pid)
}

func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// osHostname / osGetpid — injectnuteľné okraje pre deterministické testy
// identity (configFromEnv berie hostname+pid ako argumenty).
var (
	osHostname = func() string {
		h, err := os.Hostname()
		if err != nil {
			return ""
		}
		return h
	}
	osGetpid = os.Getpid
)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
