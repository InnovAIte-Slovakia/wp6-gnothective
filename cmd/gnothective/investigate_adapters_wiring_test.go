// CT-1 DELIVERABLE 5 — investigate adaptéry, ktoré v balíku
// ostávali bez svedka: evidence refetch, per-run MCP runner, fallback/mcp
// logger väzby a onClosed housekeeping hook. Testy sú fake-based (žiadny LLM,
// žiadna DB) — overujú chybovú cestu a logovanie, teda to, čo产品 robi pri
// výpadku závislosti.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/mcp"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestEvidenceFetcherRefetchPath — refetch_evidence musí (a) odmietnuť
// neplatné UUID a výpadok repo HLASNE (loop to modelu vráti ako refetch_error,
// takže ticho = falošná „evidence neexistuje"), (b) vrátiť uložený raw_result
// bez úpravy, (c) nil repo = chyba, nie nil/nil.
func TestEvidenceFetcherRefetchPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := store.NewID()
	raw := []byte(`{"lines":["a","b"]}`)
	srcQuery := `{service_name="report-service"}`
	repo := &ct5EvidenceRepo{gotID: id, raw: raw, query: srcQuery}

	// requirement: Fetch nesie aj zdrojovú identitu dôkazu (F-311).
	got, gotQuery, err := newEvidenceFetcher(repo).Fetch(ctx, id.String())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(got) != string(raw) {
		t.Errorf("raw_result = %s, chcem %s (bez úpravy)", got, raw)
	}
	if gotQuery != srcQuery {
		t.Errorf("sourceQuery = %q, chcem %q (F-311 zdrojová identita pre key-line view)", gotQuery, srcQuery)
	}
	if repo.gotCalls != 1 {
		t.Errorf("volaní Get = %d, chcem 1 (id sa parsuje pred repom)", repo.gotCalls)
	}

	if _, _, err := newEvidenceFetcher(nil).Fetch(ctx, id.String()); err == nil {
		t.Error("nil repo musí byť chyba (inak agent dostane prázdnu evidenciu ako úspech)")
	}
	if _, _, err := newEvidenceFetcher(repo).Fetch(ctx, "nie-uuid"); err == nil {
		t.Error("neplatné UUID musí byť chyba pred volaním repa")
	}
	if repo.gotCalls != 1 {
		t.Errorf("po zlyhanom parse volaní Get = %d, chcem stále 1", repo.gotCalls)
	}

	// ErrNotFound propaguje (nie je to tichá „prázdna evidencia").
	repo.getErr = store.ErrNotFound
	if _, _, err := newEvidenceFetcher(repo).Fetch(ctx, id.String()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("ErrNotFound musí prejsť nahor, dostali sme %v", err)
	}

	var nilFetcher *evidenceFetcherAdapter
	if _, _, err := nilFetcher.Fetch(ctx, id.String()); err == nil {
		t.Error("nil fetcher musí vrátiť chybu")
	}
}

// TestEvidenceFetcherSourceIdentityComposition — S-A (requirement)
// evidenceFetcherAdapter.Fetch vracia KOMPOZÍCIU citation.SourceIdentity(tool,
// query) — agent view (doRefetch → anchorextract.Values(sourceQuery)) tak
// kotví na rovnakej množine anchorov ako gate báza (evidenceStoreView.Get);
// raw_result ostáva bez úpravy a prázdny tool = passthrough query (pôvodné
// správanie — pokrýva TestEvidenceFetcherRefetchPath vyššie).
func TestEvidenceFetcherSourceIdentityComposition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := store.NewID()
	raw := []byte(`{"lines":["a","b"]}`)
	query := `{service_name="report-service"}`
	repo := &ct5EvidenceRepo{gotID: id, raw: raw, query: query, tool: "loki_query"}

	got, gotQuery, err := newEvidenceFetcher(repo).Fetch(ctx, id.String())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(got) != string(raw) {
		t.Errorf("raw_result = %s, chcem %s (bez úpravy)", got, raw)
	}
	wantQuery := `loki {service_name="report-service"}`
	if gotQuery != wantQuery {
		t.Errorf("sourceQuery = %q, chcem %q (S-A kompozícia tool+query)", gotQuery, wantQuery)
	}
	// Parita: Values kompozície musia niesť anchor "loki" (tool identita) —
	// anchorextract je jediný konvertor pre agenta aj gate.
	if !slices.Contains(anchorextract.Values(gotQuery), "loki") {
		t.Errorf("Values(%q) neobsahujú 'loki' (tool identita chýba v agent view)", gotQuery)
	}
}

// TestEvidenceEnvelopeDecodeParityGateAgent — S-1 (requirement) parita
// invariantu dizajnu (3) „gate báza ⊇ agent view" PO dekódovaní obálky:
// evidenceFetcherAdapter.Fetch (agent) aj evidenceStoreView.material (gate)
// dostanú TEN ISTÝ dekódovaný payload cez textutil.EnvelopeText — žiadna
// strana nevidí escapovaný JSON. Fixtúra: 60 logických riadkov, anchor „loki"
// na ZAČIATKU riadku 53 (za head-50 hranicou) — v escapovanej obálke ho `\n`
// escape zlepí na `nloki` a `\b` svcRe ho nenájde (H1), po dekódovaní áno.
func TestEvidenceEnvelopeDecodeParityGateAgent(t *testing.T) {
	lines := make([]string, 0, 60)
	for i := 1; i <= 60; i++ {
		if i == 53 {
			lines = append(lines, "loki state=broken") // anchor na začiatku riadku
			continue
		}
		lines = append(lines, fmt.Sprintf("line-%03d state=steady", i))
	}
	payload := strings.Join(lines, "\n")
	env := envelopeJSON(t, payload)
	if got := anchorextract.Anchors(env); len(got) != 0 {
		t.Fatalf("Anchors(escapovaná obálka) = %v, want prázdne (H1 dôkaz)", got)
	}

	query := `{service_name="unrelated-service"}`
	evID := store.NewID().String()
	repo := &fakeEvidenceRepo{last: &store.Evidence{
		ID: mustUUID(t, evID), RawResult: []byte(env), Query: query, Tool: "loki_query",
	}}
	ctx := context.Background()

	agentRaw, composed, err := newEvidenceFetcher(repo).Fetch(ctx, evID)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(agentRaw) != payload {
		t.Fatalf("agent view dostal %d bajtov, want dekódovaný payload %d (S-1 parita)", len(agentRaw), len(payload))
	}
	anchors := anchorextract.Values(composed)
	agentText := textutil.KeyLineAgentText(string(agentRaw), anchors, agentloop.DefaultLineTruncate, textutil.DefaultKeyLineWindow)
	if want := textutil.KeyLineAgentText(payload, anchors, agentloop.DefaultLineTruncate, textutil.DefaultKeyLineWindow); agentText != want {
		t.Fatal("agent view != KeyLineAgentText(dekódovaný payload) — geometria sa rozišla")
	}

	mat, found, err := evidenceStoreView{repo: repo}.Get(ctx, evID)
	if err != nil || !found {
		t.Fatalf("gate Get found=%v err=%v, want found=true bez chyby", found, err)
	}
	wantGate, wantCovered := textutil.KeyLineView(payload, anchors, agentloop.DefaultLineTruncate, textutil.DefaultKeyLineWindow)
	if string(mat.Raw) != wantGate {
		t.Fatalf("gate báza != KeyLineView(dekódovaný payload): got %d bajtov, want %d", len(mat.Raw), len(wantGate))
	}
	if mat.Truncated != !wantCovered {
		t.Fatalf("Truncated=%v, want %v", mat.Truncated, !wantCovered)
	}
	if !strings.Contains(string(mat.Raw), "loki state=broken") {
		t.Fatal("riadok 53 (anchor z tool identity) musí byť v gate báze — dekódovanie otvorí okno")
	}

	// gate báza ⊇ agent view: každý ne-marker riadok agenta je v báze.
	inGate := make(map[string]bool)
	for _, ln := range strings.Split(string(mat.Raw), "\n") {
		inGate[ln] = true
	}
	for _, ln := range strings.Split(agentText, "\n") {
		if strings.Contains(ln, "[truncated:") {
			continue // marker = dekorácia, nie obsah dôkazu
		}
		if !inGate[ln] {
			t.Fatalf("riadok agentského view chýba v gate báze: %q", ln)
		}
	}
}

// TestMcpToolRunnerForBindsInvestigation — bez bridge je MCP vypnutý (nil
// runner → loop vráti honest tool_error, nie panic); s bridge sa runner viaže
// PER-RUN na investigationID (inak by mcp_call log nedalo spojiť s
// vyšetrovaním).
func TestMcpToolRunnerForBindsInvestigation(t *testing.T) {
	t.Parallel()
	logged := &bytes.Buffer{}
	e := &investigationExecutor{log: invLogger{log: slog.New(slog.NewJSONHandler(logged, nil))}}
	if r := e.mcpToolRunnerFor("inv-1"); r != nil {
		t.Error("nil bridge musí dať nil runner (MCP nástroje sú vypnuté)")
	}

	e.mcpBridge = mcp.NewBridge("http://gateway.invalid", "", nil, nil, nil)
	r := e.mcpToolRunnerFor("inv-42")
	runner, ok := r.(*mcpToolsRunner)
	if !ok {
		t.Fatalf("runner = %T, chcem *mcpToolsRunner", r)
	}
	if runner.investigationID != "inv-42" {
		t.Errorf("investigationID = %q, chcem inv-42", runner.investigationID)
	}

	// Ne-MCP nástroj: honest error bez paniky a bez bridge volania.
	if _, err := runner.Run(t.Context(), "loki_query", nil); err == nil {
		t.Error("ne-MCP nástroj musí vrátiť chybu (T-309 scope: MCP only)")
	} else if !strings.Contains(err.Error(), "loki_query") {
		t.Errorf("chyba musí meneť nástroj: %v", err)
	}
}

// TestFallbackAndMcpLoggerBindings — fallback_used a MCP WARN musia niesť
// väzbu na investigáciu/variant (bez nej je prepínanie modelov na linke
// nezistiťné); nil logger = ticho, ale NIE panic (recorder je v hot ceste).
func TestFallbackAndMcpLoggerBindings(t *testing.T) {
	t.Parallel()
	logs := &bytes.Buffer{}
	log := invLogger{log: slog.New(slog.NewJSONHandler(logs, nil))}

	rec := fallbackEventRecorder{log: log, investigationID: "inv-7", collector: newFallbackCollector()}
	rec.RecordFallback(t.Context(), "lead", "glm-5.3", "ornith-1.5", "timeout")

	var ev map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &ev); err != nil {
		t.Fatalf("log nie je JSON: %v (%s)", err, logs)
	}
	if ev["level"] != "WARN" || ev["msg"] != "fallback_used" {
		t.Errorf("fallback event = %v/%v, chcem WARN fallback_used", ev["level"], ev["msg"])
	}
	// invLogger rozkladá kv priamo do záznamu (žiadny obal "data") — inak by
	// sa na linke nedalo filtrovať podľa investigation_id.
	if ev["from"] != "glm-5.3" || ev["to"] != "ornith-1.5" || ev["reason"] != "timeout" ||
		ev["investigation_id"] != "inv-7" {
		t.Errorf("fallback údaje = %v, chcem from/to/reason/investigation_id", ev)
	}
	// review finding (#218 nález 4/AK-4): ten istý prepín ide aj do per-run kolektora
	// (shape); WARN tvar ostáva nezmenený (bez role v logu).
	var collected []fallbackEvent
	if err := json.Unmarshal(rec.collector.usedJSON(), &collected); err != nil {
		t.Fatalf("collector JSON: %v", err)
	}
	if len(collected) != 1 || collected[0].AgentRole != "lead" ||
		collected[0].From != "glm-5.3" || collected[0].To != "ornith-1.5" ||
		collected[0].Reason != "timeout" || collected[0].TS == "" {
		t.Fatalf("collector = %+v, chcem jeden záznam {agent_role,from,to,reason,ts}", collected)
	}

	logs.Reset()
	mcpLoggerAdapter{log: log}.Warn("mcp fallback", map[string]any{"tool": "web_search"})
	if !strings.Contains(logs.String(), "web_search") {
		t.Errorf("mcp WARN musí preposlať kv, log: %s", logs)
	}

	fallbackEventRecorder{}.RecordFallback(t.Context(), "lead", "a", "b", "c")
	mcpLoggerAdapter{}.Warn("tichá vetva", nil)
	logs.Reset()
	fallbackEventRecorder{}.RecordFallback(t.Context(), "lead", "a", "b", "c")
	if logs.Len() != 0 {
		t.Errorf("nil logger nesmie nič písať: %s", logs)
	}
}

// TestOnClosedMaterializeHookLogujeVetvy — F-401: excerpty sa musia
// materializovať pred retention mazaním; žiadna vetva nesmie zabiť stavový
// stroj (OnClosed je best-effort), ale musí ostať viditeľná.
func TestOnClosedMaterializeHookLogujeVetvy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	invID := store.NewID()

	// nil repo = tichý skip (žiadny evidence store = nič materializovať).
	logs := &bytes.Buffer{}
	onClosedMaterialize(store.Repos{}, invLogger{log: slog.New(slog.NewJSONHandler(logs, nil))})(ctx, invID.String())
	if logs.Len() != 0 {
		t.Errorf("bez evidence repa ticho, dostali sme %s", logs)
	}

	cases := []struct {
		name      string
		id        string
		repo      store.EvidenceRepository
		wantLevel string
		wantMsg   string
	}{
		{"neplatne_id", "bad", &ct5EvidenceRepo{}, "WARN", "neplatné investigation id"},
		{"chyba_materializacie", invID.String(), &ct5EvidenceRepo{matErr: errors.New("db down")}, "ERROR", "materializácia excerptov zlyhala"},
		{"report_este_neexistuje", invID.String(), &ct5EvidenceRepo{matFound: false}, "WARN", "report riadok neexistuje"},
		{"uspech", invID.String(), &ct5EvidenceRepo{matFound: true}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			onClosedMaterialize(store.Repos{Evidence: tc.repo},
				invLogger{log: slog.New(slog.NewJSONHandler(buf, nil))})(ctx, tc.id)

			if tc.wantLevel == "" {
				if buf.Len() != 0 {
					t.Fatalf("úspešná materializácia sa nesmie logovať: %s", buf)
				}
				return
			}
			out := buf.String()
			if !strings.Contains(out, tc.wantLevel) || !strings.Contains(out, tc.wantMsg) {
				t.Fatalf("log = %s, chcem %s s %q", out, tc.wantLevel, tc.wantMsg)
			}
			if !strings.Contains(out, "investigation_id") {
				t.Errorf("každá vetva musí niesť investigation_id: %s", out)
			}
		})
	}
}

// TestOnClosedMaterializeAbandonsActiveHypotheses — review finding #218 nález 7: po
// uzavretí investigácie (report existuje = investigácia ostáva closed) sa
// každá ACTIVE hypotéza prepne na ABANDONED s reason textom; ostatné statusy
// ostávajú nedotknuté a poradie/ID riadkov sa zachová (UpsertAll odvodzuje ord
// z indexu slice — reorder = strata riadku). Úspech sa neloguje (best-effort
// hook, rovnaká konvencia ako materializácia).
func TestOnClosedMaterializeAbandonsActiveHypotheses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	invID := store.NewID()

	activeID, provenID, elimID := store.NewID(), store.NewID(), store.NewID()
	rows := []store.Hypothesis{
		{ID: activeID, InvestigationID: invID, Ord: 1, Text: "H1 survivor", Status: agentloop.StatusActive},
		{ID: provenID, InvestigationID: invID, Ord: 2, Text: "H2 proven", Status: agentloop.StatusProven,
			Reason: store.Text("pôvodný dôvod")},
		{ID: elimID, InvestigationID: invID, Ord: 3, Text: "H3 eliminated", Status: agentloop.HypothesisStatusEliminated},
	}
	hyp := &fakeHypothesisRepo{listRows: rows}
	logs := &bytes.Buffer{}
	onClosedMaterialize(store.Repos{
		Evidence:   &ct5EvidenceRepo{matFound: true},
		Hypotheses: hyp,
	}, invLogger{log: slog.New(slog.NewJSONHandler(logs, nil))})(ctx, invID.String())

	if hyp.upsertCalls != 1 {
		t.Fatalf("UpsertAll volaný %d×, očakávam 1", hyp.upsertCalls)
	}
	if hyp.lastInvID != invID {
		t.Fatalf("UpsertAll investigation id = %v, očakávam %v", hyp.lastInvID, invID)
	}
	if len(hyp.lastRows) != len(rows) {
		t.Fatalf("UpsertAll riadkov = %d, očakávam %d (ord law: bez filtrovania)", len(hyp.lastRows), len(rows))
	}
	// Poradie slice = ord: ID na pozícii sa nesmie zmeniť (inak by stav
	// pristál na cudzom ord).
	for i := range rows {
		if hyp.lastRows[i].ID != rows[i].ID {
			t.Fatalf("poradie sa zmenilo na %d: id=%v, očakávam %v", i, hyp.lastRows[i].ID, rows[i].ID)
		}
	}
	if got := hyp.lastRows[0]; got.Status != agentloop.StatusAbandoned ||
		got.Reason.String != hypothesisReasonAbandonedOnClose || !got.Reason.Valid {
		t.Fatalf("ACTIVE riadok = %q/%q, očakávam ABANDONED s reason textom", got.Status, got.Reason.String)
	}
	if got := hyp.lastRows[1]; got.Status != agentloop.StatusProven || got.Reason.String != "pôvodný dôvod" {
		t.Fatalf("PROVEN riadok sa nesmie meniť: %q/%q", got.Status, got.Reason.String)
	}
	if got := hyp.lastRows[2]; got.Status != agentloop.HypothesisStatusEliminated {
		t.Fatalf("ELIMINATED riadok sa nesmie meniť: %q", got.Status)
	}
	if logs.Len() != 0 {
		t.Errorf("úspešné prepnutie ABANDONED sa nesmie logovať: %s", logs)
	}
}

// TestOnClosedMaterializeAbandonBranches — review finding #218 nález 7 chybové a
// "nič-na-prácu" vetvy: report chýba (failed reklasifikácia) sa hypotéz
// NEDOTÝKA (failed nie je uzavretie rozhodnutím); bez ACTIVE riadku sa
// nezapisuje; List aj Upsert chyba sú best-effort (ERROR log, žiadna panika).
func TestOnClosedMaterializeAbandonBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	invID := store.NewID()

	t.Run("report_chyba_failed_vetva_nedotyka_hypotez", func(t *testing.T) {
		hyp := &fakeHypothesisRepo{listRows: []store.Hypothesis{
			{ID: store.NewID(), InvestigationID: invID, Ord: 1, Text: "H1", Status: agentloop.StatusActive},
		}}
		buf := &bytes.Buffer{}
		// matFound=false → reportMissingMarkFailed; Reports/Investigations nil
		// → WARN a return (žiadna DB práca nad hypotézami).
		onClosedMaterialize(store.Repos{
			Evidence:   &ct5EvidenceRepo{matFound: false},
			Hypotheses: hyp,
		}, invLogger{log: slog.New(slog.NewJSONHandler(buf, nil))})(ctx, invID.String())
		if hyp.upsertCalls != 0 {
			t.Fatalf("failed reklasifikácia nesmie prepínať hypotézy (upsertCalls=%d)", hyp.upsertCalls)
		}
		if !strings.Contains(buf.String(), "report riadok neexistuje") {
			t.Errorf("očakávam WARN report_missing: %s", buf)
		}
	})

	t.Run("ziadna_active_ziadny_zapis", func(t *testing.T) {
		hyp := &fakeHypothesisRepo{listRows: []store.Hypothesis{
			{ID: store.NewID(), InvestigationID: invID, Ord: 1, Text: "H1", Status: agentloop.StatusProven},
			{ID: store.NewID(), InvestigationID: invID, Ord: 2, Text: "H2", Status: agentloop.StatusUnresolved},
		}}
		buf := &bytes.Buffer{}
		onClosedMaterialize(store.Repos{
			Evidence:   &ct5EvidenceRepo{matFound: true},
			Hypotheses: hyp,
		}, invLogger{log: slog.New(slog.NewJSONHandler(buf, nil))})(ctx, invID.String())
		if hyp.upsertCalls != 0 {
			t.Fatalf("bez ACTIVE riadku sa nesmie zapisovať (upsertCalls=%d)", hyp.upsertCalls)
		}
		if buf.Len() != 0 {
			t.Errorf("idempotentný hook bez zmeny nesmie logovať: %s", buf)
		}
	})

	t.Run("list_error", func(t *testing.T) {
		hyp := &fakeHypothesisRepo{listErr: errors.New("db down")}
		buf := &bytes.Buffer{}
		onClosedMaterialize(store.Repos{
			Evidence:   &ct5EvidenceRepo{matFound: true},
			Hypotheses: hyp,
		}, invLogger{log: slog.New(slog.NewJSONHandler(buf, nil))})(ctx, invID.String())
		if hyp.upsertCalls != 0 {
			t.Fatalf("List chyba nesmie viesť k UpsertAll (upsertCalls=%d)", hyp.upsertCalls)
		}
		if out := buf.String(); !strings.Contains(out, "ERROR") || !strings.Contains(out, "načítanie hypotéz zlyhalo") {
			t.Fatalf("očakávam ERROR načítanie hypotéz zlyhalo: %s", out)
		}
	})

	t.Run("upsert_error", func(t *testing.T) {
		hyp := &fakeHypothesisRepo{
			listRows: []store.Hypothesis{
				{ID: store.NewID(), InvestigationID: invID, Ord: 1, Text: "H1", Status: agentloop.StatusActive},
			},
			upsertErr: errors.New("db down"),
		}
		buf := &bytes.Buffer{}
		onClosedMaterialize(store.Repos{
			Evidence:   &ct5EvidenceRepo{matFound: true},
			Hypotheses: hyp,
		}, invLogger{log: slog.New(slog.NewJSONHandler(buf, nil))})(ctx, invID.String())
		if hyp.upsertCalls != 1 {
			t.Fatalf("UpsertAll volaný %d×, očakávam 1 pokus", hyp.upsertCalls)
		}
		if out := buf.String(); !strings.Contains(out, "ERROR") || !strings.Contains(out, "zápis ABANDONED hypotéz zlyhal") {
			t.Fatalf("očakávam ERROR zápis ABANDONED: %s", out)
		}
	})
}

// ct5EvidenceRepo — evidenciálny fake s riaditeľnými vetvami (Get/Materialize).
type ct5EvidenceRepo struct {
	store.EvidenceRepository

	gotID    pgtype.UUID
	gotCalls int
	raw      []byte
	query    string
	tool     string // S-A (requirement): kanonické meno nástroja dôkazu
	getErr   error

	matFound bool
	matErr   error
	matIDs   []pgtype.UUID
}

func (r *ct5EvidenceRepo) Get(_ context.Context, id pgtype.UUID) (store.Evidence, error) {
	r.gotCalls++
	r.gotID = id
	if r.getErr != nil {
		return store.Evidence{}, r.getErr
	}
	return store.Evidence{ID: id, RawResult: r.raw, Query: r.query, Tool: r.tool}, nil
}

func (r *ct5EvidenceRepo) MaterializeExcerpts(_ context.Context, id pgtype.UUID) (bool, error) {
	r.matIDs = append(r.matIDs, id)
	if r.matErr != nil {
		return false, r.matErr
	}
	return r.matFound, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
