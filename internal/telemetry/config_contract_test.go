package telemetry

// Konfigurácia a štartovácia validácia (§4.3 + §2.8 "validácia pri
// štarte": presne jedna deployment env hodnota, dva log profily bez miešania).

import (
	"strings"
	"testing"
)

func TestConfigFromEnvDefaults(t *testing.T) {
	cfg := configFromEnv(mapGetenv(nil), "host-a", 11)
	if cfg.Project != DefaultProject || cfg.ServiceNamespace != DefaultServiceNamespace || cfg.ServiceName != DefaultServiceName {
		t.Fatalf("defaulty identity (§4.3) nesedia: %+v", cfg)
	}
	if cfg.Profile() != LogProfileStdout {
		t.Errorf("profil pre prázdny GNOT_DEPLOY_ENV = %v, očakávam stdout (zlyhá až Validate)", cfg.Profile())
	}
	if cfg.InstanceID != "host-a@11" {
		t.Errorf("instance.id = %q, očakávam hostname@pid", cfg.InstanceID)
	}
}

func TestConfigFromEnvIdentityFromK8sDownwardAPI(t *testing.T) {
	env := map[string]string{
		EnvPodNamespace:     "observability",
		EnvPodName:          "gnothective-7d9f-abcde",
		EnvPodUID:           "uid-77",
		EnvContainerName:    "backend",
		EnvDeploymentName:   "gnothective",
		EnvDeployEnv:        "staging",
		EnvOTLPEndpoint:     "http://tempo.observability.example.com:4318",
		EnvBaggageAllowlist: "gnothective.investigation_id, flow",
	}
	cfg := configFromEnv(mapGetenv(env), "pod-host", 7)

	if cfg.InstanceID != "uid-77.backend" {
		t.Errorf("service.instance.id = %q, očakávam <pod-uid>.<container-name>", cfg.InstanceID)
	}
	if cfg.K8s.PodUID != "uid-77" || cfg.K8s.ContainerName != "backend" {
		t.Errorf("k8s atribúty: %+v", cfg.K8s)
	}
	if !cfg.TracesExportEnabled() {
		t.Error("OTLP endpoint nastavený, export musí byť povolený")
	}
	if len(cfg.BaggageAllowlist) != 2 || cfg.BaggageAllowlist[1] != "flow" {
		t.Errorf("baggage allowlist = %v", cfg.BaggageAllowlist)
	}
	if cfg.Profile() != LogProfileStdout {
		t.Errorf("staging profil = %v, očakávam stdout", cfg.Profile())
	}
}

func TestValidateAcceptsCanonicalProfiles(t *testing.T) {
	cases := []struct {
		name     string
		env      string
		endpoint string
		profile  LogProfile
	}{
		{"in-cluster dev", DeployDev, "http://tempo.observability.example.com:4318", LogProfileStdout},
		{"prod bez endpointu", DeployProd, "", LogProfileStdout},
		{"local-dev verejné Tempo", DeployLocalDev, "https://tempo.example.com/v1/traces", LogProfileLokiPush},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.DeployEnv = tc.env
			cfg.OTLPEndpoint = tc.endpoint
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate(): %v", err)
			}
			if cfg.Profile() != tc.profile {
				t.Errorf("profil = %v, očakávam %v", cfg.Profile(), tc.profile)
			}
		})
	}
}

// Štartovácia validácia musí odmietnuť: chýbajúce verziu, neznámu env hodnotu,
// a miešanie profilov (local-dev s in-cluster HTTP collectorom).
func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"chýba service.version", func(c *Config) { c.ServiceVersion = "" }, "service.version"},
		{"prázdny deployment env", func(c *Config) { c.DeployEnv = "" }, "GNOT_DEPLOY_ENV"},
		{"veľkosť písmen neznamená rovnakú hodnotu", func(c *Config) { c.DeployEnv = "DEV" }, "GNOT_DEPLOY_ENV"},
		{"neznáma env hodnota", func(c *Config) { c.DeployEnv = "qa" }, "GNOT_DEPLOY_ENV"},
		{"miešanie profilov: local-dev + http collector", func(c *Config) {
			c.DeployEnv = DeployLocalDev
			c.OTLPEndpoint = "http://tempo.observability.example.com:4318"
		}, "HTTPS"},
		{"endpoint bez schémy", func(c *Config) { c.OTLPEndpoint = "tempo:4318" }, "absolútna"},
		{"neplatná URL", func(c *Config) { c.OTLPEndpoint = "http://%zz" }, "neplatn"},
		{"chýba project", func(c *Config) { c.Project = " " }, "project"},
		{"chýba instance id", func(c *Config) { c.InstanceID = "" }, "service.instance.id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate() mala zlyhať na %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("chyba neobsahuje %q: %v", tc.want, err)
			}
		})
	}
}

// Init zlyhá na rovnakej validácii — identitu nie je možné opraviť za behu.
func TestInitFailsOnInvalidIdentity(t *testing.T) {
	cfg := testConfig()
	cfg.ServiceVersion = ""
	if _, err := Init(t.Context(), cfg, WithoutGlobalRegistration()); err == nil {
		t.Fatal("Init na prázdnom service.version musí zlyhať (§2.8 povinné pole)")
	}
}

func TestResolveInstanceID(t *testing.T) {
	cases := []struct {
		name string
		k    K8s
		host string
		pid  int
		want string
	}{
		{"k8s pair", K8s{PodUID: "u1", ContainerName: "backend"}, "h", 1, "u1.backend"},
		{"pod-uid bez containera", K8s{PodUID: "u1"}, "h", 1, "h@1"},
		{"mimo k8s", K8s{}, "h", 2, "h@2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveInstanceID(tc.k, tc.host, tc.pid); got != tc.want {
				t.Errorf("resolveInstanceID() = %q, očakávam %q", got, tc.want)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
