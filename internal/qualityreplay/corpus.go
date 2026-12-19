// Package qualityreplay — deterministický replay zmrazeného korpusu pre
// merania kvality (review finding, S-M1).
//
// Vstupom je VÝHRADNE verzovaný korpus (tools/claim-audit/golden/): manifest s
// SHA-256 každého súboru + per-investigácia JSON (problem, report, evidence,
// hypotheses). Žiadna DB, žiadna sieť, žiadny čas — replay musí byť bajtovo
// reprodukovateľný (AK-1), aby sa M1a dala merať ako delta pred/po zmene
// gate/prompt správania.
//
// Korpus je NEMENITEĽNÝ: loader overuje SHA-256 proti manifestu a pri
// nezhode zlyhá (fail-loud) — zmena korpusu = nová verzia snapshotu, nie tichá
// úprava fixture.
package qualityreplay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// ManifestSchemaVersion — verzia formátu manifestu/korpusu, ktorú loader pozná.
const ManifestSchemaVersion = 1

// SemanticsAbsenceNotProofV1 — verzia korpusovej semantiky „absencia nie je
// protidôkaz" (review finding, post-#204). Korpus, ktorý nesie toto pole
// deklaruje, že jeho verdikty sa interpretujú podľa tejto semantiky (PROVEN
// len so skutočne podloženými elimináciami — absence obálka elimináciu
// nepodloží). Prázdne pole = starší korpus bez deklarácie (tolerované; výstup
// `replay-quality` zostáva pre takéto korpusy bajtovo nezmenený).
const SemanticsAbsenceNotProofV1 = "absence-not-proof/v1"

// Manifest — tools/claim-audit/golden/manifest.json (produkt S-M1 dumpu).
type Manifest struct {
	SchemaVersion    int    `json:"schema_version"`
	DBProvenance     string `json:"db_provenance"`
	FreezeTS         string `json:"freeze_ts"`
	DumpTool         string `json:"dump_tool"`
	PopulationPolicy string `json:"population_policy"`
	// SemanticsVersion — voliteľná deklarácia semantiky korpusu (issue
	// review finding, AK-3). Aditívne pole: staršie korpusy (v2/v3) ho nenesú a
	// loader ich musí načítať rovnako ako doteraz (žiadny schema_version bump —
	// ten je strict-equality gate pre všetky tri korpusy, pozri readManifest).
	SemanticsVersion string          `json:"semantics_version,omitempty"`
	Counts           ManifestCounts  `json:"counts"`
	Files            []ManifestFile  `json:"files"`
	Metrics          ManifestMetrics `json:"metrics"`
}

// ManifestCounts — populácie korpusu (M3 menovateľ = InvestigationsTotal).
type ManifestCounts struct {
	InvestigationsTotal int `json:"investigations_total"`
	WithReport          int `json:"with_report"`
	EvidenceTotal       int `json:"evidence_total"`
	HypothesesTotal     int `json:"hypotheses_total"`
}

// ManifestFile — jeden korpusový súbor s integritným hashom.
type ManifestFile struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

// ManifestMetrics — predpočítané veličiny, ktoré sa nedajú rekonštruovať
// z korpusových súborov (M3 menovateľ zahŕňa investigácie bez reportu).
type ManifestMetrics struct {
	M3Denominator int `json:"m3_denominator"`
}

// Arbitration — stub/populated blind arbitráž (S-M2, AK-3); M7 z neho číta
// golden investigation ids. Prázdne entries = M7 awaiting_arbitration.
type Arbitration struct {
	SchemaVersion int                `json:"schema_version"`
	Note          string             `json:"note"`
	Questions     []string           `json:"questions"`
	Entries       []ArbitrationEntry `json:"entries"`
	// ContestedResolution — multi-model komisné rozhodnutie (review finding)
	// pre prípady, kde slepý arbiter odpovedal true, ale komisia 3/3 rozhodla
	// inak. Aditívne pole (omitempty): korpusy bez neho sa načítavajú rovnako
	// a metrík sa to netýka (back-compat). Loader arbitration schema_version
	// nevaliduje (na rozdiel od manifestu), preto žiadny bump.
	ContestedResolution map[string]ContestedResolutionEntry `json:"contested_resolution,omitempty"`
}

// ArbitrationEntry — jeden arbitrovaný prípad; tvar drží S-M2 protokol
// (AK-3: tri oddelené otázky). Loader ho neinterpretuje, iba
// sprístupní metrikám (M7 needed: investigation_id + true_proven label).
// ArbiterModel/TruthSource — proveniencia odpovede (review finding)
// pôvodný slepý arbiter vs. multi-model komisia; aditívne, staršie korpusy
// ich nenesú.
type ArbitrationEntry struct {
	InvestigationID string          `json:"investigation_id"`
	TrueProven      bool            `json:"true_proven"`
	ArbiterModel    string          `json:"arbiter_model,omitempty"`
	TruthSource     string          `json:"truth_source,omitempty"`
	Answers         json.RawMessage `json:"answers,omitempty"`
}

// ContestedResolutionEntry — komisný verdikt pre contested prípad (issue
// review finding): effective true_proven + agreement + resolved_by + reason.
type ContestedResolutionEntry struct {
	TrueProven bool     `json:"true_proven"`
	Agreement  string   `json:"agreement"`
	ResolvedBy []string `json:"resolved_by"`
	Reason     string   `json:"reason"`
}

// resolveTrueProven — efektívna ground-truth značka entry: komisné rozhodnutie
// (ContestedResolution) vyhráva, keď existuje; inak pôvodná odpoveď slepého
// arbitra (back-compat, žiadna zmena pre korpusy bez contested_resolution).
func (a *Arbitration) resolveTrueProven(entry ArbitrationEntry) bool {
	if cr, ok := a.ContestedResolution[entry.InvestigationID]; ok {
		return cr.TrueProven
	}
	return entry.TrueProven
}

// Problem — problem_cluster riadok (identita problému; metríky ho nečítajú).
type Problem struct {
	ID            string            `json:"id"`
	Category      string            `json:"category"`
	SharedAnchors []json.RawMessage `json:"shared_anchors"`
	CreatedAt     string            `json:"created_at"`
	UpdatedAt     string            `json:"updated_at"`
}

// Report — report riadok: stĺpce tabuľky + plný report.json.
type Report struct {
	ID                 string            `json:"id"`
	InvestigationID    string            `json:"investigation_id"`
	RootCauseStatus    string            `json:"root_cause_status"`
	Confidence         *float64          `json:"confidence"`
	VerifierVerdict    string            `json:"verifier_verdict"`
	QuorumDegraded     bool              `json:"quorum_degraded"`
	DataLimited        bool              `json:"data_limited"`
	DataLimitedSources []json.RawMessage `json:"data_limited_sources"`
	CreatedAt          string            `json:"created_at"`
	Markdown           string            `json:"markdown"`
	// JSON — plný report.json (jsonb); unmarshal do agentloop.FinalReport robí
	// loader (fail-loud pri drift-e tvaru).
	JSON json.RawMessage `json:"json"`
	// Final — typovaný report.json (vyplní loader; nie je súčasťou JSON tvaru).
	Final agentloop.FinalReport `json:"-"`
}

// Evidence — evidence riadok; RawResult je jsonb hodnota (objekt/string/…).
// Produkčne je Material.Raw text jsonb::text — replay materializuje kompaktný
// JSON tej istej hodnoty (viď EvidenceRawText).
type Evidence struct {
	ID         string          `json:"id"`
	Tool       string          `json:"tool"`
	Query      string          `json:"query"`
	TS         string          `json:"ts"`
	ResultHash string          `json:"result_hash"`
	RawResult  json.RawMessage `json:"raw_result"`
}

// Hypothesis — E-06 riadok (kanonické statusy v34: PROVEN/ELIMINATED/
// UNRESOLVED/ACTIVE/REJECTED_CLAIM, v40 dopĺňa ABANDONED — review finding #218 nález 7).
// Status sa číta deskriptívne (žiadny enum switch): replay špeciálne
// rozlišuje len REJECTED_CLAIM (rekonštrukcia pre-gate claimov), ABANDONED je
// obyčajný hypotézový riadok.
type Hypothesis struct {
	ID             string            `json:"id"`
	Ord            int               `json:"ord"`
	Text           string            `json:"text"`
	Status         string            `json:"status"`
	EvidenceIDs    []string          `json:"evidence_ids"`
	Reason         string            `json:"reason"`
	QuotedEvidence []json.RawMessage `json:"quoted_evidence"`
}

// Investigation — jeden korpusový súbor corpus/<investigation_id>.json.
type Investigation struct {
	SchemaVersion   int          `json:"schema_version"`
	InvestigationID string       `json:"investigation_id"`
	Problem         Problem      `json:"problem"`
	Report          *Report      `json:"report"`
	Evidence        []Evidence   `json:"evidence"`
	Hypotheses      []Hypothesis `json:"hypotheses"`
}

// Corpus — načítaný a overený korpus.
type Corpus struct {
	Dir            string
	Manifest       Manifest
	Arbitration    Arbitration
	Investigations []Investigation // zoradené podľa InvestigationID
	evidenceIndex  map[string]corpusEvidence
}

type corpusEvidence struct {
	investigationID string
	raw             string
	tool            string
	query           string
}

// LoadCorpus načíta manifest + arbitration + všetky korpusové súbory, overí
// SHA-256 a vráti korpus v deterministickom poradí. Akýkoľvek nesúlad
// (chýbajúci súbor, hash mismatch, neznáma schema_version, drift report.json)
// je chyba — korpus sa nesmie ticho "opraviť".
func LoadCorpus(dir string) (*Corpus, error) {
	man, err := readManifest(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	arb, err := readArbitration(filepath.Join(dir, "arbitration.json"))
	if err != nil {
		return nil, err
	}
	files := append([]ManifestFile(nil), man.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].File < files[j].File })

	c := &Corpus{Dir: dir, Manifest: man, Arbitration: arb, evidenceIndex: make(map[string]corpusEvidence)}
	c.Investigations = make([]Investigation, 0, len(files))
	for _, mf := range files {
		inv, err := readInvestigation(dir, mf)
		if err != nil {
			return nil, err
		}
		if err := c.indexEvidence(inv); err != nil {
			return nil, err
		}
		c.Investigations = append(c.Investigations, inv)
	}
	sort.Slice(c.Investigations, func(i, j int) bool {
		return c.Investigations[i].InvestigationID < c.Investigations[j].InvestigationID
	})
	return c, nil
}

func readManifest(path string) (Manifest, error) {
	var man Manifest
	// #nosec G304 -- path je adresar korpusu z CLI/configu operátora (local tool,
	// ziadny server taint); obsah sa navyse overuje SHA-256 proti manifestu.
	data, err := os.ReadFile(path)
	if err != nil {
		return man, fmt.Errorf("qualityreplay: manifest: %w", err)
	}
	if err := json.Unmarshal(data, &man); err != nil {
		return man, fmt.Errorf("qualityreplay: manifest parse: %w", err)
	}
	if man.SchemaVersion != ManifestSchemaVersion {
		return man, fmt.Errorf("qualityreplay: manifest schema_version=%d, chcem %d", man.SchemaVersion, ManifestSchemaVersion)
	}
	if len(man.Files) == 0 {
		return man, fmt.Errorf("qualityreplay: manifest bez suborov")
	}
	return man, nil
}

func readArbitration(path string) (Arbitration, error) {
	var arb Arbitration
	// #nosec G304 -- rovnaky lokalny korpusovy adresar ako readManifest;
	// arbitration.json je verzovany fixture, nie user input.
	data, err := os.ReadFile(path)
	if err != nil {
		return arb, fmt.Errorf("qualityreplay: arbitration: %w", err)
	}
	if err := json.Unmarshal(data, &arb); err != nil {
		return arb, fmt.Errorf("qualityreplay: arbitration parse: %w", err)
	}
	return arb, nil
}

func readInvestigation(dir string, mf ManifestFile) (Investigation, error) {
	var inv Investigation
	path := filepath.Join(dir, mf.File)
	// #nosec G304 -- mf.File pochadza z verzovaneho manifestu (SHA-256 lock) a
	// nazov sa overuje proti investigation_id; lokalny replay tool bez serveru.
	data, err := os.ReadFile(path)
	if err != nil {
		return inv, fmt.Errorf("qualityreplay: korpus %s: %w", mf.File, err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != mf.SHA256 {
		return inv, fmt.Errorf("qualityreplay: SHA-256 mismatch %s (manifest=%s, subor=%s) — korpus je nemenitelny", mf.File, mf.SHA256, got)
	}
	if mf.Bytes != 0 && mf.Bytes != len(data) {
		return inv, fmt.Errorf("qualityreplay: velkost mismatch %s (manifest=%d, subor=%d)", mf.File, mf.Bytes, len(data))
	}
	if err := json.Unmarshal(data, &inv); err != nil {
		return inv, fmt.Errorf("qualityreplay: korpus parse %s: %w", mf.File, err)
	}
	if inv.SchemaVersion != ManifestSchemaVersion {
		return inv, fmt.Errorf("qualityreplay: %s schema_version=%d, chcem %d", mf.File, inv.SchemaVersion, ManifestSchemaVersion)
	}
	if inv.InvestigationID == "" {
		return inv, fmt.Errorf("qualityreplay: %s bez investigation_id", mf.File)
	}
	if want := "corpus/" + inv.InvestigationID + ".json"; want != mf.File {
		return inv, fmt.Errorf("qualityreplay: %s neobsahuje investigation_id %s (ocakavany nazov %s)", mf.File, inv.InvestigationID, want)
	}
	if inv.Report != nil {
		if err := json.Unmarshal(inv.Report.JSON, &inv.Report.Final); err != nil {
			return inv, fmt.Errorf("qualityreplay: report.json drift %s: %w", inv.InvestigationID, err)
		}
	}
	return inv, nil
}

// indexEvidence — globálny index evidence id → riadok (Detection Store ids sú
// UUID, unikátne naprieč korpusom; duplicita = chyba, nie tichý prepis).
func (c *Corpus) indexEvidence(inv Investigation) error {
	for _, ev := range inv.Evidence {
		if ev.ID == "" {
			return fmt.Errorf("qualityreplay: %s evidence bez id", inv.InvestigationID)
		}
		if _, dup := c.evidenceIndex[ev.ID]; dup {
			return fmt.Errorf("qualityreplay: duplicitne evidence id %s", ev.ID)
		}
		c.evidenceIndex[ev.ID] = corpusEvidence{
			investigationID: inv.InvestigationID,
			raw:             EvidenceRawText(ev.RawResult),
			tool:            ev.Tool,
			query:           ev.Query,
		}
	}
	return nil
}

// EvidenceRawText — textová podoba evidence.raw_result pre materialovú
// geometriu. Produkčne gate dostáva jsonb::text uloženého raw_resultu; replay
// materializuje ekvivalentnú hodnotu kompaktne (jsonb text vs kompaktný JSON
// sa líšia len medzerami za , a :, ktoré token normalizácia aj tak zahodí;
// single-key {"text":…} obálka sa dekóduje v oboch prípadoch rovnako).
func EvidenceRawText(raw json.RawMessage) string {
	return string(raw)
}

// HasEvidence — či korpus obsahuje dané evidence id (M10: verifier objection
// musí ukazovať na reálny dôkaz).
func (c *Corpus) HasEvidence(id string) bool {
	_, ok := c.evidenceIndex[id]
	return ok
}

// Digest — deterministický odtlačok korpusu: SHA-256 nad riadkami// "<sha256>  <file>\n" v poradí manifestu (ktoré je zoradené podľa file).
// Mení sa pri každej zmene obsahu korpusu → metrics.json nesie pôvod.
func (c *Corpus) Digest() string {
	h := sha256.New()
	files := append([]ManifestFile(nil), c.Manifest.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].File < files[j].File })
	for _, mf := range files {
		// hash.Hash.Write nikdy nevracia chybu (sha256); errcheck vyzaduje
		// explicitne ignorovanie.
		_, _ = fmt.Fprintf(h, "%s  %s\n", mf.SHA256, mf.File)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P3: ArbitrationEntry += arbiter_model/truth_source, Arbitration += contested_resolution (mapa effective verdiktov komisie) + resolveTrueProven preference helper; aditívne omitempty polia, loader arbitration schema_version nevaliduje — žiadny bump)
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
