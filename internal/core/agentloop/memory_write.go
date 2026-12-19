// memory_write — core nástroj modelom riadenej pamäte behu (review finding
// P2/P3/AK-7). Model zapisuje 1–2 vetové fakty počas slučky; pamäť prežíva
// kompresiu transkriptu (compactOldResults) a v S3 sa vkladá do per-turn
// kontextu. Loop-internal intercept (dispatchToolCall) — rovnaký precedens ako
// refetch_evidence: žiadny ToolRunner handler, žiadny cmd handled záznam.
//
// P3 („as-least-once plné dáta ku každému faktu"): každý evidence_id musí byť
// plne podložený (Complete || FullLoaded). Ak nie je, riadok sa ULOŽÍ aj tak
// (audit faktu) a beží JEDEN supplementation pokus: Fetch uloženej formy cez
// EvidenceFetcher → bounded key-line render do tool-result správy →
// MarkEvidenceFullLoaded. Fetch nedostupný/zlyhal → flag v správe, fakt ostáva
// (AK-4: žiadna demigrácia verdiktu, len príznak).
//
// D5 layering: agentloop definuje port (InvestigationMemoryWriter), cmd ho
// implementuje nad store — core nesmie importovať store.
package agentloop

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

const (
	// memoryWriteToolName — názov nástroja (Manifest riadok + tool_call).
	memoryWriteToolName = "memory_write"
	// memoryFactMaxChars — strop faktu (1–2 vety; ≤500 znakov).
	memoryFactMaxChars = 500
	// memoryWriteUnavailableText — nil writer (feature off) → honest tool_error
	// v konvencii refetch_error (ErrRefetchUnavailable), nie pád slučky.
	memoryWriteUnavailableText = "memory_write: pamäť investigácie nedostupná"
	// memorySupplementNoteText — supplementation nedostupná: fakt je uložený,
	// ale bez plného dôkazu. AK-4: príznak, NIE demigrácia verdictu.
	memorySupplementNoteText = "plné dáta nedostupné — fakt označený bez plného dôkazu; nepoužívať ako protidôkaz"
)

// EvidenceBacking — P3 stav jedného dôkazu faktu. Exists=false = id nepatrí
// investigácii (alebo neexistuje) → riadok sa NEUKLADÁ. Complete = uložená
// forma je plný payload; FullLoaded = model už dostal plnú uloženú formu
// (audit full_loaded_at). Predikát P3 = Complete || FullLoaded.
type EvidenceBacking struct {
	ID         string
	Exists     bool
	Complete   bool
	FullLoaded bool
}

// MemoryFactSaveResult — výsledok zápisu faktu: FactID (prázdne = riadok sa
// neuložil) + per-id P3 stav (poradie = poradie evidence_ids v tool_calle).
type MemoryFactSaveResult struct {
	FactID  string
	Backing []EvidenceBacking
}

// MemoryFact — jeden fakt pamäte pre per-turn injekciu (review finding S3).
// Presne tri polia, ktoré model potrebuje vidieť v ďalšom turne: turn pečiatka
// (chronológia), text faktu a id dôkazov, na ktoré sa fakt viaže. Store riadok
// navyše nesie id/created_at — tie do promptu nepatria (bounded blok).
type MemoryFact struct {
	Turn        int
	Fact        string
	EvidenceIDs []string
}

// InvestigationMemoryWriter — port na investigation_memory (review finding).
// D5: definuje core, implementuje cmd adaptér nad store. Nil-safe: nil =
// pamäť vypnutá (nástroj sa neinzeruje, dispatch vráti honest tool_error).
//
// SaveFact musí byť append-only zápis jedného faktu s turn pečiatkou; ak
// ktorýkoľvek evidence_id nepatrí investigácii, riadok sa NESMIE uložiť
// (Backing nesie Exists=false a volajúci vráti modelovi chybu na retry).
// MarkEvidenceFullLoaded = full_loaded_at audit po plnom uloženom čítaní.
// ListFacts = read cesta pre per-turn injekciu (S3): fakty v chronologickom
// poradí zápisu (turn ASC — store ORDER BY turn, created_at, id).
// EvidenceFullBacked = P3 dotaz pri final_report (S4): map evidence_id →
// plne podložené (Complete || FullLoaded), scoped na investigáciu; neznáme /
// cudzie id = false (nikdy ticho "backed").
type InvestigationMemoryWriter interface {
	SaveFact(ctx context.Context, investigationID string, turn int, fact string, evidenceIDs []string) (MemoryFactSaveResult, error)
	MarkEvidenceFullLoaded(ctx context.Context, evidenceID string) error
	ListFacts(ctx context.Context, investigationID string) ([]MemoryFact, error)
	EvidenceFullBacked(ctx context.Context, investigationID string, evidenceIDs []string) (map[string]bool, error)
}

// doMemoryWrite — loop-internal handler memory_write: zloží tool-result správu
// (úspech/chyba + prípadné supplementation rendery) a appendne ju do
// transkriptu. Volané z dispatchToolCall PO AccountCall(LeadAgent, CallTool) —
// budget slot je už spotrebovaný (rovnaká fair-queue semantika ako bežný tool).
func (l *AgentLoop) doMemoryWrite(ctx context.Context, t leadTurnVars) {
	content, saved := l.memoryWriteResult(ctx, t)
	if saved {
		// review finding: lacný per-run counter úspešných zápisov — nudge
		// sa neposiela, keď beh už fakt zapísal (žiadny ListFacts dotaz).
		l.memoryFactsSaved++
	}
	*t.msgs = append(*t.msgs, message{role: roleUser, toolResult: true, content: content})
}

// memoryWriteResult — výsledná správa toolu: validácia → zápis → P3 chyby →
// úspech so stavmi dôkazov a supplementation renderom. Každá chybová vetva je
// tool_error (model číta ako chybu nástroja, nie výsledok). saved=true len keď
// riadok faktu naozaj vznikol (úspešná vetva; P3 flag nemení úspech zápisu).
func (l *AgentLoop) memoryWriteResult(ctx context.Context, t leadTurnVars) (string, bool) {
	fact, ids, verr := parseMemoryWriteArgs(t.parsed)
	if verr != nil {
		return toolErrorPrefix + verr.Error(), false
	}
	if l.mem == nil {
		return toolErrorPrefix + memoryWriteUnavailableText, false
	}
	res, serr := l.mem.SaveFact(ctx, t.in.InvestigationID, t.turn, fact, ids)
	if serr != nil {
		return toolErrorPrefix + "memory_write: zápis zlyhal: " + serr.Error(), false
	}
	if missing := missingBackingIDs(res.Backing); len(missing) > 0 {
		return toolErrorPrefix + "memory_write: neznáme evidence id (mimo tejto investigácie): " +
			strings.Join(missing, ", ") + "; fakt neuložený", false
	}
	if len(res.Backing) == 0 {
		return toolErrorPrefix + "memory_write: pamäť nevrátila stav dôkazov; fakt nepotvrdený", false
	}
	return l.memoryWriteSuccess(ctx, t.turn, res.Backing), true
}

// parseMemoryWriteArgs — validácia argumentov: fact neprázdny a ≤500 znakov,
// evidence_ids ≥1 (AK-7 „fakt bez dôkazu nie je fakt"), dedup v poradí vstupu.
// evidence_ids je comma-separated string (ArgSpec nemá pole; registry validácia
// neznámeho kľúča je hard error).
func parseMemoryWriteArgs(parsed *ModelResponse) (string, []string, error) {
	fact := strings.TrimSpace(argString(parsed.Args, "fact"))
	if fact == "" {
		return "", nil, fmt.Errorf("memory_write: fact je prázdny (uveď 1–2 vety)")
	}
	if n := utf8.RuneCountInString(fact); n > memoryFactMaxChars {
		return "", nil, fmt.Errorf("memory_write: fact má %d znakov, max %d", n, memoryFactMaxChars)
	}
	ids := parseEvidenceIDList(argString(parsed.Args, "evidence_ids"))
	if len(ids) == 0 {
		return "", nil, fmt.Errorf("memory_write: evidence_ids je prázdne — fakt bez dôkazu nie je fakt (uveď ≥1 evidence id)")
	}
	return fact, ids, nil
}

// parseEvidenceIDList — rozdelí comma-separated evidence_ids, otrimuje,
// zahodí prázdne a dedupne (poradie prvého výskytu ostáva).
func parseEvidenceIDList(raw string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// missingBackingIDs — id, ktoré pamäť neuznala (neexistujú / patria inej
// investigácii). Neprázdny výsledok = riadok sa neuložil, model dostane chybu.
func missingBackingIDs(backing []EvidenceBacking) []string {
	var out []string
	for _, bk := range backing {
		if !bk.Exists {
			out = append(out, bk.ID)
		}
	}
	return out
}

// memoryBackingFull — P3 predikát jedného dôkazu: existuje A (plný uložený
// payload ALEBO model už plnú uloženú formu videl).
func memoryBackingFull(bk EvidenceBacking) bool {
	return bk.Exists && (bk.Complete || bk.FullLoaded)
}

// memorySupplement — výsledok jedného supplementation pokusu pre nepodložené
// dôkazy: label per id („doplnené plné dáta") + bounded rendery do správy.
type memorySupplement struct {
	labels  map[string]string
	renders []string
}

// supplementMemoryBacking — JEDEN Fetch pokus na každý nepodložený id (cap 1,
// žiadny retry loop). Úspech: bounded key-line render (rovnaký renderer ako
// doRefetch — KeyLineAgentTextFlagged) + MarkEvidenceFullLoaded audit. Fetch
// nil/zlyhal → id ostáva bez labelu (volajúci vyrenderuje „plné dáta
// nedostupné" + AK-4 note); fakt sa NEMENÍ.
func (l *AgentLoop) supplementMemoryBacking(ctx context.Context, ids []string) memorySupplement {
	sup := memorySupplement{labels: make(map[string]string, len(ids))}
	for _, id := range ids {
		if l.fetch == nil {
			continue
		}
		raw, query, ferr := l.fetch.Fetch(ctx, id)
		if ferr != nil {
			l.log.Warn("memory_write_supplement_failed", map[string]any{
				"evidence_id": id, "err": ferr.Error(),
			})
			continue
		}
		sup.labels[id] = "doplnené plné dáta"
		sup.renders = append(sup.renders, fmt.Sprintf("memory_evidence %s (plný uložený dôkaz):\n%s",
			id, textutil.KeyLineAgentTextFlagged(string(raw), anchorextract.Values(query),
				l.lineTrunc, textutil.DefaultKeyLineWindow)))
		if merr := l.mem.MarkEvidenceFullLoaded(ctx, id); merr != nil {
			l.log.Warn("memory_write_full_loaded_failed", map[string]any{
				"evidence_id": id, "err": merr.Error(),
			})
		}
	}
	return sup
}

// memoryWriteSuccess — úspešná správa: „fakt zaznamenaný (turn N); dôkazy:
// id (plné dáta)…" + supplementation rendery + AK-4 note, ak niektorý dôkaz
// ostal bez plnej formy. Pozor: riadok je uložený AJ vtedy, keď supplementation
// zlyhá (audit faktu; flag len informuje model).
func (l *AgentLoop) memoryWriteSuccess(ctx context.Context, turn int, backing []EvidenceBacking) string {
	labels := make(map[string]string, len(backing))
	var needSupplement []string
	for _, bk := range backing {
		if memoryBackingFull(bk) {
			labels[bk.ID] = "plné dáta"
			continue
		}
		needSupplement = append(needSupplement, bk.ID)
	}
	sup := l.supplementMemoryBacking(ctx, needSupplement)
	for id, label := range sup.labels {
		labels[id] = label
	}

	var b strings.Builder
	fmt.Fprintf(&b, "memory_write: fakt zaznamenaný (turn %d); dôkazy: ", turn)
	parts := make([]string, 0, len(backing))
	unbacked := false
	for _, bk := range backing {
		label, ok := labels[bk.ID]
		if !ok {
			label = "plné dáta nedostupné"
			unbacked = true
		}
		parts = append(parts, bk.ID+" ("+label+")")
	}
	b.WriteString(strings.Join(parts, ", "))
	for _, render := range sup.renders {
		b.WriteString("\n\n")
		b.WriteString(render)
	}
	if unbacked {
		b.WriteString("\n\nmemory_note: ")
		b.WriteString(memorySupplementNoteText)
	}
	return b.String()
}

// Generated/modified by AI Kilo, used model ornith-1.5
