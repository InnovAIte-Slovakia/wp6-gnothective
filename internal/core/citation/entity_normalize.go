package citation

// B2 (review finding): gate-scoped dekompozícia anchor hodnôt na komponenty.
//
// Problém: entitný subset kroku 3 (claimAnchorsSubset) aj statement grounding
// porovnávajú kotvy PRESNOU zhodou `type|value`. Tá istá entita sa ale v texte
// vyskytuje v rôznych zápisoch — `192.0.2.8:5432` vs `192.0.2.8`,
// `user@203.0.113.64` vs `203.0.113.64`, k8s `prod/web-7f9` vs `web-7f9` —
// a pravdivý claim potom padá na entity_mismatch / statement_not_grounded
// (reálny prípad f85d17fc).
//
// Riešenie: hodnota kotvy sa rozloží na komponenty a kotva je splnená, ak je
// v báze PRESNÝ kľúč alebo jej IDENTITNÝ komponent (host pri `host:port`, meno
// objektu pri k8s `ns/name`). Báza naopak eviduje aj komponenty svojich hodnôt
// (aditívne kľúče), takže claim môže entitu menovať celou hodnotou alebo
// ktorýmkoľvek komponentom.
//
// MND3 (AK-2): dekompozícia žije v gate balíčku, anchorextract sa NEMENÍ —
// zmena extrakcie by re-keyovala triage fingerprints. Invariant je
// ADITÍVNY: dekompozícia len PRIBÚDA splniteľné kľúče (FAIL→PASS), nikdy
// neodoberá (PASS→FAIL); absenceOverride mantinely (multi-target, vakuové
// scope, RepairHallucinationFloor) ostávajú nedotknuté.

import (
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// anchorTypeHost — typ host kotvy v anchorextract (rovnaký literál ako
// produkcia; statement_grounding.go drží anchorTypeIP/anchorTypeErr).
const anchorTypeHost = "host"

// anchorTypeK8s — typ k8s kotvy v anchorextract (pod/deploy/svc/ns hodnoty).
const anchorTypeK8s = "k8s"

// b2DecomposableType — B2: dekompozícia sa vzťahuje LEN na typy, ktorých
// hodnota nesie štruktúru entity (ip, host, k8s). Ostatné typy (err, svc,
// model, proc) zostávajú presnou zhodou — ich hodnota nie je zložená adresa.
func b2DecomposableType(anchorType string) bool {
	switch anchorType {
	case anchorTypeIP, anchorTypeHost, anchorTypeK8s:
		return true
	default:
		return false
	}
}

// stripUserPrefix — B2: `user@host[:port]` → `host[:port]`. Používateľ nie je
// entita dôkazu (rovnaký host je ten istý host bez ohľadu na to, kto sa prihlásil).
func stripUserPrefix(value string) string {
	if i := strings.LastIndexByte(value, '@'); i >= 0 && i < len(value)-1 {
		return value[i+1:]
	}
	return value
}

// decomposeAnchorValue — B2: rozlož hodnotu kotvy na komponenty.
//
// Tvary (v poradí aplikácie):
//   - `user@host[:port]` → strip `user@`, zvyšok sa rozloží nižšie,
//   - `ns/name` (k8s) → {ns, name},
//   - `host:port` / IPv4 s portom → {host, port} (port musí byť číselný —
//     splitEndpoint drží rovnakú zmluvu ako C pravidlo statement groundingu).
//
// Hodnota bez rozpoznanej štruktúry (holý host, holá IP, jednoduché meno)
// vracia nil — nedeliteľná kotva, žiadne syntetické komponenty.
func decomposeAnchorValue(value string) []string {
	value = stripUserPrefix(value)
	if i := strings.LastIndexByte(value, '/'); i > 0 && i < len(value)-1 {
		return []string{value[:i], value[i+1:]}
	}
	if host, port, ok := splitEndpoint(value); ok {
		return []string{host, port}
	}
	return nil
}

// anchorIdentityComponent — B2: komponent, ktorý nesie ENTITU kotvy (a teda
// stačí na splnenie kotvy, ak ho báza obsahuje):
//   - k8s `ns/name` → `name` (namespace je kontext, nie identita objektu —
//     báza s holým menom podloží claim s namespace),
//   - `host:port` / IPv4 s portom → `host` (port je služba na tom istom hoste),
//   - `user@host[:port]` → `host`.
//
// ok=false pre hodnoty bez štruktúry (presná zhoda platí nezmenená).
func anchorIdentityComponent(value string) (string, bool) {
	value = stripUserPrefix(value)
	if i := strings.LastIndexByte(value, '/'); i > 0 && i < len(value)-1 {
		return value[i+1:], true
	}
	if host, _, hasPort := splitEndpoint(value); hasPort {
		return host, true
	}
	return "", false
}

// addAnchorWithComponents — B2: zaeviduj kotvu do množiny kľúčov `type|value`
// a ADITÍVNE aj komponenty jej hodnoty (tie isté kľúče). Jediné miesto
// registrácie bázových kotiev — claimAnchorsSubset aj baseAnchorSet ho
// zdieľajú, aby báza nemala dva výklady.
func addAnchorWithComponents(set map[string]bool, a domain.Anchor) {
	set[anchorKey(a)] = true
	if !b2DecomposableType(a.Type) {
		return
	}
	for _, component := range decomposeAnchorValue(a.Value) {
		set[anchorKey(domain.Anchor{Type: a.Type, Value: component})] = true
	}
}

// anchorSatisfiedByComponent — B2: kotva claimu je splnená aj vtedy, keď báza
// nesie jej IDENTITNÝ komponent (presná zhoda sa testuje volajúcim PRED týmto
// pravidlom). Additive only: vracia true len k splneniu, nikdy neodoberá.
func anchorSatisfiedByComponent(a domain.Anchor, have map[string]bool) bool {
	if !b2DecomposableType(a.Type) {
		return false
	}
	identity, ok := anchorIdentityComponent(a.Value)
	if !ok {
		return false
	}
	return have[anchorKey(domain.Anchor{Type: a.Type, Value: identity})]
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
