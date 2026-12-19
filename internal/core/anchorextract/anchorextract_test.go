// anchorextract_test.go — package-local unit testy pre zdieľanú anchor extrakciu
// (requirement remediation: nový core balíček nemal vlastné testy; Sonar
// počíta len package-local coverage, funkčné pokrytie cez citation/triage sa
// nezapočítava). Pokrýva všetky 5 typov entít, dedupe, deterministické
// zoradenie, UUID/timestamp stripovanie a exportované regexy (UUIDRe/IPRe/TSRe
// používa triage templateize).
package anchorextract

import (
	"reflect"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// keys — pomocník: typ:hodnota zoznam pre porovnanie poradia aj obsahu.
func keys(as []domain.Anchor) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.Type+":"+a.Value)
	}
	return out
}

func TestAnchorsAllEntityTypes(t *testing.T) {
	text := `host=insight.hq.example.com ip=198.51.100.9:5001 err=ECONNREFUSED ` +
		`svc=litellm pod="orbit/backend-7d4f8b9c6-x2k1p"`
	got := keys(Anchors(text))
	// Pozn.: "orbit" v pod="orbit/..." zároveň matchne svcRe (orbit je známy
	// service name) → legitímne vzniká aj svc:orbit (zdokumentované správanie).
	want := []string{
		"err:ECONNREFUSED",
		"host:insight.hq.example.com",
		"ip:198.51.100.9:5001",
		"k8s:orbit/backend-7d4f8b9c6-x2k1p",
		"svc:litellm",
		"svc:orbit",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want %v", got, want)
	}
}

func TestAnchorsEmptyAndNoMatch(t *testing.T) {
	for _, in := range []string{"", "   ", "just a plain sentence with no entities"} {
		if got := Anchors(in); len(got) != 0 {
			t.Errorf("Anchors(%q) = %v, want empty", in, got)
		}
	}
}

func TestAnchorsDedupe(t *testing.T) {
	// Rovnaká entita viackrát → jeden anchor (dedupe podľa type|value).
	text := "ECONNREFUSED to litellm; again ECONNREFUSED litellm litellm"
	got := keys(Anchors(text))
	want := []string{"err:ECONNREFUSED", "svc:litellm"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want %v (dedupe)", got, want)
	}
}

func TestAnchorsDeterministicOrder(t *testing.T) {
	// Zoradené (type, value) — nezávisle od poradia v texte.
	a := Anchors(`svc=gitlab-shell err=ECONNREFUSED host=b.example.com`)
	b := Anchors(`host=b.example.com err=ECONNREFUSED svc=gitlab-shell`)
	if !reflect.DeepEqual(keys(a), keys(b)) {
		t.Fatalf("order not deterministic: %v vs %v", keys(a), keys(b))
	}
	// a musí byť zoradené vzostupne podľa type, potom value.
	want := []string{"err:ECONNREFUSED", "host:b.example.com", "svc:gitlab-shell"}
	if !reflect.DeepEqual(keys(a), want) {
		t.Fatalf("Anchors() = %v, want sorted %v", keys(a), want)
	}
}

func TestAnchorsStripsUUID(t *testing.T) {
	// UUID (traceId/spanId) sa NESMIE objaviť ako anchor (v1 fingerprint fail).
	text := `ENOTFOUND api.example.com traceId=0123456789abcdef span=01234567-89ab-cdef-0123-456789abcdef`
	got := keys(Anchors(text))
	for _, k := range got {
		if k != "err:ENOTFOUND" && k != "host:api.example.com" {
			t.Errorf("unexpected anchor from UUID text: %s (all=%v)", k, got)
		}
	}
	if len(got) != 2 {
		t.Fatalf("Anchors() = %v, want exactly err+host", got)
	}
}

func TestAnchorsHostVariants(t *testing.T) {
	// TLD whitelist: .com/.sk/.local/.ai/.dev/.io/.net/.org/.cz + cluster.local.
	text := "a.example.com b.example.net c.cluster.local d.example.ai e.x.dev " +
		"f.x.io g.x.net h.x.org i.x.cz not_a_host invalid"
	got := keys(Anchors(text))
	want := []string{
		"host:a.example.com", "host:b.example.net", "host:c.cluster.local",
		"host:d.example.ai", "host:e.x.dev", "host:f.x.io",
		"host:g.x.net", "host:h.x.org", "host:i.x.cz",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want %v", got, want)
	}
}

func TestAnchorsHostLowercased(t *testing.T) {
	// Host časť je case-insensitive (výstup lower), ale TLD alternatívy v hostRe
	// sú lowercase-only → "API.example.com" matchne (TLD malé), "API.Example.COM"
	// NIE (TLD veľké) — zdokumentovaná hranica regexy.
	got := keys(Anchors("API.example.com"))
	want := []string{"host:api.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want lowercased %v", got, want)
	}
	// All-uppercase TLD sa nematchne (TLD alternatívy sú case-sensitive lowercase).
	if got := Anchors("API.Example.COM"); len(got) != 0 {
		t.Errorf("Anchors() s uppercase TLD = %v, want empty (TLD je case-sensitive)", got)
	}
}

func TestAnchorsIPWithAndWithoutPort(t *testing.T) {
	got := keys(Anchors("10.0.0.1 and 198.51.100.38:8443"))
	want := []string{"ip:10.0.0.1", "ip:198.51.100.38:8443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want %v", got, want)
	}
}

func TestAnchorsErrorVariants(t *testing.T) {
	// errRe: DNS/conn/TLS/HTTP status/k8s stavy — normalizované na UPPER.
	text := "ENOTFOUND ECONNREFUSED ECONNRESET ETIMEDOUT EAI_AGAIN x509 " +
		"CERTIFICATE_VERIFY_FAILED deadline exceeded unauthorized forbidden " +
		"HTTP 401 HTTP 403 HTTP 404 HTTP 429 HTTP 500 HTTP 502 HTTP 503 " +
		"OOMKilled CrashLoopBackOff ImagePullBackOff ECONNABORTED EPIPE"
	got := keys(Anchors(text))
	for _, want := range []string{
		"err:ENOTFOUND", "err:ECONNREFUSED", "err:ECONNRESET", "err:ETIMEDOUT",
		"err:EAI_AGAIN", "err:X509", "err:CERTIFICATE_VERIFY_FAILED",
		"err:DEADLINE EXCEEDED", "err:UNAUTHORIZED", "err:FORBIDDEN",
		"err:HTTP 401", "err:HTTP 403", "err:HTTP 404", "err:HTTP 429",
		"err:HTTP 500", "err:HTTP 502", "err:HTTP 503",
		"err:OOMKILLED", "err:CRASHLOOPBACKOFF", "err:IMAGEPULLBACKOFF",
		"err:ECONNABORTED", "err:EPIPE",
	} {
		found := false
		for _, g := range got {
			if g == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing %s in %v", want, got)
		}
	}
}

func TestAnchorsServiceVariants(t *testing.T) {
	// svcRe je case-insensitive, výstup lower.
	text := "LiteLLM vLLM Gitaly TEKTON argocd harbor Loki Grafana redis"
	got := keys(Anchors(text))
	want := []string{
		"svc:argocd", "svc:gitaly", "svc:grafana", "svc:harbor",
		"svc:litellm", "svc:loki", "svc:redis", "svc:tekton", "svc:vllm",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want %v", got, want)
	}
}

func TestAnchorsK8sSelectors(t *testing.T) {
	text := `pod="ns/pod-1" deploy="app-web" svc="kube/dns" namespace="prod" ns="team-a"`
	got := keys(Anchors(text))
	// svc="kube/dns" zároveň matchne svcRe? nie — svcRe matchuje len známe mená;
	// "kube" nie je v zozname. k8sRe zachytí všetkých 5 selectorov.
	want := []string{
		"k8s:app-web", "k8s:ns/pod-1", "k8s:prod", "k8s:team-a",
	}
	// svc="kube/dns" → k8s: "kube/dns"
	wantAll := append([]string{}, want...)
	wantAll = append(wantAll, "k8s:kube/dns")
	// zoradené
	gotSet := map[string]bool{}
	for _, k := range got {
		gotSet[k] = true
	}
	for _, w := range wantAll {
		if !gotSet[w] {
			t.Errorf("missing %s in %v", w, got)
		}
	}
}

func TestAnchorsK8sValueTrimmed(t *testing.T) {
	// TrimSpace na hodnote; prázdna hodnota sa zahodí.
	if got := Anchors(`pod=""`); len(got) != 0 {
		t.Errorf("empty k8s value should be dropped, got %v", got)
	}
}

func TestUUIDRe(t *testing.T) {
	// Kanonický UUID aj 16+ hex token (traceId/spanId).
	cases := map[string]bool{
		"01234567-89ab-cdef-0123-456789abcdef": true,
		"0123456789abcdef":                     true,
		"shorthex":                             false,
		"not-a-uuid-here":                      false,
	}
	for in, wantMatch := range cases {
		if got := UUIDRe.MatchString(in); got != wantMatch {
			t.Errorf("UUIDRe.MatchString(%q) = %v, want %v", in, got, wantMatch)
		}
	}
}

func TestIPRe(t *testing.T) {
	if m := IPRe.FindStringSubmatch("198.51.100.38:8443"); m == nil || m[1] != "198.51.100.38" || m[2] != "8443" {
		t.Errorf("IPRe port submatch failed: %v", m)
	}
	if m := IPRe.FindStringSubmatch("10.0.0.1"); m == nil || m[1] != "10.0.0.1" || m[2] != "" {
		t.Errorf("IPRe no-port submatch failed: %v", m)
	}
}

func TestTSRe(t *testing.T) {
	for _, in := range []string{
		"2026-10-08T13:01:15Z",
		"2026-10-08T13:01:15.951485Z",
		"2026-10-08T13:01:15",
	} {
		if !TSRe.MatchString(in) {
			t.Errorf("TSRe should match %q", in)
		}
	}
	if TSRe.MatchString("2026-10-08") {
		t.Errorf("TSRe should not match date-only")
	}
}

// TestAnchorsModelEvidenceSamples — AK-1: tri presné vzorky z
// live prevádzky (hosted_vllm mistral/Gemma/qwen rodiny) → model anchor s
// presnou lowercased hodnotou. D3: pattern (?i)(?:^|\s)model=(\S+) — žiadne \b
// okolo hodnoty (podčiarknik v hosted_vllm je word-char a lámal pôvodnú svcRe).
func TestAnchorsModelEvidenceSamples(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{
			name: "mistral-awq-w4a16",
			text: "model=hosted_vllm/mistral-small-3.2-24b-Instruct-AWQ-W4A16 request_id=chatcmpl-abcd1234",
			want: "model:hosted_vllm/mistral-small-3.2-24b-instruct-awq-w4a16",
		},
		{
			name: "gemma-gptq-kv-fp8",
			text: "model=hosted_vllm/Gemma-4-31B-it-GPTQ-W4A16-KV-FP8 request_id=chatcmpl-beef5678",
			want: "model:hosted_vllm/gemma-4-31b-it-gptq-w4a16-kv-fp8",
		},
		{
			name: "qwen-dflash2",
			text: "model=hosted_vllm/qwen38-27b-v9-2-dflash2 request_id=chatcmpl-cafe9012",
			want: "model:hosted_vllm/qwen38-27b-v9-2-dflash2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keys(Anchors(tc.text))
			want := []string{tc.want}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Anchors(%q) = %v, want %v", tc.text, got, want)
			}
		})
	}
}

// TestAnchorsModelEdges — D3 okraje: uppercase MODEL=, model= na začiatku
// stringu, hodnota ako posledný token, chýbajúca hodnota za = a predpona
// "xmodel=" → žiadny anchor.
func TestAnchorsModelEdges(t *testing.T) {
	// Uppercase MODEL= → matchuje (?i), hodnota lowercased.
	if got := keys(Anchors("MODEL=hosted_vllm/Mistral-Large")); !reflect.DeepEqual(got, []string{"model:hosted_vllm/mistral-large"}) {
		t.Errorf("uppercase MODEL= = %v", got)
	}
	// model= na začiatku stringu (^ vetva) a hodnota na konci stringu.
	if got := keys(Anchors("model=hosted_vllm/qwen38-27b-v9-2-dflash2")); !reflect.DeepEqual(got, []string{"model:hosted_vllm/qwen38-27b-v9-2-dflash2"}) {
		t.Errorf("model= na začiatku = %v", got)
	}
	// Hodnota ako posledný token (za hodnotou už nič).
	if got := keys(Anchors("stack: model=hosted_vllm/gemma-4-31b")); !reflect.DeepEqual(got, []string{"model:hosted_vllm/gemma-4-31b"}) {
		t.Errorf("model= posledný token = %v", got)
	}
	// model= bez hodnoty (nič / medzera za =) → žiadny anchor; "xmodel=" nie je token.
	for _, in := range []string{"model=", "something model=", "model= ", "xmodel=value", "4040 modeless=token"} {
		if got := Anchors(in); len(got) != 0 {
			t.Errorf("Anchors(%q) = %v, want empty", in, got)
		}
	}
}

// TestAnchorsModelSuppressedWhenOtherAnchors — D2: model kotva sa
// pridá len keď žiadna iná kotva (host/ip/err/svc/k8s) nevznikla; inak sa model
// potláča (zero re-keying už zakotvených findings → žiadny cluster churn).
func TestAnchorsModelSuppressedWhenOtherAnchors(t *testing.T) {
	cases := map[string][]string{
		`host=api.example.com model=hosted_vllm/qwen38-27b`: {"host:api.example.com"},
		`ECONNREFUSED model=hosted_vllm/qwen38-27b`:         {"err:ECONNREFUSED"},
		`litellm model=hosted_vllm/qwen38-27b`:              {"svc:litellm"},
		`pod="ns/pod-1" model=hosted_vllm/qwen38-27b`:       {"k8s:ns/pod-1"},
	}
	for in, want := range cases {
		if got := keys(Anchors(in)); !reflect.DeepEqual(got, want) {
			t.Errorf("Anchors(%q) = %v, want %v (model musí byť potlačený)", in, got, want)
		}
	}
}

// TestAnchorsModelDedupeAndOrder — dedupe (type|value) a deterministické
// zoradenie (type, value) platia aj pre model kotvy.
func TestAnchorsModelDedupeAndOrder(t *testing.T) {
	got := keys(Anchors("model=hosted_vllm/B model=hosted_vllm/A model=hosted_vllm/B"))
	want := []string{"model:hosted_vllm/a", "model:hosted_vllm/b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want %v", got, want)
	}
}

// TestAnchorsModelAbsentWithoutModelToken — anti-false-positive
// text bez `model=` tokenu nesmie produkovať model kotvu; anchorless text
// ostáva prázdny (pred aj po zmene).
func TestAnchorsModelAbsentWithoutModelToken(t *testing.T) {
	got := keys(Anchors("host=api.example.com err=ECONNREFUSED"))
	want := []string{"err:ECONNREFUSED", "host:api.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Anchors() = %v, want %v", got, want)
	}
	for _, k := range got {
		if strings.HasPrefix(k, "model:") {
			t.Errorf("model kotva bez model= tokenu: %v", got)
		}
	}
	for _, in := range []string{"plain anchorless sentence", "no entities here"} {
		if g := Anchors(in); len(g) != 0 {
			t.Errorf("Anchors(%q) = %v, want empty", in, g)
		}
	}
}

// TestProcAnchorNormalization — AK-1 (F-105): deterministická
// `proc:` kotva z flow producenta — lowercase + `_`→`-`; kotva = type:value
// (`proc:demo-pp-injection` z live flowu `demo_pp_injection`).
func TestProcAnchorNormalization(t *testing.T) {
	cases := []struct {
		name string
		flow string
		want string
	}{
		{"live-ghost-flow", "demo_pp_injection", "proc:demo-pp-injection"},
		{"uppercase-lowercased", "demo_pp_INJECTION", "proc:demo-pp-injection"},
		{"mixed-case", "My_Flow_X", "proc:my-flow-x"},
		{"multiple-underscores", "a__b___c", "proc:a--b---c"},
		{"already-dashed", "already-dashed", "proc:already-dashed"},
		{"surrounding-space-trimmed", "  demo_pp  ", "proc:demo-pp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, ok := ProcAnchor(tc.flow)
			if !ok {
				t.Fatalf("ProcAnchor(%q) ok=false, want true", tc.flow)
			}
			if got := a.Type + ":" + a.Value; got != tc.want {
				t.Errorf("ProcAnchor(%q) = %s, want %s", tc.flow, got, tc.want)
			}
		})
	}
}

// TestProcAnchorEmptyNoAnchor — prázdny/whitespace flow → žiadna kotva
// (silent skip; NIKDY sa neemituje holý prefix `proc:`).
func TestProcAnchorEmptyNoAnchor(t *testing.T) {
	for _, flow := range []string{"", "   ", "\t\n"} {
		if a, ok := ProcAnchor(flow); ok {
			t.Errorf("ProcAnchor(%q) = %v, ok=true; want ok=false (žiadna proc kotva)", flow, a)
		}
	}
}

// TestWithProcAnchorGhostOnly — D2 precedens (#164 → #165) revidovaný
// requirement (Gap A): `proc` kotva sa pridá, keď flow != "" a existujúce kotvy
// sú iba `model` (alebo žiadne — ghost cesta); pri fyzických a err/svc kotvách
// D2 drží (proc sa nepridáva). Ghost bez flow ostáva anchorless.
func TestWithProcAnchorGhostOnly(t *testing.T) {
	anchored := []domain.Anchor{{Type: "svc", Value: "litellm"}}
	if got := WithProcAnchor(anchored, "demo_pp_injection"); !reflect.DeepEqual(got, anchored) {
		t.Errorf("WithProcAnchor(anchored) = %v, want unchanged %v", got, anchored)
	}
	// requirement Gap A: kotvy s IBA `model` → proc sa pridáva (inštancia má obe).
	modelOnly := []domain.Anchor{{Type: "model", Value: "hosted_vllm/qwen38-27b"}}
	wantBoth := []domain.Anchor{
		{Type: "model", Value: "hosted_vllm/qwen38-27b"},
		{Type: "proc", Value: "demo-pp-injection"},
	}
	if got := WithProcAnchor(modelOnly, "demo_pp_injection"); !reflect.DeepEqual(got, wantBoth) {
		t.Errorf("WithProcAnchor(model-only, flow) = %v, want %v (model už nepotláča proc)", got, wantBoth)
	}
	want := []domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}}
	if got := WithProcAnchor(nil, "demo_pp_injection"); !reflect.DeepEqual(got, want) {
		t.Errorf("WithProcAnchor(nil, flow) = %v, want %v", got, want)
	}
	if got := WithProcAnchor(nil, ""); len(got) != 0 {
		t.Errorf("WithProcAnchor(nil, \"\") = %v, want empty", got)
	}
}

// TestWithProcAnchorModelOnlyGetsProcAK1 — AK-1 (requirement Gap A): text
// s IBA `model=` kotvou + neprázdny flow → inštancia dostane OBE kotvy (model =
// identita obsluhovaného modelu, proc = ortogonálna producentská identita).
// Reálny scenár: security populácia demo_pp_* (model=true, proc=false).
func TestWithProcAnchorModelOnlyGetsProcAK1(t *testing.T) {
	text := "model=hosted_vllm/qwen38-27b-v9-2-dflash2 request_id=chatcmpl-cafe9012"
	got := keys(WithProcAnchor(Anchors(text), "demo_pp_injection"))
	want := []string{"model:hosted_vllm/qwen38-27b-v9-2-dflash2", "proc:demo-pp-injection"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("WithProcAnchor(Anchors(%q), flow) = %v, want %v", text, got, want)
	}
}

// TestWithProcAnchorPhysicalEntityKeepsD2AK2 — AK-2 (requirement Gap A)
// fyzická kotva (host/ip) + neprázdny flow → proc sa NEPRIDÁVA (D2 pre fyzické
// entity ostáva; zero re-keying už zakotvených inštancií, žiadny cluster churn).
func TestWithProcAnchorPhysicalEntityKeepsD2AK2(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"host", "host=api.example.com model=hosted_vllm/qwen38-27b", []string{"host:api.example.com"}},
		{"ip", "192.0.2.7 model=hosted_vllm/qwen38-27b", []string{"ip:192.0.2.7"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keys(WithProcAnchor(Anchors(tc.text), "demo_pp_injection"))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("WithProcAnchor(Anchors(%q), flow) = %v, want %v (proc sa pri fyzickej kotve nepridáva)", tc.text, got, tc.want)
			}
		})
	}
}

// TestWithProcAnchorErrSvcStillSuppressed — doplnkový dôkaz k AK-2 (issue
// requirement): iba-model pravidlo je výlučné — ani err/svc kotvy proc
// neaktivujú (rovnaká brána ako fyzické entity; D2 bez zmeny).
func TestWithProcAnchorErrSvcStillSuppressed(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"err", "ECONNREFUSED model=hosted_vllm/qwen38-27b", []string{"err:ECONNREFUSED"}},
		{"svc", "litellm model=hosted_vllm/qwen38-27b", []string{"svc:litellm"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keys(WithProcAnchor(Anchors(tc.text), "demo_pp_injection"))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("WithProcAnchor(Anchors(%q), flow) = %v, want %v (err/svc kotva proc neaktivuje)", tc.text, got, tc.want)
			}
		})
	}
}

// TestWithProcAnchorGhostAndEmptyFlowUnchanged — regresná poistka #165 (issue
// requirement): prázdne kotvy + flow → proc sa stále pridá (ghost cesta #165 bez
// zmeny); flow == "" → žiadna proc kotva (ani pri model-only kotvách).
func TestWithProcAnchorGhostAndEmptyFlowUnchanged(t *testing.T) {
	got := keys(WithProcAnchor(Anchors("plain anchorless sentence"), "demo_pp_injection"))
	if want := []string{"proc:demo-pp-injection"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ghost + flow = %v, want %v", got, want)
	}
	got = keys(WithProcAnchor(Anchors("model=hosted_vllm/qwen38-27b"), ""))
	if want := []string{"model:hosted_vllm/qwen38-27b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("model-only + prázdny flow = %v, want %v (žiadna proc kotva)", got, want)
	}
}

// TestAnchorsProcNeverFromText — textová extrakcia NIKDY neprodukuje `proc`
// kotvu (proc pochádza výhradne z ev.Flow, nie z regexy); regresia: existujúce
// typy entít zostávajú bez zmeny.
func TestAnchorsProcNeverFromText(t *testing.T) {
	if got := keys(Anchors("proc:my-flow-x flow=my_flow")); len(got) != 0 {
		t.Errorf("Anchors() z textu = %v, want empty (proc sa neextrahuje z textu)", got)
	}
	// existujúca extrakcia nedotknutá (host+svc z toho istého textu).
	got := keys(Anchors("host=x.example.com svc=litellm proc:whatever"))
	want := []string{"host:x.example.com", "svc:litellm"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Anchors() regresia = %v, want %v", got, want)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
