package telemetry

// Resource identita (§2.8 "Identita (resource atribúty nastavené raz
// pri štarte)"). Konštrukcia je jeden krok Initu — identita sa za behu
// nemení (ani rotáciou podu: nová inštancia = nový process = nový resource).

import (
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
)

// AttrKeyProject — ashlin umbrella atribút (§2.8 Identita: project="ashlin").
// Nie je to OTEL semconv kľúč (štandard ho definuje nad rámec upstream
// konvencií), preto vlastný — zámerne bez bodu, aby sa neplietol s hierarkiou.
const AttrKeyProject = attribute.Key("project")

// Legacy zakázané labely (§2.8: "Zakázané legacy labels
// service/namespace/environment"). Kontrola beží pri stavbe resource —
// dedičstvo predchodcu platformy sa nesmie vrátiť.
var legacyForbiddenKeys = []attribute.Key{"service", "namespace", "environment"}

// IdentityAttributes — 6 povinných identity atribútov (§2.8):
//
//	project, service.namespace, service.name, service.version,
//	deployment.environment.name, service.instance.id
//
// vrátené v tomto poradí (test vyžaduje kompletnosť, nie poradie).
func (c Config) IdentityAttributes() []attribute.KeyValue {
	return []attribute.KeyValue{
		AttrKeyProject.String(c.Project),
		semconv.ServiceNamespaceKey.String(c.ServiceNamespace),
		semconv.ServiceNameKey.String(c.ServiceName),
		semconv.ServiceVersionKey.String(c.ServiceVersion),
		semconv.DeploymentEnvironmentNameKey.String(c.DeployEnv),
		semconv.ServiceInstanceIDKey.String(c.InstanceID),
	}
}

// K8sWorkloadAttributes — workload atribúty, ktoré štandard vyžaduje zachovať
// (§2.8): k8s.namespace.name, k8s.pod.name, k8s.pod.uid, k8s.container.name
// + controller meno (Deployment). Kľúče berieme priamo zo semconv balíka,
// nie ako reťazce — mapping je na jednom mieste.
//
// mimo K8s (lokálny dev) sa neemitujú žiadne: prázdne hodnoty by vytvorili
// atribút s prázdnou hodnotou, čo je v Tempu hlučná identita.
func (c Config) K8sWorkloadAttributes() []attribute.KeyValue {
	add := func(dst []attribute.KeyValue, k attribute.Key, v string) []attribute.KeyValue {
		if v != "" {
			dst = append(dst, k.String(v))
		}
		return dst
	}
	out := make([]attribute.KeyValue, 0, 5)
	out = add(out, semconv.K8SNamespaceNameKey, c.K8s.NamespaceName)
	out = add(out, semconv.K8SPodNameKey, c.K8s.PodName)
	out = add(out, semconv.K8SPodUIDKey, c.K8s.PodUID)
	out = add(out, semconv.K8SContainerNameKey, c.K8s.ContainerName)
	out = add(out, semconv.K8SDeploymentNameKey, c.K8s.DeploymentName)
	return out
}

// Resource — kompletná resource pre TracerProvider/MeterProvider: identita +
// K8s workload + telemetry.sdk.* z resource.Default().
//
// Poradie Merge je zámerné: resource.Merge(a, b) necháva víťaziť b,
// preto Default ide ako a — inak by OTEL_SERVICE_NAME env mohol prepísať
// service.name nastavený kontraktom (§2.8 identita raz pri štarte).
func (c Config) Resource() (*resource.Resource, error) {
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("telemetry: neplatná identita: %w", err)
	}
	attrs := append(c.IdentityAttributes(), c.K8sWorkloadAttributes()...) //nolint:gocritic // append do nového rezu
	if err := noLegacyKeys(attrs); err != nil {
		return nil, err
	}
	mine := resource.NewSchemaless(attrs...)
	merged, err := resource.Merge(resource.Default(), mine)
	if err != nil {
		return nil, fmt.Errorf("telemetry: merge resource: %w", err)
	}
	return merged, nil
}

// noLegacyKeys — stráž proti návratu zakázaných labelov (aj cez
// OTEL_RESOURCE_ATTRIBUTES by sa tam dostali až po merge — táto kontrola
// chráni náš vlastný rez, env detektor kryje lower-precedence pripad).
func noLegacyKeys(attrs []attribute.KeyValue) error {
	for _, kv := range attrs {
		for _, bad := range legacyForbiddenKeys {
			if kv.Key == bad {
				return errors.New("telemetry: zakázaný legacy atribút " + string(bad) + " (§2.8)")
			}
		}
	}
	return nil
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
