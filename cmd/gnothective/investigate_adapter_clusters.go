package main

// Cluster context seeding: cluster_context_seed row build/insert/dedup, seed label
// and finding-text truncation, and the seed hint render.

// Wiretové adaptéry agent loop zásobníka (requirements
// dispatch F Step 8; #25/#26/#32/#33). Jediné miesto, kde core
// porty (investigate.Executor/DeadLetterSink, agentloop.Evidence*/ReportSink)
// stretnú store repository — vrstvenie §4.5: adaptéry žijú v cmd
// core nesmie importovať store (D5).
//
// Disciplina: wiring-only. Žiadna business logika v adaptéroch — len mapovanie
// polí + nevyhnutná ochrana zápisu (jsonb-safe obálka, DS-08 truncácia je
// volanie agentloop pomôcky, nie lokálna logika).
//
// Per-investigation väzba: agentloop.EvidenceRecorder port NENESIE
// investigation_id (loop.go:81). Recorder sa preto viaže per-run —
// investigationExecutor stavia AgentLoop na každú investigáciu zvlášť
// (čistá konštrukcia, žiadny I/O) a recorder dostane ID do closure.
// Zdieľané zostávajú len stateless závislosti (LLM klient, fetcher, report
// sink, slot allocator).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// seedClusterContext — RC-A fix: lead agent začal slepo (evidenceHint
// sa v produkcii nikdy nenastavil → ~410K tokenov blind discovery → budget
// exhaust). Toto je produkčná cesta: per-run napíše 1–5 normalizovaných
// kontextových riadkov kopy (1 cluster + max 4 members) do E-05 a vráti hint
// so zoznamom evidence_id + refetch_evidence inštrukciou (rovnaký kontrakčný
// vzor ako m3exit CI recept). Štruktúra zrkadlí correctionMemoryFor
// ktorákoľvek fáza zlyhá → "" (no-op: agentloop garantuje byte-identický
// prompt, neprekáža vyšetrovaciemu behu).
//
// Dedup (attempt>1): ListByInvestigation → filter Tool==cluster_context_seed →
// nájdené riadky sa RE-POUŽIJÚ (žiadny ďalší zápis), hint sa skladá z nich.
// Riadky idú v poradí ts (cluster row je seednutá prvá → prvá aj v hinte).
//
// Per-run výpočet z `in` — žiadny per-investigačný stav v štruktúre (executor
// je zdieľaný naprieč investigáciami).
func (e *investigationExecutor) seedClusterContext(ctx context.Context, in investigate.ExecutionInput) string {
	if e.repos.Evidence == nil || e.repos.Clusters == nil || e.repos.Problems == nil ||
		strings.TrimSpace(in.InvestigationID) == "" || strings.TrimSpace(in.ClusterID) == "" {
		return ""
	}
	invID, err := store.ParseUUID(in.InvestigationID)
	if err != nil {
		return "" // neplatné investigation id → no-op (soft)
	}
	clusterID, err := store.ParseUUID(in.ClusterID)
	if err != nil {
		return "" // neplatné cluster id → no-op (soft)
	}
	existing, err := e.repos.Evidence.ListByInvestigation(ctx, invID)
	if err != nil {
		return "" // dedup čítanie zlyhalo → no-op (neriskujeme duplicitné zápisy)
	}
	if seeded := findSeededClusterContext(existing); len(seeded) > 0 {
		return renderClusterContextHint(seeded) // attempt>1: reuse, nula nových zápisov
	}
	var stored []clusterContextRef
	for _, row := range e.buildClusterContextSeedRows(ctx, clusterID) {
		id, cerr := e.createClusterContextSeedRow(ctx, invID, row)
		if cerr != nil {
			if e.log != nil {
				e.log.Warn("investigate: cluster context seed zápis zlyhal", map[string]any{
					"investigation_id": in.InvestigationID, "cluster_id": in.ClusterID, "err": cerr.Error(),
				})
			}
			continue // soft-fail per row (rovnaká kultúra ako distinctMemberFingerprints)
		}
		stored = append(stored, clusterContextRef{id: id, label: row.label})
	}
	return renderClusterContextHint(stored) // prázdne → "" (byte-identický prompt)
}

// clusterContextSeedTool — Tool meno pred-seednutých kontextových riadkov (E-05).
// Slúži ako dedup kľúč (attempt>1 reuse) aj ako label nástroja v hinte.
// review finding: hodnota je exportovaná v agentloop — cmd adaptér aj
// qualityreplay mirror musia klasifikovať tie isté riadky; druhý literál by
// bol drift (S1192 trieda).
const clusterContextSeedTool = agentloop.ClusterContextSeedTool

// maxClusterContextMembers — strop member riadkov (celkovo ≤ 5 rows =
// 1 cluster + 4 members; prompt disciplína thin prompts, §2.3b).
const maxClusterContextMembers = 4

// clusterContextQueryPrefix — Query prefix seed riadkov; label sa pri reuse
// odvodzuje TrimPrefixom od neho.
const clusterContextQueryPrefix = "cluster context: "

// clusterContextSeedRow — pripravený (ešte nezapísaný) seed riadok: label pre
// Query/hint + finálne JSONB-safe bajty (zdroj pre hash aj pre Create).
type clusterContextSeedRow struct {
	label   string
	content []byte
}

// clusterContextRef — id+label uloženého seed riadku (položka zoznamu v hinte).
type clusterContextRef struct {
	id    string
	label string
}

// findSeededClusterContext — dedup scan: existujúce seed riadky investigácie
// (Tool==cluster_context_seed) → refy v poradí vstupu (ListByInvestigation
// = ORDER BY ts, id → cluster row prvá).
func findSeededClusterContext(existing []store.Evidence) []clusterContextRef {
	var refs []clusterContextRef
	for _, ev := range existing {
		if ev.Tool != clusterContextSeedTool {
			continue
		}
		refs = append(refs, clusterContextRef{
			id:    ev.ID.String(),
			label: strings.TrimPrefix(ev.Query, clusterContextQueryPrefix),
		})
	}
	return refs
}

// buildClusterContextSeedRows — kontext kopy → pripravené seed riadky
// (1 cluster row + max 4 member rows). Chýbajúci klaster → žiadne rows
// (ničo na seed, soft). Cluster row je užitočná aj sama o sebe → pri chybe
// ListMembers sa vráti aspoň ona. Chyba člena / preveľký row → preskočiť
// daného člena (soft-fail per member/row, nie celá funkcia).
func (e *investigationExecutor) buildClusterContextSeedRows(ctx context.Context, clusterID pgtype.UUID) []clusterContextSeedRow {
	cl, err := e.repos.Clusters.Get(ctx, clusterID)
	if err != nil {
		return nil // klaster neexistuje / čítanie zlyhalo → ničo na seed (soft)
	}
	label := strings.TrimSpace(cl.Category)
	if label == "" {
		label = "cluster"
	}
	var rows []clusterContextSeedRow
	clusterContent := map[string]any{
		"source":     "problem_cluster",
		"category":   cl.Category,
		"created_at": cl.CreatedAt,
		"updated_at": cl.UpdatedAt,
	}
	if sa := cl.SharedAnchors; len(sa) > 0 && json.Valid(sa) {
		clusterContent["shared_anchors"] = json.RawMessage(sa) // as-is, validné JSON
	}
	if b, ok := marshalClusterContextContent(clusterContent, "shared_anchors"); ok {
		rows = append(rows, clusterContextSeedRow{label: label, content: b})
	}
	members, mErr := e.repos.Clusters.ListMembers(ctx, clusterID)
	if mErr != nil {
		return rows // cluster row ostáva (soft-fail len members)
	}
	added := 0
	for _, m := range members {
		if added >= maxClusterContextMembers {
			break // celkový strop 5 rows
		}
		p, pErr := e.repos.Problems.Get(ctx, m.ProblemInstanceID)
		if pErr != nil {
			continue // soft-fail per member (rovnaká logika ako distinctMemberFingerprints)
		}
		row, ok := e.memberContextSeedRow(ctx, p)
		if !ok {
			continue // size-guard zamietol row aj bez anchors (soft-fail per row)
		}
		rows = append(rows, row)
		added++
	}
	return rows
}

// memberContextSeedRow — E-02 → map seed riadku (+ finding_text z najnovšieho
// E-01 eventu fingerprintu, requirement, CR-187-1 P0). severity_median
// NULL → null (pgtype.Text → číre .String, nie obálka); anchors iba keď platné
// JSON; finding_text iba keď najnovší event nesie text findingu (fetch je
// soft-fail — pozri findingTextFor; inak sa kľúč VYNECHÁ a row ostáva
// byte-identický s tvarom pred #187); label = fingerprint orezaný na 40 runeov
// (content nesie plný fingerprint). false = size-guard zamietol row.
//
// Size-guard poradie (requirement): finding_text vstupuje do contentu PRED
// anchors fallbackom a je bajtovo ohraničený (≤2×400 B + join) — pri pretečení
// preto marshalClusterContextContent najprv vyhodí anchors (jediné potenciálne
// veľké pole) a finding_text ostáva; row sa preskočí len keď je priveľký aj bez
// anchors (kontrakt nezmenený oproti #151).
func (e *investigationExecutor) memberContextSeedRow(ctx context.Context, p store.ProblemInstance) (clusterContextSeedRow, bool) {
	content := map[string]any{
		"source":           "problem_instance",
		"fingerprint":      p.Fingerprint,
		"severity_median":  nil,
		"state":            p.State,
		"first_seen":       p.FirstSeen,
		"last_seen":        p.LastSeen,
		"recurrence_count": p.RecurrenceCount,
	}
	if p.SeverityMedian.Valid {
		content["severity_median"] = p.SeverityMedian.String
	}
	if ft := e.findingTextFor(ctx, p.Fingerprint); ft != "" {
		content["finding_text"] = ft
	}
	if a := p.Anchors; len(a) > 0 && json.Valid(a) {
		content["anchors"] = json.RawMessage(a)
	}
	b, ok := marshalClusterContextContent(content, "anchors")
	if !ok {
		return clusterContextSeedRow{}, false
	}
	return clusterContextSeedRow{label: truncateSeedLabel(p.Fingerprint), content: b}, true
}

// marshalClusterContextContent — map → JSONB-safe bajty s DDL size-guardom
// (CHECK octet_length(raw_result::text) <= 16777216, migrácia 000043; strop =
// agentloop.MaxEvidenceRawBytes, tá istá hodnota). Príliš veľký obsah:
// vyradiť oversized kľúč (anchors/shared_anchors — jediné potenciálne veľké
// polia) a re-marshal; stále priveľký → false (row sa preskočí). jsonbSafeEvidence
// je poistka identicality (marshaled map je vždy platné UTF-8 JSON → verbatim).
// Hash aj raw_result pochádzajú z tých istých finálnych bajtov (F-401 verbatim).
func marshalClusterContextContent(content map[string]any, oversizedKey string) ([]byte, bool) {
	b, err := json.Marshal(content)
	if err != nil {
		return nil, false
	}
	if len(b) > agentloop.MaxEvidenceRawBytes {
		delete(content, oversizedKey)
		if b, err = json.Marshal(content); err != nil {
			return nil, false
		}
	}
	if len(b) > agentloop.MaxEvidenceRawBytes {
		return nil, false // stále nad stropom → skip row (soft-fail per row)
	}
	stored, err := jsonbSafeEvidence(b)
	if err != nil {
		return nil, false
	}
	return stored, true
}

// truncateSeedLabel — label do 40 runeov (čitateľnosť Query/hint); dlhé
// fingerprinty s "…" suffixom (rovnaká kultúra ako verdictReasonClaimText).
func truncateSeedLabel(s string) string {
	const maxSeedLabelRunes = 40
	r := []rune(s)
	if len(r) <= maxSeedLabelRunes {
		return s
	}
	return string(r[:maxSeedLabelRunes]) + "…"
}

// --- finding text seed riadkov (requirement, CR-187-1 P0) -------------

// maxSeedFindings, maxSeedFindingBytes, seedFindingEllipsis — stropy finding
// textu v seed riadku (requirement): najviac 2 findings, každý ≤ 400 B
// (bajtový strop; rez len na rune hranici), orezanie signalizuje "…" suffix
// (kultúra truncateSeedLabel).
const (
	maxSeedFindings     = 2
	maxSeedFindingBytes = 400
	seedFindingEllipsis = "…"
)

// orbitFindingsEnvelope — minimálny výrez raw orbit JSON riadku: findings žijú
// pod context.findings[] (parser.go:51-66 — ParseOrbitLine mapuje presne tieto
// polia na domain.Finding). Ostatné polia raw riadku (window, summary, traceId)
// sa ignorujú — seed nesie root-cause text, nie kópiu eventu.
type orbitFindingsEnvelope struct {
	Context struct {
		Findings []struct {
			Description string `json:"description"`
			Evidence    string `json:"evidence"`
		} `json:"findings"`
	} `json:"context"`
}

// extractSeedFindingText — raw E-01 JSON → finding text pre seed riadok.
// "" (= kľúč sa vynechá) keď: raw nie je JSON; shape nemá context.findings
// (sem patrí aj `{"_unparsed_line": …}` salvage z lokipull.go:194-222); všetky
// findings bez textu. Findings sa joinujú "\n"; description + evidence na
// jednom riadku oddelené " — " (evidence sa vynechá, keď je prázdne).
func extractSeedFindingText(raw []byte) string {
	if len(raw) == 0 || !json.Valid(raw) {
		return ""
	}
	var env orbitFindingsEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ""
	}
	var lines []string
	for _, f := range env.Context.Findings {
		if len(lines) >= maxSeedFindings {
			break
		}
		text := strings.TrimSpace(f.Description)
		if evd := strings.TrimSpace(f.Evidence); evd != "" {
			if text == "" {
				text = evd
			} else {
				text += " — " + evd
			}
		}
		if text == "" {
			continue
		}
		lines = append(lines, truncateSeedFindingText(text, maxSeedFindingBytes))
	}
	return strings.Join(lines, "\n")
}

// truncateSeedFindingText — bajtový strop jedného finding textu: rez LEN na
// rune hranici (unicode/utf8 — multibyte znak sa nikdy nerozreže v strede);
// keď sa orezalo, "…" suffix je SÚČASŤ stropu (výsledok ≤ maxBytes bajtov).
func truncateSeedFindingText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes - len(seedFindingEllipsis)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + seedFindingEllipsis
}

// findingTextFor — najnovší E-01 event fingerprintu → truncated finding text
// (requirement, CR-187-1 P0). Soft-fail kultúra (zrkadlí
// dataSourceContextFor/labelValuesFor): nil repo / prázdny fingerprint / query
// chyba / not-found / raw bez findings → "" — member row potom finding_text
// NEnesie (byte-identický tvar pred #187). Query chyba NIKDY nezhodí beh ani
// seed (degradácia, nie fatal — AK-3): WARN drží ju pozorovateľnú, not-found
// je normálny stav (žiadny WARN).
func (e *investigationExecutor) findingTextFor(ctx context.Context, fingerprint string) string {
	if e.repos.Events == nil || strings.TrimSpace(fingerprint) == "" {
		return ""
	}
	ev, err := e.repos.Events.LatestByFingerprint(ctx, fingerprint)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			e.warnSeedFindingText("latest orbit event fetch zlyhal", err, fingerprint)
		}
		return ""
	}
	return extractSeedFindingText(ev.Raw)
}

// warnSeedFindingText — jednotný WARN pre soft-fail cestu finding textu
// (fetch chyba nesmie zablokovať seed; WARN drží degradáciu pozorovateľnú).
// nil logger (testy) → no-op. Rovnaký tvar ako warnDataSourceContext.
func (e *investigationExecutor) warnSeedFindingText(msg string, err error, fingerprint string) {
	if e.log == nil {
		return
	}
	e.log.Warn("seed finding text: "+msg, map[string]any{
		"err": err.Error(), "fingerprint": fingerprint,
	})
}

// createClusterContextSeedRow — E-05 insert seed riadku. Kanonické políčko:
// ID=store.NewID() (UUIDv7), Tool=cluster_context_seed, Query=prefix+label,
// Ts=UTC now, RawResult=marshaled content (už JSONB-safe + size-guarded),
// ResultHash=HashEvidence z tých istých bajtov. Vráti kanonický UUID reťazec
// (rovnaký tvar ako evidenceRecorderAdapter.Record → refetch parsovateľný).
func (e *investigationExecutor) createClusterContextSeedRow(ctx context.Context, invID pgtype.UUID, row clusterContextSeedRow) (string, error) {
	// review finding (AK-3): raw_result sa zapisuje VÝHRADNE cez kanonický
	// choke point jsonbSafeEvidence (rovnaká zmluva ako evidenceRecorderAdapter.
	// Record) — seed content je dnes validný JSON objekt (pass-through), ale
	// guard je typovaný, nie konvencia: JSON-validita ani empty sémantika sa
	// nesmie obchádzať len preto, že "producent to vie". Hash ostáva odtlačkom
	// PÔVODNÝCH bajtov (F-401 verbatim nedotknutý).
	stored, err := jsonbSafeEvidence(row.content)
	if err != nil {
		return "", err
	}
	id := store.NewID()
	if err := e.repos.Evidence.Create(ctx, store.Evidence{
		ID:              id,
		InvestigationID: invID,
		Tool:            clusterContextSeedTool,
		Query:           clusterContextQueryPrefix + row.label,
		Ts:              time.Now().UTC(),
		RawResult:       stored,
		ResultHash:      agentloop.HashEvidence(row.content),
	}); err != nil {
		return "", err
	}
	return id.String(), nil
}

// renderClusterContextHint — skeleton identicalný s m3EvidenceHint()
// (m3exit_check_test.go:261-271, overený e2e-reallm recept)
// NOTE pre-loaded + refetch_evidence inštrukcia + zoznam evidence_id +
// MANDATORY claims blok VERBATIM (near-verbatim quoting je load-bearing pre
// fuzzy match citácie; claims[] je load-bearing pre kvórum excerpt feed —
// CI evidencia 2026-09-12: claims=0 → rejected). Prázdne rows → "" (no-op).
func renderClusterContextHint(rows []clusterContextRef) string {
	if len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("NOTE: evidence for this problem is pre-loaded in the evidence store.\n")
	b.WriteString("Use tool refetch_evidence with args {\"evidence_id\": \"<id>\"} to read each stored item.\n")
	b.WriteString("Available evidence_ids:\n")
	for _, r := range rows {
		b.WriteString("- " + r.id + " (" + clusterContextSeedTool + ": " + r.label + ")\n")
	}
	b.WriteString("MANDATORY: in your final_report, every supporting fact you state must also appear in the \"claims\" array as\n")
	b.WriteString("  {\"text\": \"<near-verbatim quote of the fetched evidence text>\", \"evidence_ids\": [\"<one or more of the IDs listed above>\"]}\n")
	b.WriteString("Produce at least one claim citing an evidence_id listed above for each decisive fact — quote the fetched evidence text as close to verbatim as possible (preserve hostnames, error codes, timestamps). A final_report whose decisive facts are recorded only in hypotheses without a cited claim will be treated as unsupported.\n")
	return b.String()
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
