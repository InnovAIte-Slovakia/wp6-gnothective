package agentloop

// Tool-result payload cap + chunked refill (IA audit 2026-11-26).
//
// Meraný problém: tool výsledky vstupovali do agent kontextu BEZ capu
// (litellm_api max 6,2 MB; obe budget_tokens zlyhania spôsobil jeden obrí
// request). Line-based truncateLines obrí JEDNORIADKOVÝ payload nezachytí,
// preto cap beží nad FINÁLNYM renderom v bajtoch.
//
// Kontrakt (žiadne tiché useknutie):
//   - UNSET GNOT_TOOL_RESULT_MAX_BYTES = 0 = žiadny cap = presne pôvodné
//     správanie (byte-compat).
//   - Nad cap: prvých N bajtov pôvodného (redigovaného) výsledku + explicitný
//     marker so VŠETKÝMI poľami (truncated/total_bytes/returned_bytes/
//     chunk_token/offset) + hint na chunk refill.
//   - Zvyšok sa dočíta pseudo-nástrojom get_chunk(evidence_id, offset) —
//     chunk_token ≡ evidence_id, offset = ďalší neprečítaný bajt raw
//     výsledku (Evidence Store drží verbatim formu pred capom, takže refill
//     je lossless).
//   - Každý orez aj každý chunk request ide do audit stopy: marker v
//     transkripte + ToolResultAuditRecorder seam (metriky
//     gnothective_tool_result_truncated_total{tool} a
//     gnothective_tool_result_chunk_requests_total{outcome}) — refill rate je
//     tak merateľný v ďalšom IA audite.

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// EnvToolResultMaxBytes — deployment knob per tool výsledok.
// Symetria s EnvMaxLLMTokens/EnvClaimRepairMax (package-local knob, fail-safe
// parser: garbage/prázdny/0/negatívny → 0 (bez capu) + WARN, nikdy nepadá
// štart). Odporúčaná produkčná hodnota v §4.3 je 131072 B.
const EnvToolResultMaxBytes = "GNOT_TOOL_RESULT_MAX_BYTES"

// defaultChunkBytes — veľkosť jedného get_chunk výrezu, keď cap nie je
// nastavený (limit argument sa môže použiť vždy; 0/negatívny → tento default).
const defaultChunkBytes = 65536

// toolResultMaxBytesEnvLookup — inject seam (unit testy); produkcia = os.LookupEnv.
var toolResultMaxBytesEnvLookup = os.LookupEnv

// resolveToolResultMaxBytes — efektívny cap z env: 0 = bez capu (UNSET aj
// nevalidná hodnota; nevalidná navyše WARN). Validná kladná hodnota = cap v
// bajtoch. Fail-safe: nikdy nepadá štart (rovnaký vzor ako
// claimRepairMaxFromEnv/GNOT_MAX_LLM_TOKENS).
func resolveToolResultMaxBytes(log Logger) int {
	raw, ok := toolResultMaxBytesEnvLookup(EnvToolResultMaxBytes)
	if !ok {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		log.Warn("tool_result_max_bytes_invalid", map[string]any{
			"default": 0,
		})
		return 0
	}
	return v
}

// Marker prefixy (deterministické, test-pinned; jediný zdroj pravdy pre tvar).
const (
	toolResultTruncatedMarkerPrefix = "[tool-result truncated]"
	toolResultCompleteMarkerPrefix  = "[tool-result complete]"
)

// Hinty refill cesty — marker nesie inštrukciu PREČO a KEDY (anti blind-refetch
// kultúra: „použi chunk request, len ak zvyšok skutočne potrebuješ").
const (
	toolResultRefillHint   = "Výsledok bol skrátený — ďalší výrez dočítaš cez get_chunk(evidence_id, offset); použi ho, len ak zvyšok skutočne potrebuješ."
	toolResultNoRefillHint = "Výsledok bol skrátený — zvyšok nie je dostupný na dočítanie (žiadny evidence store); zúž dotaz."
)

// toolResultTruncatedMarker — štruktúrovaný marker čiastkového výrezu. Polia
// sú povinné (AC): truncated=true, total_bytes = plná veľkosť
// výsledku, returned_bytes = koľko model reálne dostal, chunk_token ≡
// evidence_id (chunk zdroj), offset = ďalší neprečítaný bajt.
func toolResultTruncatedMarker(totalBytes, returnedBytes int, chunkToken string, nextOffset int) string {
	return fmt.Sprintf("%s truncated=true total_bytes=%d returned_bytes=%d chunk_token=%s offset=%d",
		toolResultTruncatedMarkerPrefix, totalBytes, returnedBytes, chunkToken, nextOffset)
}

// toolResultCompleteMarker — koncový marker get_chunk odpovede (žiadny ďalší
// výrez): rovnaký tvar polí, vlastný prefix; offset = veľkosť výsledku.
func toolResultCompleteMarker(totalBytes, returnedBytes int, chunkToken string, nextOffset int) string {
	return fmt.Sprintf("%s total_bytes=%d returned_bytes=%d chunk_token=%s offset=%d",
		toolResultCompleteMarkerPrefix, totalBytes, returnedBytes, chunkToken, nextOffset)
}

// capToolResultContent — aplikácia GNOT_TOOL_RESULT_MAX_BYTES na JEDEN
// tool-result render. Vstup: content = finálny render pre model
// kontext (po truncateLines), raw = presné bajty uložené v Evidence Store
// (po RedactOutput; chunk zdroj), tool = meno nástroja (bounded label),
// evidenceID = chunk_token.
//
// cap <= 0 alebo render <= cap → content nezmenený (byte-compat). Inak: prefix
// raw (UTF-8-safe, ≤ cap bajtov) + marker + hint. Prefix sa berie z RAW (nie z
// renderu), aby offset sedel na bajtový priestor get_chunk výrezov — inak by
// riadkový JSON príznak posunul offset a chunk by ticho preskočil alebo
// zopakoval obsah.
func (l *AgentLoop) capToolResultContent(ctx context.Context, content string, raw []byte, tool, evidenceID string) string {
	if l.toolResultMaxBytes <= 0 || len(content) <= l.toolResultMaxBytes {
		return content
	}
	if len(raw) == 0 {
		return content // nedosiahnuteľné: render vzniká z raw; poistka proti strate obsahu
	}
	prefix := safeUTF8Prefix(raw, l.toolResultMaxBytes)
	total := len(raw)
	marker := toolResultTruncatedMarker(total, len(prefix), evidenceID, len(prefix))
	hint := toolResultNoRefillHint
	if evidenceID != "" && l.fetch != nil {
		hint = toolResultRefillHint
	}
	l.recordToolResultTruncated(ctx, tool, total, len(prefix))
	return string(prefix) + "\n" + marker + "\n" + hint
}

// ToolChunkOutcome* — bounded hodnoty labelu outcome pre
// gnothective_tool_result_chunk_requests_total: served = výrez s
// ďalším zvyškom, complete = výrez dočítal výsledok (alebo offset za koncom),
// error = neplatný request (chýbajúce evidence_id, nedostupný/neznámy store).
// Refill rate = (served+complete)/truncated (PromQL, §2.8 pomery sa neexponujú).
const (
	ToolChunkOutcomeServed   = "served"
	ToolChunkOutcomeComplete = "complete"
	ToolChunkOutcomeError    = "error"
)

// ToolResultAuditRecorder — audit/metric seam pre payload cap a chunk refill
// Rovnaká one-way kultúra ako ostatné recordery: agentloop
// (core) nesmie importovať telemetry (vrstvenie §4.5), cmd adaptér mapuje
// záznam na counter + Info log (bounded labely; čísla len v logu, žiadne ID v
// labeloch — §2.8). nil seam = no-op (behavior-preserving pre behy bez metriky).
type ToolResultAuditRecorder interface {
	// RecordToolResultTruncated — jeden orez tool výsledku nad cap; totalBytes
	// = plná veľkosť výsledku, returnedBytes = doručený prefix.
	RecordToolResultTruncated(ctx context.Context, tool string, totalBytes, returnedBytes int)
	// RecordToolResultChunkRequest — jeden get_chunk request; outcome ∈
	// {served, complete, error} (ToolChunkOutcome*).
	RecordToolResultChunkRequest(ctx context.Context, outcome string)
}

// recordToolResultTruncated — nil-safe zápis orezu do audit seamu.
func (l *AgentLoop) recordToolResultTruncated(ctx context.Context, tool string, totalBytes, returnedBytes int) {
	if l.payloadAuditRec == nil {
		return
	}
	l.payloadAuditRec.RecordToolResultTruncated(ctx, tool, totalBytes, returnedBytes)
}

// recordToolResultChunkRequest — nil-safe zápis chunk requestu do audit seamu.
func (l *AgentLoop) recordToolResultChunkRequest(ctx context.Context, outcome string) {
	if l.payloadAuditRec == nil {
		return
	}
	l.payloadAuditRec.RecordToolResultChunkRequest(ctx, outcome)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
