// Materialová transformácia dôkazu (S-M1, review finding): produkčná
// geometria porovnávacej bázy presunutá z cmd/gnothective (evidenceStoreView.
// material) do core, aby ju mohol replay harness (internal/qualityreplay)
// volať bez importu cmd balíka.
//
// Chovanie je PRESNE produkčné (čistý presun, žiadna zmena):
//  1. textutil.EnvelopeText — dekódovanie single-key {"text":...} obálky
//     (requirement S-1: materiálová báza nikdy neobsahuje escapovaný JSON)
//  2. textutil.KeyLineView — head-N ∪ ±DefaultKeyLineWindow okolo anchor
//     matchov SourceIdentity(tool, query) (requirement), markerless
//  3. Truncated = !covered || textutil.TailKeepTruncated(raw)
//     requirement + #196 D4 tail-keep orezanie už v TOOLE).
//
// Layering: citation už importuje agentloop (Gate nad FinalReport), takže
// default strop sa NEAliasuje druhým literálom 50 — je to const alias na
// agentloop.DefaultLineTruncate (jediný zdroj pravdy, viz loop.go).
package citation

import (
	"encoding/json"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// DefaultLineTruncate — defaultný head-N strop porovnávacej bázy; const alias
// na agentloop.DefaultLineTruncate (nikdy druhý literál 50).
const DefaultLineTruncate = agentloop.DefaultLineTruncate

// DefaultKeyLineWindow — ±N riadkov okolo anchor matchu; const alias na
// textutil.DefaultKeyLineWindow (bounded okno, dizajn (5)/E7).
const DefaultKeyLineWindow = textutil.DefaultKeyLineWindow

// BuildMaterial — porovnávacia báza dôkazu z (raw, tool, query) v produkčnej
// geometrii: rovnaká postupnosť ako evidenceStoreView.material (EnvelopeText →
// KeyLineView nad anchorami SourceIdentity → Truncated). lineTrunc <= 0 znamená
// DefaultLineTruncate (rovnaký efektívny strop, aký používa agentloop pri
// nenastavenom Config.LineTruncate).
//
// SourceQuery ostáva čistá query dôkazu (F-311) — kompozíciu so zdrojovou
// identitou skladá až SourceIdentity pri výpočte anchorov; Material dostáva
// surové polia tak, ako ich nesie store.Evidence.
//
// review finding S3 (OOFS-216-2): StorageTruncated sa počíta TU z uloženého
// raw (StoredRawTruncated) — build čas je jediné miesto, ktoré vidí PÔVODNÉ
// uložené bajty skôr, než ich view skryje; jednoriadková DS-08 obálka je pre
// view pokrytá (Truncated=false), takže bez tohto príznaku by statement
// grounding nemal ako zistiť, že neprítomnosť tokenu je nedokázateľná.
func BuildMaterial(raw, tool, query string, lineTrunc int) Material {
	if lineTrunc <= 0 {
		lineTrunc = DefaultLineTruncate
	}
	text := textutil.EnvelopeText(raw)
	view, covered := textutil.KeyLineView(
		text,
		anchorextract.Values(SourceIdentity(tool, query)),
		lineTrunc,
		DefaultKeyLineWindow,
	)
	return Material{
		Raw:              []byte(view),
		SourceQuery:      query,
		SourceTool:       tool,
		Truncated:        !covered || textutil.TailKeepTruncated(text),
		StorageTruncated: StoredRawTruncated([]byte(raw)),
	}
}

// StoredRawTruncated — review finding: true, ak ULOŽENÉ raw_result je
// DS-08 head-obálka — pôvodný obsah sa do store nezmestil a je nezvratne preč.
// Dve tvary, oba emitované produkciou:
//   - ingest obálka agentloop.TruncateEvidence
//     ({"_truncated":true,"original_bytes":N,"payload_head":"…"}),
//   - report/excerpt obálka store.evidenceExcerptFromRaw
//     ({"_truncated_head":"…"}).
//
// Detekcia je ZÁMERNE konzervatívna (iba platný JSON objekt s týmito kľúčmi):
// plain text, single-key {"text":…} jsonb obálka (requirement) ani náhodný JSON
// s poľom "_truncated":false sa za orezaný nepovažujú. Jediné miesto
// markerov: implementátori portu (cmd evidenceStoreView,
// qualityreplay corpusEvidenceStore) to volajú namiesto vlastných literálov.
func StoredRawTruncated(raw []byte) bool {
	var env struct {
		Truncated     *bool   `json:"_truncated"`
		PayloadHead   *string `json:"payload_head"`
		TruncatedHead *string `json:"_truncated_head"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false // nie JSON objekt → žiadna DS-08 obálka
	}
	if env.TruncatedHead != nil {
		return true
	}
	return env.Truncated != nil && *env.Truncated && env.PayloadHead != nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
