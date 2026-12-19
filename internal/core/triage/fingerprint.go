// Package triage — L2 anchor-based fingerprint (víťazný v3 dizajn,
// 03-triage-analyza.md §2.1; porovnanie v1/v2/v3 na reálnych 24h dátach).
//
// anchors = extract(description + evidence):
//
//	host: FQDN (*.example.com, *.cluster.local, ...)
//	ip:   IP alebo IP:port
//	err:  error signatúra (ENOTFOUND, ECONNREFUSED, 401, x509, ...)
//	svc:  známy service name (litellm, vllm, gitlab-shell, ...)
//	k8s:  pod/deploy/ns mená
//	proc: kotva procesu producenta z flow (#165; pridá sa pri flow != "" a
//	      kotvách iba `model`/žiadnych — rev. requirement; identita ghostov
//	      aj model-only inštancií, F-105)
//
// fingerprint = hash(flow, category, sorted(anchors))
// fallback pre anchorless bez flow identity: hash(flow, templatizovaný
// description) (#165: ghost s flow ide anchor path s `proc` kotvou)
//
// Prečo funguje: LLM parafraza mení slová, ale nemôže zmeniť fyzikálne entity.
package triage

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ExtractAnchors — extrahuje stabilné entity z description + evidence všetkých findings.
// UUID/traceId/spanId a timestamps sa STRIPUJÚ (v1 fingerprint fail: každý záznam unikátny).
// POZN.: per-event agregácia — používa sa pre L3 koreláciu (kontext problému),
// nie ako problémový kľúč (kanonický kľúč je per-finding, pozri FingerprintFinding).
// Extrakcia samotná je zdieľaná v internal/core/anchorextract (requirement).
func ExtractAnchors(e domain.OrbitEvent) []domain.Anchor {
	text := e.Summary
	for _, f := range e.Findings {
		text += "\n" + f.Description + "\n" + f.Evidence
	}
	// Ghost a model-only identita (F-105, rev. requirement): keď
	// kotvy neobsahujú nič okrem `model` (vrátane prázdnych), identitou je
	// aj producentský proces — `proc` kotva z e.Flow (D2: host/ip/k8s/err/
	// svc kotva ju potlačí; prázdny flow = no-op → anchorless stav nezmenený).
	return anchorextract.WithProcAnchor(anchorextract.Anchors(text), e.Flow)
}

// Category — derivovaná kategória z anchors (dns, conn, auth, certs, k8s, app, generic).
// Použitá v korelácii (L3, correlation.go): merge len cez typed adjacency anchor
// pair AND kompatibilnú kategóriu (adjacency list, §2.2) —
// over-merge guard: 53 problémov zlúčených cez samotné `litellm` svc anchor.
func Category(anchors []domain.Anchor) string {
	has := func(t string) bool {
		for _, a := range anchors {
			if a.Type == t {
				return true
			}
		}
		return false
	}
	for _, a := range anchors {
		if a.Type == "err" {
			switch {
			case strings.Contains(a.Value, "ENOTFOUND"), strings.Contains(a.Value, "EAI_AGAIN"):
				return "dns"
			case strings.Contains(a.Value, "ECONNREFUSED"), strings.Contains(a.Value, "ECONNRESET"), strings.Contains(a.Value, "EPIPE"):
				return "conn"
			case strings.Contains(a.Value, "401"), strings.Contains(a.Value, "403"), strings.Contains(a.Value, "UNAUTHORIZED"), strings.Contains(a.Value, "FORBIDDEN"):
				return "auth"
			case strings.Contains(a.Value, "X509"), strings.Contains(a.Value, "CERTIFICATE"):
				return "certs"
			case strings.Contains(a.Value, "429"), strings.Contains(a.Value, "500"), strings.Contains(a.Value, "502"), strings.Contains(a.Value, "503"):
				return "http5xx"
			}
		}
	}
	if has("k8s") {
		return "k8s"
	}
	if has("host") || has("ip") {
		return "net"
	}
	return "generic"
}

// Fingerprint — v3 anchor-based: hash(flow, category, sorted anchors).
// Anchorless fallback: hash(flow, templatizovaný description) — digitálny
// strip + lowercase (v1 naive fail: embedded traceId unikátnosť).
//
// KANONICKÁ GRANULARITA (09-04, subagent review B9): fingerprint sa počíta
// PER FINDING (nie per event) — funnel čísla v 03-triage-analyza.md §2.3
// (1 267 findings → 468 problémov) sú počítané per finding; jeden event
// s 3 findings o rôznych entitách = až 3 problémy. Per-event hash by
// dedup ratio zafalsifikoval. ExtractAnchors z eventu zostáva ako
// agregovaný kontext pre koreláciu (L3), nie ako problémový kľúč.
func Fingerprint(e domain.OrbitEvent) string {
	text := e.Summary
	for _, f := range e.Findings {
		text += "\n" + f.Description + "\n" + f.Evidence
	}
	return FingerprintFinding(e.Flow, "", text)
}

// FingerprintFinding — fingerprint jedného findingu (kanonická jednotka).
// summary sa priloží len pre anchorless fallback (kontext bez entít).
// Ghost s flow (#165): `proc` kotva → anchor path; digest fallback ostáva
// len pre zdroje bez flow identity (F-105).
func FingerprintFinding(flow, summary, findingText string) string {
	anchors := anchorextract.WithProcAnchor(anchorextract.Anchors(findingText), flow)
	parts := make([]string, 0, len(anchors))
	for _, a := range anchors {
		parts = append(parts, a.Type+":"+a.Value)
	}
	h := sha256.New()
	if len(parts) == 0 {
		// fallback: templatizovaný description (summary + finding)
		tmpl := templateize(summary)
		if findingText != "" {
			tmpl += "|" + templateize(findingText)
		}
		h.Write([]byte("fallback\x00" + flow + "\x00" + tmpl))
	} else {
		h.Write([]byte(flow + "\x00" + Category(anchors) + "\x00" + strings.Join(parts, ",")))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// FingerprintVersion — verzia fingerprint algoritmu (§3 problem_instance.fingerprint_version).
// Sentry lekcia (03 §3.2): zmena grouping rules potichu pregrupuje históriu —
// verzia sa zapisuje od prvého dňa, aby pregrupovanie bolo detekovateľné.
const FingerprintVersion = 5 // v5: `proc` kotva (#165) — ghost findings s flow kľúčované F-105 anchor path (predtým event-level fallback); bez flow identity ostáva digest fallback; v4: anchorless nálezy kľúčované na event úrovni (funnel.upsertFindings)

// templateize — strip premenných častí (čísla, UUID, IP, timestampy) z textu.
func templateize(s string) string {
	s = anchorextract.UUIDRe.ReplaceAllString(s, "<N>")
	s = anchorextract.IPRe.ReplaceAllString(s, "<IP>")
	s = anchorextract.TSRe.ReplaceAllString(s, "<TS>")
	digitRunRe := regexp.MustCompile(`\d+`)
	return strings.ToLower(digitRunRe.ReplaceAllString(s, "<N>"))
}

// L3 korelácia (ShouldMerge, kategorická adjacency, typed anchor pairs,
// 30-min okno) — kanonická definícia v correlation.go (requirement, F-205).
// Fingerprint (L2) zostáva kanonickým zdrojom hash/anchorov (F-204).

// Modified by AI Kilo, used model litellm/ornith-1.5 (B-135-1: FingerprintVersion 3→4 — anchorless findings kľúčované na event úrovni v funnel.upsertFindings)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement S3: doc komentáre zosúladené s only-model pravidlom WithProcAnchor (#170 Gap A) — proc sa pridáva aj k model-only kotvám; staré znenie "len keď žiadna iná" už neplatilo)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
