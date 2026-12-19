// Package golden — loader zlatého dátového súboru (golden dataset) pre replay
// testy (requirement §2: export findings z Orbita/Loki).
//
// Kľúčová dohoda (D1 z mrazeného špecifikácie): NULOVÉ vlastné parsovanie.
// Každý riadok deleguje na produkčný ingest.ParseOrbitLine, takže salvage,
// normalizácia flow a klasifikácia severity sú identické s produkčnou
// ingestnou cestou — test tested to isté čo beží v produkcii.
//
// Jednotky sa NESMÚ zamieňať (pitfall note, §2.3)
//
//	Lines          = L0 log-riadkov exportu (všetky stavy)
//	AnomalyRecords = L2 záznamy so stavom anomalies_found
//	Findings       = položky context.findings[] naprieč záznamami
//
// Smer importov (§4.5, LRN-store-layer-boundary): testutil smie
// importovať internal/core/{domain,ingest}; internal/store sem nesmie nikdy
// siahnuť — ani testovací support core-adjacent vrstvy nesmie pretnúť hranicu
// perzistencie. DSN/žiadne kredenciály tu neexistujú: loader číta len súbory.
package golden

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// statusAnomaliesFound — kanonický stav záznamu s nálezmi (norma LogQL
// §2.1, ingest lokiPipeline). L2 jednotka funnela (§2.3)
// počíta PRÁVE tieto záznamy, nie riadky (pitfall note).
const statusAnomaliesFound = "anomalies_found"

// errFmtOpen — fmt vzor chyby otvorenia vstupného súboru golden datasetu
// (LoadFile otvára priečinok aj súbor — dve vetvy, rovnaký tvar hlášky).
// Stabilná časť hlášky je konštanta, cesta je argument (sonar S1192, #89).
const errFmtOpen = "golden: open %s: %w"

// maxLineBytes — strop dĺžky riadku skenera. Reálny strop dáva Loki:
// ~256 KB na riadok (node_health dump → salvage režim, F-103)
// 8 MB je rezerva s nadhľadom. Dlhší riadok = poškodený súbor → explicitná
// chyba, nikdy tichý drop (kulturou repozitára, analógia F-101).
const maxLineBytes = 8 * 1024 * 1024

// Counts — počítadlá troch SAMOSTATNÝCH jednotiek exportu (pitfall note
// lines ≠ anomaly-records ≠ findings; nikdy nesplývať). Salvage riadky
// (Truncated) počítajú Lines — prišli a Replay s nimi počíta, rovnako
// ako produkčný LokiSource.FetchWindow (requirement).
type Counts struct {
	Lines          int
	AnomalyRecords int
	Findings       int
}

// add — započíta jeden naparsovaný event do počítadiel.
func (c *Counts) add(ev domain.OrbitEvent) {
	c.Lines++
	if ev.Status == statusAnomaliesFound {
		c.AnomalyRecords++
	}
	c.Findings += len(ev.Findings)
}

// LoadFile — načíta jeden súbor exportu (JSONL alebo jednotlivo-riadkový
// JSON objekt; formát reálnych fixtures testdata/real_*.json).
//
// I/O ide cez os.OpenRoot (Go 1.24+): path rozdelíme na priečinok a meno
// súboru, priečinok otvoríme ako koreň (os.Root) a súbor otvárame relátívne
// k nemu. Meno súboru tak nemôže siahnuť mimo priečinka — ani "..",
// ani absolútnu cestu, ani symlink vedúci von (Root.Open ohraničenie).
// Dôvod: gosec G304 / CWE-22 (file inclusion via variable) je blocking brána
// quality stage; explicitné ohraničenie je repo konvencia (G115 → explicitný
// guard, commit 97826f1), nie //nosec. Cesty sem píše výhradne testovací kód
// (testdata/ v repozitári, t.TempDir()), nikdy koncipient — ohraničenie je
// preto obrana zadarmo, bez funkčnej zmeny. OpenRoot naopak symlink v
// samotnom argumente priečinka nasleduje (t.TempDir je na macOS
// pod /var → /private), takže dočasné testové priečinky fungujú bez výnimky.
//
// Sémantika chyby (presne podľa ParseOrbitLine, parser.go:76-108):
// neplatný/truncated JSON NIE je chyba — parser vráti salvage event s
// Truncated=true a počítadlo Lines ho zapíše (počet, nie error). Prázdne
// riadky sa preskakujú (trailing newline je formátovanie súboru, nie L0
// dátový riadok). Chyby súboru/skenera sú prísne a prenosové — test má
// zomrieť na chýbajúcom vstupe, nie pariť prázdnu sadu.
func LoadFile(path string) ([]domain.OrbitEvent, Counts, error) {
	var counts Counts

	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, counts, fmt.Errorf(errFmtOpen, path, err)
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, counts, fmt.Errorf(errFmtOpen, path, err)
	}
	defer func() { _ = f.Close() }()

	events, err := scanFile(path, f, &counts)
	if err != nil {
		return nil, counts, err
	}
	return events, counts, nil
}

// LoadDir — načíta všetky súbory *.json a *.jsonl v priečinku (nerenzívne),
// zoradené podľa mena: zoznam ide cez fs.ReadDir nad root.FS() a rootFS.ReadDir
// vracia entries setridené podľa mena, čo dáva deterministické poradie eventov
// medzi behmi (pitfall note: poradie bez náhody). Eventy aj počítadlá sa
// spájajú v poradí súborov.
//
// Rovnaké ohraničenie ako LoadFile (gosec G304 / CWE-22): priečinok je koreň
// (os.OpenRoot), zoznam aj otváranie súborov idú relátívne k nemu, takže
// žiadna položka zoznamu nemôže siahnuť mimo priečinka.
//
// Prázdny priečinok / žiadne vyhovujúce súbory = nulové počítadlá bez chyby
// (drop-in seam: reálny 24-h export — 6 120 riadkov — pribudne do testdata/
// neskôr, dovoly kŕmi tento loader fixes z kroku 2).
func LoadDir(dir string) ([]domain.OrbitEvent, Counts, error) {
	var counts Counts

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, counts, fmt.Errorf("golden: read dir %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, counts, fmt.Errorf("golden: read dir %s: %w", dir, err)
	}

	var events []domain.OrbitEvent
	for _, e := range entries {
		if e.IsDir() || !matchesExt(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())

		f, err := root.Open(e.Name())
		if err != nil {
			return nil, counts, fmt.Errorf(errFmtOpen, path, err)
		}
		// Jeden koreň na celý priečinok: súbor otvárame relátívne k nemu,
		// nie cez LoadFile (ktorý by koreň otváral znova a znova).
		fileEvents, err := scanFile(path, f, &counts)
		_ = f.Close()
		if err != nil {
			return nil, counts, err
		}
		events = append(events, fileEvents...)
	}
	return events, counts, nil
}

// scanFile — jeden súbor → eventy + počítadlá; riadok po riadku, jeden
// ParseOrbitLine na riadok (žiaden vlastný JSON). lineNo posiela do chýb
// SKUTOČNÉ číslo riadku súboru (vrátane prázdnych), nie poradie eventov.
func scanFile(path string, r io.Reader, counts *Counts) ([]domain.OrbitEvent, error) {
	var events []domain.OrbitEvent

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)

	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		res, err := ingest.ParseOrbitLine(line)
		if err != nil {
			return nil, fmt.Errorf("golden: %s:%d: %w", path, lineNo, err)
		}
		counts.add(res.Event)
		// Salvage príznak sa MUSÍ preniesť na event (requirement) — rovnako ako
		// produkčná cesta windowLineEvent (parser.go:400): truncation rate
		// je metrika replaya, nie dôvod na drop.
		res.Event.Truncated = res.Truncated
		events = append(events, res.Event)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("golden: scan %s: %w", path, err)
	}
	return events, nil
}

// matchesExt — vyhovujúca prípona exportu (veľkosť písmen nerozhoduje).
func matchesExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".json", ".jsonl":
		return true
	}
	return false
}

// Generated/modified by AI Kilo Agent, used model gti-litellm/glm-5.3-flash
