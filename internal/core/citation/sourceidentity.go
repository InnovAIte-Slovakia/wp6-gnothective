package citation

// sourceidentity.go — requirement (S-A): zdrojová IDENTITA dôkazu ako
// kompozícia normalizovaného TOOL mena a agentom autorovanej query (F-311).
//
// Dôvod (trieda I+III reálneho behu, ~13/27 zamietnutých claims): claim menuje
// zdrojový SYSTÉM ("No Loki logs…", "orbit flow…", "Tempo recorded…"), ale
// entitná báza dôkazu (Anchors(raw) ∪ Anchors(query)) tento systém neobsahuje
// — tool identita (akým nástrojom bol dôkaz získaný) sa do bázy nikdy
// nedostala. Oprava: tool meno sa NORMALIZUJE na identitu systému (alias
// tabuľka nižšie) a spolu s query tvorí jednu kompozitnú zdrojovú identitu,
// ktorá vstupuje do TEJ ISTEJ zjednotky ako doteraz query — symetricky na
// gate strane (claimAnchorsSubset/baseAnchorSet v citation.go) aj v agent
// view (evidenceStoreView/evidenceFetcherAdapter v cmd).
//
// Doktrína 1:1 (anti-hallucination floor): alias je injectívny tool → systém —
// žiadny tool nemapuje na viac systémov a žiadny systém neakumuluje cudzie
// tools; kompozícia preto nikdy nepridá do bázy identitu, ktorú dôkaz nemá
// (claim menujúci systém mimo všetkých báz FAILuje entity_mismatch rovnako
// ako predtým). Nerozpoznaný tool prispieva VLASTNÝM menom (passthrough —
// medzery z podčiarkovníkov, aby token prešiel svc extrakciou, napr.
// argocd_api → "argocd"); aj to je len identita toho istého dôkazu.
//
// Jediný konvertor (doktrína anchorextract L100-102): kompozíciu konzumujú
// obe strany (gate aj agent) cez anchorextract.Values tej istej kompozície —
// parita "gate báza ⊇ agent view" (dizajn (3)) ostáva štrukturálna.

import "strings"

// toolSourceAliases — 1:1 mapa kanonických tool mien (tools.DefaultCatalog /
// dispatch konštanty cmd) na identitu zdrojového systému; hodnoty sú presne
// slová rozpoznávané svc extrakciou (anchorextract.svcRe), takže kompozícia
// produkuje svc:<systém> kotvu, ktorú claim strana ("No Loki logs…") menuje.
// Kľúč `litellm_api` (nie `litellm_query` — ten nástroj neexistuje; reálne
// meno je catalog.go:65/adapters:1687).
var toolSourceAliases = map[string]string{
	"loki_query":        "loki",
	"loki_label_values": "loki",
	"prom_query":        "prometheus",
	"tempo_trace":       "tempo",
	"tempo_search":      "tempo",
	"orbit_executions":  "orbit",
	"orbit_env_summary": "orbit",
	"litellm_api":       "litellm",
}

// SourceIdentity — verejná kompozícia zdrojovej identity dôkazu: normalizované
// tool meno (alias, inak passthrough vlastného mena) + query. Vracia query s
// prefixom identity; prázdny tool → query bez zmeny (pôvodné správanie,
// byte-parita — existujúce bázy bez tool slotu sú nedotknuté), prázdna query
// bez tool identity → "".
func SourceIdentity(tool, query string) string {
	name := normalizedToolIdentity(tool)
	switch {
	case name == "":
		return query
	case query == "":
		return name
	default:
		return name + " " + query
	}
}

// normalizedToolIdentity — tool meno → identita systému: trim + lowercase,
// alias lookup (1:1), inak passthrough vlastného mena s `_`→space (word
// boundary pre svc extrakciu; nerozpoznaný tool prispieva len sám seba).
func normalizedToolIdentity(tool string) string {
	t := strings.ToLower(strings.TrimSpace(tool))
	if t == "" {
		return ""
	}
	if sys, ok := toolSourceAliases[t]; ok {
		return sys
	}
	return strings.ReplaceAll(t, "_", " ")
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
