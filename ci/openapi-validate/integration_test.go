//go:build openapi

// integration_test.go — integračná časť brány (AK3 na živej binárke, #76).
//
// DB je nevyhnutná len preto, že binary fail-fast na nedostupnom pooli
// (cmd/gnothective/main.go:388-402). MIGROVANÁ SCHÉMA JE TIEŽ POTREBNÁ —
// prieskum R4 predpokladal, že stačí dosiahnuteľný pool (workeri sú
// crash-nesmie), ale overenie naživo ukázalo opak: mountFlowAck
// (cmd/gnothective/main.go:245) je SYNCHRONNY boot krok, ktorý obnovuje ack
// stav z E-10 a na chýbajúcej tabuľke acknowledgement padne (SQLSTATE 42P01,
// exit 1). Brána preto aplikuje migrácie sama (store.MigrateUp — rovnaká
// politika ako e2e-smoke: migrácie aplikuje TEST, nikdy externý správca DB)
// a potom robí len jednu sondu; DB úlohy brány to neznamená.
//
// Súčasné očakávanie: binárka na hlavnej vetve /openapi.json NEMÁ, takže
// test zlyhá so sentinelom AK3. To je DesignedState (brána čaká na requirement)
// nie chyba implementácie; zelená bude po #42. Žiadny skip (pitfall note).
package openapivalidate

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// migrateSchema — boot fallback: binárka neštartuje nad práznou schémou
// (dôvod v hlavičke súboru). Verzia schémy ide do logu ako sanity kontrola,
// že cieľová DB je naozaj tá naša; DSN sa nevypisuje (AGENTS.md).
//
// Import internal/store z ci/ balíka je v Go regulárny: internal/ pravidlo
// dovoľuje importovať kódem z podstromu koreňa, ktorý obsahuje internal/ —
// ním je koreň modulu, takže ci/ je splnené. functest
// (cmd/gnothective/functest) importuje store.MigrateUp rovnako (precedencia).
func migrateSchema(t *testing.T, dsn string) {
	t.Helper()

	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("store.MigrateUp: %v", err)
	}
	t.Logf("migrácie aplikované testom, schéma vo verzii v%d", version)
}

// dsnGate — brána DB: GNOT_OPENAPI_DB_DSN nenastavený = FATÁLNE, nikdy skip.
//
// Skip by dovolil zelenu bez overenia (pitfall note); v CI jobe DSN nastavuje
// postgres service (job openapi-validate v .gitlab-ci.yml). Lokálny postup je
// súčasťou hlášky, aby červená sama o sebe povedala, čo doplniť. Hodnota SA
// nevypisuje — DSN je kredenciál (AGENTS.md).
func dsnGate(t *testing.T) string {
	t.Helper()

	dsn := strings.TrimSpace(os.Getenv("GNOT_OPENAPI_DB_DSN"))
	if dsn == "" {
		t.Fatalf("GNOT_OPENAPI_DB_DSN nie je nastaveny — integračná časť brány sa nedá skipnúť (PIT-2026-0076). " +
			"Lokálne: dočasná Postgres + export DSN, napr. docker run --rm -d " +
			"-p 127.0.0.1:55432:5432 -e POSTGRES_PASSWORD=gate -e POSTGRES_DB=gnothective postgres:17.10-alpine " +
			"a GNOT_OPENAPI_DB_DSN=postgres://postgres:gate@127.0.0.1:55432/gnothective?sslmode=disable " +
			"pomôže; v CI to nastavuje service kontajner automaticky.")
	}
	return dsn
}

// TestOpenAPIGateAgainstBinary — plná brána: build → boot nad DB →
// /healthz → GET /openapi.json → validácia.
//
// Výsledok dnes (pred #42): FAIL s ErrMissingEndpoint. Po requirement: zelená
// (alebo FAIL s detailom validátora, ak bude dokument zlomený — AK2).
func TestOpenAPIGateAgainstBinary(t *testing.T) {
	dsn := dsnGate(t)
	ctx := t.Context()

	migrateSchema(t, dsn)
	bin := buildBinary(t)
	depsBase := startDepsStub(t)
	proc := startBinary(t, bin, dsn, depsBase)

	awaitHealthy(t, ctx, proc)
	probeAgainstBinary(t, ctx, proc)
	proc.stopGracefully(t)
}

// probeAgainstBinary — sonda + report. Chyba sa vypisuje aj s tailom logu
// binárky: pri 404 je dôvod "route neexistuje", pri 500 napr. "schema nie je
// migrovaná" — bez logu by sa tieto stavy nedali rozlíšiť.
func probeAgainstBinary(t *testing.T, ctx context.Context, proc *binaryProcess) {
	t.Helper()

	err := probeAndValidate(ctx, gateHTTP, openapiListenBase)
	if err == nil {
		t.Log("/openapi.json existuje a je validny — brána zelená")
		return
	}

	if isMissing(err) {
		t.Fatalf("%v — T-601 (#42) ešte nenasadil GET /openapi.json, preto je tento job červený. Tail logu:\n%s",
			err, proc.tail(30))
	}

	t.Fatalf("OpenAPI dokument neplatný (AK2): %v\nTail logu:\n%s", err, proc.tail(30))
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
