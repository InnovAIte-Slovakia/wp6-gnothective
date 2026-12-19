package citation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// Parity lock (S-M1, krok 2): testdata/material_parity/*.json sú
// RUNTIME zachytené výstupy pôvodného evidenceStoreView.material() (pred
// extrakciou) — normal, head-truncated, anchor-rich (kotva len za head
// stropom), JSON obálka, tail-keep, prázdny raw a testovací lineTrunc seam.
// BuildMaterial musí vrátiť bajtovo identické Material hodnoty.

type materialParityExpected struct {
	Raw         string `json:"raw"`
	SourceTool  string `json:"source_tool"`
	SourceQuery string `json:"source_query"`
	Truncated   bool   `json:"truncated"`
}

type materialParityCase struct {
	Name      string                 `json:"name"`
	Raw       string                 `json:"raw"`
	Tool      string                 `json:"tool"`
	Query     string                 `json:"query"`
	LineTrunc int                    `json:"line_trunc"`
	Expected  materialParityExpected `json:"expected"`
}

func TestBuildMaterialParity(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "material_parity", "*.json"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(paths) < 3 {
		t.Fatalf("parita potrebuje >=3 fixné vstupy, nasiel som %d", len(paths))
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var c materialParityCase
		if err := json.Unmarshal(data, &c); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		t.Run(c.Name, func(t *testing.T) {
			got := BuildMaterial(c.Raw, c.Tool, c.Query, c.LineTrunc)
			if string(got.Raw) != c.Expected.Raw {
				t.Fatalf("Raw sa rozisiel s produkciou: len(got)=%d len(want)=%d",
					len(got.Raw), len(c.Expected.Raw))
			}
			if got.SourceTool != c.Expected.SourceTool {
				t.Fatalf("SourceTool = %q, chcem %q", got.SourceTool, c.Expected.SourceTool)
			}
			if got.SourceQuery != c.Expected.SourceQuery {
				t.Fatalf("SourceQuery = %q, chcem %q", got.SourceQuery, c.Expected.SourceQuery)
			}
			if got.Truncated != c.Expected.Truncated {
				t.Fatalf("Truncated = %v, chcem %v", got.Truncated, c.Expected.Truncated)
			}
		})
	}
}

// TestMaterialDefaultConstants — hodnoty defaultov sú súčasťou produkčnej
// geometrie (head 50, okno ±5); pin proti tichej zmene pri budúcich refaktoroch.
func TestMaterialDefaultConstants(t *testing.T) {
	if DefaultLineTruncate != 50 {
		t.Fatalf("DefaultLineTruncate = %d, chcem 50", DefaultLineTruncate)
	}
	if DefaultKeyLineWindow != 5 {
		t.Fatalf("DefaultKeyLineWindow = %d, chcem 5", DefaultKeyLineWindow)
	}
}

// TestBuildMaterialZeroLineTruncFallsBack — lineTrunc <= 0 = default strop
// (rovnaký efektívny strop ako pri nenastavenom Config.LineTruncate).
func TestBuildMaterialZeroLineTruncFallsBack(t *testing.T) {
	raw := ""
	for i := 0; i < 120; i++ {
		raw += "line\n"
	}
	got := BuildMaterial(raw, "", "", 0)
	if got.Truncated != true {
		t.Fatalf("120 riadkov musí byť truncated pri default strope, got %v", got.Truncated)
	}
	if n := len(splitLines(string(got.Raw))); n != DefaultLineTruncate {
		t.Fatalf("view riadkov = %d, chcem %d", n, DefaultLineTruncate)
	}
}

func splitLines(s string) []string {
	out := []string{}
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// TestStoredRawTruncated — review finding: detekcia DS-08 head-obálky
// uloženého raw_resultu. Konzervatívna množina: iba platný JSON objekt
// s markerom (_truncated=true + payload_head, alebo _truncated_head); jsonb
// textová obálka ({"text":…}), plain text a JSON bez markeru = netruncované.
func TestStoredRawTruncated(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"ingest DS-08 envelope", `{"_truncated":true,"original_bytes":104857600,"payload_head":"head"}`, true},
		{"excerpt envelope", `{"_truncated_head":"head"}`, true},
		{"explicitly not truncated", `{"_truncated":false,"payload_head":"head"}`, false},
		{"truncated flag without head", `{"_truncated":true}`, false},
		{"jsonb text envelope", `{"text":"line1\nline2"}`, false},
		{"plain multi-line text", "2026-10-21T12:55:19Z | MinIO reset 6712 connections", false},
		{"empty raw", ``, false},
		{"invalid json", `{"_truncated":true`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StoredRawTruncated([]byte(tc.raw)); got != tc.want {
				t.Fatalf("StoredRawTruncated(%q)=%v, čakám %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestBuildMaterialGateInputCarriesNoTruncationFlag_S8 — review finding S8
// (D3): Material.Raw je GATE VSTUP (absence-kind klasifikácia, usableCited
// token floor, extrakcia čísel), NIE prompt render — JSON príznak orezania doň
// preto nepatrí. Príznak patrí do prompt renderov (agentloop truncateLines/
// doRefetch + verifier excerpt), ktoré gate nečíta.
//
// Negatívny test (inertness): príznak pred absence textom by zmenil vetvu
// ClassifyAbsence — json.Unmarshal by zlyhal (dva top-level objekty) a text by
// sa klasifikoval ako plain (absence kind falsifies_existence → none). Pin
// preto drží: žiadny príznak v Material.Raw A absence kind ostáva konkluzívny.
func TestBuildMaterialGateInputCarriesNoTruncationFlag_S8(t *testing.T) {
	raw := `{"text":"0 entries for {service_name=\"orbit-agent\"} from 1h","empty":true}`
	mat := BuildMaterial(raw, "loki_query", `{service_name="orbit-agent"}`, 0)
	if strings.Contains(string(mat.Raw), textutil.TruncationFlagLinePrefix) {
		t.Fatalf("Material.Raw nesie JSON príznak orezania (gate vstup): %q", string(mat.Raw))
	}
	if got, want := string(mat.Raw), textutil.EnvelopeText(raw); got != want {
		t.Fatalf("Material.Raw = %q, chcem dekódovaný payload %q", got, want)
	}
	ctx := AbsenceContext{
		Tool:           "loki_query",
		Query:          `{service_name="orbit-agent"}`,
		HypothesisKind: HypothesisExistence,
		HypothesisText: "orbit-agent appears",
		EntityExists:   true,
		DomainActive:   true,
		WindowCovers:   true,
		StreamLive:     true,
	}
	if kind, reason := ClassifyAbsence(json.RawMessage(mat.Raw), ctx); kind != AbsenceFalsifiesExistence {
		t.Fatalf("absence kind = %q (%q), chcem %q — gate vstup sa nesmie zmeniť", kind, reason, AbsenceFalsifiesExistence)
	}
}

// TestBuildMaterialBoundedViewFlagFree_S8 — ani OREZANÝ key-line view nenesie
// príznak: Material.Raw ostáva markerless porovnávacia báza (doktrína #153) a
// štrukturálny Material.Truncated nesie signál orezania (príznak je ADITÍVNY
// len v prompt renderi, nie v gate báze).
func TestBuildMaterialBoundedViewFlagFree_S8(t *testing.T) {
	raw := strings.Repeat("evidence-line\n", 120)
	mat := BuildMaterial(raw, "", "", 0)
	if !mat.Truncated {
		t.Fatal("120 riadkov > 50 → Material.Truncated musí byť true")
	}
	if strings.Contains(string(mat.Raw), textutil.TruncationFlagLinePrefix) {
		t.Fatalf("orezaný Material.Raw nesie príznak (gate vstup): %q", string(mat.Raw))
	}
	view, _ := textutil.KeyLineView(raw, nil, DefaultLineTruncate, DefaultKeyLineWindow)
	if string(mat.Raw) != view {
		t.Fatalf("Material.Raw sa rozisiel s KeyLineView geometriou")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
