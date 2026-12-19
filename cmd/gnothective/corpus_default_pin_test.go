// TestCorpusDefaultPin — pin predvolenej hodnoty --corpus
// wp6-gnothective#10). Predtým default ukazoval na internú neexpedovanú cestu
// tools/claim-audit/golden, takže holý `gnothective replay-quality` na čistom
// checkoute padol, hoci docs/usage.md tvrdil shipped syntetický set. Žiadny
// test default nepinal — regresia bola tichá.
//
// Test pinuje tri veci: rezolvovanú hodnotu oboch subcommandov (konštanta je
// jediný zdroj pre registráciu flagu), existenciu korpusu relatívne ku koreňu
// repa (proxy na čistý checkout — interný korpus sa neexpeduje) a to, že
// registrácia flagu používa konštantu, nie vlastný literál.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	// corpusDefaultSynthetic — expedovaný syntetický replay set v repe.
	corpusDefaultSynthetic = "testdata/replay_synthetic"
	// corpusDefaultRepoRoot — koreň repa z CWD `go test ./cmd/gnothective`.
	corpusDefaultRepoRoot = "../.."
)

// corpusDefaultRegistrations — súbor + konštanta, ktorou sa --corpus registruje.
var corpusDefaultRegistrations = []struct {
	file      string
	constName string
}{
	{"replay_quality.go", "replayDefaultCorpus"},
	{"arbitrate.go", "arbitrateDefaultCorpus"},
}

func TestCorpusDefaultPin(t *testing.T) {
	t.Run("rezolvovana defaulta = shipped synteticky replay set", func(t *testing.T) {
		if replayDefaultCorpus != corpusDefaultSynthetic {
			t.Errorf("replayDefaultCorpus = %q, chceme %q", replayDefaultCorpus, corpusDefaultSynthetic)
		}
		if arbitrateDefaultCorpus != corpusDefaultSynthetic {
			t.Errorf("arbitrateDefaultCorpus = %q, chceme %q", arbitrateDefaultCorpus, corpusDefaultSynthetic)
		}
	})

	t.Run("defaultny korpus existuje voci korenu repa", func(t *testing.T) {
		root := filepath.Join(corpusDefaultRepoRoot, filepath.FromSlash(corpusDefaultSynthetic))
		for _, name := range []string{"manifest.json", "corpus"} {
			if _, err := os.Stat(filepath.Join(root, name)); err != nil {
				t.Errorf("defaultny korpus chyba v cistom checkoute (%s): %v", name, err)
			}
		}
	})

	t.Run("registracia flagu pouziva konstantu", func(t *testing.T) {
		for _, reg := range corpusDefaultRegistrations {
			raw, err := os.ReadFile(reg.file)
			if err != nil {
				t.Fatalf("%s nedostupny (CWD ma byt cmd/gnothective): %v", reg.file, err)
			}
			want := `"corpus", ` + reg.constName
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s: registracia %q chyba — --corpus nesmie mat vlastny literal", reg.file, want)
			}
		}
	})
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
