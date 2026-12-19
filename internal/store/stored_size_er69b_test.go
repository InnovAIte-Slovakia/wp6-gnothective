package store_test

// (review finding) AK-6 — meranie efektu selektívnej retencie na ULOŽENÉ
// bajty (before/after downsizing). Vzor: internal/core/ingest/stored_size_ak6_test.go
// (#253) — test PINuje mechanizmus (bajty klesnú, bounded forma nesie part-A
// príznak, keep-set ostane plný, complete flagy sedia, účtovníctvo sedí), NIE
// hodnotu pomeru: čísla sú informatívne (t.Log) a menia sa s fixtures.
//
// Fixtúry sú zdrojovo kvalifikované, rovnaké ako v #253:
//   - testdata/synthetic_loki_app_logs.json (syntetický Orbit app-log JSON
//     riadok, 1357 B > starý 512 B per-row cap) — uložená forma je produkčná
//     obálka {"text":…} pre N riadkov (Loki okno).
//   - internal/core/ingest/testdata/litellm_health_78.json (reálna 78-endpoint
//     /health odpoveď) — uložená forma je verbatim JSON.
//
// Zmes 20 dôkazov (10 % keep-set = 2 riadky) reprezentuje uzavretú
// investigáciu: keep-set (pamäť ∪ claims ∪ hypotheses) ostáva plný, zvyšok sa
// prepíše na ~4 KiB bounded render + complete=false. Meraná veličina je
// súčet len() uložených bajtov (proxy na octet_length(raw_result::text);
// jsonb normalizácia škáluje OBE strany — rovnaká argumentácia ako v #253).
//
// D-Target (<2× pred-#253 baseline 4 930 B) je design goal merateľný metrikami
// v produkcii; tento offline harness dodáva pomer before/after pre zmes
// fixtures a NEslúži ako brána cieľa.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// ak6ER69bRows — veľkosť vzorky (uzavretá investigácia s 20 dôkazmi).
	ak6ER69bRows = 20
	// ak6ER69bKeep — keep-set ~10 % (2 riadky, ako pamäť/claims referencie).
	ak6ER69bKeep = 2
	// ak6ER69bHeadBytes — produkčný strop bounded renderu pri downsizingu
	// (cmd.evidenceDownsizeHeadBytes = owner addendum ~4 KiB).
	ak6ER69bHeadBytes = 4096
	// ak6ER69bLokiLines — počet riadkov v Loki okne (realistické okno).
	ak6ER69bLokiLines = 20

	ak6ER69bRealLogFixture = "../../testdata/synthetic_loki_app_logs.json"
	ak6ER69bHealthFixture  = "../core/ingest/testdata/litellm_health_78.json"
)

// ak6ER69bLokiStored — produkčná uložená forma Loki výstupu: N riadkov
// reálneho app-log JSONu spojených "\n" v jsonb-safe obálke {"text":…}.
func ak6ER69bLokiStored(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(ak6ER69bRealLogFixture)
	if err != nil {
		t.Fatalf("fixture %s: %v", ak6ER69bRealLogFixture, err)
	}
	line := strings.TrimRight(string(raw), "\n")
	if len(line) == 0 {
		t.Fatalf("fixture %s je prázdny", ak6ER69bRealLogFixture)
	}
	lines := make([]string, ak6ER69bLokiLines)
	for i := range lines {
		lines[i] = line
	}
	stored, err := json.Marshal(map[string]string{"text": strings.Join(lines, "\n")})
	if err != nil {
		t.Fatalf("loki obálka: %v", err)
	}
	return string(stored)
}

// ak6ER69bHealthStored — reálna /health odpoveď (verbatim JSON = produkčná
// uložená forma; jsonbSafeEvidence platné JSON neprebaľuje).
func ak6ER69bHealthStored(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(ak6ER69bHealthFixture)
	if err != nil {
		t.Fatalf("fixture %s: %v", ak6ER69bHealthFixture, err)
	}
	if !json.Valid(raw) {
		t.Fatalf("fixture %s nie je platné JSON", ak6ER69bHealthFixture)
	}
	return string(raw)
}

// ak6ER69bStoredBytes — súčet uložených bajtov investigácie + počet complete
// riadkov (proxy na octet_length(raw_result::text); pgx vracia jsonb text).
func ak6ER69bStoredBytes(ctx context.Context, t *testing.T,
	repos store.Repos, invID pgtype.UUID,
) (total int64, complete int, n int) {
	t.Helper()
	rows, err := repos.Evidence.ListByInvestigation(ctx, invID)
	if err != nil {
		t.Fatalf("list evidence: %v", err)
	}
	for i := range rows {
		total += int64(len(rows[i].RawResult))
		if rows[i].Complete {
			complete++
		}
	}
	return total, complete, len(rows)
}

// TestAK6StoredEvidenceSizeDownsize_BeforeAfter — AK-6 offline harness:
// 20 reálnych dôkazov → avg stored BEFORE → keep-set 10 % → downsizing
// zvyšku → avg stored AFTER; log pomery, assert mechanizmus.
func TestAK6StoredEvidenceSizeDownsize_BeforeAfter(t *testing.T) {
	loki := ak6ER69bLokiStored(t)
	health := ak6ER69bHealthStored(t)
	if len(loki) <= ak6ER69bHeadBytes || len(health) <= ak6ER69bHeadBytes {
		t.Fatalf("fixtúry musia byť nad stropom %d B: loki=%d health=%d",
			ak6ER69bHeadBytes, len(loki), len(health))
	}

	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		// Zmes: párne riadky Loki okno, nepárne /health; keep-set = prvé dva
		// (simulácia referencií z pamäte/claims — reálny výpočet drží cmd).
		rows := make([]store.Evidence, 0, ak6ER69bRows)
		for i := 0; i < ak6ER69bRows; i++ {
			raw := loki
			if i%2 == 1 {
				raw = health
			}
			rows = append(rows, newStatusEvidence(ctx, t, repos, inv.ID, raw))
		}
		// Audit stopa: model videl plnú uloženú formu downsized riadku —
		// downsizing ju nesmie zmazať (S1 kontrakt).
		downsizedAudit := rows[ak6ER69bKeep]
		if err := repos.EvidenceStatus.MarkFullLoaded(ctx, downsizedAudit.ID); err != nil {
			return fmt.Errorf("mark full loaded: %w", err)
		}

		beforeTotal, beforeComplete, beforeN := ak6ER69bStoredBytes(ctx, t, repos, inv.ID)
		if beforeN != ak6ER69bRows || beforeComplete != ak6ER69bRows {
			t.Fatalf("pred: n=%d complete=%d, chcem %d/%d", beforeN, beforeComplete, ak6ER69bRows, ak6ER69bRows)
		}
		keepIDs := make([]pgtype.UUID, 0, ak6ER69bKeep)
		for i := 0; i < ak6ER69bKeep; i++ {
			keepIDs = append(keepIDs, rows[i].ID)
		}

		cands, err := repos.EvidenceStatus.ListDownsizeCandidates(ctx, inv.ID, keepIDs, ak6ER69bHeadBytes)
		if err != nil {
			return fmt.Errorf("list candidates: %w", err)
		}
		if len(cands) != ak6ER69bRows-ak6ER69bKeep {
			t.Fatalf("kandidáti=%d, chcem %d (keep-set ostáva plný)", len(cands), ak6ER69bRows-ak6ER69bKeep)
		}

		downsizeRows := make([]store.EvidenceDownsizeRow, 0, len(cands))
		prefixes := make(map[string]string, len(cands))
		maxBounded := 0
		for _, c := range cands {
			bounded := textutil.RenderBoundedHeadFlagBytesJSON(c.RawResult, ak6ER69bHeadBytes)
			if !textutil.HasTruncationFlag(bounded) {
				t.Fatalf("kandidát %s: bounded forma nemá part-A príznak", c.ID)
			}
			// Uložená forma = 4 KiB head + príznak + JSON escaping obálky
			// (úvodzovky v JSON riadkoch escapujú na 2 B), preto sa
			// neporovnáva s head+konštanta, ale s PÔVODNÝMI bajtmi: downsizing
			// musí reálne zmenšiť uložený payload (kandidáti sú > strop).
			if len(bounded) >= len(c.RawResult) {
				t.Fatalf("kandidát %s: bounded forma %d B nezmenšila pôvodných %d B",
					c.ID, len(bounded), len(c.RawResult))
			}
			if len(bounded) > maxBounded {
				maxBounded = len(bounded)
			}
			orig := textutil.EnvelopeText(string(c.RawResult))
			head := orig
			if len(head) > 256 {
				head = head[:256]
			}
			if !strings.Contains(textutil.EnvelopeText(string(bounded)), head) {
				t.Fatalf("kandidát %s: bounded forma nestráca hlavičku pôvodného obsahu", c.ID)
			}
			prefixes[c.ID.String()] = head
			downsizeRows = append(downsizeRows, store.EvidenceDownsizeRow{ID: c.ID, BoundedRaw: bounded})
		}

		n, removed, err := repos.EvidenceStatus.DownsizeEvidenceBatch(ctx, inv.ID, downsizeRows)
		if err != nil {
			return fmt.Errorf("downsize batch: %w", err)
		}
		eq(t, "downsize count", n, int64(ak6ER69bRows-ak6ER69bKeep))

		afterTotal, afterComplete, afterN := ak6ER69bStoredBytes(ctx, t, repos, inv.ID)
		if afterN != ak6ER69bRows {
			t.Fatalf("po: n=%d, chcem %d", afterN, ak6ER69bRows)
		}
		if afterComplete != ak6ER69bKeep {
			t.Fatalf("po: complete=%d, chcem %d (len keep-set)", afterComplete, ak6ER69bKeep)
		}
		// Presné účtovníctvo: store počíta octet_length pred/po v SQL; náš
		// súčet len() z pgx musí sedieť (obe strany = jsonb text).
		eq(t, "bytesRemoved = before-after", removed, beforeTotal-afterTotal)
		if removed <= 0 || afterTotal >= beforeTotal {
			t.Fatalf("bajty neklesli: before=%d after=%d removed=%d", beforeTotal, afterTotal, removed)
		}

		// Keep-set riadky: plný obsah + complete=true.
		for i := 0; i < ak6ER69bKeep; i++ {
			got, gerr := repos.Evidence.Get(ctx, rows[i].ID)
			if gerr != nil {
				return fmt.Errorf("get keep %d: %w", i, gerr)
			}
			jsonEq(t, fmt.Sprintf("keep[%d] raw_result nezmenený", i), got.RawResult, string(rows[i].RawResult))
			eq(t, fmt.Sprintf("keep[%d].complete", i), got.Complete, true)
		}
		// Downsized riadky: bounded forma s príznakom, complete=false,
		// full_loaded_at audit ostáva.
		for _, r := range downsizeRows {
			got, gerr := repos.Evidence.Get(ctx, r.ID)
			if gerr != nil {
				return fmt.Errorf("get downsized %s: %w", r.ID, gerr)
			}
			jsonEq(t, "downsized.raw_result = bounded", got.RawResult, string(r.BoundedRaw))
			eq(t, "downsized.complete", got.Complete, false)
			if !textutil.HasTruncationFlag(got.RawResult) {
				t.Fatalf("downsized %s: uložená forma nemá part-A príznak", r.ID)
			}
			if !strings.Contains(textutil.EnvelopeText(string(got.RawResult)), prefixes[r.ID.String()]) {
				t.Fatalf("downsized %s: uložená forma nestráca hlavičku (P3 re-fetch kontrakt)", r.ID)
			}
		}
		gotAudit, err := repos.Evidence.Get(ctx, downsizedAudit.ID)
		if err != nil {
			return fmt.Errorf("get audit: %w", err)
		}
		eq(t, "downsized.full_loaded_at ostáva", gotAudit.FullLoadedAt.Valid, true)

		// Idempotencia: druhý beh nemá kandidátov (complete=false je filter).
		again, err := repos.EvidenceStatus.ListDownsizeCandidates(ctx, inv.ID, keepIDs, ak6ER69bHeadBytes)
		if err != nil {
			return fmt.Errorf("list candidates po downsizingu: %w", err)
		}
		if len(again) != 0 {
			t.Fatalf("druhý beh: kandidáti=%d, chcem 0 (idempotencia)", len(again))
		}

		beforeAvg := float64(beforeTotal) / float64(beforeN)
		afterAvg := float64(afterTotal) / float64(afterN)
		lokiKeep, healthKeep := len(loki), len(health)
		t.Logf("AK-6 ER-69b stored size: before=%d B (%d rows, avg %.0f B) after=%d B (avg %.0f B) ratio=%.2fx",
			beforeTotal, beforeN, beforeAvg, afterTotal, afterAvg, afterAvg/beforeAvg)
		t.Logf("AK-6 ER-69b downsized: rows=%d removed=%d B (%.1f%% z before), max bounded=%d B; keep-set=%d rows (%d B loki + %d B health)",
			n, removed, 100*float64(removed)/float64(beforeTotal), maxBounded, ak6ER69bKeep, lokiKeep, healthKeep)
		t.Logf("AK-6 ER-69b avg after vs pred-#253 baseline 4930 B: %.2fx (D-Target < 2x = design goal, nie brána)",
			afterAvg/4930.0)
		return nil
	})
}

// Generated/modified by AI Kilo, used model ornith-1.5
