package telemetry

// Resource-kontrakt (CT-3 / T3, §2.8 "Identita").
//
// §2.8 fixuje presnú identitu resource atribútov nastavenú RAZ pri
// štarte: project="ashlin", service.namespace="gnothective",
// service.name="gnothective-backend", service.version (z ldflags),
// deployment.environment.name ∈ {dev,staging,prod,local-dev} práve jedna,
// service.instance.id = <pod-uid>.<container-name> (K8s) alebo hostname@pid
// (mimo K8s). K8s atribúty: k8s.namespace.name/pod.name/pod.uid/container.name.
// Legacy kľúče service/namespace/environment sú ZAKÁZANÉ.
//
// Kontrakt je viazaný: akákoľvek zmena kľúča ALEBO hodnoty musí zlyhať tento
// test (assert per-pár, exact-match, žiadna substring voľnosť). Dôvod: identita
// je v Tempo SearchTags jediné kritérium dohľadateľnosti (AK requirement) — drift =
// stratený trace.

import (
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
)

// TestResourceContractExactValues — Resource() na testConfig() vracia EXACTNE
// hodnoty §2.8 pre každú povinnú identitu (K8s plná identita).
//
// Contract-binding (T3): každý z 6 povinných párov overený osobitne
// rovnosťou kľúč-prítomný + hodnota-exact. Žiadna substring voľnosť — inak by
// tichý drift identity prešiel a test by nepadal.
func TestResourceContractExactValues(t *testing.T) {
	cfg := testConfig() // plná K8s identita (helpers_test.go)
	res, err := cfg.Resource()
	if err != nil {
		t.Fatalf("Resource(): %v", err)
	}
	got := resourceMap(res)

	// 6 povinných identity atribútov §2.8 — presné páry kľúč=hodnota.
	pairs := map[string]string{
		"project":                     cfg.Project,
		"service.namespace":           cfg.ServiceNamespace,
		"service.name":                cfg.ServiceName,
		"service.version":             cfg.ServiceVersion,
		"deployment.environment.name": cfg.DeployEnv,
		"service.instance.id":         cfg.InstanceID,
	}
	for k, want := range pairs {
		v, ok := got[k]
		if !ok {
			t.Errorf("contract atribút %s CHÝBA v resource (§2.8 identita, issue #94 T3)", k)
			continue
		}
		// exact-match: žiadna substring voľnosť — inak by drift prešiel
		if v != want {
			t.Errorf("contract atribút %s = %q, očakávam EXACT %q (§2.8, issue #94 T3)", k, v, want)
		}
	}
}

// TestResourceContractDefaultConstantsPinnedToDocs — pinuje defaultné konštanty
// identity PRIAMO na literály §2.8, nie na cfg.Project atď. Test
// TestResourceContractExactValues porovnáva cfg proti cfg (rovnaké Config
// polia) — priama editácia DefaultProject/DefaultServiceNamespace/
// DefaultServiceName (config.go:66-68) by ním prešla potichu (drift oboch strán).
// Tento test viaže konštanty na §2.8 literál ⇒ akýkoľvek zásah do defaultov
// (aj konštánt) rozbije kontrakt.
//
// Issue #94 T3: akýkoľvek zásah do identity atribútov (aj konštánt) musí
// zlyhať kontraktový test.
func TestResourceContractDefaultConstantsPinnedToDocs(t *testing.T) {
	// §2.8 literály — fixované reťazce, nie odvodené hodnoty.
	if DefaultProject != "ashlin" {
		t.Errorf("DefaultProject = %q, očakávam EXACT §2.8 literál %q (issue #94 T3)", DefaultProject, "ashlin")
	}
	if DefaultServiceNamespace != "gnothective" {
		t.Errorf("DefaultServiceNamespace = %q, očakávam EXACT §2.8 literál %q (issue #94 T3)", DefaultServiceNamespace, "gnothective")
	}
	if DefaultServiceName != "gnothective-backend" {
		t.Errorf("DefaultServiceName = %q, očakávam EXACT §2.8 literál %q (issue #94 T3)", DefaultServiceName, "gnothective-backend")
	}

	// Honest fallback flow: configFromEnv s PRÁZDNOU env mapou (žiadny projektový
	// kľúč) padne na Default* — overenie skutočného fallbacku, nie fake-env trick.
	// firstNonEmpty(getenv(EnvProject), DefaultProject) s prázdnou mapou = Default*.
	empty := mapGetenv(nil)
	cfg := configFromEnv(empty, "dev-mac", 4242)
	// cfg.* == Default* (skutočný fallback) a Default* == §2.8 literál.
	if cfg.Project != DefaultProject {
		t.Errorf("configFromEnv(prázdna mapa).Project = %q, očakávam fallback DefaultProject = %q (§2.8)", cfg.Project, DefaultProject)
	}
	if cfg.Project != "ashlin" {
		t.Errorf("configFromEnv(prázdna mapa).Project = %q, očakávam §2.8 literál %q", cfg.Project, "ashlin")
	}
	if cfg.ServiceNamespace != DefaultServiceNamespace {
		t.Errorf("configFromEnv(prázdna mapa).ServiceNamespace = %q, očakávam fallback %q (§2.8)", cfg.ServiceNamespace, DefaultServiceNamespace)
	}
	if cfg.ServiceNamespace != "gnothective" {
		t.Errorf("configFromEnv(prázdna mapa).ServiceNamespace = %q, očakávam §2.8 literál %q", cfg.ServiceNamespace, "gnothective")
	}
	if cfg.ServiceName != DefaultServiceName {
		t.Errorf("configFromEnv(prázdna mapa).ServiceName = %q, očakávam fallback %q (§2.8)", cfg.ServiceName, DefaultServiceName)
	}
	if cfg.ServiceName != "gnothective-backend" {
		t.Errorf("configFromEnv(prázdna mapa).ServiceName = %q, očakávam §2.8 literál %q", cfg.ServiceName, "gnothective-backend")
	}
}

// TestResourceContractNonK8sInstanceID — mimo-K8s varianta: service.instance.id
// = hostname@pid (§2.8), odvodené cez injectnuteľný seam osHostname/osGetpid
// (config.go:282-291). K8s workload atribúty sa v resource NEobjavia.
func TestResourceContractNonK8sInstanceID(t *testing.T) {
	// deterministická identita z env + injectnutý hostname/pid seam
	t.Setenv(EnvProject, DefaultProject)
	t.Setenv(EnvServiceNamespace, DefaultServiceNamespace)
	t.Setenv(EnvServiceName, DefaultServiceName)
	t.Setenv(EnvDeployEnv, DeployDev)
	// žiadne K8s downward API → non-K8s cesta
	for _, k := range []string{EnvPodName, EnvPodUID, EnvPodNamespace, EnvContainerName, EnvDeploymentName} {
		t.Setenv(k, "")
	}

	oldHostname, oldGetpid := osHostname, osGetpid
	osHostname = func() string { return "dev-mac" }
	osGetpid = func() int { return 4242 }
	defer func() { osHostname, osGetpid = oldHostname, oldGetpid }()

	cfg := ConfigFromEnv()                // berie hostname+pid z osHostname/osGetpid seamu
	cfg.ServiceVersion = "1.2.3-test+abc" // jediný zdroj je ldflags build-info

	if cfg.K8s.OnCluster() {
		t.Fatalf("off-cluster vstup bez K8s env musí byť K8s.OnCluster()==false")
	}
	res, err := cfg.Resource()
	if err != nil {
		t.Fatalf("Resource() off-cluster: %v", err)
	}
	got := resourceMap(res)

	// service.instance.id = hostname@pid (§2.8)
	if got["service.instance.id"] != "dev-mac@4242" {
		t.Errorf("service.instance.id off-cluster = %q, očakávam hostname@pid = %q (§2.8)",
			got["service.instance.id"], "dev-mac@4242")
	}
	// K8s workload atribúty sa mimo K8s neemitujú (prázdne = žiadny atribút)
	for _, k := range []string{"k8s.namespace.name", "k8s.pod.name", "k8s.pod.uid", "k8s.container.name"} {
		if v, ok := got[k]; ok {
			t.Errorf("off-cluster nesmie niesť K8s atribút %s, got %q (§2.8)", k, v)
		}
	}
}

// TestResourceContractNoLegacyKeysFromEnv — zakázané legacy kľúče
// service/namespace/environment sa NEobjavia v resource ani vtedy, keď ich
// procesové prostredie obsahuje (feed via mapGetenv). Náš vlastný rez atribútov
// (IdentityAttributes + K8sWorkloadAttributes) legacy kľúče nikdy nenesie —
// guard noLegacyKeys ich nad ním potvrdí ako neprítomné.
func TestResourceContractNoLegacyKeysFromEnv(t *testing.T) {
	getenv := mapGetenv(map[string]string{
		// adversariálne: legacy kľúče v env (nesmú preniknúť do resource)
		"service":           "legacy-service",
		"namespace":         "legacy-namespace",
		"environment":       "legacy-environment",
		EnvProject:          DefaultProject,
		EnvServiceNamespace: DefaultServiceNamespace,
		EnvServiceName:      DefaultServiceName,
		EnvDeployEnv:        DeployDev,
	})
	cfg := configFromEnv(getenv, "gnothective", 4242)
	cfg.ServiceVersion = "1.2.3-test+abc"

	res, err := cfg.Resource()
	if err != nil {
		t.Fatalf("Resource(): %v", err)
	}
	got := resourceMap(res)
	for _, bad := range legacyForbiddenKeys {
		if v, ok := got[string(bad)]; ok {
			t.Errorf("zakázaný legacy atribút %s=%q PRENIKOL do resource (mapGetenv feed, §2.8)", bad, v)
		}
	}
}

// TestResourceContractValidateRejectsInvalidDeployEnv — resource error branch:
// neplatná hodnota deployment.environment.name → Resource() vracia chybu
// (Validate zostáva fatálny, §2.8 "presne jedna hodnota").
//
// Poznámka: negatívny Validate výsledok už pinuje S1 (TestInitStillFailsOnInvalidConfig)
// cez Init(); tu je pinutá chyba priamo na Resource() (resource.go:73-74), nie
// na Init ceste — overenie, že Resource() samotná nedegraduje config kontrakt.
func TestResourceContractValidateRejectsInvalidDeployEnv(t *testing.T) {
	cfg := testConfig()
	cfg.DeployEnv = "production" // MIMO množiny {dev,staging,prod,local-dev}

	if _, err := cfg.Resource(); err == nil {
		t.Fatalf("Resource s deployment.environment.name=%q musí vrátiť chybu (Validate fatálny, §2.8 presne jedna hodnota)", cfg.DeployEnv)
	}
}

// TestResourceContractNoLegacyKeysHit — HIT vetva strážcu noLegacyKeys
// (resource.go:91-100): ak by náš vlastný rez atribútov niesol zakázaný legacy
// kľúč (service/namespace/environment, §2.8), noLegacyKeys ho odmietne chybou
// s menom kľúča. Doteraz táto vetva nebola pokrytá žiadnym testom — všetky
// testy legacy kľúče len spomínali (legacyForbiddenKeys), ale nikdy ich do
// funkcie nefeedli (dôkaz: 0% coverage hit vetvy, research E104).
//
// Seam je priamy function call (balík-internal, rovnaký vzor ako newTraceExporter/
// configFromEnv v residual testoch): Config API nevie vyprodukovať zakázaný
// kľúč (IdentityAttributes ani K8sWorkloadAttributes ho neniesu ani pri adversariálnej
// env mape — overené v TestResourceContractNoLegacyKeysFromEnv), preto je call
// noLegacyKeys jediný realistický spôsob overenia strážcu. Žiadny panic.
func TestResourceContractNoLegacyKeysHit(t *testing.T) {
	// §2.8 zakázané legacy kľúče — každý musí samostatne spustiť HIT vetvu.
	for _, bad := range legacyForbiddenKeys {
		t.Run(string(bad), func(t *testing.T) {
			// náš rez: jeden zakázaný kľúč + jeden legálny (kontext, nie jediný pár)
			attrs := []attribute.KeyValue{
				AttrKeyProject.String("ashlin"),
				bad.String("legacy-value"),
			}
			// HIT vetva: nesmie panicnúť, musí vrátiť chybu identifikujúcu kľúč.
			err := noLegacyKeys(attrs)
			if err == nil {
				t.Fatalf("noLegacyKeys so zakázaným kľúčom %q musí vrátiť chybu (§2.8 guard), nie nil", bad)
			}
			// chyba explicitne menuje porušujúci kľúč (§2.8 identifikovateľnosť)
			if !strings.Contains(err.Error(), string(bad)) {
				t.Errorf("noLegacyKeys chyba = %q, musí obsahovať meno kľúča %q (§2.8)", err.Error(), bad)
			}
		})
	}

	// negatívna cesta: čistý rez bez legacy kľúčov -> nil (žiadny falošný poplach)
	if err := noLegacyKeys([]attribute.KeyValue{AttrKeyProject.String("ashlin")}); err != nil {
		t.Errorf("noLegacyKeys na čistom reze musí byť nil, got %v", err)
	}
	// prázdny rez -> nil
	if err := noLegacyKeys(nil); err != nil {
		t.Errorf("noLegacyKeys na prázdnom reze musí byť nil, got %v", err)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
