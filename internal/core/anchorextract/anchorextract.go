// Package anchorextract — zdieľaná extrakcia stabilných entít (anchors) z textu.
//
// Pôvodne súkromná logika internal/core/triage/fingerprint.go (v3 dizajn,
// 03-triage-analyza.md §2.1); requirement ju presúva do samostatného core
// balíčka, aby ju bez duplikácie regexov používali obaja konzumenti: triage
// (fingerprint) aj F-403 citation gate (entitná subset kontrola claim ⊆ cited
// evidence).
//
// anchors = extract(text):
//
//	host: FQDN (*.example.com, *.cluster.local, ...)
//	ip:   IP alebo IP:port
//	err:  error signatúra (ENOTFOUND, ECONNREFUSED, 401, x509, ...)
//	svc:  známy service name (litellm, vllm, gitlab-shell, ...)
//	k8s:  pod/deploy/ns mená
//	model: model=<name> token (len keď žiadna iná kotva — D2)
//	proc: kotva procesu producenta z ev.Flow (normalizácia
//	      lowercase + `_`→`-`; pridá sa pri flow != "" a kotvách iba `model`/žiadnych — rev. requirement)
//
// Semantika je bit-identická s pôvodnou triage extrakciou: dedupe podľa
// type:value, UUID → <UUID>, výstup zoradený (type, value).
package anchorextract

import (
	"regexp"
	"sort"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

var (
	hostRe  = regexp.MustCompile(`\b((?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?\.)+(?:com|sk|local|ai|dev|io|net|org|cz|cluster\.local))\b`)
	errRe   = regexp.MustCompile(`\b(ENOTFOUND|ECONNREFUSED|ECONNRESET|ETIMEDOUT|EAI_AGAIN|x509|CERTIFICATE_VERIFY_FAILED|deadline exceeded|context deadline exceeded|unauthorized|forbidden|HTTP ?(?:401|403|404|429|500|502|503)|OOMKilled|CrashLoopBackOff|ImagePullBackOff|ECONNABORTED|EPIPE)\b`)
	svcRe   = regexp.MustCompile(`(?i)\b(litellm|vllm|sglang|gitlab-shell|sidekiq|gitaly|tekton|argocd|harbor|opensearch|postgres|pgvector|cnpg|loki|tempo|prometheus|grafana|redis|minio|nexus|zabbix|orbit|sydafa|gnotheia)\b`)
	k8sRe   = regexp.MustCompile(`\b(?:pod|deploy(?:ment)?|svc|namespace|ns)="([a-z0-9]([-a-z0-9]*[a-z0-9])?(?:/[-a-z0-9._]+)?)"`)
	modelRe = regexp.MustCompile(`(?i)(?:^|\s)model=(\S+)`)
)

// UUIDRe — UUID/traceId/spanId vzory; navyše exportované pre triage templateize
// (anchorless fallback stripuje UUID na <N>).
var UUIDRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9a-f]{16,}`)

// IPRe — IPv4 adresa s voliteľným :port; exportované pre triage templateize
// (anchorless fallback stripuje IP na <IP>).
var IPRe = regexp.MustCompile(`\b(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})(?::(\d{2,5}))?\b`)

// TSRe — ISO-8601 timestamp; exportované pre triage templateize
// (anchorless fallback stripuje timestamp na <TS>).
var TSRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z?`)

// Anchors — extrahuje stabilné entity z jedného textu (zdieľaná per-event aj
// per-finding cesta vo fingerprintovaní; citation gate ju používa na entitnú
// subset kontrolu). UUID/traceId/spanId a timestamps sa STRIPUJÚ (v1
// fingerprint fail: každý záznam unikátny).
func Anchors(text string) []domain.Anchor {
	seen := map[string]bool{}
	var out []domain.Anchor
	add := func(t, v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[t+"|"+v] {
			return
		}
		seen[t+"|"+v] = true
		out = append(out, domain.Anchor{Type: t, Value: v})
	}
	text = UUIDRe.ReplaceAllString(text, "<UUID>")
	for _, m := range hostRe.FindAllStringSubmatch(text, -1) {
		add("host", strings.ToLower(m[1]))
	}
	for _, m := range IPRe.FindAllStringSubmatch(text, -1) {
		if m[2] != "" {
			add("ip", m[1]+":"+m[2])
		} else {
			add("ip", m[1])
		}
	}
	for _, m := range errRe.FindAllStringSubmatch(text, -1) {
		add("err", strings.ToUpper(m[1]))
	}
	for _, m := range svcRe.FindAllStringSubmatch(text, -1) {
		add("svc", strings.ToLower(m[1]))
	}
	for _, m := range k8sRe.FindAllStringSubmatch(text, -1) {
		add("k8s", m[1])
	}
	extractModelAnchor(out, text, add)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Value < out[j].Value
	})
	return out
}

// Values — hodnoty kotiev ako []string (requirement): dedupnuté, v
// kanonickom poradí Anchors (type, value). Slúži key-line geometrii
// (textutil.KeyLineView/KeyLineAgentText) — match je substring riadku
// (case-insensitive), takže typ kotvy tam nie je potrebný. JEDINÝ zdroj
// konverzie pre agentloop (doRefetch) aj cmd evidenceStoreView — parita
// anchorov je tak štrukturálna (dizajn (3) "gate báza ⊇ agent view").
func Values(text string) []string {
	anchors := Anchors(text)
	out := make([]string, 0, len(anchors))
	seen := make(map[string]bool, len(anchors))
	for _, a := range anchors {
		if seen[a.Value] {
			continue
		}
		seen[a.Value] = true
		out = append(out, a.Value)
	}
	return out
}

// extractModelAnchor — D2 model kotva (vyčlenené z Anchors kvôli
// Sonar S3776): model kotva sa pridá LEN keď žiadna iná kotva
// (host/ip/err/svc/k8s) nevznikla — práve anchorless ("ghost") findings
// dostanú prvú stabilnú entitu (dedup + visibility), kým už zakotvené
// findings si držia presne ten istý kľúč (zero re-keying, žiadny cluster
// churn). Potlačenie, nie post-filter.
func extractModelAnchor(out []domain.Anchor, text string, add func(t, v string)) {
	if len(out) != 0 {
		return
	}
	for _, m := range modelRe.FindAllStringSubmatch(text, -1) {
		add("model", strings.ToLower(m[1]))
	}
}

// ProcAnchorType — typ `proc` kotvy (F-105): identita biznisového
// procesu producenta. Konštanta (Sonar S1192) — jediné miesto pravdy pre typ.
const ProcAnchorType = "proc"

// ProcAnchor — deterministická `proc:` kotva z flow producenta (F-105,
// rozhodnutie majiteľa 10-11): ghost/anchorless inštancie nemajú
// fyzickú entitu — identitou je biznisový proces, ktorý nález vyprodukoval
// (flow = kódovo viazaná exkluzívna identita producenta). Normalizácia:
// lowercase + `_`→`-` (napr. `checkout_pp_injection` →
// `proc:checkout-pp-injection`). Prázdny (alebo whitespace-only) flow →
// ok=false — žiadna `proc:` kotva (silent skip; zdroje bez flow identity
// ostávajú na digest fallbacku).
func ProcAnchor(flow string) (domain.Anchor, bool) {
	v := strings.ToLower(strings.TrimSpace(flow))
	v = strings.ReplaceAll(v, "_", "-")
	if v == "" {
		return domain.Anchor{}, false
	}
	return domain.Anchor{Type: ProcAnchorType, Value: v}, true
}

// WithProcAnchor — D2 precedens (#164 model → #165 proc) revidovaný requirement
// (Gap A): `proc` kotva (ortogonálna producentská identita) sa pridá vždy, keď
// flow != "" a existujúce kotvy obsahujú IBA `model` (model = identita
// obsluhovaného modelu, nie fyzická entita) — inštancia dostane obe kotvy.
// Fyzické entity (host/ip/k8s) a err/svc kotvy D2 držia: proc sa pri nich
// nepridáva (zero re-keying, žiadny cluster churn). Prázdny zoznam kotiev je
// vakuovo iba-model — ghost cesta #165 ostáva nezmenená.
func WithProcAnchor(anchors []domain.Anchor, flow string) []domain.Anchor {
	for _, a := range anchors {
		if a.Type != "model" {
			return anchors
		}
	}
	pa, ok := ProcAnchor(flow)
	if !ok {
		return anchors
	}
	return append(anchors, pa)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
