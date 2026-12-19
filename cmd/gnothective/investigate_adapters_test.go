package main

// investigate_adapters_test.go — čisté (bez DB) testy wiretových adaptérov
// (dispatch F Step 8, requirements; #32/#33). wiring-only
// adaptér = mapovanie polí + nevyhnutná ochrana zápisu (DS-08 truncácia,
// jsonb-safe obálka, 000008 NOT NULL stĺpce). Overujeme IBA mapovanie +
// invarianty, nie store integráciu (tá je v repo_* testoch, docker-gated).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/reportgen"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- fake store repository (cmd-level, len metódy ktoré adaptér volá) ------

// fakeDeadLetterRepo — fake store.DeadLetterRepository; Create zachytí posledný
// riadok a vráti nakonfigurovanú chybu (error-propagation test).
type fakeDeadLetterRepo struct {
	last   *store.DeadLetter
	create error
}

func (r *fakeDeadLetterRepo) Create(_ context.Context, dl store.DeadLetter) error {
	r.last = &dl
	return r.create
}
func (r *fakeDeadLetterRepo) Get(context.Context, pgtype.UUID) (store.DeadLetter, error) {
	return store.DeadLetter{}, nil
}
func (r *fakeDeadLetterRepo) UpdateAttempts(context.Context, pgtype.UUID, int32, string) error {
	return nil
}
func (r *fakeDeadLetterRepo) ListRecent(context.Context, int32) ([]store.DeadLetter, error) {
	return nil, nil
}
func (r *fakeDeadLetterRepo) Delete(context.Context, pgtype.UUID) error { return nil }

// TestDLQSinkAdapterMapsEntry — DeadLetterEntry → store.DeadLetter: všetky
// polia (entity_type, entity_id, reason, payload, failed_at, attempts) sa
// prenesú; ID je vygenerované (non-zero); chyba repo sa propaguje (manager ju
// zaloguje a NEpropaguje ďalej — best-effort, adaptér ju nesmie prehltnúť).
func TestDLQSinkAdapterMapsEntry(t *testing.T) {
	wantErr := errors.New("db: write failed")
	repo := &fakeDeadLetterRepo{create: wantErr}
	a := &dlqSinkAdapter{repo: repo}

	invID := store.NewID().String()
	entry := investigate.DeadLetterEntry{
		EntityType: "investigation",
		EntityID:   invID,
		Reason:     investigate.StallReasonBudgetTokens,
		Payload:    []byte(`{"id":"` + invID + `"}`),
		FailedAt:   time.Date(2026, 9, 10, 1, 2, 3, 0, time.UTC),
		Attempts:   3,
	}
	err := a.WriteDLQ(context.Background(), entry)
	if !errors.Is(err, wantErr) {
		t.Fatalf("WriteDLQ err = %v, očakávam propagáciu chyby repo (%v)", err, wantErr)
	}
	got := repo.last
	if got == nil {
		t.Fatal("Create nebol volaný — adaptér prehltol chybu (best-effort porušený)")
	}
	if got.ID == (pgtype.UUID{}) {
		t.Fatal("DLQ id nie je vygenerované (UUIDv7)")
	}
	if got.EntityType != "investigation" || got.EntityID != invID {
		t.Fatalf("entity mapovanie = %q/%q, očakávam investigation/%s", got.EntityType, got.EntityID, invID)
	}
	if got.Reason != string(investigate.StallReasonBudgetTokens) {
		t.Fatalf("reason = %q, očakávam %q", got.Reason, string(investigate.StallReasonBudgetTokens))
	}
	if string(got.Payload) != string(entry.Payload) {
		t.Fatalf("payload = %q, očakávam %q", got.Payload, entry.Payload)
	}
	if got.Attempts != 3 || !got.FailedAt.Equal(entry.FailedAt) {
		t.Fatalf("attempts/failed_at = %d/%v, očakávam 3/%v", got.Attempts, got.FailedAt, entry.FailedAt)
	}
}

// fakeEvidenceRepo — fake store.EvidenceRepository; Create zachytí riadok;
// rows vracia ListByInvestigation (requirement data_coverage test z fake riadkov).
// byID — review finding S4: per-id riadky pre scoping testy
// (EvidenceFullBacked) bez závislosti na jedinom poslednom Create.
type fakeEvidenceRepo struct {
	last   *store.Evidence
	rows   []store.Evidence
	byID   map[pgtype.UUID]store.Evidence
	getErr error // simulácia store chyby (DB down) pre gate test
}

func (r *fakeEvidenceRepo) Create(_ context.Context, ev store.Evidence) error {
	r.last = &ev
	return nil
}
func (r *fakeEvidenceRepo) Get(_ context.Context, id pgtype.UUID) (store.Evidence, error) {
	if r.getErr != nil {
		return store.Evidence{}, r.getErr
	}
	if ev, ok := r.byID[id]; ok {
		return ev, nil
	}
	if r.last != nil && r.last.ID == id {
		return *r.last, nil
	}
	return store.Evidence{}, store.ErrNotFound
}
func (r *fakeEvidenceRepo) ListByInvestigation(_ context.Context, _ pgtype.UUID) ([]store.Evidence, error) {
	return r.rows, nil
}
func (r *fakeEvidenceRepo) Delete(context.Context, pgtype.UUID) error { return nil }
func (r *fakeEvidenceRepo) DeleteOlderThan(context.Context, time.Time, int32) (int64, error) {
	return 0, nil
}
func (r *fakeEvidenceRepo) MaterializeExcerpts(context.Context, pgtype.UUID) (bool, error) {
	return true, nil
}

// TestEvidenceRecorderAdapterHashTruncatePreInsert — DS-08 app-level guardrail:
// ResultHash = sha256:<hex> pôvodného (pre-truncation) obsahu (verbatim odtlačok
// celku, F-401). Od review finding (D1): payload ≤ 16 MiB sa ukladá CELÝ
// (žiadna obálka) — orezanie patrí až renderu; obálka je len anomália > 16 MiB
// a hash sa vždy počíta z ORIGINÁLU, nie z obálky.
func TestEvidenceRecorderAdapterHashTruncatePreInsert(t *testing.T) {
	// (a) 300 KiB — nad starým 256 KiB stropom, pod novým 16 MiB guardrailom:
	//     uloží sa plný payload (non-JSON vstup → {"text":...} obal, bajty plné).
	t.Run("mid_payload_stored_full", func(t *testing.T) {
		invID := store.NewID().String()
		repo := &fakeEvidenceRepo{}
		rec := newEvidenceRecorder(repo, nil, invID, nilLogger())

		big := make([]byte, 300*1024)
		for i := range big {
			big[i] = byte('a' + (i % 26))
		}
		origHash := hexSum(big)

		eid, err := rec.Record(context.Background(), "loki_query", "q1", time.Now(), big)
		if err != nil {
			t.Fatalf("Record: %v", err)
		}
		if _, perr := store.ParseUUID(eid); perr != nil {
			t.Fatalf("evidence_id %q nie je UUID: %v", eid, perr)
		}
		got := repo.last
		if got == nil {
			t.Fatal("Create nevolaný")
		}
		if got.ResultHash != origHash {
			t.Fatalf("result_hash = %s, očakávam verbatim hash originálu %s", got.ResultHash, origHash)
		}
		if len(got.RawResult) <= 262144 {
			t.Fatalf("RawResult %d bajtov — plný 300 KiB payload sa neuložil", len(got.RawResult))
		}
		if strings.Contains(string(got.RawResult), "_truncated") {
			t.Fatal("mid-range payload nesie _truncated obálku — orezanie patrí až renderu")
		}
		if !json.Valid(got.RawResult) {
			t.Fatal("RawResult nie je platné JSON (jsonb-safe)")
		}
		var wrap struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(got.RawResult, &wrap); err != nil {
			t.Fatalf("jsonb obal sa nedá dekódovať: %v", err)
		}
		if wrap.Text != string(big) {
			t.Fatalf("uložený text nie je plný originál: %d vs %d bajtov", len(wrap.Text), len(big))
		}
		if got.InvestigationID.String() != invID {
			t.Fatalf("investigation_id = %s, očakávam %s", got.InvestigationID.String(), invID)
		}
	})

	// (b) > 16 MiB — anomália nad guardrailom: DS-08 obálka
	//     (_truncated/original_bytes/payload_head), hash stále odtlačok originálu.
	t.Run("over_guardrail_envelope", func(t *testing.T) {
		invID := store.NewID().String()
		repo := &fakeEvidenceRepo{}
		rec := newEvidenceRecorder(repo, nil, invID, nilLogger())

		huge := make([]byte, agentloop.MaxEvidenceRawBytes+1024*1024) // 17 MiB
		for i := range huge {
			huge[i] = byte('a' + (i % 26))
		}
		origHash := hexSum(huge)

		if _, err := rec.Record(context.Background(), "orbit_executions", "q2", time.Now(), huge); err != nil {
			t.Fatalf("Record: %v", err)
		}
		got := repo.last
		if got == nil {
			t.Fatal("Create nevolaný")
		}
		if got.ResultHash != origHash {
			t.Fatalf("result_hash = %s, očakávam verbatim hash originálu %s", got.ResultHash, origHash)
		}
		if len(got.RawResult) > agentloop.MaxEvidenceRawBytes {
			t.Fatalf("RawResult %d bajtov > guardrail %d (DB CHECK by zamietol)",
				len(got.RawResult), agentloop.MaxEvidenceRawBytes)
		}
		var env struct {
			Truncated     bool   `json:"_truncated"`
			OriginalBytes int    `json:"original_bytes"`
			PayloadHead   string `json:"payload_head"`
		}
		if err := json.Unmarshal(got.RawResult, &env); err != nil {
			t.Fatalf("obálka nie je platné JSON: %v", err)
		}
		if !env.Truncated || env.OriginalBytes != len(huge) {
			t.Fatalf("obálka: _truncated=%v original_bytes=%d, want true/%d", env.Truncated, env.OriginalBytes, len(huge))
		}
		if env.PayloadHead == "" {
			t.Fatal("payload_head prázdny — hlava pôvodného obsahu sa nezachovala")
		}
	})
}

// TestJsonbSafeEvidenceEmptyStamp — requirement: každý syntakticky prázdny
// payload sa pri zápise normalizuje na kanonický stamp {"text":"","empty":true}
// (storage stamp choke point, Frozen Spec v2 bod 2).
func TestJsonbSafeEvidenceEmptyStamp(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
	}{
		{"empty bytes", []byte("")},
		{"whitespace", []byte("  \n\t ")},
		{"empty array", []byte("[]")},
		{"empty object", []byte("{}")},
		{"json null", []byte("null")},
		{"text shell", []byte(`{"text":""}`)},
		{"text shell blank", []byte(`{"text":"  "}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jsonbSafeEvidence(tc.in)
			if err != nil {
				t.Fatalf("jsonbSafeEvidence: %v", err)
			}
			if string(got) != citation.EmptyEvidenceStamp {
				t.Fatalf("stored = %q, want kanonický stamp %q", got, citation.EmptyEvidenceStamp)
			}
		})
	}
}

// TestJsonbSafeEvidenceNonEmptyVerbatim — neprázdne payloady: platné JSON
// verbatim, ne-JSON text do {"text":...} obálky (pôvodné správanie nedotknuté,
// Frozen Spec v2 bod 2).
func TestJsonbSafeEvidenceNonEmptyVerbatim(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"valid json verbatim", []byte(`{"a":1}`), `{"a":1}`},
		{"text shell with content verbatim", []byte(`{"text":"abc"}`), `{"text":"abc"}`},
		{"plain text wrapped", []byte("connection refused"), `{"text":"connection refused"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jsonbSafeEvidence(tc.in)
			if err != nil {
				t.Fatalf("jsonbSafeEvidence: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("stored = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestEvidenceRecorderAdapterEmptyStampHashOriginal — Record-path: prázdny
// raw_result sa uloží ako kanonický stamp, ale ResultHash zostáva odtlačkom
// PÔVODNÝCH (pred-normalizačných) bajtov (F-401 verbatim; Frozen Spec v2
// bod 2 — original-bytes hash nedotknutý).
func TestEvidenceRecorderAdapterEmptyStampHashOriginal(t *testing.T) {
	invID := store.NewID().String()
	repo := &fakeEvidenceRepo{}
	rec := newEvidenceRecorder(repo, nil, invID, nilLogger())

	raw := []byte("")
	origHash := hexSum(raw)
	if _, err := rec.Record(context.Background(), "loki_query", "q-empty", time.Now(), raw); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got := repo.last
	if got == nil {
		t.Fatal("Create nevolaný")
	}
	if string(got.RawResult) != citation.EmptyEvidenceStamp {
		t.Fatalf("RawResult = %q, want kanonický stamp %q", got.RawResult, citation.EmptyEvidenceStamp)
	}
	if got.ResultHash != origHash {
		t.Fatalf("result_hash = %s, očakávam verbatim hash PÔVODNÝCH (prázdnych) bajtov %s", got.ResultHash, origHash)
	}
}

// TestJsonbSafeEvidenceCitableAbsencePassthrough — requirement: citovateľná
// prázdna obálka (absence report s obsahom + empty=true — IsCitableEmpty) sa
// ukladá VERBATIM; kanonický stamp by zahodil porovnávaciu bázu gate. Plain
// necitovateľné tvary ostávajú na stampe (piny vyššie, nedotknuté).
func TestJsonbSafeEvidenceCitableAbsencePassthrough(t *testing.T) {
	in := []byte(`{"text":"0 entries for {service_name=\"x\"} from 1h","empty":true}`)
	if !citation.IsEmptyEvidence(in) {
		t.Fatal("predpoklad testu: citovateľná obálka je pre IsEmptyEvidence prázdny tvar")
	}
	if !citation.IsCitableEmpty(in) {
		t.Fatal("predpoklad testu: absence report je citovateľný tvar")
	}
	got, err := jsonbSafeEvidence(in)
	if err != nil {
		t.Fatalf("jsonbSafeEvidence: %v", err)
	}
	if string(got) != string(in) {
		t.Fatalf("stored = %q, want verbatim %q (stamp by zahodil absence text)", got, in)
	}
}

// TestLokiQueryZeroRowsCitableForm — requirement S2b (handler-level)
// loki_query s NULOVÝM počtom výsledkových riadkov serializuje citovateľnú
// prázdnu formu (absence report) namiesto holého prázdna — "text" echo query
// aj okna VERBATIM tak, ako ich agent poslal; "empty":true. Record path ju
// uloží VERBATIM (S2a IsCitableEmpty passthrough) a ResultHash ostáva
// odtlačkom formy (F-401: forma JE tool output). Model: S2a test vzor.
func TestLokiQueryZeroRowsCitableForm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/loki/api/v1/labels" { // P-1: label help fetch — prázdny tenant
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/loki/api/v1/label/") {
			// E5 (addendum S4): selector-scoped label help pri
			// prázdnom výsledku — prázdny tenant vracia žiadne hodnoty, blok sa
			// vynechá a forma ostáva bez helpu (rovnaké očakávania nižšie).
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
			return
		}
		if r.URL.Path != "/loki/api/v1/query_range" {
			t.Fatalf("loki path = %q, očakávam /loki/api/v1/query_range", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
	}))
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-s2b",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	cases := []struct {
		name  string
		query string
		from  any
		to    any
		text  string // text obálky BEZ hint bloku (note 10866 nudge)
	}{
		{
			name:  "query+okno verbatim",
			query: `{service_name="x"} |= "boom"`,
			from:  "1h",
			to:    "30m",
			text:  `0 entries for {service_name="x"} |= "boom" in from 1h to 30m`,
		},
		{
			name:  "iba from (čiastočné okno)",
			query: "q-no-to",
			from:  "2h",
			text:  "0 entries for q-no-to in from 2h",
		},
		{
			name:  "bez okna (fallback tvar)",
			query: "q-no-window",
			text:  "0 entries for q-no-window",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"query": tc.query}
			if tc.from != nil {
				args["from"] = tc.from
			}
			if tc.to != nil {
				args["to"] = tc.to
			}
			out, err := r.Run(context.Background(), toolLokiQuery, args)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			// STAGE C: prázdny obs výsledok spúšťa AUTOMATICKÉ merané
			// porovnanie (default okno 6h); kontrolné okno je prázdne, takže text
			// obálky nesie meraný TAIL hint namiesto pôvodného nudge riadku.
			var env citableEmptyPayload
			if err := json.Unmarshal([]byte(out), &env); err != nil {
				t.Fatalf("citovateľná forma nie je JSON: %v", err)
			}
			if !strings.HasPrefix(env.Text, tc.text+"\n") {
				t.Fatalf("text obálky = %q, čakám prefix %q", env.Text, tc.text)
			}
			if !strings.Contains(env.Text, citation.HintLinePrefix+"baseline no samples ") {
				t.Fatalf("prázdna forma nemá meraný tail hint: %q", env.Text)
			}
			if strings.Contains(out, baselineNudgeLinePin) {
				t.Fatalf("nudge sa nesmie skladať pri auto-porovnaní: %q", out)
			}
			want := out
			var doc map[string]any
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("citovateľná forma nie je JSON: %v", err)
			}
			if s, _ := doc["text"].(string); s == "" {
				t.Fatalf("text prázdny: %v", doc)
			}
			if doc["empty"] != true {
				t.Fatalf("empty = %v, očakávam true", doc["empty"])
			}
			if !citation.IsCitableEmpty([]byte(out)) {
				t.Fatal("forma musí byť citovateľná (IsCitableEmpty)")
			}
			// Record path: uloženie VERBATIM + hash = odtlačok formy (F-401)
			// MÍNUS hint metadata (stripHintPayload projekcia).
			repo := &fakeEvidenceRepo{}
			rec := newEvidenceRecorder(repo, nil, store.NewID().String(), nilLogger())
			if _, err := rec.Record(context.Background(), toolLokiQuery, tc.query, time.Now(), []byte(out)); err != nil {
				t.Fatalf("Record: %v", err)
			}
			got := repo.last
			if got == nil || string(got.RawResult) != want {
				t.Fatalf("RawResult = %v, want verbatim formu %q", got, want)
			}
			hintFree := citableEmptyEnvelope(tc.text)
			if got.ResultHash != hexSum([]byte(hintFree)) {
				t.Fatalf("result_hash = %s, očakávam hash hint-free formy %s", got.ResultHash, hexSum([]byte(hintFree)))
			}
			if string(got.RawResult) == citation.EmptyEvidenceStamp {
				t.Fatal("forma nesmie byť prepísaná kanonickým stampom (S2a passthrough)")
			}
		})
	}
}

// TestPromQueryZeroRowsCitableForm — S-C (requirement, trieda V)
// prom_query s nulovým výsledkom serializuje citovateľnú prázdnu formu
// {"text":"0 series for <query>","empty":true} (zdieľaný builder
// citableEmptyEnvelope — generalizácia S2b mimo loki_query); Record path ju
// uloží VERBATIM (IsCitableEmpty passthrough). Neprázdny výsledok ostáva
// nezmenený (žiadna obálka).
func TestPromQueryZeroRowsCitableForm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/metadata" { // P-1: žiadna zhoda
			_, _ = w.Write([]byte(`{"status":"success","data":{}}`))
			return
		}
		if r.URL.Query().Get("query") == "up" {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up","job":"node"},"values":[[1791920654,"1"]]}]}}`))
	}))
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-sc-prom",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	t.Run("prázdny výsledok → citovateľná forma", func(t *testing.T) {
		out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up"})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		// P-1: neznáma menina (prázdna metadata data mapa) →
		// TAIL help riadok "(unavailable)" VNÚTRI text poľa obálky.
		// STAGE C: default-on auto-porovnanie (prázdne kontrolné
		// okno) pridáva meraný tail hint NAMIESTO pôvodného nudge riadku.
		var env citableEmptyPayload
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("obálka sa nedá parsovať: %v", err)
		}
		if !strings.HasPrefix(env.Text, "0 series for up\n") {
			t.Fatalf("text obálky = %q, čakám prefix \"0 series for up\"", env.Text)
		}
		if !strings.Contains(env.Text, "\nmetric help: up: (unavailable)") {
			t.Fatalf("text obálky nemá metric help riadok: %q", env.Text)
		}
		if !strings.Contains(env.Text, citation.HintLinePrefix+"baseline no samples ") {
			t.Fatalf("prázdna forma nemá meraný tail hint: %q", env.Text)
		}
		if strings.Contains(out, baselineNudgeLinePin) {
			t.Fatalf("nudge sa nesmie skladať pri auto-porovnaní: %q", out)
		}
		want := out
		if !citation.IsCitableEmpty([]byte(out)) {
			t.Fatal("forma musí byť citovateľná (IsCitableEmpty)")
		}
		// Record path: uloženie VERBATIM + hash = odtlačok formy (F-401).
		repo := &fakeEvidenceRepo{}
		rec := newEvidenceRecorder(repo, nil, store.NewID().String(), nilLogger())
		if _, err := rec.Record(context.Background(), toolPromQuery, "up", time.Now(), []byte(out)); err != nil {
			t.Fatalf("Record: %v", err)
		}
		got := repo.last
		if got == nil || string(got.RawResult) != want {
			t.Fatalf("RawResult = %v, want verbatim formu %q", got, want)
		}
		if string(got.RawResult) == citation.EmptyEvidenceStamp {
			t.Fatal("forma nesmie byť prepísaná kanonickým stampom (passthrough)")
		}
	})

	t.Run("neprázdny výsledok → beze zmeny (žiadna obálka)", func(t *testing.T) {
		out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "node_up"})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if out == "" || strings.Contains(out, `"empty":true`) {
			t.Fatalf("neprázdny výsledok = %q, očakávam plain render bez obálky", out)
		}
		if !strings.Contains(out, "up") || !strings.Contains(out, "job=node") {
			t.Fatalf("neprázdny výsledok = %q, očakávam vzorku série", out)
		}
		if citation.IsCitableEmpty([]byte(out)) {
			t.Fatal("neprázdny výsledok nesmie byť citovateľná prázdna forma")
		}
	})
}

// TestCitableEmptyFormsStoragePassthrough — S-C (requirement): VŠETKY
// per-tool citovateľné prázdne formy spĺňajú IsCitableEmpty → storage choke
// point (jsonbSafeEvidence) ich ukladá VERBATIM, nie kanonický stamp
// (#186 behavior rozšírené na triedu V).
func TestCitableEmptyFormsStoragePassthrough(t *testing.T) {
	forms := []string{
		`{"text":"0 entries for {app=\"foo\"} in from 1h","empty":true}`,           // loki_query (S2b)
		`{"text":"0 series for up","empty":true}`,                                  // prom_query
		`{"text":"0 spans for deadbeef","empty":true}`,                             // tempo_trace
		`{"text":"0 spans for service.name=frontend && duration>1s","empty":true}`, // tempo_search query mód
		`{"text":"tag service.name has no values","empty":true}`,                   // tempo_search tag mód
		`{"text":"tag has no values","empty":true}`,                                // tempo_search tags mód
		`{"text":"empty run history for loki-error-focus","empty":true}`,           // orbit_executions
		`{"text":"label namespace has no values","empty":true}`,                    // loki_label_values
	}
	for _, form := range forms {
		if !citation.IsCitableEmpty([]byte(form)) {
			t.Fatalf("forma %q nespĺňa IsCitableEmpty", form)
		}
		got, err := jsonbSafeEvidence([]byte(form))
		if err != nil {
			t.Fatalf("jsonbSafeEvidence(%q): %v", form, err)
		}
		if string(got) != form {
			t.Fatalf("stored = %q, want verbatim %q (kanonický stamp by zahodil bázu)", got, form)
		}
	}
}

// TestEvidenceRecorderAdapterInvalidUUID — neplatné investigation_id → chyba
// (adaptér nemôže vygenerovať evidence pre neznámu investigáciu).
func TestEvidenceRecorderAdapterInvalidUUID(t *testing.T) {
	rec := newEvidenceRecorder(&fakeEvidenceRepo{}, nil, "not-a-uuid", nilLogger())
	_, err := rec.Record(context.Background(), "loki_query", "q", time.Now(), []byte(`{}`))
	if err == nil {
		t.Fatal("Record s neplatným investigation_id = nil, očakávam chybu")
	}
}

// TestEvidenceRecorderAdapterNilSafe — nil adaptér/repo → chyba, nie panic.
func TestEvidenceRecorderAdapterNilSafe(t *testing.T) {
	var rec *evidenceRecorderAdapter
	if _, err := rec.Record(context.Background(), "t", "q", time.Now(), []byte("{}")); err == nil {
		t.Fatal("nil evidenceRecorderAdapter: očakávam chybu, nie nil")
	}
}

// --- inertný Executor (D4: nezaseknúť claim bez LLM configu) ----------------

// TestBuildInvestigateExecutorInertOnIncompleteLLMConfig — chýbajúca ktorákoľvek
// z troch LLM premenných (MENÁ, nie hodnoty) → Executor=nil (inert, D4): claim
// queued gated OFF, Recover-drvený requeue beží ďalej, žiadny planý pokus o
// Complete. GNOT_LITELLM_KEY je v config.Load() required, guard je pre
// struct-built configy (testy) a budúce zriedenie validácie.
func TestBuildInvestigateExecutorInertOnIncompleteLLMConfig(t *testing.T) {
	base := func() config.Config {
		return config.Config{
			LiteLLMKey:     "k",
			LiteLLMBaseURL: "http://litellm",
			AgentModel:     "glm-5.3",
		}
	}
	cases := []struct {
		name string
		mut  func(*config.Config)
		want bool // true = inert (Executor nil)
	}{
		{"úplný config → nie inert", func(c *config.Config) {}, false},
		{"chýba kľúč", func(c *config.Config) { c.LiteLLMKey = "" }, true},
		{"chýba baseURL", func(c *config.Config) { c.LiteLLMBaseURL = "" }, true},
		{"chýba model", func(c *config.Config) { c.AgentModel = "" }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mut(&cfg)
			exec, _ := buildInvestigateExecutor(cfg, store.Repos{}, nil, nilLoggerSlog(), nil, nil, nil)
			gotInert := exec == nil
			if gotInert != tc.want {
				t.Fatalf("inert = %v, očakávam %v (Executor=%v)", gotInert, tc.want, exec)
			}
		})
	}
}

// --- requirement IN-SCOPE #2: /v1/models validácia nakonfigurovaných modelov (D2) --

// TestValidateChainModelsAgainstProxy — pure validácia VŠETKÝCH členov reťazí
// proti /v1/models (D2, frozen-spec split). Tri cesty: fetch ZLYHÁ (proxy down/
// 401) → (blocked=false, fetchFailed=true, err) = NEblokuj štart; fetch OK +
// neznámy model → (blocked=true, fetchFailed=false, err) = fail-fast, chyba menuje
// rolu+env+model (requirement collect-all); fetch OK + všetky prítomné → (false,false
// nil). chains = default reťaze (glm-5.3 / mimo-2.6-flash / deepseek-v4.1-flash,
// #149), env neprítomné.
func TestValidateChainModelsAgainstProxy(t *testing.T) {
	chains := modelconfig.Load(nil)

	t.Run("fetch zlyhá → neblokovať štart", func(t *testing.T) {
		blocked, fetchFailed, err := validateChainModelsAgainstProxy(context.Background(), chains,
			"http://litellm", "k", func(context.Context, string, string) ([]string, error) {
				return nil, errors.New("proxy unavailable")
			})
		if blocked || !fetchFailed || err == nil {
			t.Fatalf("blocked=%v fetchFailed=%v err=%v (chcem fetchFailed=true, blocked=false)", blocked, fetchFailed, err)
		}
	})

	t.Run("neznamy model → fail-fast blocked", func(t *testing.T) {
		// glm-5.3 prítomný, mimo-2.6-flash + deepseek-v4.1-flash chýbajú → Validate zlyhá.
		blocked, fetchFailed, err := validateChainModelsAgainstProxy(context.Background(), chains,
			"http://litellm", "k", func(context.Context, string, string) ([]string, error) {
				return []string{"glm-5.3"}, nil
			})
		if !blocked || fetchFailed || err == nil {
			t.Fatalf("blocked=%v fetchFailed=%v err=%v (chcem blocked=true, fetchFailed=false)", blocked, fetchFailed, err)
		}
		if !strings.Contains(err.Error(), "mimo-2.6-flash") || !strings.Contains(err.Error(), "role") {
			t.Fatalf("chyba nemá menuje chýbajúci model+rolu (T-002 collect-all): %v", err)
		}
	})

	t.Run("všetky modely prítomné → pass", func(t *testing.T) {
		blocked, fetchFailed, err := validateChainModelsAgainstProxy(context.Background(), chains,
			"http://litellm", "k", func(context.Context, string, string) ([]string, error) {
				return []string{"glm-5.3", "glm-5.3-flash", "mimo-2.6-flash", "deepseek-v4.1-flash"}, nil
			})
		if blocked || fetchFailed || err != nil {
			t.Fatalf("blocked=%v fetchFailed=%v err=%v (chcem čistý pass)", blocked, fetchFailed, err)
		}
	})
}

// TestBuildInvestigateExecutorGatesOnModelValidation — D2 wiring do startup:
// neznámy nakonfigurovaný model (fetch OK, Validate zlyhá) → Executor=nil
// (fail-fast gated OFF, investigácie OFF); fetch nedostupný → štart pokračuje
// (Executor!=nil, služba beží pre API/ingest, D4 inert-guard zachovaný). Prepis
// package seam chainModelsFetcher (restore po teste; zámerne BEZ t.Parallel —
// mutuje package-level premennú).
func TestBuildInvestigateExecutorGatesOnModelValidation(t *testing.T) {
	orig := chainModelsFetcher
	defer func() { chainModelsFetcher = orig }()

	complete := func() config.Config {
		return config.Config{LiteLLMKey: "k", LiteLLMBaseURL: "http://litellm", AgentModel: "glm-5.3"}
	}

	t.Run("neznamy model → gated OFF", func(t *testing.T) {
		chainModelsFetcher = func(context.Context, string, string) ([]string, error) {
			return []string{"glm-5.3"}, nil // mimo-2.6-flash / deepseek-v4.1-flash chýbajú
		}
		exec, _ := buildInvestigateExecutor(complete(), store.Repos{}, nil, nilLoggerSlog(), nil, nil, nil)
		if exec != nil {
			t.Fatalf("Executor má byť nil (fail-fast gated OFF pre neplatný model), dostal %T", exec)
		}
	})

	t.Run("fetch zlyhá → štart pokračuje", func(t *testing.T) {
		chainModelsFetcher = func(context.Context, string, string) ([]string, error) {
			return nil, errors.New("proxy unavailable")
		}
		exec, _ := buildInvestigateExecutor(complete(), store.Repos{}, nil, nilLoggerSlog(), nil, nil, nil)
		if exec == nil {
			t.Fatal("Executor má byť non-nil: fetch zlyhal → validácia preskočená, služba beží (LLM down už stalluje per dizajn)")
		}
	})
}

// TestBuildInvestigateExecutorInjectsToolRegistry — D3: executor z complete
// configu nesie injektovanú registry-backed catalog (requirement dispatch enforcement
// ACTIVE, nie dormant/nil). Registry lookup/rate-limit/WBTimeout enforcement je
// unit-testovaná v agentloop (tool_dispatch_test.go); tu overujeme cmd-level
// injektáž do investigationExecutor (Run → Config.Tools = e.toolRegistry).
func TestBuildInvestigateExecutorInjectsToolRegistry(t *testing.T) {
	orig := chainModelsFetcher
	defer func() { chainModelsFetcher = orig }()
	// fetch zlyhá → validácia preskočená, executor sa aj tak zostaví s catalog.
	chainModelsFetcher = func(context.Context, string, string) ([]string, error) {
		return nil, errors.New("proxy unavailable")
	}
	cfg := config.Config{LiteLLMKey: "k", LiteLLMBaseURL: "http://litellm", AgentModel: "glm-5.3"}
	exec, _ := buildInvestigateExecutor(cfg, store.Repos{}, nil, nilLoggerSlog(), nil, nil, nil)
	if exec == nil {
		t.Fatal("Executor má byť non-nil")
	}
	ie, ok := exec.(*investigationExecutor)
	if !ok {
		t.Fatalf("Executor nie je *investigationExecutor: %T", exec)
	}
	if ie.toolRegistry == nil {
		t.Fatal("toolRegistry je nil → T-308 catalog injection dormant (Config.Tools=nil → registry enforcement sa neaplikuje)")
	}
}

// --- report constraint mapping (000008 NOT NULL stĺpce) --------------------

// fakeReportRepo — fake store.ReportRepository; GetByInvestigation vracia
// ErrNotFound (Create cesta) alebo nakonfigurovaný riadok (Update cesta).
type fakeReportRepo struct {
	getErr     error
	existing   *store.Report
	lastCreate *store.Report
	lastUpdate *store.Report
}

func (r *fakeReportRepo) Create(_ context.Context, rep store.Report) error {
	r.lastCreate = &rep
	return nil
}
func (r *fakeReportRepo) Update(_ context.Context, rep store.Report) error {
	r.lastUpdate = &rep
	return nil
}
func (r *fakeReportRepo) GetByInvestigation(context.Context, pgtype.UUID) (store.Report, error) {
	if r.getErr != nil {
		return store.Report{}, r.getErr
	}
	if r.existing != nil {
		return *r.existing, nil
	}
	return store.Report{}, store.ErrNotFound
}
func (r *fakeReportRepo) Get(context.Context, pgtype.UUID) (store.Report, error) {
	return store.Report{}, nil
}
func (r *fakeReportRepo) List(context.Context, int32) ([]store.Report, error) { return nil, nil }
func (r *fakeReportRepo) Delete(context.Context, pgtype.UUID) error           { return nil }

// TestReportSinkAdapterSaveMapsConstraints — FinalReport → store.Report uspokojí
// NOT NULL stĺpce 000008: root_cause_status (UNRESOLVED pre syntetizovaný
// budget report), confidence NULL-able → platná hodnota, markdown=reportgen
// generátor (requirement, nenulový), verifier_verdict=NULL keď loop nenesie verdikt
// (requirement: verifier nebežal/skip/zlyhal → VerifierVerdict==""), quorum_degraded =
// report surface field Degraded (requirement S9/S10, NIE heuristika status==UNRESOLVED)
// — syntetizovaný report po budget/turn exhauste nesie Degraded=true priamo.
// json obsahuje budget_used (AK requirement) + requirement polia (degraded/data_coverage/
// claims) a je validný per §2.4 Schéma. Neexistujúci report → Create;
// existujúci → Update (ID/created_at zachované).
func TestReportSinkAdapterSaveMapsConstraints(t *testing.T) {
	invID := store.NewID().String()

	t.Run("UNRESOLVED syntetizovaný report → Create, degraded=true", func(t *testing.T) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		// Syntetizovaný never-empty report (budget/turn/wall exhaust) nesie
		// Degraded=true priamo (loop.go synthesizeReport, requirement S9) — už nie cez
		// heuristiku status==UNRESOLVED. Manuálna konštrukcia to odráža.
		rep := agentloop.FinalReport{
			RootCause:  agentloop.RootCause{Status: agentloop.StatusUnresolved, Confidence: 0.3},
			BudgetUsed: investigate.BudgetUsed{Tokens: 400000, ToolCalls: 30, WallClockS: 1200},
			Degraded:   true,
		}
		err := sink.Save(context.Background(), invID, rep)
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		got := repo.lastCreate
		if got == nil {
			t.Fatal("Create nevolaný pre neexistujúci report")
		}
		if got.RootCauseStatus != agentloop.StatusUnresolved {
			t.Fatalf("root_cause_status = %q, očakávam UNRESOLVED", got.RootCauseStatus)
		}
		if !got.Confidence.Valid || got.Confidence.Float64 != 0.3 {
			t.Fatalf("confidence = %+v, očakávam platnú 0.3", got.Confidence)
		}
		if strings.TrimSpace(got.Markdown) == "" {
			t.Fatal("markdown je prázdny; T-402 reportgen musí vygenerovať nenulový markdown")
		}
		// markdown neobsahuje kľúč evidence_excerpts (requirement ho doplní až pri close).
		if strings.Contains(got.Markdown, "evidence_excerpts") {
			t.Fatal("markdown nesmie obsahovať evidence_excerpts (MaterializeExcerpts ho dopĺňa do json)")
		}
		if got.VerifierVerdict.Valid {
			t.Fatal("verifier_verdict má byť NULL (kvórum verifikára ešte nebolo)")
		}
		if !got.QuorumDegraded {
			t.Fatal("quorum_degraded = false pre UNRESOLVED, očakávam true")
		}
		if got.ID == (pgtype.UUID{}) {
			t.Fatal("Create report nemá vygenerované ID")
		}
		// json obsahuje budget_used (AK requirement: report z evidencie nesie budget).
		if !strings.Contains(string(got.JSON), "budget_used") {
			t.Fatalf("report json neobsahuje budget_used: %s", got.JSON)
		}
	})

	t.Run("PROVEN report → quorum_degraded=false", func(t *testing.T) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		if repo.lastCreate.QuorumDegraded {
			t.Fatal("quorum_degraded = true pre PROVEN, očakávam false")
		}
	})

	t.Run("existujúci report → Update (ID/created_at zachované)", func(t *testing.T) {
		existing := store.Report{ID: store.NewID(), InvestigationID: mustUUID(t, invID),
			CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		repo := &fakeReportRepo{existing: &existing}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.8},
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		if repo.lastUpdate == nil {
			t.Fatal("Update nevolaný pre existujúci report")
		}
		if repo.lastUpdate.ID != existing.ID {
			t.Fatalf("Update zmenil ID reportu (%s != %s)", repo.lastUpdate.ID, existing.ID)
		}
		if !repo.lastUpdate.CreatedAt.Equal(existing.CreatedAt) {
			t.Fatalf("Update zmenil created_at reportu")
		}
	})
}

// TestReportSinkAdapterNilSafe — nil adaptér → chyba, nie panic.
func TestReportSinkAdapterNilSafe(t *testing.T) {
	var sink *reportSinkAdapter
	if err := sink.Save(context.Background(), store.NewID().String(), agentloop.FinalReport{}); err == nil {
		t.Fatal("nil reportSinkAdapter: očakávam chybu, nie nil")
	}
}

// mergeExcerpt — simulácia requirement MaterializeExcerpts jsonb merge
// (`report."json" = report."json" || '{"evidence_excerpts":[…]}'`): pridá/prepíše
// kľúč "evidence_excerpts", ostatné kľúče zachová. Overuje, že reportgeneratorov
// output po materializácii excerptov ostáva validný a evidence_excerpts prítomný.
func mergeExcerpt(b []byte) []byte {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	m["evidence_excerpts"] = []any{map[string]any{"evidence_id": "ev-1", "tool": "loki_query"}}
	out, _ := json.Marshal(m)
	return out
}

// TestReportSinkAdapterRoundTripPartial — requirement roundtrip cez closing path s
// parcialným stavom (budget-exhausted UNRESOLVED): closing investigácie s fake
// evidence riadkami → validný report.json + nenulový markdown; data_coverage
// derived z distinct toolov; claims pole zachované (F-403); evidence_excerpts
// kľúč generátor NEpíše (requirement close ho doplní) a po materializácii ostáva
// report.json stále validný per §2.4 Schéma (nikdy-prázdna garancia F-402/F-303).
func TestReportSinkAdapterRoundTripPartial(t *testing.T) {
	invID := store.NewID()
	// claim musí citovať REÁLNE existujúce evidence (validný UUID v
	// store), inak ho #147-ový citation gate správne downgraduje (non-UUID resp.
	// neexistujúce ID = existence-FAIL). Tento test overuje zachovanie claims[]
	// pre VALIDNÝ claim, preto fixture nesie evidence riadok s UUID + raw_result
	// zhodným s excerptom claimu (PASS).
	claimEvID := store.NewID()
	const claimExcerpt = "5xx errors increased 20%"
	evRepo := &fakeEvidenceRepo{
		last: &store.Evidence{ID: claimEvID, RawResult: []byte(claimExcerpt)},
		rows: []store.Evidence{
			{ID: store.NewID(), InvestigationID: invID, Tool: "loki_query", Query: "q1"},
			{ID: store.NewID(), InvestigationID: invID, Tool: "prom_query", Query: "q2"},
			{ID: store.NewID(), InvestigationID: invID, Tool: "loki_query", Query: "q3"}, // dup tool → distinct
		},
	}
	repRepo := &fakeReportRepo{}
	sink := newReportSink(repRepo, evRepo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusUnresolved,
			Statement:   "Report generated from accumulated evidence after budget exhausted; 2 findings.",
			Confidence:  0.3,
			EvidenceIDs: []string{"ev-1"},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "partial finding", Status: agentloop.StatusUnresolved, EvidenceIDs: []string{"ev-1"}},
		},
		ProposedSolution: agentloop.ProposedSolution{
			Steps:            []string{"Resume the investigation with a fresh budget."},
			Risk:             "Root cause is unconfirmed; analysis is partial.",
			VerificationPlan: []string{"Re-run the investigation."},
		},
		OpenQuestions: []string{},
		Claims:        []agentloop.Claim{{Text: claimExcerpt, EvidenceIDs: []string{claimEvID.String()}, QuotedEvidence: []string{claimExcerpt}}},
		BudgetUsed:    investigate.BudgetUsed{Tokens: 400000, ToolCalls: 30, WallClockS: 1200},
	}
	if err := sink.Save(context.Background(), invID.String(), rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný pre parcialný report")
	}

	// (5a) nenulový markdown.
	if strings.TrimSpace(got.Markdown) == "" {
		t.Fatal("markdown je prázdny pre parcialný report (never-empty porušený)")
	}
	// (5b) report.json validný per §2.4 Schéma.
	if err := reportgen.ValidateReport(got.JSON); err != nil {
		t.Fatalf("report.json nevalidný: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(got.JSON, &doc); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	// (5c) data_coverage z fake evidence riadkov: jeden pokus na riadok.
	// Issue #207 D2: fixture riadky majú PRÁZDNY raw_result → status empty,
	// preto ratio 0.0 (pôvodné natvrdo `ok` + dedup dalo 1.0 nad prázdnymi
	// evidencami — presne defekt z note 7371).
	dc, ok := doc["data_coverage"].(map[string]any)
	if !ok {
		t.Fatal("report.json neobsahuje data_coverage")
	}
	if len(dc["sources"].([]any)) != 3 {
		t.Fatalf("data_coverage sources = %d, očakávam 3 pokusy (3 evidence riadky)", len(dc["sources"].([]any)))
	}
	if ratio, _ := dc["ratio"].(float64); ratio != 0.0 {
		t.Fatalf("data_coverage ratio = %v, očakávam 0.0 (všetky riadky prázdne)", ratio)
	}
	// (5d) evidence_excerpts generátor NEpíše — requirement close ho doplní (DS-02 poradie).
	if _, has := doc["evidence_excerpts"]; has {
		t.Fatal("report.json nesmie obsahovať evidence_excerpts pred MaterializeExcerpts (T-401 kľúč)")
	}
	// claims pole zachované (F-403: requirement preserves/emits the array).
	if len(doc["claims"].([]any)) != 1 {
		t.Fatalf("claims = %d, očakávam 1 (pole zachované)", len(doc["claims"].([]any)))
	}
	// S2: PASS claim (žiadny citation-gate FAIL) → žiadny gate
	// segment. review finding (#218 nález 2/AK-2) však vyžaduje neprázdny verdict_reason
	// pre KAŽDÝ ne-PROVEN verdikt — partial report (UNRESOLVED) preto nesie
	// deterministický default, nie gate FAIL text.
	if got := doc["verdict_reason"]; got != fmt.Sprintf(verdictReasonMissingFmt, agentloop.StatusUnresolved) {
		t.Fatalf("verdict_reason = %v, očakávam AK-2 default pre non-PROVEN (žiadny gate FAIL)", got)
	}

	// (5e) po requirement materializácii excerptov ostáva report.json stále validný.
	if err := reportgen.ValidateReport(mergeExcerpt(got.JSON)); err != nil {
		t.Fatalf("report.json po materializácii excerptov nevalidný: %v", err)
	}
}

// TestReportSinkAdapterDegradedPassthrough — degraded surface field: true len
// keď report metadata nesie quorum_degraded (producent requirement). Existujúci report
// s QuorumDegraded=true → report.json degraded=true; prvý report → degraded=false.
func TestReportSinkAdapterDegradedPassthrough(t *testing.T) {
	invID := store.NewID().String()

	// existujúci report s quorum_degraded=true → degraded surface field = true.
	existing := store.Report{ID: store.NewID(), InvestigationID: mustUUID(t, invID), QuorumDegraded: true}
	repo := &fakeReportRepo{existing: &existing}
	sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	if err := sink.Save(context.Background(), invID, agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(repo.lastUpdate.JSON, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc["degraded"] != true {
		t.Fatalf("degraded = %v, očakávam true (report metadata nesie quorum_degraded)", doc["degraded"])
	}
	// review finding (#218 nález 8/D2): starý existujúci report degraded_kind nemá →
	// nový kľúč sa neobjaví (omitempty, spätná kompatibilita).
	if _, has := doc["degraded_kind"]; has {
		t.Fatalf("legacy report nesmie dostať degraded_kind: %v", doc["degraded_kind"])
	}

	// review finding (#218): existujúci report s degraded_kind → carry-over dôvodu.
	existingKind := store.Report{
		ID: store.NewID(), InvestigationID: mustUUID(t, invID), QuorumDegraded: true,
		JSON: []byte(`{"degraded":true,"degraded_kind":"` + agentloop.DegradedKindVerifierDegraded + `"}`),
	}
	repoKind := &fakeReportRepo{existing: &existingKind}
	sinkKind := newReportSink(repoKind, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	if err := sinkKind.Save(context.Background(), invID, agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "Proven.", Confidence: 0.9},
	}); err != nil {
		t.Fatalf("Save s kind: %v", err)
	}
	var docKind map[string]any
	if err := json.Unmarshal(repoKind.lastUpdate.JSON, &docKind); err != nil {
		t.Fatalf("unmarshal kind: %v", err)
	}
	if docKind["degraded_kind"] != agentloop.DegradedKindVerifierDegraded {
		t.Fatalf("degraded_kind = %v, očakávam carry-over %q", docKind["degraded_kind"], agentloop.DegradedKindVerifierDegraded)
	}

	// Nový degradovaný report nesie dôvod priamo (writer site → report.json).
	repoNew := &fakeReportRepo{}
	sinkNew := newReportSink(repoNew, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	if err := sinkNew.Save(context.Background(), invID, agentloop.FinalReport{
		RootCause:    agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "Stalled.", Confidence: 0.3},
		Degraded:     true,
		DegradedKind: agentloop.DegradedKindBudgetExhausted,
	}); err != nil {
		t.Fatalf("Save nový kind: %v", err)
	}
	var docNew map[string]any
	if err := json.Unmarshal(repoNew.lastCreate.JSON, &docNew); err != nil {
		t.Fatalf("unmarshal nový kind: %v", err)
	}
	if docNew["degraded_kind"] != agentloop.DegradedKindBudgetExhausted {
		t.Fatalf("degraded_kind = %v, očakávam %q", docNew["degraded_kind"], agentloop.DegradedKindBudgetExhausted)
	}

	// prvý report (žiadna metadata) → degraded=false (default, producent requirement).
	repo2 := &fakeReportRepo{}
	sink2 := newReportSink(repo2, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	if err := sink2.Save(context.Background(), invID, agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	doc2 := map[string]any{}
	if err := json.Unmarshal(repo2.lastCreate.JSON, &doc2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc2["degraded"] != false {
		t.Fatalf("degraded = %v, očakávam false (default, quorum metadata neprítomná)", doc2["degraded"])
	}
}

// TestReportSinkAdapterVerdictReasonGuarantee — review finding (#218 nález 2/AK-2)
// choke-point v prepareReport garantuje neprázdny verdict_reason pre KAŽDÝ
// ne-PROVEN report. Prázdny dôvod = writer bug → deterministický default +
// WARN verdikt_reason_missing; existujúci dôvod sa neprepisuje a PROVEN
// report kľúč nenesie (reason nie je povinný).
func TestReportSinkAdapterVerdictReasonGuarantee(t *testing.T) {
	invID := store.NewID().String()

	t.Run("non-PROVEN bez reason → default + WARN", func(t *testing.T) {
		repo := &fakeReportRepo{}
		log := &captureLogger{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, log)
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusUnresolved, Statement: "Partial root cause.", Confidence: 0.4,
			},
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(repo.lastCreate.JSON, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		want := fmt.Sprintf(verdictReasonMissingFmt, agentloop.StatusUnresolved)
		if doc["verdict_reason"] != want {
			t.Fatalf("verdict_reason = %v, očakávam default %q", doc["verdict_reason"], want)
		}
		if len(log.warns) != 1 || log.warns[0].msg != "verdict_reason_missing" {
			t.Fatalf("warns = %+v, očakávam práve jeden verdict_reason_missing", log.warns)
		}
	})

	t.Run("non-PROVEN s reason → writer dôvod zostáva", func(t *testing.T) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		const reason = "survivor arithmetic: no effective survivor after elimination repair, UNPROVEN downgraded to UNRESOLVED"
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusUnresolved, Statement: "No survivor.", Confidence: 0.2,
			},
			VerdictReason: reason,
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(repo.lastCreate.JSON, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if doc["verdict_reason"] != reason {
			t.Fatalf("verdict_reason = %v, očakávam nezmenený writer dôvod %q", doc["verdict_reason"], reason)
		}
	})

	t.Run("PROVEN bez reason → strojový dôvod (#273)", func(t *testing.T) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause: agentloop.RootCause{
				Status: agentloop.StatusProven, Statement: "Proven root cause.", Confidence: 0.9,
			},
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(repo.lastCreate.JSON, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		// review finding: PROVEN je od #273 strojovo odôvodnený rovnako ako
		// ne-PROVEN — prázdny dôvod už nie je prípustný stav reportu.
		got, _ := doc["verdict_reason"].(string)
		if !strings.HasPrefix(got, "proven: ") {
			t.Fatalf("PROVEN verdict_reason = %v, čakám strojový dôvod 'proven: …'", doc["verdict_reason"])
		}
	})
}

// TestReportSinkAdapterPersistsConfidencePenalty — review finding (#218 nález 6/AK-6)
// penalizovaná confidence z FinalReport.RootCause sa perzistuje do
// report.confidence stĺpca (žiadna druhá write cesta) a report.json nesie
// confidence_adjusted + confidence_reason (reportgen schéma ich toleruje).
func TestReportSinkAdapterPersistsConfidencePenalty(t *testing.T) {
	invID := store.NewID().String()
	repo := &fakeReportRepo{}
	sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	const (
		reason     = "downgrade: quorum hard reject"
		confidence = 0.765 // 0.9 × 0.85 (confidenceDowngradeFactor)
	)
	err := sink.Save(context.Background(), invID, agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status: agentloop.StatusUnresolved, Statement: "Penalized root cause.", Confidence: confidence,
		},
		ConfidenceAdjusted: true,
		ConfidenceReason:   reason,
	})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := repo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný pre neexistujúci report")
	}
	if !got.Confidence.Valid || got.Confidence.Float64 != confidence {
		t.Fatalf("report.confidence = %+v, očakávam penalizovanú hodnotu %v", got.Confidence, confidence)
	}
	var doc map[string]any
	if err := json.Unmarshal(got.JSON, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc["confidence_adjusted"] != true {
		t.Fatalf("confidence_adjusted = %v, očakávam true", doc["confidence_adjusted"])
	}
	if doc["confidence_reason"] != reason {
		t.Fatalf("confidence_reason = %v, očakávam %q", doc["confidence_reason"], reason)
	}
}

// TestReportSinkAdapterVerifierVerdictMapping — requirement (S10): VerifierVerdict z
// reportu sa mapuje na store.Report.VerifierVerdict (pgtype.Text): "approved"/
// "rejected" → Valid=true + daná hodnota; "" → Valid=false (NULL row). Zároveň
// QuorumDegraded = report.Degraded (surface field), NIE heuristika status.
func TestReportSinkAdapterVerifierVerdictMapping(t *testing.T) {
	invID := store.NewID().String()

	t.Run("approved → Valid text, degraded=false", func(t *testing.T) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause:       agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
			VerifierVerdict: "approved",
			Degraded:        false,
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		got := repo.lastCreate
		if !got.VerifierVerdict.Valid || got.VerifierVerdict.String != "approved" {
			t.Fatalf("verifier_verdict = %+v, očakávam Valid+\"approved\"", got.VerifierVerdict)
		}
		if got.QuorumDegraded {
			t.Fatal("quorum_degraded = true pre approved quorum, očakávam false")
		}
	})

	t.Run("rejected → Valid text, degraded=false (quorum fungovalo)", func(t *testing.T) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause:       agentloop.RootCause{Status: agentloop.StatusUnresolved, Confidence: 0.4},
			VerifierVerdict: "rejected",
			Degraded:        false,
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		got := repo.lastCreate
		if !got.VerifierVerdict.Valid || got.VerifierVerdict.String != "rejected" {
			t.Fatalf("verifier_verdict = %+v, očakávam Valid+\"rejected\"", got.VerifierVerdict)
		}
		if got.QuorumDegraded {
			t.Fatal("quorum_degraded = true pre rejected quorum, očakávam false (quorum fungovalo)")
		}
	})

	t.Run("skipnutý verifier → NULL verdict, degraded=true (kolízia)", func(t *testing.T) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
		// VerifierVerdict "" (skipnutý kolíziou) + Degraded=true (PROVEN zostal).
		err := sink.Save(context.Background(), invID, agentloop.FinalReport{
			RootCause:       agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
			VerifierVerdict: "",
			Degraded:        true,
		})
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		got := repo.lastCreate
		if got.VerifierVerdict.Valid {
			t.Fatalf("verifier_verdict = %+v, očakávam NULL (Valid=false) pre skipnutý verifier", got.VerifierVerdict)
		}
		if !got.QuorumDegraded {
			t.Fatal("quorum_degraded = false pre kolízny skip, očakávam true")
		}
		// report.json degraded banner viditeľný (surface field → markdown).
		if !strings.Contains(got.Markdown, "DEGRADED VERIFICATION") {
			t.Fatal("degraded report musí mať degraded banner v markdown")
		}
	})
}

// --- helpers ----------------------------------------------------------------

// nilLoggerSlog — prázdna *slog.Logger pre adaptéry, ktoré berú priamo
// *slog.Logger (buildInvestigateExecutor), nie investigate.Logger wrapper.
func nilLoggerSlog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// nilLogger — investigate.Logger nad discard slog (invLogger.Info/Warn/Error sú
// no-op-able; testy overujú mapovanie, nie log výstup).
func nilLogger() investigate.Logger {
	return invLogger{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// hexSum — SHA-256 sum v tvare "sha256:<hex>" (sha256.Sum256 vracia [32]byte,
// čo nie je addressable → nemožno rezať priamo; lokálna premenná to obíde).
func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func mustUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	u, err := store.ParseUUID(s)
	if err != nil {
		t.Fatalf("ParseUUID(%q): %v", s, err)
	}
	return u
}

// TestReportSinkAdapterSaveCitationGate — requirement citation gate end-to-end cez
// reportSinkAdapter.Save: FAIL claims (fabrikované evidence_id + claim bez
// quoted_evidence snippetu) sú preklasifikované z claims[] do hypotheses[]
// (UNRESOLVED + elimination_reason) a root_cause PROVEN → UNRESOLVED; PASS claim
// (quoted_evidence snippet matchuje citovanú evidenciu) ostane v claims[].
// Downgrade je observovateľný v persistnutom report.json aj v stĺpci
// root_cause_status (F-403 / F-304 §4; requirement trojzložková validácia).
func TestReportSinkAdapterSaveCitationGate(t *testing.T) {
	invID := store.NewID().String()
	evidID := store.NewID().String()
	evRepo := &fakeEvidenceRepo{last: &store.Evidence{
		ID:        mustUUID(t, evidID),
		RawResult: []byte("ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z (trace=1A2B3C4D5E6F7A8B)"),
	}}
	repRepo := &fakeReportRepo{}
	sink := newReportSink(repRepo, evRepo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: gate prah nezávislý od env test runnera

	passExcerpt := "error: Disk FULL on /dev/sda2 at 2026-09-11t10:00:00z (trace=9f8e7d6c5b4a3210)"
	mismatchExcerpt := "network latency between microservices increased sharply overnight"
	fabricatedID := "00000000-0000-0000-0000-000000000000"

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
		Claims: []agentloop.Claim{
			// requirement: porovnávacou zložkou je quoted_evidence snippet.
			{Text: passExcerpt, EvidenceIDs: []string{evidID}, QuotedEvidence: []string{"ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z"}},
			// FAIL claim bez snippetu → strict excerpt_mismatch (pin ostáva platný).
			{Text: mismatchExcerpt, EvidenceIDs: []string{evidID}},
			{Text: "the DB connection pool was exhausted", EvidenceIDs: []string{fabricatedID}},
		},
	}
	if err := sink.Save(context.Background(), invID, rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný pre neexistujúci report")
	}
	// root_cause PROVEN → UNRESOLVED (downgrade observovateľný v stĺpci).
	if got.RootCauseStatus != agentloop.StatusUnresolved {
		t.Fatalf("root_cause_status = %q, očakávam UNRESOLVED po citation-gate downgrade", got.RootCauseStatus)
	}
	// persistnutý report.json = už downgrade-nutý report (claims[] + hypotheses[]).
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(got.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	// PASS claim ostal v claims[]; oba FAIL claims odstránené.
	if len(persisted.Claims) != 1 {
		t.Fatalf("persisted claims count = %d, want 1 (PASS claim); claims=%+v", len(persisted.Claims), persisted.Claims)
	}
	if persisted.Claims[0].Text != passExcerpt {
		t.Fatalf("persisted claims[0].Text = %q, want PASS excerpt", persisted.Claims[0].Text)
	}
	// FAIL claims presunuté do rejected_claims[] s elimination_reason
	// (review finding #209 D3: claim NIE je hypotéza — hypotheses[] ostáva prázdne).
	inHyp := map[string]bool{}
	for _, h := range persisted.RejectedClaims {
		if h.EliminationReason != "" {
			inHyp[h.Text] = true
			if h.Status != agentloop.StatusRejectedClaim {
				t.Fatalf("rejected claim %q status = %q, očakávam REJECTED_CLAIM", h.Text, h.Status)
			}
		}
	}
	if !inHyp[mismatchExcerpt] {
		t.Fatalf("mismatch claim nie je v rejected_claims s elimination_reason; rejected=%+v", persisted.RejectedClaims)
	}
	if !inHyp["the DB connection pool was exhausted"] {
		t.Fatalf("fabrikovaný-evidence claim nie je v rejected_claims; rejected=%+v", persisted.RejectedClaims)
	}
	if len(persisted.Hypotheses) != 0 {
		t.Fatalf("report.json hypotheses = %d, očakávam 0 (rejected claims nie sú hypotézy)", len(persisted.Hypotheses))
	}
	// PASS claim sa NEMÁ objaviť v rejected_claims.
	if inHyp[passExcerpt] {
		t.Fatal("PASS claim sa nemá objaviť v rejected_claims")
	}
	// review finding: verdict_reason NESMIE odkazovať na claim_index ani
	// evidence_id mimo záverečných claims[] (oba FAIL claims sú v
	// rejected_claims[], claims[] nesie len PASS claim). Namiesto per-claim
	// segmentov nesie bez-ID segment demócie; per-claim detail (reason +
	// priestupný evidence_id) ostáva forenzne v rejected_claims[].
	vr := persisted.VerdictReason
	if !strings.Contains(vr, "downgrade: citation gate FAIL claimov") {
		t.Fatalf("verdict_reason %q neobsahuje segment demócie citation gate", vr)
	}
	if strings.Contains(vr, "claim_index=") || strings.Contains(vr, "evidence_id=") {
		t.Fatalf("verdict_reason %q odkazuje na claim/evidence mimo záverečných claims[]", vr)
	}
	if strings.Contains(vr, passExcerpt) || strings.Contains(vr, fabricatedID) {
		t.Fatalf("verdict_reason %q nesmie obsahovať detail mimo claims[]", vr)
	}
	rejectedReason := map[string]string{}
	for _, h := range persisted.RejectedClaims {
		rejectedReason[h.Text] = h.EliminationReason
	}
	if !strings.Contains(rejectedReason[mismatchExcerpt], "below threshold") {
		t.Fatalf("rejected claim %q elimination_reason=%q, čakám excerpt_mismatch detail", mismatchExcerpt, rejectedReason[mismatchExcerpt])
	}
	if !strings.Contains(rejectedReason["the DB connection pool was exhausted"], "not found in Evidence Store") ||
		!strings.Contains(rejectedReason["the DB connection pool was exhausted"], fabricatedID) {
		t.Fatalf("rejected fabrikovaný claim elimination_reason=%q, čakám evidence_not_found detail s %s",
			rejectedReason["the DB connection pool was exhausted"], fabricatedID)
	}
}

// TestReportSinkAdapterNonUUIDEvidenceExistenceFail — (RC-4): report
// s claimom citujúcim ne-UUID evidence_id ("E1"). evidenceStoreView.Get pre
// non-UUID vracia (nil,false,nil) → Gate existence-FAIL → downgrade (claim →
// hypothesis, root_cause PROVEN → UNRESOLVED). KĽÚČOVÉ: signál je
// `citation_gate_claim_failed`, NIE `citation_gate_store_unavailable` (store je
// v poriadku; predtým non-UUID → error → passthrough phantom PROVEN @117002c0).
func TestReportSinkAdapterNonUUIDEvidenceExistenceFail(t *testing.T) {
	invID := store.NewID().String()
	repRepo := &fakeReportRepo{}
	log := &captureLogger{}
	sink := newReportSink(repRepo, &fakeEvidenceRepo{}, nil, nil, log)
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
		Claims: []agentloop.Claim{
			{Text: "the DB connection pool was exhausted", EvidenceIDs: []string{"E1"}},
		},
	}
	if err := sink.Save(context.Background(), invID, rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný")
	}
	// downgrade aplikovaný: PROVEN → UNRESOLVED.
	if got.RootCauseStatus != agentloop.StatusUnresolved {
		t.Fatalf("root_cause_status = %q, want UNRESOLVED (non-UUID existence-FAIL downgrade)", got.RootCauseStatus)
	}
	// report.json: claim preklasifikovaný do hypotheses.
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(got.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	if len(persisted.Claims) != 0 {
		t.Fatalf("persisted claims = %d, want 0 (non-UUID claim downgradovaný)", len(persisted.Claims))
	}
	// `citation_gate_store_unavailable` sa pre tento prípad NESMIE logovať.
	for _, e := range log.warns {
		if e.msg == "citation_gate_store_unavailable" {
			t.Fatalf("non-UUID existence-FAIL nesmie hlásiť store_unavailable: %+v", e)
		}
	}
	// Rozlíšiteľný signál claim FAIL s claim_index + evidence_id.
	foundFail := false
	for _, e := range log.warns {
		if e.msg != "citation_gate_claim_failed" {
			continue
		}
		foundFail = true
		if e.kv["evidence_id"] != "E1" {
			t.Fatalf("claim_failed evidence_id = %v, want E1", e.kv["evidence_id"])
		}
		if e.kv["claim_index"] != 0 {
			t.Fatalf("claim_failed claim_index = %v, want 0", e.kv["claim_index"])
		}
	}
	if !foundFail {
		t.Fatal("očakávam WARN citation_gate_claim_failed pre non-UUID existence-FAIL")
	}
	// review finding: non-UUID existence-FAIL sa surfaceuje v report.json
	// cez rejected_claims[] (claim + evidence_id "E1" sú uložené → failure je
	// dohľadateľný); verdict_reason nesie len bez-ID segment demócie a NESMIE
	// odkazovať na claim_index/evidence_id, ktorý v záverečných claims[] nie je.
	vr := persisted.VerdictReason
	if !strings.Contains(vr, "downgrade: citation gate FAIL claimov") {
		t.Fatalf("verdict_reason %q neobsahuje segment demócie", vr)
	}
	if strings.Contains(vr, "claim_index=") || strings.Contains(vr, "E1") {
		t.Fatalf("verdict_reason %q odkazuje na claim/evidence mimo záverečných claims[]", vr)
	}
	if len(persisted.RejectedClaims) != 1 ||
		!strings.Contains(persisted.RejectedClaims[0].EliminationReason, "E1") {
		t.Fatalf("rejected_claims=%+v, čakám 1 záznam s elimination_reason obsahujúcim E1", persisted.RejectedClaims)
	}
}

// --- review finding  gate error-path fail-closed kontrakt ----------------
//
// Rule 1 (verbatim issue): gate, ktorý nemohol bežať (store error, nil seam),
// nesmie ticho prepustiť — report nesie UnverifiedClaims=true + verdict_reason
// "gate_unavailable: <gate-id>" a ide do review queue (requirement seam
// reviewQueueRow → disputed_proven). Rule 3: každý gate má maticu stavov
// (store error, truncácia, chýbajúci id, nil seam) × 4 asercie (status,
// verdict_reason, report flag, log/metrika) + passed (AK-1 "neoverené").
// Stav, ktorý pre gate nemôže nastať, je vynechaný s explicitným dôvodom
// v komentári príslušnej matice. Tento blok NAHRÁDZA pôvodný test
// TestReportSinkAdapterStoreErrorStillUnavailable, ktorý fail-open správanie
// (passthrough bez stopy) zakotvoval.

const (
	er44ReasonCitation       = gateUnavailableVerdictPrefix + gateIDCitation
	er44ReasonD13            = gateUnavailableVerdictPrefix + gateIDD13Grounding
	er44ReasonSurvivorRepair = gateUnavailableVerdictPrefix + gateIDSurvivorRepair
	er44WarnCitationStore    = "citation_gate_store_unavailable"
	er44WarnCitationSeam     = "citation_gate_seam_unavailable"
	er44WarnClaimFailed      = "citation_gate_claim_failed"
	er44WarnD13Store         = "statement_grounding_store_unavailable"
	er44WarnD13Unverified    = "statement_grounding_basis_unverified"
	// er44StatementNotGrounded — verdict_reason segment aj WARN msg D13 flipu.
	er44StatementNotGrounded = "statement_not_grounded"
	er44WarnSurvivorStore    = "survivor_repair_gate_store_unavailable"
	er44WarnElimRepaired     = "elimination_unbacked_repaired"
	// er44ReasonEvidenceRows / er44WarnEvidenceRowsStore — AK-3
	// chyba loadEvidenceRows = log + fail-closed flag (predtým tichý nil).
	er44ReasonEvidenceRows    = gateUnavailableVerdictPrefix + gateIDLoadEvidenceRows
	er44WarnEvidenceRowsStore = "evidence_rows_store_unavailable"
	// er44PenaltySurvivorGate — confidence_reason segment adaptérskeho survivor
	// recompute downgradu (AK-4). review finding: text skladá jediný
	// agentloop helper (bez „gate-verified" prívesku).
	er44PenaltySurvivorGate = "downgrade: PROVEN→UNPROVEN (survivor aritmetika)"
)

// er44State — očakávaný výsledok jedného stavu matice (rule 3). reasonContains
// = segmenty, ktoré verdict_reason MUSÍ niesť; rejectedReasonContains =
// detaily, ktoré MUSÍ niesť rejected_claims[].elimination_reason (review finding #272
// failure pre claim mimo záverečných claims[] patrí do rejected_claims[], nie
// do verdict_reason); denyGateUnavailable = stav, v ktorom gate reálne bežal
// (nesmie sa tváriť ako nedostupný); warn/denyWarn = pozitívna/negatívna log
// asercia.
type er44State struct {
	status                 string
	passed                 bool
	unverified             bool
	reasonContains         []string
	rejectedReasonContains []string
	denyGateUnavailable    bool
	warn                   string
	denyWarn               string
}

// er44Warns — WARN eventy daného msg.
func er44Warns(log *captureLogger, msg string) []kvEntry {
	var out []kvEntry
	for _, e := range log.warns {
		if e.msg == msg {
			out = append(out, e)
		}
	}
	return out
}

// er44AssertState — 4 asercie fail-closed kontraktu (rule 3): status,
// verdict_reason, report flag, log — plus passed (AK-1: gate, ktorý nemohol
// bežať, nesmie hlásiť PASS).
func er44AssertState(t *testing.T, got agentloop.FinalReport, passed bool, log *captureLogger, want er44State) {
	t.Helper()
	if got.RootCause.Status != want.status {
		t.Fatalf("status=%q, čakám %q", got.RootCause.Status, want.status)
	}
	for _, segment := range want.reasonContains {
		if !strings.Contains(got.VerdictReason, segment) {
			t.Fatalf("verdict_reason=%q neobsahuje %q", got.VerdictReason, segment)
		}
	}
	for _, detail := range want.rejectedReasonContains {
		found := false
		for _, h := range got.RejectedClaims {
			if strings.Contains(h.EliminationReason, detail) {
				found = true
			}
		}
		if !found {
			t.Fatalf("rejected_claims=%+v: žiadny elimination_reason neobsahuje %q", got.RejectedClaims, detail)
		}
	}
	if want.denyGateUnavailable && strings.Contains(got.VerdictReason, gateUnavailableVerdictPrefix) {
		t.Fatalf("verdict_reason=%q nesie gate_unavailable, hoci gate bežal", got.VerdictReason)
	}
	if got.UnverifiedClaims != want.unverified {
		t.Fatalf("UnverifiedClaims=%v, čakám %v", got.UnverifiedClaims, want.unverified)
	}
	if want.warn != "" && len(er44Warns(log, want.warn)) == 0 {
		t.Fatalf("chýba WARN %q (log=%+v)", want.warn, log.warns)
	}
	if want.denyWarn != "" && len(er44Warns(log, want.denyWarn)) != 0 {
		t.Fatalf("WARN %q nesmie byť emitovaný, hoci gate bežal", want.denyWarn)
	}
	if passed != want.passed {
		t.Fatalf("passed=%v, čakám %v", passed, want.passed)
	}
}

// er44EvidenceRepo — fake store.EvidenceRepository pre čiastočný výpadok:
// rows = čitateľné dôkazy, failIDs = per-ID store chyba (celý výpadok simuluje
// fakeEvidenceRepo{getErr}); listErr = chyba zoznamu evidence riadkov (AK-3
// loadEvidenceRows cesta).
type er44EvidenceRepo struct {
	rows    []store.Evidence
	failIDs map[pgtype.UUID]error
	listErr error
}

func (r *er44EvidenceRepo) Create(context.Context, store.Evidence) error { return nil }

func (r *er44EvidenceRepo) Get(_ context.Context, id pgtype.UUID) (store.Evidence, error) {
	if err, ok := r.failIDs[id]; ok {
		return store.Evidence{}, err
	}
	for _, ev := range r.rows {
		if ev.ID == id {
			return ev, nil
		}
	}
	return store.Evidence{}, store.ErrNotFound
}

func (r *er44EvidenceRepo) ListByInvestigation(context.Context, pgtype.UUID) ([]store.Evidence, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.rows, nil
}

func (r *er44EvidenceRepo) Delete(context.Context, pgtype.UUID) error { return nil }

func (r *er44EvidenceRepo) DeleteOlderThan(context.Context, time.Time, int32) (int64, error) {
	return 0, nil
}

func (r *er44EvidenceRepo) MaterializeExcerpts(context.Context, pgtype.UUID) (bool, error) {
	return true, nil
}

// er44ReviewQueueStub — recording review queue seam: Save na fail-closed
// report zapisuje review bod produkčnou cestou (nil embedding by pri
// EnqueueReportReview panikol, preto je metóda implementovaná).
type er44ReviewQueueStub struct {
	store.ReviewQueueRepository
	enqueued []store.ReviewQueueRow
}

func (s *er44ReviewQueueStub) EnqueueReportReview(_ context.Context, row store.ReviewQueueRow) error {
	s.enqueued = append(s.enqueued, row)
	return nil
}

// er44ProvenClaimReport — PROVEN draft s jedným claimom (store error na claim
// gate-i). Statement bez grounding targetov, aby P1 matica merala LEN citation
// gate (D13 má vlastnú maticu).
func er44ProvenClaimReport(evidID, claimText string) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
		Claims:    []agentloop.Claim{{Text: claimText, EvidenceIDs: []string{evidID}}},
	}
}

// TestER44CitationGateStoreErrorFailClosed — AK-1 (P1) na produkčnej Save
// ceste: store chyba = report sa uloží (never-empty) s fail-closed signálom a
// review bodom; predtým tichý passthrough bez stopy.
func TestER44CitationGateStoreErrorFailClosed(t *testing.T) {
	invID := store.NewID().String()
	evidID := store.NewID().String()
	repRepo := &fakeReportRepo{}
	log := &captureLogger{}
	sink := newReportSink(repRepo, &fakeEvidenceRepo{getErr: errors.New("db down")}, nil, nil, log)
	sink.threshold = 0.95
	rq := &er44ReviewQueueStub{}
	sink.reviewQueue = rq // non-nil seam → fail-closed report zakladá review bod
	sink.now = func() time.Time { return sgFixedNow }

	if err := sink.Save(context.Background(), invID, er44ProvenClaimReport(evidID, "the disk filled up")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný (store chyba nesmie zhodiť Save — never-empty)")
	}
	if got.RootCauseStatus != agentloop.StatusProven {
		t.Fatalf("root_cause_status = %q, čakám PROVEN (gate nič neoveril → žiadny downgrade)", got.RootCauseStatus)
	}
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(got.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	if !persisted.UnverifiedClaims {
		t.Fatal("persisted UnverifiedClaims=false, čakám true (fail-closed signál)")
	}
	if !strings.Contains(persisted.VerdictReason, er44ReasonCitation) {
		t.Fatalf("persisted verdict_reason=%q neobsahuje %q", persisted.VerdictReason, er44ReasonCitation)
	}
	if len(er44Warns(log, er44WarnCitationStore)) == 0 {
		t.Fatalf("chýba WARN %q", er44WarnCitationStore)
	}
	if len(er44Warns(log, er44WarnClaimFailed)) != 0 {
		t.Fatal("store chyba nesmie emitovať claim_failed")
	}
	// rule 1: report ide do review queue cez existujúci requirement seam (Save
	// zapisuje bod v tej istej ceste ako report + hypotézy).
	if len(rq.enqueued) != 1 {
		t.Fatalf("review_queue zápisov=%d, čakám 1 (fail-closed report)", len(rq.enqueued))
	}
	row := rq.enqueued[0]
	if row.Kind != store.ReviewKindDisputedProven {
		t.Fatalf("review kind=%q, čakám %q", row.Kind, store.ReviewKindDisputedProven)
	}
	if !row.VerifierObjection.Valid || !strings.Contains(row.VerifierObjection.String, er44ReasonCitation) {
		t.Fatalf("review objection=%v, čakám verdict_reason s %q", row.VerifierObjection, er44ReasonCitation)
	}
	if want := sgFixedNow.Add(store.ReviewDisputeTTL); !row.ExpiresAt.Valid || !row.ExpiresAt.Time.Equal(want) {
		t.Fatalf("review expires_at=%v, čakám %v (disputed_proven TTL)", row.ExpiresAt, want)
	}
}

// TestER44CitationGateErrorPathStates — P1 matica (rule 3): store error,
// truncation, chýbajúci id, nil seam. Truncation/chýbajúci id sú stavy, v
// ktorých gate REÁLNE beží (deterministický FAIL → downgrade) — matica
// overuje, že nedostupnosť sa nehlási falošne (denyGateUnavailable).
func TestER44CitationGateErrorPathStates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport)
		state er44State
	}{
		{
			name: "store_error",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				sink := newReportSink(&fakeReportRepo{}, &fakeEvidenceRepo{getErr: errors.New("db down")}, nil, nil, log)
				return sink, er44ProvenClaimReport(store.NewID().String(), "the disk filled up")
			},
			state: er44State{
				status: agentloop.StatusProven, passed: false, unverified: true,
				reasonContains: []string{er44ReasonCitation}, warn: er44WarnCitationStore,
			},
		},
		{
			name: "truncation",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				evid := store.NewID().String()
				repo := &er44EvidenceRepo{rows: []store.Evidence{{ID: mustUUID(t, evid), RawResult: sgTruncatedPlainRaw()}}}
				sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, log)
				// Claim cituje token ZA head view → view ho nevidí → FAIL.
				return sink, er44ProvenClaimReport(evid, "sustained ingest latency 4321 ms")
			},
			state: er44State{
				status: agentloop.StatusUnresolved, passed: false, unverified: false,
				reasonContains:         []string{"downgrade: citation gate FAIL claimov"},
				rejectedReasonContains: []string{"below threshold"},
				denyGateUnavailable:    true,
				warn:                   er44WarnClaimFailed, denyWarn: er44WarnCitationStore,
			},
		},
		{
			name: "missing_evidence_id",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				sink := newReportSink(&fakeReportRepo{}, &er44EvidenceRepo{}, nil, nil, log)
				return sink, er44ProvenClaimReport(store.NewID().String(), "the disk filled up")
			},
			state: er44State{
				status: agentloop.StatusUnresolved, passed: false, unverified: false,
				reasonContains:         []string{"downgrade: citation gate FAIL claimov"},
				rejectedReasonContains: []string{"not found in Evidence Store"},
				denyGateUnavailable:    true,
				warn:                   er44WarnClaimFailed, denyWarn: er44WarnCitationStore,
			},
		},
		{
			name: "nil_evidence_seam",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				sink := newReportSink(&fakeReportRepo{}, nil, nil, nil, log)
				return sink, er44ProvenClaimReport(store.NewID().String(), "the disk filled up")
			},
			state: er44State{
				status: agentloop.StatusProven, passed: false, unverified: true,
				reasonContains: []string{er44ReasonCitation}, warn: er44WarnCitationSeam,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &captureLogger{}
			sink, report := tc.setup(t, log)
			sink.threshold = 0.95
			got, passed, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), report)
			er44AssertState(t, got, passed, log, tc.state)
		})
	}
}

// TestER44D13GroundingErrorPathStates — P2 matica (rule 3). Nil seam nie je
// vynechaný omylom: v gate ceste sa D13 s nil evidence nestretne — P1 nil seam
// vracia skôr, než sa grounding zavolá (standalone nil vetva D13 znamená
// "grounding neaplikovateľný", nie nedostupný store).
func TestER44D13GroundingErrorPathStates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport)
		state er44State
	}{
		{
			name: "store_error",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				evid := store.NewID().String()
				sink := newReportSink(&fakeReportRepo{}, &fakeEvidenceRepo{getErr: errors.New("db down")}, nil, nil, log)
				rep := agentloop.FinalReport{
					RootCause: agentloop.RootCause{
						Status: agentloop.StatusProven, Statement: "latency 4321 ms exceeded budget", EvidenceIDs: []string{evid},
					},
					Claims: []agentloop.Claim{{Text: "the disk filled up", EvidenceIDs: []string{evid}}},
				}
				return sink, rep
			},
			// Ten istý výpadok trafí aj claim gate → oba gate-y nesú svoj segment.
			state: er44State{
				status: agentloop.StatusProven, passed: false, unverified: true,
				reasonContains: []string{er44ReasonD13, er44ReasonCitation}, warn: er44WarnD13Store,
			},
		},
		{
			name: "truncation",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				evid := store.NewID().String()
				repo := &er44EvidenceRepo{rows: []store.Evidence{{ID: mustUUID(t, evid), RawResult: sgStoredEnvelopeRaw(t)}}}
				sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, log)
				rep := agentloop.FinalReport{
					RootCause: agentloop.RootCause{
						Status: agentloop.StatusProven, Statement: "sustained ingest latency 4321 ms", EvidenceIDs: []string{evid},
					},
				}
				return sink, rep
			},
			// DS-08 obálka: token nemožno dokázať neprítomný → flag + segment,
			// status zostáva PROVEN (review finding #216 semantika, gate bežal).
			state: er44State{
				status: agentloop.StatusProven, passed: true, unverified: true,
				reasonContains: []string{"statement_unverified"}, denyGateUnavailable: true,
				warn: er44WarnD13Unverified,
			},
		},
		{
			name: "missing_evidence_id",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				sink := newReportSink(&fakeReportRepo{}, &er44EvidenceRepo{}, nil, nil, log)
				rep := agentloop.FinalReport{
					RootCause: agentloop.RootCause{
						Status:      agentloop.StatusProven,
						Statement:   "latency 4321 ms exceeded budget",
						EvidenceIDs: []string{store.NewID().String()},
					},
				}
				return sink, rep
			},
			// Fantóm ID = dôkaz neexistuje → grounding bežal a flipol PROVEN.
			state: er44State{
				status: agentloop.StatusUnresolved, passed: true, unverified: false,
				reasonContains: []string{er44StatementNotGrounded}, denyGateUnavailable: true,
				warn: er44StatementNotGrounded,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &captureLogger{}
			sink, report := tc.setup(t, log)
			sink.threshold = 0.95
			got, passed, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), report)
			er44AssertState(t, got, passed, log, tc.state)
		})
	}
}

// TestER44SurvivorRepairErrorPathStates — P3 matica (rule 3). Nil seam je
// NEAKTÍVNY štrukturálne: applySurvivorRepair sa volá až po claim gate-i, ktorý
// pri nil evidence short-circuitne skôr (P1 nil seam) — repair sa s nil seamom
// nemôže stretnúť.
func TestER44SurvivorRepairErrorPathStates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport)
		state er44State
	}{
		{
			name: "store_error",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				evidA := store.NewID().String()
				evidB := store.NewID().String()
				// eliminated_by = fantóm (FAIL, nie store chyba) → claim gate
				// prejde; repair gate padne na evidB → P3 chybová cesta.
				repo := &er44EvidenceRepo{
					rows: []store.Evidence{
						{ID: mustUUID(t, evidA), RawResult: []byte(survivorRepairRaw)},
						{ID: mustUUID(t, evidB), RawResult: []byte(survivorRepairRaw)},
					},
					failIDs: map[pgtype.UUID]error{mustUUID(t, evidB): errors.New("db down")},
				}
				sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, log)
				rep := agentloop.FinalReport{
					RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evidA}},
					Hypotheses: []agentloop.Hypothesis{
						{ID: "H1", Status: "survived", EvidenceIDs: []string{evidA}},
						{ID: "H2", Status: "eliminated", EvidenceIDs: []string{evidB}, EliminatedBy: []string{store.NewID().String()}},
					},
					Claims: []agentloop.Claim{passingClaim(evidA)},
				}
				return sink, rep
			},
			// Recompute MUSÍ bežať aj po chybe repair gate-u → PROVEN sa zúži.
			// review finding (#265): H2 (repaired, neoverený protidôkaz) ostáva nevyvrátený
			// rival vedľa podloženého H1 → POTENTIAL_CANDIDATE (refine segment).
			state: er44State{
				status: agentloop.StatusPotentialCandidate, passed: false, unverified: true,
				reasonContains: []string{er44ReasonSurvivorRepair, "reason=potential_candidate"},
				warn:           er44WarnSurvivorStore,
			},
		},
		{
			name: "truncation",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				evidA := store.NewID().String()
				evidC := store.NewID().String()
				repo := &er44EvidenceRepo{rows: []store.Evidence{
					{ID: mustUUID(t, evidA), RawResult: []byte(survivorRepairRaw)},
					{ID: mustUUID(t, evidC), RawResult: sgTruncatedPlainRaw()},
				}}
				sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, log)
				rep := agentloop.FinalReport{
					RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evidA}},
					Hypotheses: []agentloop.Hypothesis{
						{ID: "H1", Status: "survived", EvidenceIDs: []string{evidA}},
						// review finding: grounded elimination_reason — prázdny
						// reason je fail-closed NOT grounded a COUNTER rola by padla.
						{ID: "H2", Status: "eliminated", EvidenceIDs: []string{evidC}, EliminatedBy: []string{evidC},
							EliminationReason: "sustained ingest latency 4321 ms observed on the node"},
					},
					Claims: []agentloop.Claim{passingClaim(evidA)},
				}
				return sink, rep
			},
			// Orezaný view má citovateľný obsah → eliminácia overená, žiadny
			// fail-closed signál (matica overuje, že sa nehlási falošne).
			state: er44State{
				status: agentloop.StatusProven, passed: true, unverified: false,
				denyGateUnavailable: true, denyWarn: er44WarnSurvivorStore,
			},
		},
		{
			name: "missing_evidence_id",
			setup: func(t *testing.T, log *captureLogger) (*reportSinkAdapter, agentloop.FinalReport) {
				t.Helper()
				evidA := store.NewID().String()
				phantom := store.NewID().String()
				repo := &er44EvidenceRepo{rows: []store.Evidence{
					{ID: mustUUID(t, evidA), RawResult: []byte(survivorRepairRaw)},
				}}
				sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, log)
				rep := agentloop.FinalReport{
					RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evidA}},
					Hypotheses: []agentloop.Hypothesis{
						{ID: "H1", Status: "survived", EvidenceIDs: []string{evidA}},
						{ID: "H2", Status: "eliminated", EvidenceIDs: []string{phantom}, EliminatedBy: []string{phantom}},
					},
					Claims: []agentloop.Claim{passingClaim(evidA)},
				}
				return sink, rep
			},
			state: er44State{
				status: agentloop.StatusPotentialCandidate, passed: true, unverified: false,
				reasonContains: []string{"elimination_not_backed"}, denyGateUnavailable: true,
				warn: er44WarnElimRepaired,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &captureLogger{}
			sink, report := tc.setup(t, log)
			sink.threshold = 0.95
			got, passed, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), report)
			er44AssertState(t, got, passed, log, tc.state)
		})
	}
}

// --- S4: evidenceStoreView = agent head view ----------------------

// d60Nato/d60Latin — dve DISJUNKTNÉ abecedy alfa tokenov: NATO pre HEAD časť
// raw (riadky 1-50 = to, čo agent videl), latin pre STRED/tail (51+ = obsah,
// ktorý agent nevidel). Tokeny musia byť (a) čisto alfabetické — číslice by
// normalizácia zrovnala na [num], susedné riadky by sa v okne matchedli navzájom
// a negatívny test by falošne PASSol; (b) navzájom disjunktne — inak nie je
// „obsah za head view" odlíšiteľný od head view a test by meral artifact
// fixture, nie geometriu pohľadu.
var (
	d60Nato  = []string{"alfa", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliett", "kilo", "lima", "mike", "november", "oscar", "papa", "quebec", "romeo", "sierra", "tango", "uniform", "victor", "whiskey", "xray", "yankee", "zulu"}
	d60Latin = []string{"prima", "secunda", "tertia", "quarta", "quinta", "sexta", "septima", "nona", "decima", "undecima", "duodecima", "terdecima", "quartadecima", "quintadecima", "sextadecima", "septimadecima"}
)

// d60TagPair — deterministická dvojica alfa tokenov jedinečná pre riadok i.
func d60TagPair(alpha []string, i int) (string, string) {
	n := len(alpha)
	return alpha[i%n], alpha[(i/n)%n]
}

// d60UUID — kanonický UUID pre riadok (normalizuje sa na [uuid] → claim ho môže
// meniť ľubovoľne bez vplyvu na ratio).
func d60UUID(seed int) string { return fmt.Sprintf("%08x-1111-4ccc-8ddd-%012x", seed, seed) }

// d60HeadLine — riadok HEAD časti (checkout stream, logfmt Loki-štýl).
func d60HeadLine(i int) string {
	w1, w2 := d60TagPair(d60Nato, i)
	return fmt.Sprintf("2026-10-05T14:%02d:%02dZ level=error pod=checkout-%s-%s req=%s msg=\"%s %s queue depth exceeded watermark\"",
		i%60, (3*i)%60, w1, w2, d60UUID(i), w1, w2)
}

// d60MidLine — riadok STRED/tail časti (payments stream — iný formát aj slovník,
// preto ho head-view okno nedokáže vysvetliť).
func d60MidLine(i int) string {
	w1, w2 := d60TagPair(d60Latin, i)
	return fmt.Sprintf("2026-10-05T15:%02d:%02dZ severity=critical host=paydb%s note=\"%s %s deadlock ix_invoice_state\" latency=%d",
		i%60, (5*i)%60, w1, w1, w2, 400+i)
}

// d60RawFixture — syntetický Loki-štýl raw_result s geometriou run d60bff9f
// 220 riadkov / ~28 kB (kópia veľkosti d60 raw
// ~28 585 znakov), head 1..50 checkout, 51+
// payments. Kómia fixture je zámerná — d60 mal 5× excerpt_mismatch na reálnych
// citáciách, ktoré agent v transcripte videl (head 50 riadkov).
func d60RawFixture(lines int) string {
	if lines < 52 {
		lines = 52
	}
	out := make([]string, 0, lines)
	for i := 1; i <= lines; i++ {
		if i <= 50 {
			out = append(out, d60HeadLine(i))
			continue
		}
		out = append(out, d60MidLine(i))
	}
	return strings.Join(out, "\n")
}

// d60Line — i-ty riadok rawu (1-indexovaný).
func d60Line(raw string, i int) string { return strings.Split(raw, "\n")[i-1] }

// TestEvidenceStoreViewAgentHeadView — S4: evidenceStoreView.Get
// vracia AGENT HEAD VIEW (prvých DefaultLineTruncate riadkov, BEZ truncation
// markeru), nie plný raw_result. Invarianty: (a) byte-parita s
// textutil.HeadLines(raw, agentloop.DefaultLineTruncate) = ten istý zdroj pravdy
// ako loop truncateLines; (b) obsah za head view (riadok 61+) v báze NIE JE;
// (c) #147 hranice (non-UUID / ErrNotFound → found=false, store chyba → error)
// NEZMENENÉ; (d) prázdny raw → prázdna báza (excerpt potom FAILne
// deterministicky, žiadne tiché exonerovanie claimu).
func TestEvidenceStoreViewAgentHeadView(t *testing.T) {
	raw := d60RawFixture(220)
	if n := strings.Count(raw, "\n") + 1; n <= agentloop.DefaultLineTruncate {
		t.Fatalf("fixture musí mať viac riadkov ako head strop, got %d", n)
	}
	evID := store.NewID().String()
	repo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, evID), RawResult: []byte(raw)}}

	mat, found, err := evidenceStoreView{repo: repo}.Get(context.Background(), evID)
	got := mat.Raw // requirement: Get vracia Material; porovnávacia báza je Raw
	if err != nil || !found {
		t.Fatalf("found=%v err=%v, want found=true bez chyby", found, err)
	}
	if want := textutil.HeadLines(raw, agentloop.DefaultLineTruncate); string(got) != want {
		t.Fatalf("Get nie je byte-parita HeadLines(raw, %d): got %d bajtov, want %d",
			agentloop.DefaultLineTruncate, len(got), len(want))
	}
	if n := strings.Count(string(got), "\n") + 1; n != agentloop.DefaultLineTruncate {
		t.Fatalf("head view má %d riadkov, want %d", n, agentloop.DefaultLineTruncate)
	}
	if len(got) >= len(raw) {
		t.Fatalf("head view nesmie byť celý raw (%d bajtov)", len(got))
	}
	if !strings.Contains(string(got), d60Line(raw, 50)) {
		t.Fatal("riadok 50 (posledný, čo agent videl) chýba v head view")
	}
	if strings.Contains(string(got), d60Line(raw, 61)) {
		t.Fatal("riadok 61 (agent ho NEvidel) nesmie byť v porovnávacej báze")
	}
	if strings.Contains(string(got), "[truncated") {
		t.Fatal("head view nesmie niesť truncation marker (bol by token navyše v báze)")
	}

	// testovací seam: lineTrunc > 0 sa rešpektuje.
	seamMat, _, _ := evidenceStoreView{repo: repo, lineTrunc: 3}.Get(context.Background(), evID)
	seam := seamMat.Raw
	if n := strings.Count(string(seam), "\n") + 1; n != 3 {
		t.Fatalf("seam lineTrunc=3: %d riadkov, want 3", n)
	}
	// efektívny default = zdieľaný agentloop default (žiadny druhý literál 50;
	// cmd Config.LineTruncate nikdy nenastavuje → investigate_adapters.go:126).
	if gotN := (evidenceStoreView{repo: repo}).effectiveLineTrunc(); gotN != agentloop.DefaultLineTruncate {
		t.Fatalf("effectiveLineTrunc = %d, want agentloop.DefaultLineTruncate = %d", gotN, agentloop.DefaultLineTruncate)
	}

	// prázdny raw_result → prázdna porovnávacia báza, found=true.
	emptyID := store.NewID().String()
	emptyRepo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, emptyID)}}
	if em, f, e := (evidenceStoreView{repo: emptyRepo}).Get(context.Background(), emptyID); !f || e != nil || len(em.Raw) != 0 {
		t.Fatalf("prázdny raw: got %d bajtov found=%v err=%v, want 0 bajtov + found + bez chyby", len(em.Raw), f, e)
	}

	// #147 hranice MUSIA ostať nezmenené (orezáva sa až báza, nie existencia).
	if bm, f, e := (evidenceStoreView{repo: repo}).Get(context.Background(), "E1"); bm.Raw != nil || f || e != nil {
		t.Fatalf("non-UUID #147 hranica: got %v/%v/%v, want nil/false/nil", bm.Raw, f, e)
	}
	if _, f, e := (evidenceStoreView{repo: repo}).Get(context.Background(), store.NewID().String()); f || e != nil {
		t.Fatalf("ErrNotFound hranica: got found=%v err=%v, want false/nil", f, e)
	}
	down := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, evID)}, getErr: errors.New("db down")}
	if _, f, e := (evidenceStoreView{repo: down}).Get(context.Background(), evID); f || e == nil {
		t.Fatalf("store chyba hranica: got found=%v err=%v, want false/error", f, e)
	}
}

// TestEvidenceStoreViewTruncatedFlag — requirement (S1)
// evidenceStoreView.Get nesie Material.Truncated — pure compute (počet riadkov
// plného raw > efektívny head strop) nad už načítanými bajtmi; Raw bajty
// ostávajú byte-parita HeadLines (#153). Hranice: 220-riadkový raw → true;
// krátky raw (5 riadkov) → false; presne na strope → false (HeadLines nič
// neorezal); seam lineTrunc=3 → true; prázdny raw → false.
func TestEvidenceStoreViewTruncatedFlag(t *testing.T) {
	raw220 := d60RawFixture(220)
	evID := store.NewID().String()
	repo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, evID), RawResult: []byte(raw220)}}

	mat, found, err := evidenceStoreView{repo: repo}.Get(context.Background(), evID)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v, want found=true bez chyby", found, err)
	}
	if !mat.Truncated {
		t.Fatalf("220-riadkový raw musí mať Truncated=true (strop %d)", agentloop.DefaultLineTruncate)
	}

	// krátky raw: 5 riadkov → netruncované.
	short := strings.Join([]string{d60HeadLine(1), d60HeadLine(2), d60HeadLine(3), d60HeadLine(4), d60HeadLine(5)}, "\n")
	shortID := store.NewID().String()
	shortRepo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, shortID), RawResult: []byte(short)}}
	if m, f, e := (evidenceStoreView{repo: shortRepo}).Get(context.Background(), shortID); !f || e != nil || m.Truncated {
		t.Fatalf("5-riadkový raw: Truncated=%v found=%v err=%v, want false/true/nil", m.Truncated, f, e)
	}

	// presne na strope (DefaultLineTruncate riadkov) → HeadLines neorezal → false.
	exact := strings.Repeat("line\n", agentloop.DefaultLineTruncate-1) + "line"
	if n := strings.Count(exact, "\n") + 1; n != agentloop.DefaultLineTruncate {
		t.Fatalf("fixture: %d riadkov, want %d", n, agentloop.DefaultLineTruncate)
	}
	exactID := store.NewID().String()
	exactRepo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, exactID), RawResult: []byte(exact)}}
	if m, f, e := (evidenceStoreView{repo: exactRepo}).Get(context.Background(), exactID); !f || e != nil || m.Truncated {
		t.Fatalf("presne %d riadkov: Truncated=%v, want false (hranica bez orezania)", agentloop.DefaultLineTruncate, m.Truncated)
	}

	// jeden riadok navyše (strop+1) → true + Raw byte-parita HeadLines.
	over := exact + "\nline"
	overID := store.NewID().String()
	overRepo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, overID), RawResult: []byte(over)}}
	m, f, e := (evidenceStoreView{repo: overRepo}).Get(context.Background(), overID)
	if !f || e != nil || !m.Truncated {
		t.Fatalf("strop+1 riadkov: Truncated=%v found=%v err=%v, want true/true/nil", m.Truncated, f, e)
	}
	if want := textutil.HeadLines(over, agentloop.DefaultLineTruncate); string(m.Raw) != want {
		t.Fatal("Raw nesmie byť ovplyvnený Truncated computation — byte-parita HeadLines zlyhala")
	}

	// testovací seam lineTrunc=3: orezané → true.
	if m, f, e := (evidenceStoreView{repo: repo, lineTrunc: 3}).Get(context.Background(), evID); !f || e != nil || !m.Truncated {
		t.Fatalf("seam lineTrunc=3: Truncated=%v, want true", m.Truncated)
	}

	// prázdny raw → false (žiadne riadky na orezanie).
	emptyID := store.NewID().String()
	emptyRepo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, emptyID)}}
	if m, f, e := (evidenceStoreView{repo: emptyRepo}).Get(context.Background(), emptyID); !f || e != nil || m.Truncated {
		t.Fatalf("prázdny raw: Truncated=%v, want false", m.Truncated)
	}
}

// kl60RawFixture — 60-riadková key-line fixture (requirement): riadok 53
// nesie anchor entitu, zvyšok bez anchorov (jediný match = riadok 53, teda
// okno ±DefaultKeyLineWindow = riadky 48..58; head = prvých 50).
func kl60RawFixture(entity string) string {
	out := make([]string, 0, 60)
	for i := 1; i <= 60; i++ {
		if i == 53 {
			out = append(out, fmt.Sprintf("line-%03d entity=%s state=broken", i, entity))
			continue
		}
		out = append(out, fmt.Sprintf("line-%03d state=steady", i))
	}
	return strings.Join(out, "\n")
}

// TestEvidenceStoreViewKeyLineEntityView — requirement S3 (AK-1 carrier
// adaptérová úroveň): evidenceStoreView.Get so zdrojovou query vracia KEY-LINE
// ENTITY-VIEW — head (DefaultLineTruncate) ∪ ±DefaultKeyLineWindow okolo
// anchor matchov query (entita na riadku 53/60 za head-50 hranicou); byte-parita
// s textutil.KeyLineView (JEDINÝ zdroj geometrie — symetria s agentloop
// doRefetch, parita "gate báza ⊇ agent view"); báza je markerless (doktrína
// #153) a Truncated = !covered (view nepokrýva celý raw → riadky 59..60).
// Query bez zhodného anchoru → #153 head fallback (byte-parita HeadLines).
func TestEvidenceStoreViewKeyLineEntityView(t *testing.T) {
	const entity = "report-service.example.com"
	raw := kl60RawFixture(entity)
	query := `{host="` + entity + `"}`
	evID := store.NewID().String()
	repo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, evID), RawResult: []byte(raw), Query: query}}

	mat, found, err := evidenceStoreView{repo: repo}.Get(context.Background(), evID)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v, want found=true bez chyby", found, err)
	}
	want, wantCovered := textutil.KeyLineView(raw, []string{entity}, agentloop.DefaultLineTruncate, textutil.DefaultKeyLineWindow)
	if string(mat.Raw) != want {
		t.Fatalf("view != textutil.KeyLineView (geometria sa rozišla): got %d bajtov, want %d", len(mat.Raw), len(want))
	}
	if mat.Truncated != !wantCovered {
		t.Fatalf("Truncated=%v, want %v (!covered — riadky 59..60 vynechané)", mat.Truncated, !wantCovered)
	}
	if !strings.Contains(string(mat.Raw), "entity="+entity) {
		t.Fatal("riadok 53 (anchor entita) musí byť v báze")
	}
	if strings.Contains(string(mat.Raw), "line-059") || strings.Contains(string(mat.Raw), "line-060") {
		t.Fatal("riadky 59..60 (mimo okna) nesmú byť v báze")
	}
	if strings.Contains(string(mat.Raw), "[truncated") {
		t.Fatal("porovnávacia báza musí byť markerless (#153 doktrína)")
	}
	if mat.SourceQuery != query {
		t.Fatalf("SourceQuery = %q, want %q (F-311)", mat.SourceQuery, query)
	}

	// Query bez zhodného anchoru → head fallback (byte-parita #153 nezmenená).
	repo2 := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, evID), RawResult: []byte(raw), Query: `{service_name="unrelated-service"}`}}
	mat2, _, _ := evidenceStoreView{repo: repo2}.Get(context.Background(), evID)
	if string(mat2.Raw) != textutil.HeadLines(raw, agentloop.DefaultLineTruncate) {
		t.Fatal("query bez zhody: báza musí byť byte-parita HeadLines (#153 fallback)")
	}
}

// TestEvidenceStoreViewSourceIdentityParity — S-A (requirement)
// evidenceStoreView.Get nesie Material.SourceTool (kanonické meno toolu) a
// key-line anchory počíta z citation.SourceIdentity(tool, query) — ROVNAKÁ
// kompozícia, akú vracia evidenceFetcherAdapter.Fetch agentovi (parita
// gate⊇agent konštrukciou). Fixtúra: query bez vlastného anchoru — jediný
// anchor "loki" pochádza z tool meny; okno okolo riadku 53 (za head-50
// hranicou) sa otvorí LEN vďaka tomu, že zdroj nesie tool identitu. Kontrola bez tool identity =
// head fallback (riadok 53 v báze nie je) — identita je load-bearing.
func TestEvidenceStoreViewSourceIdentityParity(t *testing.T) {
	raw := kl60RawFixture("loki")
	query := `{service_name="unrelated-service"}`
	evID := store.NewID().String()
	repo := &fakeEvidenceRepo{last: &store.Evidence{
		ID: mustUUID(t, evID), RawResult: []byte(raw), Query: query, Tool: "loki_query",
	}}

	mat, found, err := evidenceStoreView{repo: repo}.Get(context.Background(), evID)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v, want found=true bez chyby", found, err)
	}
	if mat.SourceTool != "loki_query" {
		t.Fatalf("SourceTool = %q, want %q (S-A kanonické meno toolu)", mat.SourceTool, "loki_query")
	}
	if mat.SourceQuery != query {
		t.Fatalf("SourceQuery = %q, want %q (F-311 — čistá ev.Query bez kompozície)", mat.SourceQuery, query)
	}
	composed := citation.SourceIdentity("loki_query", query)
	if !slices.Contains(anchorextract.Values(composed), "loki") {
		t.Fatal("kompozícia musí niesť anchor 'loki' z tool identity")
	}
	want, wantCovered := textutil.KeyLineView(raw, anchorextract.Values(composed), agentloop.DefaultLineTruncate, textutil.DefaultKeyLineWindow)
	if string(mat.Raw) != want {
		t.Fatalf("view != KeyLineView(Values(SourceIdentity)): got %d bajtov, want %d", len(mat.Raw), len(want))
	}
	if mat.Truncated != !wantCovered {
		t.Fatalf("Truncated=%v, want %v (!covered)", mat.Truncated, !wantCovered)
	}
	if !strings.Contains(string(mat.Raw), "entity=loki") {
		t.Fatal("riadok 53 (tool-identity anchor loki) musí byť v báze (okno za head-50)")
	}

	// Kontrola: bez tool identity (query bez anchoru) = #153 head fallback.
	ctrlRepo := &fakeEvidenceRepo{last: &store.Evidence{
		ID: mustUUID(t, evID), RawResult: []byte(raw), Query: query,
	}}
	ctrl, _, _ := evidenceStoreView{repo: ctrlRepo}.Get(context.Background(), evID)
	if string(ctrl.Raw) != textutil.HeadLines(raw, agentloop.DefaultLineTruncate) {
		t.Fatal("bez tool identity: báza musí byť byte-parita HeadLines (#153 fallback)")
	}
	if strings.Contains(string(ctrl.Raw), "line-053") {
		t.Fatal("bez tool identity riadok 53 v báze byť nesmie (head 50)")
	}
}

// envelopeJSON — S-1 (requirement): fixture single-key jsonb textová
// obálka PRESNE v tvare produkčnej cesty jsonbSafeEvidence
// (json.Marshal map[string]string{"text": payload}).
func envelopeJSON(t *testing.T, payload string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"text": payload})
	if err != nil {
		t.Fatalf("envelope fixture: %v", err)
	}
	return string(b)
}

// TestEvidenceStoreViewEnvelopeDecodeH1 — S-1 (requirement, defekt H1)
// produkčný dôkaz na adaptérovej úrovni. Anchors nad ULOŽENOU escapovanou
// obálkou `{"text":"…"}` nenájde žiadnu svc kotvu — za `\n` escape nasleduje
// zlepené `nLiteLLM`/`nloki`/`ncnpg`, takže `\b` svcRe sa nerozhodí; po
// dekódovaní payloadu ich nájde (litellm/loki/cnpg). evidenceStoreView.Get
// preto vracia Raw = DEKÓDOVANÝ payload (žiadne `{"text"` ani `\n` escape),
// Truncated=false pre krátky payload.
func TestEvidenceStoreViewEnvelopeDecodeH1(t *testing.T) {
	payload := "x\nLiteLLM y\nloki: no errors observed\ncnpg cluster healthy"
	env := envelopeJSON(t, payload)

	if got := anchorextract.Anchors(env); len(got) != 0 {
		t.Fatalf("Anchors(escapovaná obálka) = %v, want prázdne (H1 dôkaz)", got)
	}
	decodedValues := anchorextract.Values(payload)
	for _, want := range []string{"litellm", "loki", "cnpg"} {
		if !slices.Contains(decodedValues, want) {
			t.Fatalf("Values(dekódovaný payload) = %v, chýba %q (H1 dôkaz)", decodedValues, want)
		}
	}

	evID := store.NewID().String()
	repo := &fakeEvidenceRepo{last: &store.Evidence{
		ID: mustUUID(t, evID), RawResult: []byte(env), Query: `{service_name="litellm"}`,
	}}
	mat, found, err := evidenceStoreView{repo: repo}.Get(context.Background(), evID)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v, want found=true bez chyby", found, err)
	}
	if string(mat.Raw) != payload {
		t.Fatalf("Material.Raw = %q, want dekódovaný payload %q", mat.Raw, payload)
	}
	if strings.Contains(string(mat.Raw), `{"text"`) || strings.Contains(string(mat.Raw), `\n`) {
		t.Fatal("Raw nesmie niesť JSON obálku ani \\n escape (S-1)")
	}
	if mat.Truncated {
		t.Fatal("krátky dekódovaný payload: Truncated musí byť false (covered)")
	}
}

// TestReportSinkAdapterSaveCitationGateHeadViewGeometry — end-to-end
// cez reportSinkAdapter.Save (+ requirement quoted_evidence snippety)
// claim s head-view snippetom (riadky 1..50) PASSne a zostane v claims[]; claim
// so snippetom z riadkov 61+ (obsah, ktorý agent nikdy nevidel) FAILne
// excerpt_mismatch „below threshold" a downgrade na hypothesis UNRESOLVED.
// Reprodukuje geometriu run d60bff9f
// 5× similarity 0.007–0.018 pri prahu 0.85) deterministicky a offline.
func TestReportSinkAdapterSaveCitationGateHeadViewGeometry(t *testing.T) {
	raw := d60RawFixture(220)
	invID := store.NewID().String()
	evID := store.NewID().String()
	evRepo := &fakeEvidenceRepo{last: &store.Evidence{ID: mustUUID(t, evID), RawResult: []byte(raw)}}
	repRepo := &fakeReportRepo{}
	sink := newReportSink(repRepo, evRepo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera

	headQuote := d60Line(raw, 7) + "\n" + d60Line(raw, 8) // verbatim z head view
	midQuote := d60Line(raw, 61) + "\n" + d60Line(raw, 62)
	// requirement: quoted_evidence snippety — head fragment matchuje head view
	// mid fragment (obsah za head view) nemá v head view žiadnu zhodu.
	midW1, midW2 := d60TagPair(d60Latin, 61)
	headSnippet := "queue depth exceeded watermark"
	midSnippet := fmt.Sprintf("%s %s deadlock", midW1, midW2)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "queue watermark"},
		Claims: []agentloop.Claim{
			{Text: headQuote, EvidenceIDs: []string{evID}, QuotedEvidence: []string{headSnippet}},
			{Text: midQuote, EvidenceIDs: []string{evID}, QuotedEvidence: []string{midSnippet}},
		},
	}
	if err := sink.Save(context.Background(), invID, rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := repRepo.lastCreate
	if got == nil {
		t.Fatal("Create nevolaný pre neexistujúci report")
	}
	var persisted agentloop.FinalReport
	if err := json.Unmarshal(got.JSON, &persisted); err != nil {
		t.Fatalf("report.json nie je platný JSON: %v", err)
	}
	// head-view citácia ostala ako ROOT CAUSE claim (RC-C bug ju zahodil).
	if len(persisted.Claims) != 1 || persisted.Claims[0].Text != headQuote {
		t.Fatalf("claims po gate = %+v, want 1 claim s head-quote", persisted.Claims)
	}
	// citácia za head view → rejected claim (review finding #209: REJECTED_CLAIM mimo
	// hypotheses[]) s „below threshold".
	if len(persisted.Hypotheses) != 0 {
		t.Fatalf("hypotheses = %d, očakávam 0 (downgradovaný claim nie je hypotéza)", len(persisted.Hypotheses))
	}
	foundMid := false
	for _, h := range persisted.RejectedClaims {
		if h.Text != midQuote {
			continue
		}
		foundMid = true
		if h.Status != agentloop.StatusRejectedClaim {
			t.Fatalf("downgrade status = %q, want REJECTED_CLAIM", h.Status)
		}
		if !strings.Contains(h.EliminationReason, "below threshold") {
			t.Fatalf("elimination_reason = %q, want obsahuje 'below threshold' (#148 formát)", h.EliminationReason)
		}
	}
	if !foundMid {
		t.Fatalf("mid-quote claim nie je v rejected_claims; rejected=%+v", persisted.RejectedClaims)
	}
	// root cause PROVEN → UNRESOLVED (aspoň jeden claim FAILol).
	if got.RootCauseStatus != agentloop.StatusUnresolved {
		t.Fatalf("root_cause_status = %q, want UNRESOLVED", got.RootCauseStatus)
	}
	// review finding: verdict_reason nesie bez-ID segment demócie —
	// FAIL claim bol odstránený z claims[], takže segment s claim_index=1 /
	// evidence_id by odkazoval mimo uloženého reportu; detail ostáva
	// v rejected_claims[] (assert vyššie: 'below threshold').
	if !strings.Contains(persisted.VerdictReason, "downgrade: citation gate FAIL claimov") {
		t.Fatalf("verdict_reason %q neobsahuje segment demócie citation gate", persisted.VerdictReason)
	}
	if strings.Contains(persisted.VerdictReason, "claim_index=") {
		t.Fatalf("verdict_reason %q odkazuje na claim_index mimo záverečných claims[]", persisted.VerdictReason)
	}
}

// ---  S2: E-06 perzistencia hypotéz z reportu ----------------------

// fakeHypothesisRepo — fake store.HypothesisRepository; UpsertAll zachytí
// posledné investigation id + riadky a vráti nakonfigurovanú chybu (issue
// #161 S2: overenie E-06 zrkadla a fallback vetvy report sinku bez tx).
// listRows/listErr (review finding nález 7) simulujú načítanie E-06 pre
// close hook (ListByInvestigation).
type fakeHypothesisRepo struct {
	upsertCalls int
	lastInvID   pgtype.UUID
	lastRows    []store.Hypothesis
	upsertErr   error
	listRows    []store.Hypothesis
	listErr     error
}

func (r *fakeHypothesisRepo) Create(context.Context, store.Hypothesis) error { return nil }
func (r *fakeHypothesisRepo) Get(context.Context, pgtype.UUID) (store.Hypothesis, error) {
	return store.Hypothesis{}, store.ErrNotFound
}
func (r *fakeHypothesisRepo) Update(context.Context, store.Hypothesis) error { return nil }
func (r *fakeHypothesisRepo) Delete(context.Context, pgtype.UUID) error      { return nil }
func (r *fakeHypothesisRepo) ListByInvestigation(context.Context, pgtype.UUID) ([]store.Hypothesis, error) {
	return r.listRows, r.listErr
}

func (r *fakeHypothesisRepo) UpsertAll(_ context.Context, investigationID pgtype.UUID, hyps []store.Hypothesis) error {
	r.upsertCalls++
	r.lastInvID = investigationID
	r.lastRows = hyps
	return r.upsertErr
}

// countWarns — počet Warn záznamov daného msg v captureLogger (#161 S2).
func countWarns(c *captureLogger, msg string) int {
	n := 0
	for _, w := range c.warns {
		if w.msg == msg {
			n++
		}
	}
	return n
}

// TestMapReportHypothesesStatusNormalization — status → DB CHECK množina
// (000007 + 000034: ACTIVE|PROVEN|ELIMINATED|UNRESOLVED): ELIMINATED_ALL
// (agentloop root-cause konštanta, model ju môže použiť aj pri hypotéze) →
// ELIMINATED; prázdny a neznámy status → UNRESOLVED. review finding #209 D1: hodnoty sa
// porovnávajú case-insensitive a bez okrajových medzier (prompt žiada
// lowercase). CHECK nesmie padnúť pre žiadny vstup.
func TestMapReportHypothesesStatusNormalization(t *testing.T) {
	invID := store.NewID().String()
	cases := []struct{ in, want string }{
		{agentloop.StatusProven, "PROVEN"},
		{agentloop.StatusEliminatedAll, "ELIMINATED"},
		{"ELIMINATED", "ELIMINATED"},
		{"UNRESOLVED", "UNRESOLVED"},
		// review finding #209 D1 — model posiela lowercase (prompt.go HYPOTHESIS DISCIPLINE).
		{agentloop.StatusActive, agentloop.StatusActive},
		{"active", agentloop.StatusActive},
		{"Active", agentloop.StatusActive},
		{" active ", agentloop.StatusActive},
		{"ACTIVE", agentloop.StatusActive},
		// Q7/#204 B7 — slovník survived|eliminated|proven: survived = survivor
		// (DB nemá SURVIVED, survivor status je ACTIVE), case-insensitive.
		{"survived", agentloop.StatusActive},
		{"SURVIVED", agentloop.StatusActive},
		{"Survived", agentloop.StatusActive},
		{" survived ", agentloop.StatusActive},
		{"proven", "PROVEN"},
		{"Proven", "PROVEN"},
		{"eliminated", "ELIMINATED"},
		{"eliminated_all", "ELIMINATED"},
		{"unresolved", "UNRESOLVED"},
		// review finding #218 nález 7 — ABANDONED je platný E-06 stav (000040); bez
		// case by ho default zhodil na UNRESOLVED a close hook by stratil
		// sémantiku opustenia.
		{agentloop.StatusAbandoned, agentloop.StatusAbandoned},
		{"abandoned", agentloop.StatusAbandoned},
		{" Abandoned ", agentloop.StatusAbandoned},
		{"", "UNRESOLVED"},
		{"weird-status", "UNRESOLVED"},
	}
	for _, tc := range cases {
		rows, ok := mapReportHypotheses(invID,
			[]agentloop.Hypothesis{{Text: "H", Status: tc.in}}, nil, nilLogger())
		if !ok || len(rows) != 1 {
			t.Fatalf("status %q: ok=%v rows=%d", tc.in, ok, len(rows))
		}
		if rows[0].Status != tc.want {
			t.Fatalf("status %q → %q, očakávam %q", tc.in, rows[0].Status, tc.want)
		}
	}
}

// TestNormalizeHypothesisStatusWarnOnUnknown — review finding #209 D1: neznáma
// NEPRÁZDNA hodnota → UNRESOLVED + WARN hypothesis_status_normalized (konvencia
// normalizeRootCauseStatus). Prázdny status (syntetizovaný report) a známe
// hodnoty v ľubovoľnej case WARN nespúšťajú; nil logger nespadne.
func TestNormalizeHypothesisStatusWarnOnUnknown(t *testing.T) {
	log := &captureLogger{}
	if got := agentloop.NormalizeHypothesisStatus("weird-status", log); got != agentloop.StatusUnresolved {
		t.Fatalf("weird-status → %q, očakávam UNRESOLVED", got)
	}
	if got := countWarns(log, "hypothesis_status_normalized"); got != 1 {
		t.Fatalf("WARN hypothesis_status_normalized = %d, očakávam 1", got)
	}
	if kv := log.warns[0].kv; kv["from"] != "weird-status" || kv["to"] != agentloop.StatusUnresolved {
		t.Fatalf("WARN polia = %v, očakávam from=weird-status to=UNRESOLVED", kv)
	}
	if got := agentloop.NormalizeHypothesisStatus("weird-status", nil); got != agentloop.StatusUnresolved {
		t.Fatalf("nil logger: %q, očakávam UNRESOLVED bez paniky", got)
	}

	clean := &captureLogger{}
	for _, in := range []string{"", "active", "Active", "PROVEN", "eliminated", "unresolved", " active ", "survived", "SURVIVED", "abandoned", "ABANDONED"} {
		agentloop.NormalizeHypothesisStatus(in, clean)
	}
	if got := countWarns(clean, "hypothesis_status_normalized"); got != 0 {
		t.Fatalf("WARN pre známe/prázdne statusy = %d, očakávam 0", got)
	}
}

// TestMapReportHypothesesFieldsAndClaimDowngradeShape — mapovanie polí: nové
// store ID, investigation id z parametra, text verbatim (aj prázdny — NOT
// NULL), downgrade shape claimu (UNRESOLVED + elimination_reason → reason,
// nie NULL), prázdny dôvod → NULL, prázdny zoznam → prázdny slice (mirror
// semantika: UpsertAll potom vyčistí tabuľku).
func TestMapReportHypothesesFieldsAndClaimDowngradeShape(t *testing.T) {
	invID := store.NewID().String()
	evID := store.NewID().String()
	rows, ok := mapReportHypotheses(invID, []agentloop.Hypothesis{{
		ID:                "claim-3", // model ID sa NEPRENÁŠA — PK generuje store
		Text:              "network latency between microservices increased sharply overnight",
		Status:            agentloop.StatusUnresolved,
		EvidenceIDs:       []string{evID},
		EliminationReason: "excerpt mismatch (similarity below threshold)",
	}}, nil, nilLogger())
	if !ok || len(rows) != 1 {
		t.Fatalf("ok=%v rows=%d, očakávam 1 riadok", ok, len(rows))
	}
	row := rows[0]
	if row.ID == (pgtype.UUID{}) {
		t.Fatal("ID riadku nie je vygenerované (store.NewID)")
	}
	if row.InvestigationID != mustUUID(t, invID) {
		t.Fatalf("investigation_id = %v, očakávam %s", row.InvestigationID, invID)
	}
	if row.Text != "network latency between microservices increased sharply overnight" {
		t.Fatalf("text = %q, očakávam verbatim text claimu", row.Text)
	}
	if row.Status != agentloop.StatusUnresolved {
		t.Fatalf("status = %q, očakávam UNRESOLVED", row.Status)
	}
	if len(row.EvidenceIDs) != 1 || row.EvidenceIDs[0] != mustUUID(t, evID) {
		t.Fatalf("evidence_ids = %v, očakávam [%s]", row.EvidenceIDs, evID)
	}
	if !row.Reason.Valid || !strings.Contains(row.Reason.String, "below threshold") {
		t.Fatalf("reason = %+v, očakávam Valid s 'below threshold'", row.Reason)
	}

	// Prázdny text + prázdny dôvod → text "", reason NULL.
	rows2, ok := mapReportHypotheses(invID, []agentloop.Hypothesis{{Status: agentloop.StatusProven}}, nil, nilLogger())
	if !ok || len(rows2) != 1 {
		t.Fatalf("ok=%v rows=%d, očakávam 1 riadok", ok, len(rows2))
	}
	if rows2[0].Text != "" {
		t.Fatalf("text = %q, očakávam prázdny (NOT NULL, \"\" je platná hodnota)", rows2[0].Text)
	}
	if rows2[0].Reason.Valid {
		t.Fatalf("reason = %+v, očakávam NULL pre prázdny elimination_reason", rows2[0].Reason)
	}

	// Prázdny zoznam → prázdny (nie nil-ovaný) slice; ok=true (zrkadlo vyčistí).
	rows3, ok := mapReportHypotheses(invID, nil, nil, nilLogger())
	if !ok || rows3 == nil || len(rows3) != 0 {
		t.Fatalf("prázdny vstup: ok=%v rows=%v, očakávam prázdny slice s ok=true", ok, rows3)
	}
}

// TestMapReportHypothesesDropsInvalidEvidenceIDs — neplatné UUID (#146 garbage
// ako "E1") sa zahodia s WARN per ID; platné ostávajú; všetky neplatné →
// prázdne pole (NOT NULL DEFAULT '{}').
func TestMapReportHypothesesDropsInvalidEvidenceIDs(t *testing.T) {
	invID := store.NewID().String()
	valid := store.NewID().String()
	log := &captureLogger{}
	rows, ok := mapReportHypotheses(invID, []agentloop.Hypothesis{{
		Text: "H", Status: agentloop.StatusProven,
		EvidenceIDs: []string{valid, "E1", "", "not-a-uuid"},
	}}, nil, log)
	if !ok || len(rows) != 1 {
		t.Fatalf("ok=%v rows=%d", ok, len(rows))
	}
	if len(rows[0].EvidenceIDs) != 1 || rows[0].EvidenceIDs[0] != mustUUID(t, valid) {
		t.Fatalf("evidence_ids = %v, očakávam len platné [%s]", rows[0].EvidenceIDs, valid)
	}
	if got := countWarns(log, "hypothesis_evidence_id_dropped"); got != 3 {
		t.Fatalf("WARN hypothesis_evidence_id_dropped = %d, očakávam 3 (E1, prázdne, not-a-uuid)", got)
	}

	allBad, ok := mapReportHypotheses(invID, []agentloop.Hypothesis{{
		Text: "H", Status: agentloop.StatusProven, EvidenceIDs: []string{"E1"},
	}}, nil, nilLogger())
	if !ok || allBad[0].EvidenceIDs == nil || len(allBad[0].EvidenceIDs) != 0 {
		t.Fatalf("všetky neplatné: ok=%v evidence_ids=%v, očakávam prázdne pole", ok, allBad[0].EvidenceIDs)
	}
}

// TestMapReportHypothesesInvalidInvestigationID — neplatné investigation id →
// (nil, false) + WARN: hypotézy sa preskočia, Save to nikdy nezmení na chybu
// (report sa uloží aj tak — vetva je poistka mapovacej funkcie).
func TestMapReportHypothesesInvalidInvestigationID(t *testing.T) {
	log := &captureLogger{}
	rows, ok := mapReportHypotheses("not-a-uuid", []agentloop.Hypothesis{{Text: "H", Status: "PROVEN"}}, nil, log)
	if ok || rows != nil {
		t.Fatalf("ok=%v rows=%v, očakávam (nil, false)", ok, rows)
	}
	if got := countWarns(log, "hypothesis_persist_skipped"); got != 1 {
		t.Fatalf("WARN hypothesis_persist_skipped = %d, očakávam 1", got)
	}
}

// TestMapReportHypothesesHybridOrdAndRejectedStatus — review finding #209 D3 (HYBRID)
// rejected_claims[] sa mapujú ZA hypotézy (poradie v slice = ord; hypotézy
// 1..H, rejected H+1..H+R, UpsertAll ord odvodzuje z indexu), so statusom
// REJECTED_CLAIM priamo — bez normalize a bez WARN; forenzná stopa (text,
// evidence_ids, quoted_evidence, reason) ostáva. Opakované mapovanie dáva
// rovnaké poradie a statusy (idempotentný tvar pre UpsertAll).
func TestMapReportHypothesesHybridOrdAndRejectedStatus(t *testing.T) {
	invID := store.NewID().String()
	evHyp, evRej := store.NewID().String(), store.NewID().String()
	quote := "p99 latency rose from 120ms to 950ms within ten minutes"
	reason := "citation gate: excerpt similarity 0.100 below threshold"
	hyps := []agentloop.Hypothesis{
		{Text: "aktívna hypotéza", Status: "active", EvidenceIDs: []string{evHyp}},
		{Text: "vylúčená hypotéza", Status: "eliminated", EliminationReason: "protidôkaz v E-05"},
	}
	rejected := []agentloop.Hypothesis{{
		Text:              "claim zamietnutý citation gate",
		Status:            agentloop.StatusRejectedClaim,
		EvidenceIDs:       []string{evRej},
		QuotedEvidence:    []string{quote},
		EliminationReason: reason,
	}}
	log := &captureLogger{}
	rows, ok := mapReportHypotheses(invID, hyps, rejected, log)
	if !ok || len(rows) != 3 {
		t.Fatalf("ok=%v rows=%d, očakávam 3 (2 hypotézy + 1 rejected)", ok, len(rows))
	}
	if rows[0].Status != agentloop.StatusActive {
		t.Fatalf("rows[0].status = %q, očakávam ACTIVE (lowercase 'active' cez normalize)", rows[0].Status)
	}
	if rows[1].Status != "ELIMINATED" {
		t.Fatalf("rows[1].status = %q, očakávam ELIMINATED", rows[1].Status)
	}
	// Ord law: rejected ide ZA hypotézy (posledný riadok), status priamo.
	if rows[2].Status != agentloop.StatusRejectedClaim {
		t.Fatalf("rows[2].status = %q, očakávam REJECTED_CLAIM", rows[2].Status)
	}
	if rows[2].Text != rejected[0].Text {
		t.Fatalf("rows[2].text = %q, očakávam text rejected claimu", rows[2].Text)
	}
	if len(rows[2].EvidenceIDs) != 1 || rows[2].EvidenceIDs[0] != mustUUID(t, evRej) {
		t.Fatalf("rows[2].evidence_ids = %v, očakávam [%s]", rows[2].EvidenceIDs, evRej)
	}
	var quotes []string
	if err := json.Unmarshal(rows[2].QuotedEvidence, &quotes); err != nil || len(quotes) != 1 || quotes[0] != quote {
		t.Fatalf("rows[2].quoted_evidence = %s (err=%v), očakávam [%q]", rows[2].QuotedEvidence, err, quote)
	}
	if !rows[2].Reason.Valid || rows[2].Reason.String != reason {
		t.Fatalf("rows[2].reason = %+v, očakávam %q", rows[2].Reason, reason)
	}
	// Rejected status nejde cez normalize → žiadny WARN; známe lowercase
	// hypotézy tiež nie (WARN je len pre neznáme hodnoty).
	if got := countWarns(log, "hypothesis_status_normalized"); got != 0 {
		t.Fatalf("WARN hypothesis_status_normalized = %d, očakávam 0 (rejected sa nehodnotí, 'active'/'eliminated' sú známe)", got)
	}
	// Stabilita: druhé mapovanie dáva rovnaké statusy v rovnakom poradí.
	again, ok := mapReportHypotheses(invID, hyps, rejected, nilLogger())
	if !ok || len(again) != len(rows) {
		t.Fatalf("re-map: ok=%v rows=%d, očakávam %d", ok, len(again), len(rows))
	}
	for i := range again {
		if again[i].Status != rows[i].Status || again[i].Text != rows[i].Text {
			t.Fatalf("re-map riadok %d = (%q,%q), prvý beh (%q,%q)", i, again[i].Text, again[i].Status, rows[i].Text, rows[i].Status)
		}
	}
}

// TestReportSinkAdapterSavePersistsHypothesesFallback — bez tx-kapacity (nil
// pool) sa report uloží ako doteraz a hypotézy sa zapíšu netransakčne cez
// hypotheses repo: zrkadlo finálneho stavu (statusy normalizované), prázdny
// zoznam druhej Save → UpsertAll s prázdnym slice (vyčistenie tabuľky).
func TestReportSinkAdapterSavePersistsHypothesesFallback(t *testing.T) {
	invID := store.NewID().String()
	repRepo := &fakeReportRepo{}
	hypRepo := &fakeHypothesisRepo{}
	sink := newReportSink(repRepo, &fakeEvidenceRepo{}, hypRepo, nil, nilLogger())

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "prvá hypotéza", Status: agentloop.StatusProven, EvidenceIDs: []string{store.NewID().String()}},
			{ID: "H2", Text: "druhá hypotéza", Status: agentloop.StatusEliminatedAll, EliminationReason: "eliminated by evidence"},
		},
	}
	if err := sink.Save(context.Background(), invID, rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if repRepo.lastCreate == nil {
		t.Fatal("report nebol uložený (Create) popri hypotézach")
	}
	if hypRepo.upsertCalls != 1 {
		t.Fatalf("UpsertAll volaní = %d, očakávam 1", hypRepo.upsertCalls)
	}
	if hypRepo.lastInvID != mustUUID(t, invID) {
		t.Fatalf("UpsertAll investigation_id = %v, očakávam %s", hypRepo.lastInvID, invID)
	}
	if len(hypRepo.lastRows) != 2 {
		t.Fatalf("UpsertAll riadkov = %d, očakávam 2", len(hypRepo.lastRows))
	}
	if hypRepo.lastRows[0].Status != "PROVEN" || hypRepo.lastRows[1].Status != "ELIMINATED" {
		t.Fatalf("statusy = [%q, %q], očakávam [PROVEN, ELIMINATED]", hypRepo.lastRows[0].Status, hypRepo.lastRows[1].Status)
	}
	if !hypRepo.lastRows[1].Reason.Valid || hypRepo.lastRows[1].Reason.String != "eliminated by evidence" {
		t.Fatalf("reason druhého riadku = %+v, očakávam 'eliminated by evidence'", hypRepo.lastRows[1].Reason)
	}

	// Druhý Save bez hypotéz → prázdny slice (mirror semantika: vyčisti).
	if err := sink.Save(context.Background(), invID, agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.8},
	}); err != nil {
		t.Fatalf("Save 2: %v", err)
	}
	if hypRepo.upsertCalls != 2 || hypRepo.lastRows == nil || len(hypRepo.lastRows) != 0 {
		t.Fatalf("druhý UpsertAll: calls=%d rows=%v, očakávam prázdny slice (vyčistenie)",
			hypRepo.upsertCalls, hypRepo.lastRows)
	}
}

// TestReportSinkAdapterSaveHypothesisUpsertErrorPropagates — fallback vetva:
// chyba hypotézy sa NEprehltne (Save ju vráti), report ostáva uložený
// (slabšia atomicita bez tx — dokumentovaná fallback kultúra #161 S2).
func TestReportSinkAdapterSaveHypothesisUpsertErrorPropagates(t *testing.T) {
	wantErr := errors.New("db: hypothesis write failed")
	repRepo := &fakeReportRepo{}
	hypRepo := &fakeHypothesisRepo{upsertErr: wantErr}
	sink := newReportSink(repRepo, &fakeEvidenceRepo{}, hypRepo, nil, nilLogger())

	err := sink.Save(context.Background(), store.NewID().String(), agentloop.FinalReport{
		RootCause:  agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
		Hypotheses: []agentloop.Hypothesis{{Text: "H", Status: agentloop.StatusUnresolved}},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Save err = %v, očakávam propagáciu chyby hypotéz (%v)", err, wantErr)
	}
	if repRepo.lastCreate == nil {
		t.Fatal("report musí ostať uložený (fallback bez tx — slabšia atomicita)")
	}
}

// TestReportSinkAdapterSavePersistsDowngradedClaim — citation gate FAIL claim
// → rejected claim (status REJECTED_CLAIM + elimination_reason; review finding #209 D3)
// E-06 zrkadlo musí vidieť FINÁLNY stav (po gate), t. j. rejected claim
// s jeho evidence_ids — nie pôvodný claims[].
func TestReportSinkAdapterSavePersistsDowngradedClaim(t *testing.T) {
	invID := store.NewID().String()
	evID := store.NewID().String()
	evRepo := &fakeEvidenceRepo{last: &store.Evidence{
		ID:        mustUUID(t, evID),
		RawResult: []byte("ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z (trace=1A2B3C4D5E6F7A8B)"),
	}}
	hypRepo := &fakeHypothesisRepo{}
	sink := newReportSink(&fakeReportRepo{}, evRepo, hypRepo, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera

	claimText := "network latency between microservices increased sharply overnight"
	if err := sink.Save(context.Background(), invID, agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
		Claims:    []agentloop.Claim{{Text: claimText, EvidenceIDs: []string{evID}}},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if hypRepo.upsertCalls != 1 || len(hypRepo.lastRows) != 1 {
		t.Fatalf("E-06 riadkov = %d (calls=%d), očakávam 1 downgradovaný claim",
			len(hypRepo.lastRows), hypRepo.upsertCalls)
	}
	row := hypRepo.lastRows[0]
	if row.Text != claimText {
		t.Fatalf("E-06 text = %q, očakávam text claimu %q", row.Text, claimText)
	}
	if row.Status != agentloop.StatusRejectedClaim {
		t.Fatalf("E-06 status = %q, očakávam REJECTED_CLAIM (claim nie je hypotéza, ER-30/#209)", row.Status)
	}
	if !row.Reason.Valid || !strings.Contains(row.Reason.String, "below threshold") {
		t.Fatalf("E-06 reason = %+v, očakávam 'below threshold' (verdict detail)", row.Reason)
	}
	if len(row.EvidenceIDs) != 1 || row.EvidenceIDs[0] != mustUUID(t, evID) {
		t.Fatalf("E-06 evidence_ids = %v, očakávam [%s] z claimu", row.EvidenceIDs, evID)
	}
}

// TestReportSinkAdapterLayersConflict — requirement (AK-2 + guardy
// short-circuitov): approved verifier + citation-gate FAIL → LayersConflict
// flag + verdict_reason prefix segment „verifier approved but citation gate
// rejected N claims" (N = počet !Pass claim verdiktov). approved+PASS,
// rejected+FAIL, claims==0 aj store-unavailable short-circuity → bez flagu
// aj bez segmentu (logika je štrukturálne len v default branch gate).
func TestReportSinkAdapterLayersConflict(t *testing.T) {
	invID := store.NewID().String()
	evidID := store.NewID().String()
	fabricatedID := "00000000-0000-0000-0000-000000000000" // platný UUID tvar, neexistuje
	passExcerpt := "ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z"
	mismatchText := "network latency between microservices increased sharply overnight"

	passClaim := agentloop.Claim{
		Text:           passExcerpt,
		EvidenceIDs:    []string{evidID},
		QuotedEvidence: []string{"ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z"},
	}
	mismatchClaim := agentloop.Claim{Text: mismatchText, EvidenceIDs: []string{evidID}} // bez snippetu → strict FAIL
	fabricatedClaim := agentloop.Claim{Text: "the DB connection pool was exhausted", EvidenceIDs: []string{fabricatedID}}

	evidenced := func() *fakeEvidenceRepo {
		return &fakeEvidenceRepo{last: &store.Evidence{
			ID:        mustUUID(t, evidID),
			RawResult: []byte("ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z (trace=1A2B3C4D5E6F7A8B)"),
		}}
	}
	newSink := func(evidence *fakeEvidenceRepo) (*reportSinkAdapter, *fakeReportRepo) {
		repo := &fakeReportRepo{}
		sink := newReportSink(repo, evidence, nil, nil, nilLogger())
		sink.threshold = 0.95 // determinizmus: gate prah nezávislý od env test runnera
		return sink, repo
	}
	persist := func(t *testing.T, sink *reportSinkAdapter, repo *fakeReportRepo, rep agentloop.FinalReport) (agentloop.FinalReport, map[string]any) {
		t.Helper()
		if err := sink.Save(context.Background(), invID, rep); err != nil {
			t.Fatalf("Save: %v", err)
		}
		got := repo.lastCreate
		if got == nil {
			t.Fatal("Create nevolaný")
		}
		var persisted agentloop.FinalReport
		if err := json.Unmarshal(got.JSON, &persisted); err != nil {
			t.Fatalf("report.json nie je platný JSON: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(got.JSON, &doc); err != nil {
			t.Fatalf("unmarshal report.json: %v", err)
		}
		return persisted, doc
	}

	t.Run("approved + gate FAIL → flag + prefix segment s N", func(t *testing.T) {
		sink, repo := newSink(evidenced())
		persisted, doc := persist(t, sink, repo, agentloop.FinalReport{
			RootCause:       agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
			VerifierVerdict: "approved",
			Claims:          []agentloop.Claim{mismatchClaim, fabricatedClaim},
		})
		if !persisted.LayersConflict {
			t.Fatal("LayersConflict = false, očakávam true (approved verifier + citation-gate FAIL)")
		}
		if doc["layers_conflict"] != true {
			t.Fatalf("report.json layers_conflict = %v, očakávam true (AK-1)", doc["layers_conflict"])
		}
		if want := "verifier approved but citation gate rejected 2 claims"; !strings.HasPrefix(persisted.VerdictReason, want) {
			t.Fatalf("verdict_reason = %q, očakávam prefix %q", persisted.VerdictReason, want)
		}
		// review finding: per-claim failure segment sa NESMIE objaviť —
		// odmietnuté claimy nie sú v záverečných claims[], odkaz by nebol
		// dohľadateľný z uloženého reportu (detail nesie rejected_claims[]).
		if strings.Contains(persisted.VerdictReason, "citation gate claim failed") {
			t.Fatalf("verdict_reason %q: stale claim failure segment (claim mimo claims[])", persisted.VerdictReason)
		}
	})

	t.Run("approved + gate PASS → bez flagu aj segmentu", func(t *testing.T) {
		sink, repo := newSink(evidenced())
		persisted, doc := persist(t, sink, repo, agentloop.FinalReport{
			// review finding AK-4: PROVEN statement musí mať vlastnú bázu (root_cause.
			// evidence_ids) — report shape produkčného reportu.
			RootCause:       agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full", EvidenceIDs: []string{evidID}},
			VerifierVerdict: "approved",
			Claims:          []agentloop.Claim{passClaim},
		})
		if persisted.LayersConflict {
			t.Fatal("LayersConflict = true, očakávam false (všetky claimy PASS)")
		}
		// review finding: bez layers-conflict segmentu, ale PROVEN nesie strojový
		// dôvod (prázdny verdict_reason už nie je prípustný).
		if !strings.HasPrefix(persisted.VerdictReason, "proven: ") {
			t.Fatalf("verdict_reason = %q, očakávam strojový PROVEN dôvod", persisted.VerdictReason)
		}
		if strings.Contains(persisted.VerdictReason, "verifier approved but citation gate rejected") {
			t.Fatalf("verdict_reason = %q: layers-conflict segment pri PASS", persisted.VerdictReason)
		}
		if _, has := doc["layers_conflict"]; has {
			t.Fatalf("report.json nemá obsahovať layers_conflict pri PASS (omitempty): %v", doc["layers_conflict"])
		}
		if _, has := doc["verdict_reason"]; !has {
			t.Fatal("report.json má obsahovať verdict_reason (#273 strojový dôvod PROVEN)")
		}
	})

	t.Run("rejected + gate FAIL → bez flagu", func(t *testing.T) {
		sink, repo := newSink(evidenced())
		persisted, doc := persist(t, sink, repo, agentloop.FinalReport{
			RootCause:       agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "disk full"},
			VerifierVerdict: "rejected",
			Claims:          []agentloop.Claim{fabricatedClaim},
		})
		if persisted.LayersConflict {
			t.Fatal("LayersConflict = true, očakávam false (verifier rejected — žiadny rozpor vrstiev)")
		}
		if strings.Contains(persisted.VerdictReason, "verifier approved but citation gate") {
			t.Fatalf("verdict_reason %q nemá obsahovať layers-conflict segment pri rejected", persisted.VerdictReason)
		}
		if _, has := doc["layers_conflict"]; has {
			t.Fatal("report.json nemá obsahovať layers_conflict pri rejected verifier")
		}
	})

	t.Run("claims==0 short-circuit → bez flagu", func(t *testing.T) {
		sink, repo := newSink(evidenced())
		persisted, doc := persist(t, sink, repo, agentloop.FinalReport{
			RootCause:       agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
			VerifierVerdict: "approved",
		})
		if persisted.LayersConflict {
			t.Fatal("LayersConflict = true, očakávam false (claims==0 — gate nebežal)")
		}
		if _, has := doc["layers_conflict"]; has {
			t.Fatal("report.json nemá obsahovať layers_conflict pri claims==0")
		}
	})

	t.Run("store unavailable short-circuit → bez flagu", func(t *testing.T) {
		sink, repo := newSink(&fakeEvidenceRepo{getErr: errors.New("db down")})
		persisted, doc := persist(t, sink, repo, agentloop.FinalReport{
			RootCause:       agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
			VerifierVerdict: "approved",
			Claims:          []agentloop.Claim{fabricatedClaim},
		})
		if persisted.LayersConflict {
			t.Fatal("LayersConflict = true, očakávam false (store nedostupný — gate nebežal)")
		}
		if strings.Contains(persisted.VerdictReason, "verifier approved but citation gate") {
			t.Fatalf("verdict_reason %q nemá obsahovať layers-conflict segment pri store chybe", persisted.VerdictReason)
		}
		if _, has := doc["layers_conflict"]; has {
			t.Fatal("report.json nemá obsahovať layers_conflict pri store chybe")
		}
	})
}

// TestER44LoadEvidenceRowsErrorFailClosed — AK-3: chyba čítania
// evidence riadkov je logovaná a premietnutá do report flagu. Predtým tichý
// `return nil` spravil coverage 0/0 a ledger 0 nerozoznateľné od čistého behu.
// Happy path signál nenesie (matica overuje, že sa nehlási falošne).
func TestER44LoadEvidenceRowsErrorFailClosed(t *testing.T) {
	cases := []struct {
		name     string
		listErr  error
		wantFlag bool
		wantWarn bool
	}{
		{name: "store_error", listErr: errors.New("db down"), wantFlag: true, wantWarn: true},
		{name: "happy_path", wantFlag: false, wantWarn: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			invID := store.NewID().String()
			repRepo := &fakeReportRepo{}
			log := &captureLogger{}
			repo := &er44EvidenceRepo{
				rows:    []store.Evidence{{ID: mustUUID(t, store.NewID().String()), Tool: "loki_query", RawResult: []byte(`{"status":"success"}`)}},
				listErr: tc.listErr,
			}
			sink := newReportSink(repRepo, repo, nil, nil, log)
			sink.now = func() time.Time { return sgFixedNow }
			// Gate už bežal v loop fáze (CitationGateDone) — meria sa LEN
			// loadEvidenceRows cesta, nie fail-closed signál citation gate-u.
			rep := agentloop.FinalReport{
				RootCause:        agentloop.RootCause{Status: agentloop.StatusProven, Statement: "disk full"},
				CitationGateDone: true,
			}
			if err := sink.Save(context.Background(), invID, rep); err != nil {
				t.Fatalf("Save: %v", err)
			}
			row := repRepo.lastCreate
			if row == nil {
				t.Fatal("Create nevolaný (store chyba nesmie zhodiť Save — never-empty)")
			}
			var persisted agentloop.FinalReport
			if err := json.Unmarshal(row.JSON, &persisted); err != nil {
				t.Fatalf("report.json nie je platný JSON: %v", err)
			}
			if persisted.UnverifiedClaims != tc.wantFlag {
				t.Fatalf("persisted UnverifiedClaims=%v, čakám %v", persisted.UnverifiedClaims, tc.wantFlag)
			}
			if tc.wantFlag {
				if !strings.Contains(persisted.VerdictReason, er44ReasonEvidenceRows) {
					t.Fatalf("persisted verdict_reason=%q neobsahuje %q", persisted.VerdictReason, er44ReasonEvidenceRows)
				}
			} else if strings.Contains(persisted.VerdictReason, gateUnavailableVerdictPrefix) {
				t.Fatalf("happy path nesie gate_unavailable: %q", persisted.VerdictReason)
			}
			if gotWarn := len(er44Warns(log, er44WarnEvidenceRowsStore)) > 0; gotWarn != tc.wantWarn {
				t.Fatalf("WARN %q prítomný=%v, čakám %v (log=%+v)",
					er44WarnEvidenceRowsStore, gotWarn, tc.wantWarn, log.warns)
			}
		})
	}
}

// TestER44SurvivorRecomputeAppliesConfidencePenalty — AK-4
// adaptérsky survivor recompute (applyDerivedSurvivorVerdict) je downgrade
// cesta — PROVEN → nižší verdikt musí penalizovať modelom pridelenú confidence
// (predtým obišla applyConfidencePenalty — rozpor s review finding AK-6). PROVEN
// zostávajúca cesta nesmie penalizovať.
func TestER44SurvivorRecomputeAppliesConfidencePenalty(t *testing.T) {
	verified := map[string]bool{"ev-1": true, "ev-2": true}
	sink := newReportSink(&fakeReportRepo{}, nil, nil, nil, nilLogger())
	failures := []string(nil)

	t.Run("PROVEN + 2 survivori → UNPROVEN + penalizácia", func(t *testing.T) {
		rep := agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "r", Confidence: 0.9},
			Hypotheses: []agentloop.Hypothesis{
				{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-2"}},
			},
		}
		sink.applyDerivedSurvivorVerdict("inv-recompute", &rep, verified, failures, eliminationAbsence{}, agentloop.AdjudicationVerifierInput{})
		if rep.RootCause.Status != agentloop.StatusUnproven {
			t.Fatalf("status=%q, čakám %q", rep.RootCause.Status, agentloop.StatusUnproven)
		}
		if !rep.ConfidenceAdjusted {
			t.Fatal("confidence_adjusted=false, čakám true (downgrade penalizuje)")
		}
		if want := 0.9 * 0.85; rep.RootCause.Confidence != want {
			t.Fatalf("confidence=%v, čakám %v", rep.RootCause.Confidence, want)
		}
		if !strings.Contains(rep.ConfidenceReason, er44PenaltySurvivorGate) {
			t.Fatalf("confidence_reason=%q neobsahuje %q", rep.ConfidenceReason, er44PenaltySurvivorGate)
		}
		if !strings.Contains(rep.VerdictReason, "survivor arithmetic:") {
			t.Fatalf("verdict_reason=%q neobsahuje survivor segment (ER-78 jediný zdroj textu)", rep.VerdictReason)
		}
	})

	t.Run("PROVEN + 1 survivor → zostáva PROVEN bez penalizácie", func(t *testing.T) {
		rep := agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "r", Confidence: 0.9},
			Hypotheses: []agentloop.Hypothesis{
				{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-1"}},
			},
		}
		sink.applyDerivedSurvivorVerdict("inv-recompute-ok", &rep, verified, failures, eliminationAbsence{}, agentloop.AdjudicationVerifierInput{})
		if rep.RootCause.Status != agentloop.StatusProven {
			t.Fatalf("status=%q, čakám %q", rep.RootCause.Status, agentloop.StatusProven)
		}
		if rep.ConfidenceAdjusted || rep.RootCause.Confidence != 0.9 || rep.ConfidenceReason != "" {
			t.Fatalf("PROVEN cesta penalizovala: adjusted=%v confidence=%v reason=%q",
				rep.ConfidenceAdjusted, rep.RootCause.Confidence, rep.ConfidenceReason)
		}
	})
}

// fakeEvidenceStatusRepo — minimálny store.EvidenceStatusRepository pre cmd
// testy (review finding S4): recorder part-A príznak → MarkIncomplete
// MarkFullLoaded/GetEvidenceFull sú tu len pre rozhranie. S5: downsizing seam
// (kandidáti + batch capture, seq pre test poradia hookov).
type fakeEvidenceStatusRepo struct {
	markIncompleteCalls []pgtype.UUID
	markIncompleteErr   error
	fullLoadedCalls     []pgtype.UUID

	candidates []store.EvidenceDownsizeCandidate
	listErr    error
	listCalls  int
	listKeep   []pgtype.UUID
	listMin    int
	batched    []store.EvidenceDownsizeRow
	batchBytes int64
	batchErr   error
	seq        *[]string
}

func (r *fakeEvidenceStatusRepo) MarkFullLoaded(_ context.Context, id pgtype.UUID) error {
	r.fullLoadedCalls = append(r.fullLoadedCalls, id)
	return nil
}

func (r *fakeEvidenceStatusRepo) MarkIncomplete(_ context.Context, id pgtype.UUID) error {
	r.markIncompleteCalls = append(r.markIncompleteCalls, id)
	return r.markIncompleteErr
}

func (r *fakeEvidenceStatusRepo) GetEvidenceFull(context.Context, pgtype.UUID) ([]byte, bool, error) {
	return nil, false, store.ErrNotFound
}

func (r *fakeEvidenceStatusRepo) ListDownsizeCandidates(
	_ context.Context, _ pgtype.UUID, keep []pgtype.UUID, minBytes int,
) ([]store.EvidenceDownsizeCandidate, error) {
	r.listCalls++
	r.listKeep = keep
	r.listMin = minBytes
	if r.seq != nil {
		*r.seq = append(*r.seq, "retention")
	}
	return r.candidates, r.listErr
}

func (r *fakeEvidenceStatusRepo) DownsizeEvidenceBatch(
	_ context.Context, _ pgtype.UUID, rows []store.EvidenceDownsizeRow,
) (int64, int64, error) {
	r.batched = append(r.batched, rows...)
	if r.batchErr != nil {
		return 0, 0, r.batchErr
	}
	return int64(len(rows)), r.batchBytes, nil
}

// fakeInvestigationMemoryRepo — minimálny store.InvestigationMemoryRepository
// (review finding S4): rows pre memory_summary, listErr pre WARN vetvu.
type fakeInvestigationMemoryRepo struct {
	rows      []store.InvestigationMemory
	listErr   error
	listInvID pgtype.UUID
	created   []store.InvestigationMemory
}

func (r *fakeInvestigationMemoryRepo) Create(_ context.Context, m store.InvestigationMemory) error {
	r.created = append(r.created, m)
	return nil
}

func (r *fakeInvestigationMemoryRepo) ListByInvestigation(
	_ context.Context, invID pgtype.UUID,
) ([]store.InvestigationMemory, error) {
	r.listInvID = invID
	return r.rows, r.listErr
}

func (r *fakeInvestigationMemoryRepo) CountByInvestigation(context.Context, pgtype.UUID) (int64, error) {
	return int64(len(r.rows)), nil
}

// numberedLines — n riadkov "line-000".. ako jeden text (fixture pre reálny
// emitent príznaku, RenderBoundedHeadFlag).
func numberedLines(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "line-%03d\n", i)
	}
	return strings.TrimRight(b.String(), "\n")
}

// TestEvidenceRecorderAdapterMarkIncomplete — review finding S4 (P3)
// uložená forma nesie part-A príznak truncated=true → complete=false
// (MarkIncomplete s id PRÁVE vytvoreného riadku); kompletný render
// (truncated=false) ani obyčajný payload značku nespustia. Chyba značky beh
// neprerušuje (audit je sekundárny) — Record vráti id a WARNuje.
func TestEvidenceRecorderAdapterMarkIncomplete(t *testing.T) {
	t.Run("truncated_flag_marks_incomplete", func(t *testing.T) {
		repo := &fakeEvidenceRepo{}
		status := &fakeEvidenceStatusRepo{}
		rec := newEvidenceRecorder(repo, status, store.NewID().String(), nilLogger())
		raw := []byte(textutil.RenderBoundedHeadFlag(numberedLines(80), 10))

		eid, err := rec.Record(context.Background(), "loki_query", "q", time.Now(), raw)
		if err != nil {
			t.Fatalf("Record: %v", err)
		}
		if len(status.markIncompleteCalls) != 1 {
			t.Fatalf("MarkIncomplete volaný %d×, čakám 1", len(status.markIncompleteCalls))
		}
		if got := status.markIncompleteCalls[0].String(); got != eid {
			t.Fatalf("MarkIncomplete id = %s, čakám id vytvoreného riadku %s", got, eid)
		}
		if repo.last == nil {
			t.Fatal("Create nevolaný — značka bez uloženého riadku")
		}
	})

	t.Run("complete_render_no_mark", func(t *testing.T) {
		status := &fakeEvidenceStatusRepo{}
		rec := newEvidenceRecorder(&fakeEvidenceRepo{}, status, store.NewID().String(), nilLogger())
		raw := []byte(textutil.RenderBoundedHeadFlag(numberedLines(5), 50))

		if _, err := rec.Record(context.Background(), "loki_query", "q", time.Now(), raw); err != nil {
			t.Fatalf("Record: %v", err)
		}
		if len(status.markIncompleteCalls) != 0 {
			t.Fatalf("kompletný render (truncated=false) označil complete=false (%d volaní)",
				len(status.markIncompleteCalls))
		}
	})

	t.Run("plain_payload_no_mark", func(t *testing.T) {
		status := &fakeEvidenceStatusRepo{}
		rec := newEvidenceRecorder(&fakeEvidenceRepo{}, status, store.NewID().String(), nilLogger())

		if _, err := rec.Record(context.Background(), "loki_query", "q", time.Now(), []byte(`{"status":"ok"}`)); err != nil {
			t.Fatalf("Record: %v", err)
		}
		if len(status.markIncompleteCalls) != 0 {
			t.Fatalf("payload bez príznaku označil complete=false (%d volaní)", len(status.markIncompleteCalls))
		}
	})

	t.Run("mark_error_does_not_break_record", func(t *testing.T) {
		log := &captureLogger{}
		status := &fakeEvidenceStatusRepo{markIncompleteErr: errors.New("db down")}
		rec := newEvidenceRecorder(&fakeEvidenceRepo{}, status, store.NewID().String(), log)
		raw := []byte(textutil.RenderBoundedHeadFlag(numberedLines(80), 10))

		eid, err := rec.Record(context.Background(), "loki_query", "q", time.Now(), raw)
		if err != nil {
			t.Fatalf("Record zlyhal na sekundárnej značke: %v", err)
		}
		if _, perr := store.ParseUUID(eid); perr != nil {
			t.Fatalf("evidence id %q nie je UUID: %v", eid, perr)
		}
		if countWarns(log, "evidence_mark_incomplete_failed") != 1 {
			t.Fatalf("WARN evidence_mark_incomplete_failed = %d, čakám 1",
				countWarns(log, "evidence_mark_incomplete_failed"))
		}
	})

	t.Run("nil_status_no_panic", func(t *testing.T) {
		rec := newEvidenceRecorder(&fakeEvidenceRepo{}, nil, store.NewID().String(), nilLogger())
		raw := []byte(textutil.RenderBoundedHeadFlag(numberedLines(80), 10))

		if _, err := rec.Record(context.Background(), "loki_query", "q", time.Now(), raw); err != nil {
			t.Fatalf("Record bez status seamu: %v", err)
		}
	})
}

// TestInvestigationMemoryAdapterEvidenceFullBackedScopeAndP3 —
// review finding S4 (P3 dotaz pri final_report): plne podložené = Complete ||
// FullLoadedAt, ale LEN pre dôkaz TEJTO investigácie; cudzia investigácia,
// neznáme id aj ne-UUID sú false (nikdy ticho "backed"); iná chyba čítania
// sa propaguje (volajúci doplnenie preskočí).
func TestInvestigationMemoryAdapterEvidenceFullBackedScopeAndP3(t *testing.T) {
	invID := store.NewID()
	fullID := store.NewID()
	loadedID := store.NewID()
	staleID := store.NewID()
	foreignID := store.NewID()
	unknownID := store.NewID()
	repo := &fakeEvidenceRepo{byID: map[pgtype.UUID]store.Evidence{
		fullID:   {ID: fullID, InvestigationID: invID, Complete: true},
		loadedID: {ID: loadedID, InvestigationID: invID, FullLoadedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}},
		staleID:  {ID: staleID, InvestigationID: invID},
		foreignID: {
			ID: foreignID, InvestigationID: store.NewID(), Complete: true,
		},
	}}
	adapter := &investigationMemoryAdapter{evid: repo}

	got, err := adapter.EvidenceFullBacked(context.Background(), invID.String(), []string{
		fullID.String(), loadedID.String(), staleID.String(),
		foreignID.String(), unknownID.String(), "not-a-uuid",
	})
	if err != nil {
		t.Fatalf("EvidenceFullBacked: %v", err)
	}
	want := map[string]bool{
		fullID.String():    true,  // complete=true
		loadedID.String():  true,  // complete=false + full_loaded_at
		staleID.String():   false, // ani complete, ani full_loaded_at
		foreignID.String(): false, // cudzia investigácia
		unknownID.String(): false, // ErrNotFound
		"not-a-uuid":       false, // ne-UUID
	}
	for id, wantVal := range want {
		if got[id] != wantVal {
			t.Fatalf("full_backed[%s] = %v, čakám %v", id, got[id], wantVal)
		}
	}

	t.Run("read_error_propagates", func(t *testing.T) {
		broken := &investigationMemoryAdapter{evid: &fakeEvidenceRepo{getErr: errors.New("db down")}}
		if _, err := broken.EvidenceFullBacked(context.Background(), invID.String(), []string{fullID.String()}); err == nil {
			t.Fatal("chyba čítania evidence sa prehltla — čakám propagáciu")
		}
	})
}

// TestReportSinkPopulateMemorySummary — review finding S4 (AK-7 základ)
// fakty z investigation_memory (turn/fact/evidence_ids + full_backed = VŠETKY
// id plne podložené) a eliminačné podloženie z report hypotéz (per ord a
// eliminated_by id). Repo nil → blok zostáva nil (omitempty); chyba čítania
// → WARN memory_summary_unavailable + blok zostáva nil.
func TestReportSinkPopulateMemorySummary(t *testing.T) {
	invID := store.NewID()
	fullID := store.NewID()
	staleID := store.NewID()
	evRows := []store.Evidence{
		{ID: fullID, InvestigationID: invID, Complete: true},
		{ID: staleID, InvestigationID: invID},
	}

	t.Run("facts_and_eliminations", func(t *testing.T) {
		mem := &fakeInvestigationMemoryRepo{rows: []store.InvestigationMemory{
			{Turn: 1, Fact: "prvý fakt", EvidenceIDs: []pgtype.UUID{fullID}},
			{Turn: 2, Fact: "druhý fakt", EvidenceIDs: []pgtype.UUID{fullID, staleID}},
		}}
		sink := newReportSink(nil, nil, nil, nil, nilLogger())
		sink.memory = mem
		rep := &agentloop.FinalReport{Hypotheses: []agentloop.Hypothesis{
			{EliminatedBy: []string{fullID.String()}},
			{EliminatedBy: []string{staleID.String(), "not-an-id"}},
		}}

		sink.populateMemorySummary(context.Background(), invID.String(), rep, evRows)

		if mem.listInvID != invID {
			t.Fatalf("ListByInvestigation inv = %v, čakám %v", mem.listInvID, invID)
		}
		ms := rep.MemorySummary
		if ms == nil {
			t.Fatal("MemorySummary nil — repo s riadkami musí blok vyplniť")
		}
		if len(ms.Facts) != 2 {
			t.Fatalf("facts = %d, čakám 2", len(ms.Facts))
		}
		if ms.Facts[0].Turn != 1 || ms.Facts[0].Fact != "prvý fakt" || !ms.Facts[0].FullBacked {
			t.Fatalf("fakt 0 = %+v, čakám turn=1 fact=\"prvý fakt\" full_backed=true", ms.Facts[0])
		}
		if len(ms.Facts[1].EvidenceIDs) != 2 || ms.Facts[1].EvidenceIDs[0] != fullID.String() ||
			ms.Facts[1].EvidenceIDs[1] != staleID.String() {
			t.Fatalf("fakt 1 evidence_ids = %v, čakám kanonické UUID [%s %s]",
				ms.Facts[1].EvidenceIDs, fullID.String(), staleID.String())
		}
		if ms.Facts[1].FullBacked {
			t.Fatal("fakt s jedným nepodloženým dôkazom nesmie byť full_backed")
		}
		wantElim := []agentloop.EliminationBackingSummary{
			{HypothesisOrd: 0, EvidenceID: fullID.String(), FullBacked: true},
			{HypothesisOrd: 1, EvidenceID: staleID.String(), FullBacked: false},
			{HypothesisOrd: 1, EvidenceID: "not-an-id", FullBacked: false},
		}
		if !slices.Equal(ms.Eliminations, wantElim) {
			t.Fatalf("eliminations = %+v, čakám %+v", ms.Eliminations, wantElim)
		}
	})

	t.Run("repo_nil_keeps_nil", func(t *testing.T) {
		sink := newReportSink(nil, nil, nil, nil, nilLogger())
		rep := &agentloop.FinalReport{}
		sink.populateMemorySummary(context.Background(), invID.String(), rep, evRows)
		if rep.MemorySummary != nil {
			t.Fatal("nil memory repo nesmie vyplniť MemorySummary (omitempty zero-diff)")
		}
	})

	t.Run("read_error_warns_and_keeps_nil", func(t *testing.T) {
		log := &captureLogger{}
		sink := newReportSink(nil, nil, nil, nil, log)
		sink.memory = &fakeInvestigationMemoryRepo{listErr: errors.New("db down")}
		rep := &agentloop.FinalReport{}
		sink.populateMemorySummary(context.Background(), invID.String(), rep, evRows)
		if rep.MemorySummary != nil {
			t.Fatal("chyba čítania pamäte nesmie vyplniť MemorySummary")
		}
		if countWarns(log, "memory_summary_unavailable") != 1 {
			t.Fatalf("WARN memory_summary_unavailable = %d, čakám 1",
				countWarns(log, "memory_summary_unavailable"))
		}
	})
}

// TestFinalReportMemorySummaryOmitEmpty — review finding S4: staré
// reporty/fixtures bez pamäťového bloku musia serializovať BYTE-IDENTICKY —
// nil MemorySummary sa v report.json nesmie objaviť; vyplnený blok kľúč nesie.
func TestFinalReportMemorySummaryOmitEmpty(t *testing.T) {
	plain, err := json.Marshal(agentloop.FinalReport{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(plain), "memory_summary") {
		t.Fatalf("FinalReport{} nesie memory_summary: %s", plain)
	}
	filled, err := json.Marshal(agentloop.FinalReport{MemorySummary: &agentloop.ReportMemorySummary{
		Facts:        []agentloop.MemoryFactSummary{},
		Eliminations: []agentloop.EliminationBackingSummary{},
	}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(filled), `"memory_summary":{"facts":[],"eliminations":[]}`) {
		t.Fatalf("vyplnený blok nemá očakávaný tvar: %s", filled)
	}
}

// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S5: fakeEvidenceStatusRepo prepnutý na per-row kontrakt — ListDownsizeCandidates/DownsizeEvidenceBatch so seq capture pre test poradia hookov)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: layers-conflict PASS fixture — root_cause.evidence_ids doplnené ako statement basis pre AK-4 decider; assertion nezmenené)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (STAGE C: TestLokiQueryZeroRowsCitableForm/TestPromQueryZeroRowsCitableForm — prázdna forma nesie meraný tail hint auto-porovnania namiesto nudge; hash hint-free formy bez zmeny)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
