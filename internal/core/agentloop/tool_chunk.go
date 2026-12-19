package agentloop

// get_chunk — chunkované dočítavanie tool výsledku (IA audit
// 2026-11-26). Loop-internal pseudo-nástroj, rovnaký precedens ako
// refetch_evidence (dispatchToolCall intercept PRED bežnou tool cestou: žiadny
// ToolRunner, žiadny cmd handled záznam, žiadny manifest riadok — inzeruje ho
// dynamický truncated marker v transkripte, takže manifest_bytes ostáva Δ0).
//
// Zdroj výrezov je EvidenceFetcher.Fetch(evidence_id) — Evidence Store drží
// VERBATIM formu výsledku PRED capom (runTool Record), preto je refill
// lossless. Bajtový priestor offsetov je presne tento raw: cap marker nesie
// offset = ďalší neprečítaný bajt raw výsledku (nie renderu — riadkový JSON
// príznak by inak posunul offset a chunk by ticho preskočil obsah).

import (
	"context"
	"strings"
)

// getChunkToolName — kanonické meno chunk nástroja (marker hint aj dispatch
// používajú ten istý literál; žiadny drift emitent↔handler).
const getChunkToolName = "get_chunk"

// doGetChunk — obsluha jedného get_chunk requestu: načíta raw z
// Evidence Store, vráti výrez [offset, offset+limit) + marker (ďalší offset
// alebo koncový), každý request zapíše do audit seamu (refill rate) a
// evidence_id do run accumulátora (čo model čítal, zostáva v jeho vedomí —
// rovnaká kultúra ako doRefetch). Chyby idú honest tool_error envelope
// (toolErrorPrefix), nikdy pád.
func (l *AgentLoop) doGetChunk(ctx context.Context, parsed *ModelResponse, msgs *[]message, evidenceIDs *[]string) {
	eid := strings.TrimSpace(argString(parsed.Args, "evidence_id"))
	if eid == "" {
		l.recordToolResultChunkRequest(ctx, ToolChunkOutcomeError)
		*msgs = append(*msgs, message{role: roleUser, content: toolErrorPrefix + "get_chunk: argument evidence_id je povinný"})
		return
	}
	if l.fetch == nil {
		l.recordToolResultChunkRequest(ctx, ToolChunkOutcomeError)
		*msgs = append(*msgs, message{role: roleUser, content: toolErrorPrefix + "get_chunk: " + ErrRefetchUnavailable.Error()})
		return
	}
	raw, _, err := l.fetch.Fetch(ctx, eid)
	if err != nil {
		l.recordToolResultChunkRequest(ctx, ToolChunkOutcomeError)
		*msgs = append(*msgs, message{role: roleUser, content: toolErrorPrefix + "get_chunk: " + err.Error()})
		return
	}
	content, outcome := l.chunkResponse(raw, eid, argInt(parsed.Args, "offset"), argInt(parsed.Args, "limit"))
	l.recordToolResultChunkRequest(ctx, outcome)
	*evidenceIDs = append(*evidenceIDs, eid)
	*msgs = append(*msgs, message{
		role:       roleUser,
		toolResult: true,
		evidenceID: eid,
		content:    content,
	})
}

// chunkResponse — čistý výrez raw + marker: offset < 0 → 0
// offset > len(raw) → graceful prázdny výrez s koncovým markerom
// (returned_bytes=0), limit 0/negatívny → cap (ak nastavený) inak
// defaultChunkBytes. Výrez reže UTF-8-safe (safeUTF8Prefix), takže odpoveď
// nikdy nekončí v polovici znaku.
func (l *AgentLoop) chunkResponse(raw []byte, eid string, offset, limit int) (string, string) {
	total := len(raw)
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = l.toolResultMaxBytes
		if limit <= 0 {
			limit = defaultChunkBytes
		}
	}
	if offset > total {
		offset = total
	}
	slice := safeUTF8Prefix(raw[offset:], limit)
	end := offset + len(slice)
	if offset >= total {
		return toolResultCompleteMarker(total, 0, eid, total), ToolChunkOutcomeComplete
	}
	if end >= total {
		return string(slice) + "\n" + toolResultCompleteMarker(total, len(slice), eid, total), ToolChunkOutcomeComplete
	}
	return string(slice) + "\n" + toolResultTruncatedMarker(total, len(slice), eid, end), ToolChunkOutcomeServed
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
