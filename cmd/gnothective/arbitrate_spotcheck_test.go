// arbitrate-spot-check-record — testy (review finding spot-check proces).
//
// Parse je testovaný na fixnom template tvare, ktorý produkuje
// internal/qualityreplay.writeSpotCheckSection (sekcia "## <id>" + riadok
// "Human verdict (pass/fail): X / Comment: Y"). DB sa v testoch nikdy neotvára
// — seam spotCheckVerdictsWriter dosadí fake, takže CLI testy nepotrebujú
// Postgres (rovnaký vzor ako arbitrate_db_test.go).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// spotCheckFixtureHeader — hlavička presne ako writeSpotCheckHeader (parser ju
// ignoruje; drží fixture v tvare reálneho súboru).
const spotCheckFixtureHeader = `# Blind arbitration — human spot-check

- model: ` + "`fake-strong`" + `
- scope: ` + "`all`" + `
- corpus digest: ` + "`digest`" + `
- entries: 3
- spot-check sample: 3
- sampling rule: sorted IDs, every ` + "`round(1/F)`" + `-th (F=0.2 → every 5th)

`

// spotCheckFixtureSection — jedna sekcia v tvare writeSpotCheckSection.
func spotCheckFixtureSection(id, verdictLine string) string {
	return "## " + id + "\n\n" +
		"- claims: 1\n- evidence: 2\n- hypotheses: 1\n" +
		"- feed digest (SHA-256): `deadbeef`\n\n" +
		"Hypotheses (without statuses and verdicts):\n\n- `h-1`: text\n\n" +
		"| Question | Pass | Note |\n|---|---|---|\n| citation_integrity | true | ok |\n\n" +
		verdictLine + "\n\n"
}

// writeSpotCheckFixture — zapíše fixture do dočasného priečinka a vráti cestu.
func writeSpotCheckFixture(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return path
}

// stubSpotCheckWriter — nahradí produkčný zápis fake-om; vráti pointer na
// zachytené volania (id, payload) a počet volaní.
type spotCheckCall struct {
	id      int64
	payload []byte
}

func stubSpotCheckWriter(t *testing.T, err error) *[]spotCheckCall {
	t.Helper()
	calls := &[]spotCheckCall{}
	original := spotCheckVerdictsWriter
	spotCheckVerdictsWriter = func(_ context.Context, _ string, id int64, verdicts []byte) error {
		*calls = append(*calls, spotCheckCall{id: id, payload: verdicts})
		return err
	}
	t.Cleanup(func() { spotCheckVerdictsWriter = original })
	return calls
}

// runSpotCheckRecord — plný beh subcommanda s hermetickým env.
func runSpotCheckRecord(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runArbitrateSpotCheckRecordIO(context.Background(), args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestSpotCheckParseHappyPath — vyplnené verdicty sa zapíšu (pass + FAIL
// normalizovaný na lowercase), nevyplnená sekcia sa preskakuje, poradie je
// deterministické podľa investigation_id.
func TestSpotCheckParseHappyPath(t *testing.T) {
	dir := t.TempDir()
	body := spotCheckFixtureHeader +
		spotCheckFixtureSection("inv-b", "Human verdict (pass/fail): FAIL / Comment: ___") +
		spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): pass / Comment: citacia sedi") +
		spotCheckFixtureSection("inv-c", "Human verdict (pass/fail): ___ / Comment: ___")
	writeSpotCheckFixture(t, dir, "spot_check.md", body)

	verdicts, err := collectSpotCheckVerdicts(dir, "reviewer@example", "2026-10-24T08:00:00Z")
	if err != nil {
		t.Fatalf("collectSpotCheckVerdicts: %v", err)
	}
	if len(verdicts) != 2 {
		t.Fatalf("verdiktov = %d, chcem 2 (nevyplnená sekcia sa preskakuje)", len(verdicts))
	}
	if verdicts[0].InvestigationID != "inv-a" || verdicts[1].InvestigationID != "inv-b" {
		t.Fatalf("poradie = %q/%q, chcem inv-a/inv-b", verdicts[0].InvestigationID, verdicts[1].InvestigationID)
	}
	if verdicts[0].Verdict != spotCheckVerdictPass || verdicts[0].Comment != "citacia sedi" {
		t.Fatalf("inv-a = %+v", verdicts[0])
	}
	if verdicts[1].Verdict != spotCheckVerdictFail || verdicts[1].Comment != "" {
		t.Fatalf("inv-b (FAIL → fail, comment ___ → prázdny) = %+v", verdicts[1])
	}
	if verdicts[0].CheckedBy != "reviewer@example" || verdicts[0].CheckedAt != "2026-10-24T08:00:00Z" {
		t.Fatalf("audit stopa = %q/%q", verdicts[0].CheckedBy, verdicts[0].CheckedAt)
	}
}

// TestSpotCheckParseUnknownVerdict — verdict mimo {pass,fail} = hard error s
// file:line (operátor musí vidieť, ktorý riadok opraviť).
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertions below realigned to the English parser errors of arbitrate_spotcheck.go — unknown verdict, malformed verdict line, outside section, no filled-in verdict, no <glob> file, already has a verdict).
func TestSpotCheckParseUnknownVerdict(t *testing.T) {
	dir := t.TempDir()
	body := spotCheckFixtureHeader +
		spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): maybe / Comment: neviem")
	path := writeSpotCheckFixture(t, dir, "spot_check.md", body)

	_, err := collectSpotCheckVerdicts(dir, "rev", "ts")
	if err == nil {
		t.Fatal("neznámy verdict musí zlyhať")
	}
	if !strings.Contains(err.Error(), "unknown verdict") || !strings.Contains(err.Error(), "maybe") {
		t.Fatalf("chyba musí menovať verdict: %v", err)
	}
	lineRef := regexp.MustCompile(regexp.QuoteMeta(path) + `:\d+: `)
	if !lineRef.MatchString(err.Error()) {
		t.Fatalf("chyba musí niesť file:line (%s:N): %v", path, err)
	}
}

// TestSpotCheckParseMalformedLine — chýbajúci oddeľovač ' / Comment: ' = chyba
// formátu (template ho vždy vypisuje; jeho odstránenie je poškodenie súboru).
func TestSpotCheckParseMalformedLine(t *testing.T) {
	dir := t.TempDir()
	writeSpotCheckFixture(t, dir, "spot_check.md", spotCheckFixtureHeader+
		spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): pass bez komentara"))

	_, err := collectSpotCheckVerdicts(dir, "rev", "ts")
	if err == nil || !strings.Contains(err.Error(), "malformed verdict line") {
		t.Fatalf("malformed riadok musí zlyhať s 'malformed verdict line', err=%v", err)
	}
}

// TestSpotCheckParseVerdictOutsideSection — verdict bez sekcie nemá
// investigation_id → nedá sa zapísať, musí zlyhať.
func TestSpotCheckParseVerdictOutsideSection(t *testing.T) {
	dir := t.TempDir()
	writeSpotCheckFixture(t, dir, "spot_check.md", spotCheckFixtureHeader+
		"Human verdict (pass/fail): pass / Comment: bez sekcie\n")

	_, err := collectSpotCheckVerdicts(dir, "rev", "ts")
	if err == nil || !strings.Contains(err.Error(), "outside section") {
		t.Fatalf("verdict mimo sekcie musí zlyhať, err=%v", err)
	}
}

// TestSpotCheckNoFilledVerdicts — samé prázdne polia = chyba (nič by sa
// nezapísalo a beh by sa tváril, že prešiel).
func TestSpotCheckNoFilledVerdicts(t *testing.T) {
	dir := t.TempDir()
	writeSpotCheckFixture(t, dir, "spot_check.md", spotCheckFixtureHeader+
		spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): ___ / Comment: ___"))

	_, err := collectSpotCheckVerdicts(dir, "rev", "ts")
	if err == nil || !strings.Contains(err.Error(), "no filled-in verdict") {
		t.Fatalf("nevyplnený markdown musí zlyhať, err=%v", err)
	}
}

// TestSpotCheckNoFiles — prázdny priečinok = chyba, nie tichý úspech.
func TestSpotCheckNoFiles(t *testing.T) {
	_, err := collectSpotCheckVerdicts(t.TempDir(), "rev", "ts")
	if err == nil || !strings.Contains(err.Error(), "no "+spotCheckGlob) {
		t.Fatalf("prázdny priečinok musí zlyhať, err=%v", err)
	}
}

// TestSpotCheckDuplicateAcrossFiles — dva behy v jednom priečinku = nejednoznačný
// záznam pre tú istú investigáciu → chyba (nie tichý výber jedného z nich).
func TestSpotCheckDuplicateAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	section := spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): pass / Comment: a")
	writeSpotCheckFixture(t, dir, "spot_check.md", spotCheckFixtureHeader+section)
	writeSpotCheckFixture(t, dir, "spot_check-2.md", spotCheckFixtureHeader+section)

	_, err := collectSpotCheckVerdicts(dir, "rev", "ts")
	if err == nil || !strings.Contains(err.Error(), "already has a verdict") {
		t.Fatalf("duplicita musí zlyhať, err=%v", err)
	}
}

// TestSpotCheckRecordMissingDSN — bez GNOT_DATABASE_URL je to HARD error
// (zmyslom príkazu je zápis do DB) a zapisovateľ sa nesmie zavolať.
func TestSpotCheckRecordMissingDSN(t *testing.T) {
	calls := stubSpotCheckWriter(t, nil)
	t.Setenv(store.EnvDatabaseURL, "")
	dir := t.TempDir()
	writeSpotCheckFixture(t, dir, "spot_check.md", spotCheckFixtureHeader+
		spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): pass / Comment: ok"))

	code, _, stderr := runSpotCheckRecord(t, "--arbitration-id", "7", "--spot-check-dir", dir)
	if code != 1 {
		t.Fatalf("exit = %d, chcem 1 (bez DSN niet čo zapísať)", code)
	}
	if !strings.Contains(stderr, store.EnvDatabaseURL) {
		t.Fatalf("stderr musí menovať chýbajúcu env: %s", stderr)
	}
	if len(*calls) != 0 {
		t.Fatalf("bez DSN sa zapisovať nesmie, volaní = %d", len(*calls))
	}
}

// TestSpotCheckRecordWritesVerdicts — šťastná cesta: payload má tvar
// [{investigation_id, verdict, comment, checked_by, checked_at}] a nesie id
// arbitration riadku.
func TestSpotCheckRecordWritesVerdicts(t *testing.T) {
	calls := stubSpotCheckWriter(t, nil)
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	t.Setenv(arbitrateDBActorEnv, "reviewer@example")
	dir := t.TempDir()
	writeSpotCheckFixture(t, dir, "spot_check.md", spotCheckFixtureHeader+
		spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): fail / Comment: chyba citacie"))

	code, stdout, stderr := runSpotCheckRecord(t, "--arbitration-id", "42", "--spot-check-dir", dir)
	if code != 0 {
		t.Fatalf("exit = %d, chcem 0; stderr:\n%s", code, stderr)
	}
	if len(*calls) != 1 || (*calls)[0].id != 42 {
		t.Fatalf("volania zapisovateľa = %+v, chcem 1× id=42", *calls)
	}
	var verdicts []spotCheckVerdict
	if err := json.Unmarshal((*calls)[0].payload, &verdicts); err != nil {
		t.Fatalf("payload nie je pole verdiktov: %v (%s)", err, (*calls)[0].payload)
	}
	if len(verdicts) != 1 {
		t.Fatalf("payload = %+v", verdicts)
	}
	got := verdicts[0]
	if got.InvestigationID != "inv-a" || got.Verdict != spotCheckVerdictFail || got.Comment != "chyba citacie" {
		t.Fatalf("verdikt = %+v", got)
	}
	if got.CheckedBy != "reviewer@example" {
		t.Fatalf("checked_by = %q (GNOT_ACTOR)", got.CheckedBy)
	}
	if _, err := time.Parse(time.RFC3339, got.CheckedAt); err != nil {
		t.Fatalf("checked_at nie je RFC3339: %q (%v)", got.CheckedAt, err)
	}
	if !strings.Contains(stdout, "id=42") || !strings.Contains(stdout, "1 verdicts") {
		t.Fatalf("stdout musí hlásiť počet + id:\n%s", stdout)
	}
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertion realigned to the English "N verdicts" count emitted by arbitrate_spotcheck.go; id=42 pin unchanged).

// TestSpotCheckRecordErrNotFound — neexistujúce arbitration id sa nesmie
// prehltnúť: store.ErrNotFound prejde do stderr a exit je 1.
func TestSpotCheckRecordErrNotFound(t *testing.T) {
	stubSpotCheckWriter(t, errors.Join(errors.New("arbitration id"), store.ErrNotFound))
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	dir := t.TempDir()
	writeSpotCheckFixture(t, dir, "spot_check.md", spotCheckFixtureHeader+
		spotCheckFixtureSection("inv-a", "Human verdict (pass/fail): pass / Comment: ok"))

	code, _, stderr := runSpotCheckRecord(t, "--arbitration-id", "999", "--spot-check-dir", dir)
	if code != 1 {
		t.Fatalf("exit = %d, chcem 1; stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, store.ErrNotFound.Error()) {
		t.Fatalf("stderr musí obsahovať %q:\n%s", store.ErrNotFound.Error(), stderr)
	}
}

// TestSpotCheckRecordBadArguments — chýbajúce/povinné flagy = exit 2.
func TestSpotCheckRecordBadArguments(t *testing.T) {
	dir := t.TempDir()
	cases := map[string][]string{
		"bez arbitration-id": {"--spot-check-dir", dir},
		"bez spot-check-dir": {"--arbitration-id", "5"},
		"neznamy argument":   {"--arbitration-id", "5", "--spot-check-dir", dir, "extra"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			code, _, stderr := runSpotCheckRecord(t, args...)
			if code != 2 {
				t.Fatalf("exit = %d, chcem 2; stderr:\n%s", code, stderr)
			}
		})
	}
}

// TestSpotCheckRecordMissingDir — neexistujúci priečinok = jasná chyba
// (nie „žiadne vyplnené verdikty" z prázdneho globu).
func TestSpotCheckRecordMissingDir(t *testing.T) {
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	code, _, stderr := runSpotCheckRecord(t, "--arbitration-id", "5",
		"--spot-check-dir", filepath.Join(t.TempDir(), "neexistuje"))
	if code != 1 || !strings.Contains(stderr, "neexistuje") {
		t.Fatalf("exit = %d, stderr:\n%s", code, stderr)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
