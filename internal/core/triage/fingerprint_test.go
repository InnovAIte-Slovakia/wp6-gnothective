// Fingerprint testy — validácia v3 anchor-based dizajnu na reálnych dátach
// (03-triage-analyza.md §2: v3 = 2.7× dedup na 1 267 real-signál findings).
package triage

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

func mkEvent(flow string, findings ...domain.Finding) domain.OrbitEvent {
	return domain.OrbitEvent{Flow: flow, Findings: findings, Summary: "summary"}
}

func dnsFinding(desc, evidence string) domain.Finding {
	return domain.Finding{Severity: domain.SeverityHigh, Description: desc, Evidence: evidence}
}

func TestFingerprintStableUnderParaphrase(t *testing.T) {
	// Ten istý DNS problém, dvakrát parafrazovaný LLM-om — fyzikálne entity
	// (hostname, errno) sa nezmenia → ROVNAKÝ fingerprint (validované 09-02).
	a := mkEvent("loki_app_logs", dnsFinding(
		"DNS resolution failed for observability service",
		`getaddrinfo ENOTFOUND observability.example.local at node 192.0.2.7`))
	b := mkEvent("loki_app_logs", dnsFinding(
		"Cannot resolve hostname of the observability platform",
		`error code ENOTFOUND while looking up observability.example.local (node 192.0.2.7)`))
	fa, fb := Fingerprint(a), Fingerprint(b)
	if fa != fb {
		t.Errorf("paraphrase broke fingerprint: %s != %s\nanchors a: %v\nanchors b: %v",
			fa, fb, ExtractAnchors(a), ExtractAnchors(b))
	}
}

func TestFingerprintPerFindingGranularity(t *testing.T) {
	// B9 (09-04): kanonická jednotka = finding, nie event. Dva rôzne
	// root causes v jednom evente (rovnaký flow) = dva fingerprinty;
	// ten istý problém rozdelený do dvoch eventov = jeden fingerprint.
	evt := mkEvent("loki_app_logs",
		dnsFinding("DNS fail", `ENOTFOUND insight.hq.example.com`),
		dnsFinding("Conn refused", `ECONNREFUSED 198.51.100.195:5004`))
	fp1 := FingerprintFinding(evt.Flow, evt.Summary, evt.Findings[0].Description+"\n"+evt.Findings[0].Evidence)
	fp2 := FingerprintFinding(evt.Flow, evt.Summary, evt.Findings[1].Description+"\n"+evt.Findings[1].Evidence)
	if fp1 == fp2 {
		t.Errorf("two different findings in one event must have different fingerprints")
	}
	// Ten istý finding v samostatnom evente → rovnaký fingerprint (dedup naprieč eventmi).
	solo := mkEvent("loki_app_logs", dnsFinding("DNS fail", `ENOTFOUND insight.hq.example.com`))
	fpSolo := FingerprintFinding(solo.Flow, solo.Summary, solo.Findings[0].Description+"\n"+solo.Findings[0].Evidence)
	if fpSolo != fp1 {
		t.Errorf("same finding across events must dedup: %s != %s", fpSolo, fp1)
	}
}

func TestFingerprintDifferentProblems(t *testing.T) {
	a := mkEvent("loki_app_logs", dnsFinding("DNS fail", `ENOTFOUND insight.hq.example.com`))
	b := mkEvent("loki_app_logs", dnsFinding("Conn refused", `ECONNREFUSED 198.51.100.195:5004`))
	if Fingerprint(a) == Fingerprint(b) {
		t.Errorf("different problems merged into one fingerprint")
	}
}

func TestFingerprintStripsUUID(t *testing.T) {
	// v1 fail mode: embedded traceId/spanId → každý záznam unikátny.
	a := mkEvent("loki_app_logs", dnsFinding("x", `ENOTFOUND api.example.com traceId=abc123def4567890`))
	b := mkEvent("loki_app_logs", dnsFinding("x", `ENOTFOUND api.example.com traceId=fffffffffffffff`))
	if Fingerprint(a) != Fingerprint(b) {
		t.Errorf("UUID/traceId leaked into fingerprint")
	}
}

func TestExtractAnchorsRealPatterns(t *testing.T) {
	e := mkEvent("loki_app_logs", dnsFinding("multiple",
		`host=insight.hq.example.com ip=198.51.100.9:5001 err=ECONNREFUSED svc=litellm pod="orbit/backend-7d4f8b9c6-x2k1p"`))
	anchors := ExtractAnchors(e)
	want := map[string]bool{
		"host:insight.hq.example.com":       false,
		"ip:198.51.100.9:5001":              false,
		"err:ECONNREFUSED":                  false,
		"svc:litellm":                       false,
		"k8s:orbit/backend-7d4f8b9c6-x2k1p": false,
	}
	for _, a := range anchors {
		key := a.Type + ":" + a.Value
		if _, ok := want[key]; ok {
			want[key] = true
		}
	}
	for key, found := range want {
		if !found {
			t.Errorf("missing anchor %s; got %v", key, anchors)
		}
	}
}

func TestCategory(t *testing.T) {
	cases := []struct {
		ev   domain.OrbitEvent
		want string
	}{
		{mkEvent("f", dnsFinding("", `ENOTFOUND x.y.local`)), "dns"},
		{mkEvent("f", dnsFinding("", `ECONNREFUSED 1.2.3.4:80`)), "conn"},
		{mkEvent("f", dnsFinding("", `HTTP 401 unauthorized`)), "auth"},
		{mkEvent("f", dnsFinding("", `x509 certificate verify failed`)), "certs"},
		{mkEvent("f", dnsFinding("", `pod="x/y" OOMKilled`)), "k8s"},
		{mkEvent("f", dnsFinding("", `just a generic app error`)), "generic"},
	}
	for i, c := range cases {
		if got := Category(ExtractAnchors(c.ev)); got != c.want {
			t.Errorf("case %d: Category = %q, want %q", i, got, c.want)
		}
	}
}

func TestShouldMergeOverMergeGuard(t *testing.T) {
	// Over-merge guard (overené na dátach: 53 problémov zlúčených cez `litellm`):
	// shared svc anchor + ROVNAKÁ generic kategória + rôzne root causes → NEMERGOVAŤ.
	p1 := domain.Problem{Category: "auth", Anchors: []domain.Anchor{
		{Type: "svc", Value: "litellm"}, {Type: "host", Value: "litellm.example.com"}}}
	p2 := domain.Problem{Category: "conn", Anchors: []domain.Anchor{
		{Type: "svc", Value: "litellm"}, {Type: "host", Value: "litellm.example.com"}}}
	if ShouldMerge(p1, p2) {
		t.Errorf("auth + conn categories must NOT merge (over-merge guard)")
	}
	// Legitimná korelácia: dns + conn na tom istom host → jeden cluster.
	p3 := domain.Problem{Category: "dns", Anchors: []domain.Anchor{
		{Type: "host", Value: "insight.hq.example.com"}}}
	p4 := domain.Problem{Category: "conn", Anchors: []domain.Anchor{
		{Type: "host", Value: "insight.hq.example.com"}}}
	if !ShouldMerge(p3, p4) {
		t.Errorf("dns + conn on shared host SHOULD merge")
	}
}

// TestL1Route presunut do l1_test.go (requirement): testuje L1 routing
// nie fingerprint — patri do suboru po L1 (rovnake rozhodnutie U4).

// ---- requirement S1: `proc` kotva + dedup kľúč (AK-1) ----------------------

// anchorPathHash — nezávislý orákulum F-105 anchor path formully
// `sha256(flow || \0 || Category(anchors) || \0 || join(sorted "type:value"))`:
// test tak dokazuje TVAR kľúča (nie iba jeho zmenu), nezávisle od produkčnej
// implementácie.
func anchorPathHash(t *testing.T, flow string, anchors []domain.Anchor) string {
	t.Helper()
	parts := make([]string, 0, len(anchors))
	for _, a := range anchors {
		parts = append(parts, a.Type+":"+a.Value)
	}
	h := sha256.New()
	h.Write([]byte(flow + "\x00" + Category(anchors) + "\x00" + strings.Join(parts, ",")))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// fallbackHash — nezávislý orákulum F-105 fallback formully
// `sha256("fallback" || \0 || flow || \0 || templatizovaný text)`.
func fallbackHash(flow, summary, text string) string {
	tmpl := templateize(summary)
	if text != "" {
		tmpl += "|" + templateize(text)
	}
	h := sha256.New()
	h.Write([]byte("fallback\x00" + flow + "\x00" + tmpl))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// TestFingerprintFindingProcAnchorPath — AK-1 (#165): finding BEZ textových
// kotiev s flow dostane `proc` kotvu → kľúč = F-105 anchor path
// (nie templatizovaný digest fallback); bez flow ostáva fallback stabilný.
func TestFingerprintFindingProcAnchorPath(t *testing.T) {
	const (
		flow     = "demo_pp_injection"
		summary  = "summary bez entít"
		ghostTxt = "žiadne entity v tomto texte"
	)
	withFlow := FingerprintFinding(flow, summary, ghostTxt)
	withoutFlow := FingerprintFinding("", summary, ghostTxt)

	wantAnchorPath := anchorPathHash(t, flow, []domain.Anchor{
		{Type: "proc", Value: "demo-pp-injection"},
	})
	if withFlow != wantAnchorPath {
		t.Errorf("flow → fingerprint = %s, očakávam anchor path %s (F-105 s proc kotvou)",
			withFlow, wantAnchorPath)
	}
	wantFallback := fallbackHash("", summary, ghostTxt)
	if withoutFlow != wantFallback {
		t.Errorf("bez flow → fingerprint = %s, očakávam fallback digest %s (stabilita)",
			withoutFlow, wantFallback)
	}
	if withFlow == withoutFlow {
		t.Errorf("proc anchor path a fallback digest musia sa líšiť (%s)", withFlow)
	}
}

// TestFingerprintFindingProcDedup — AK-1 (#165): ghost nálezy TOHO ISTÉHO
// flowu (rôzne texty/parafrázy) ⇒ JEDEN fingerprint (identita = proces
// producenta; cieľ: 158-inštančné ghost flows → ~1–3 inštancie); rôzne flowy
// cross-flow NEzlúči (exkluzívna identita).
func TestFingerprintFindingProcDedup(t *testing.T) {
	a := FingerprintFinding("demo_pp_injection", "s1", "prvý ghost text")
	b := FingerprintFinding("demo_pp_injection", "s2", "druhý ghost text, iná parafráza")
	if a != b {
		t.Errorf("rovnaký flow musí dedupovať ghost nálezy: %s != %s", a, b)
	}
	c := FingerprintFinding("demo_pp_classification", "s1", "prvý ghost text")
	if a == c {
		t.Errorf("cross-flow ghost nálezy sa NESMÚ zlúčiť (exkluzívna identita): %s", a)
	}
}

// TestFingerprintFindingAnchoredKeepsKey — zero re-keying (#165): už
// zakotvený finding (textové kotvy) si s flow aj bez flow drží anchor path
// z TEXTových kotiev — `proc` sa NEpridáva (D2 precedens), kľúč sa nemení.
func TestFingerprintFindingAnchoredKeepsKey(t *testing.T) {
	const (
		flow     = "demo_pp_injection"
		summary  = "s"
		anchored = "ECONNREFUSED host node-1.example.com"
	)
	want := anchorPathHash(t, flow, []domain.Anchor{
		{Type: "err", Value: "ECONNREFUSED"},
		{Type: "host", Value: "node-1.example.com"},
	})
	if got := FingerprintFinding(flow, summary, anchored); got != want {
		t.Errorf("anchored finding s flow = %s, očakávam anchor path bez proc %s", got, want)
	}
	if got := FingerprintFinding("", summary, anchored); got == want {
		t.Errorf("sanity: bez flow sa mení iba prefix — ale nesmie sa rovnať flow variante")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
