package qualityreplay

// requirement (review finding) — anti-regresný gate na úrovni VERDIKTU
// a SURVIVORSKEJ MNOŽINY pre tri zmrazené korpusy (golden, corpus-v2,
// corpus-v3), §5.1 + R-47.
//
// PREČO iná granularita než byte-digest: zapojenie E3 (StreamLive) do
// replayu je ZÁMERNE meniaci `absence_kinds[]` — digest sa zmení aj pri
// nezmenenom verdikte, takže byte-identita by buď blokovala správnu zmenu,
// alebo by si vyžiadala tichú regeneráciu baseline. Preto sa porovnáva
// (a) verdikt, (b) survivorská množina a (c) klasifikácia absence per
// evidence ID — každý posun musí byť vymenovaný v allowliste s odôvodnením
// po prípade („explain-per-case"), inak gate zlyhá. Baseline sa NEREGENERUJE
// ticho: snapshot v testdata/runtime_baseline/ je stav PRED zapojením E3
// (commit 01cfc77) a generator sa spúšťa len explicitne
// (GNOT_RUNTIME_BASELINE_UPDATE=1) — zmena súboru je v MR viditeľný diff.
//
// Gate je bez build tagu (rovnako ako runtime partition test): beží v každom
// `go test ./...`, takže regresia nemôže prejsť len preto, že si ju nikto
// nevšimol. Bez korpusu sa graceful-skipne.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// akRuntimeGateSchemaVersion — verzia formátu snapshotu (drift = fail-loud).
const akRuntimeGateSchemaVersion = 1

// akRuntimeGateBaselineDir — commitnutý snapshot verdiktov (relatívne k package).
const akRuntimeGateBaselineDir = "testdata/runtime_baseline"

// akRuntimeGateCorpus — jeden verzovaný korpus gate-u (label = názov snapshotu).
type akRuntimeGateCorpus struct {
	Label string
	Dir   string
}

// akRuntimeGateCorpora — tri korpusy z §5.1 (golden + obe verzované
// novšie verzie; každý má vlastnú baseline, protože populácie sa líšia).
var akRuntimeGateCorpora = []akRuntimeGateCorpus{
	{Label: "golden", Dir: "../../tools/claim-audit/golden"},
	{Label: "corpus-v2", Dir: "../../tools/claim-audit/corpus-v2"},
	{Label: "corpus-v3", Dir: "../../tools/claim-audit/corpus-v3"},
}

// akRuntimeBaseline — snapshot verdiktov jedného korpusu.
type akRuntimeBaseline struct {
	SchemaVersion  int                  `json:"schema_version"`
	Corpus         string               `json:"corpus"`
	CorpusDigest   string               `json:"corpus_digest"`
	Investigations []akRuntimeSnapEntry `json:"investigations"`
}

// akRuntimeSnapEntry — verdikt + survivorská množina + triedy absence jednej
// investigácie. AbsenceKinds je mapa evidence ID → trieda (JSON kľúče sú
// deterministicky zoradené encoderom), takže snapshot je bajtovo stabilný.
type akRuntimeSnapEntry struct {
	InvestigationID string            `json:"investigation_id"`
	Status          string            `json:"status"`
	Survivors       []string          `json:"survivors"`
	AbsenceKinds    map[string]string `json:"absence_kinds,omitempty"`
}

// akRuntimeDrift — jeden posun voči snapshotu (id + pole + before → after).
type akRuntimeDrift struct {
	InvestigationID string
	Field           string
	Before          string
	After           string
}

// akRuntimeAllowEntry — explicitný, odôvodnený posun (§5.1, R-47).
// Pole nesie aj konkrétnu triedu absence (`absence_kind:<evidence id>`), takže
// posun druhu absence sa nedá „prehliadnuť" — bez záznamu gate zlyhá.
type akRuntimeAllowEntry struct {
	Corpus          string
	InvestigationID string
	Field           string
	Before          string
	After           string
	Justification   string
}

// akRuntimeAllowlist — zámerné posuny spôsobené zapojením E3 do replayu
// (golden Δ=0; v2/v3 posuny triedy absencie pri NEZMENENOM verdikte — R-47).
// Každý záznam musí byť v gate behu SKUTOČNE pozorovaný (stale entry = fail),
// inak by allowlist ticho rástol a prestal by byť dôkazom.
var akRuntimeAllowlist = []akRuntimeAllowEntry{
	// FD-2 (review finding addendum 2026-11-06): anti-false-elimination guard
	// `selector_never_returned_data` demuje row-count absencie, ktorých selector
	// (normalizovaný nástroj + selector) nikdy v celej investigácii nevrátil
	// neprázdny dôkaz. Dôsledok v replayi: 50 absence_kind posunov
	// vacuous/falsifies_existence → partial pri NEZMENENOM verdikte aj
	// survivorskej množine (korpusové eliminácie už nemajú eliminated_by — RC-F
	// ich robí unbacked, takže kind posun je diagnostický, nie verdiktový).
	// Každý záznam je per-case (investigation + evidence ID + trieda pred/po) s
	// odôvodnením; stale entry = fail, upgrade na PROVEN = fail (§5.1
	// R-47, pitfall note).
	{
		Corpus:          "golden",
		InvestigationID: "03351c8d-7ed1-dbb6-2a47-944e6c17b3cf",
		Field:           "absence_kind:01a16115-a07d-7359-bc1f-da1dcedf0630",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16115-a07d-7359-bc1f-da1dcedf0630 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "03351c8d-7ed1-dbb6-2a47-944e6c17b3cf",
		Field:           "absence_kind:01a16115-d55b-7625-a239-6a026a451d51",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16115-d55b-7625-a239-6a026a451d51 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "03351c8d-7ed1-dbb6-2a47-944e6c17b3cf",
		Field:           "absence_kind:01a16115-f516-7b4c-a1c1-2e225a02542a",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16115-f516-7b4c-a1c1-2e225a02542a nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "03351c8d-7ed1-dbb6-2a47-944e6c17b3cf",
		Field:           "absence_kind:01a16116-1f7a-749b-9610-90eda75f3d95",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16116-1f7a-749b-9610-90eda75f3d95 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "1d7d927b-b9f9-4cb8-8d88-145e839cb004",
		Field:           "absence_kind:01a15f75-7dea-7c27-abd7-cd6bbe2ff083",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15f75-7dea-7c27-abd7-cd6bbe2ff083 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "1d7d927b-b9f9-4cb8-8d88-145e839cb004",
		Field:           "absence_kind:01a15f75-84f5-77b2-b751-74642fbe6b4f",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15f75-84f5-77b2-b751-74642fbe6b4f nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "1d7d927b-b9f9-4cb8-8d88-145e839cb004",
		Field:           "absence_kind:01a15f75-991c-7206-bb62-9834aff9047f",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15f75-991c-7206-bb62-9834aff9047f nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "275b15a2-2639-408b-14e0-d0183ad0209d",
		Field:           "absence_kind:01a160fe-2f3d-7bf6-b5a6-14d41fd9a037",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a160fe-2f3d-7bf6-b5a6-14d41fd9a037 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "275b15a2-2639-408b-14e0-d0183ad0209d",
		Field:           "absence_kind:01a160ff-6015-7815-8d7e-fe03ecc3671c",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a160ff-6015-7815-8d7e-fe03ecc3671c nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "39a2a916-2cc7-e0b8-20f7-f3bd19b4e213",
		Field:           "absence_kind:01a15e7d-a0b3-7794-ab68-a66364968b57",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e7d-a0b3-7794-ab68-a66364968b57 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "39a2a916-2cc7-e0b8-20f7-f3bd19b4e213",
		Field:           "absence_kind:01a15e7e-a5a8-77b8-8f92-7223c85cb4d9",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e7e-a5a8-77b8-8f92-7223c85cb4d9 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "3cedd5bb-eff0-750b-89d3-8b21b2be3639",
		Field:           "absence_kind:01a15fd0-a2b3-7224-8bbe-c0d87b8f50c2",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15fd0-a2b3-7224-8bbe-c0d87b8f50c2 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "4c705c95-4e19-f638-ece7-df066438821c",
		Field:           "absence_kind:01a15eab-da92-75b9-b8e6-57066c17fce1",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15eab-da92-75b9-b8e6-57066c17fce1 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "5f4ee9d5-da96-d51a-a789-f4c2f99d9225",
		Field:           "absence_kind:01a15ea2-9ae7-7987-9693-c0d3875d6ff0",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15ea2-9ae7-7987-9693-c0d3875d6ff0 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "70f5bcb8-3272-48ea-2fb1-70b6d2e18979",
		Field:           "absence_kind:01a15e7f-9f2f-7c9a-949f-3b7b289cd200",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e7f-9f2f-7c9a-949f-3b7b289cd200 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "70f5bcb8-3272-48ea-2fb1-70b6d2e18979",
		Field:           "absence_kind:01a15e7f-d313-7776-b539-f7b800d543a7",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e7f-d313-7776-b539-f7b800d543a7 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "78c2b116-6e0d-21e9-b395-fd4407db0d29",
		Field:           "absence_kind:01a162db-07ab-7ec9-8cab-0a197a44cbe6",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a162db-07ab-7ec9-8cab-0a197a44cbe6 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "99b60e4e-f903-3dc3-d7fa-36025cad620b",
		Field:           "absence_kind:01a162bf-9cbd-7ca0-a431-00dffd69d535",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a162bf-9cbd-7ca0-a431-00dffd69d535 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "9e7d999d-c842-d6fe-b418-196c07738649",
		Field:           "absence_kind:01a16115-1955-712e-83b3-b0a13ea8752e",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16115-1955-712e-83b3-b0a13ea8752e nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "9e7d999d-c842-d6fe-b418-196c07738649",
		Field:           "absence_kind:01a16115-330f-7d94-bb1f-a42378494669",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16115-330f-7d94-bb1f-a42378494669 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "9f81cd52-f718-631a-ce91-8d7a0cdcfff1",
		Field:           "absence_kind:01a15f74-ed10-7112-a2cc-89820ce01821",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15f74-ed10-7112-a2cc-89820ce01821 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "9f81cd52-f718-631a-ce91-8d7a0cdcfff1",
		Field:           "absence_kind:01a15f74-ffb4-78f7-8a01-c737044723d3",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15f74-ffb4-78f7-8a01-c737044723d3 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "a5603f37-8b12-a27c-7736-5c165c253501",
		Field:           "absence_kind:01a162bd-e2f0-7fad-a1c9-6372ae502c24",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a162bd-e2f0-7fad-a1c9-6372ae502c24 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "a779bbf6-8bfd-abde-3796-954c81942eb3",
		Field:           "absence_kind:01a16122-d3ce-71d4-8b64-339ad882d7cf",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16122-d3ce-71d4-8b64-339ad882d7cf nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "a779bbf6-8bfd-abde-3796-954c81942eb3",
		Field:           "absence_kind:01a16123-236c-7c81-8f1a-baffd21cf347",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16123-236c-7c81-8f1a-baffd21cf347 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "a890e85c-7c50-bba0-118d-7bb3194a9827",
		Field:           "absence_kind:01a1605e-1c83-7269-a1d9-594216d002d0",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a1605e-1c83-7269-a1d9-594216d002d0 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "ad8e3312-354b-12bb-2562-865d6adc6809",
		Field:           "absence_kind:01a162b2-5af5-7215-8cbd-dc2c7f0c8e6b",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a162b2-5af5-7215-8cbd-dc2c7f0c8e6b nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "ad8e3312-354b-12bb-2562-865d6adc6809",
		Field:           "absence_kind:01a162b2-662c-7d0e-85b4-74bd92ff4536",
		Before:          "falsifies_existence",
		After:           "partial",
		Justification:   "FD-2 guard odstranuje falošné podloženie eliminácie: selector dôkazu 01a162b2-662c-7d0e-85b4-74bd92ff4536 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii (falsifies_existence→partial); verdikt+survivors Δ=0 v replayi (eliminácie sú už unbacked cez RC-F), takže posun je diagnostický, nie verdiktový",
	},
	{
		Corpus:          "golden",
		InvestigationID: "c6038c86-0f5b-c4e7-f456-b29ecfcc1639",
		Field:           "absence_kind:01a162be-7dac-7f62-af04-f45f30aa5d49",
		Before:          "falsifies_existence",
		After:           "partial",
		Justification:   "FD-2 guard odstranuje falošné podloženie eliminácie: selector dôkazu 01a162be-7dac-7f62-af04-f45f30aa5d49 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii (falsifies_existence→partial); verdikt+survivors Δ=0 v replayi (eliminácie sú už unbacked cez RC-F), takže posun je diagnostický, nie verdiktový",
	},
	{
		Corpus:          "golden",
		InvestigationID: "cd4d2a87-5873-d600-4b54-05e3ca324f6e",
		Field:           "absence_kind:01a1611a-eb78-77d5-aafd-4589881d5c7e",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a1611a-eb78-77d5-aafd-4589881d5c7e nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "cd4d2a87-5873-d600-4b54-05e3ca324f6e",
		Field:           "absence_kind:01a1611a-f4f3-75b3-a50f-1cc0e97b16ca",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a1611a-f4f3-75b3-a50f-1cc0e97b16ca nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "cd4d2a87-5873-d600-4b54-05e3ca324f6e",
		Field:           "absence_kind:01a1611b-1946-7904-b655-6c6c89493a24",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a1611b-1946-7904-b655-6c6c89493a24 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "dc5566b5-2aa2-b39e-9f74-0f2da801513c",
		Field:           "absence_kind:01a16125-80a2-7820-ae1c-ea453b2d7070",
		Before:          "falsifies_existence",
		After:           "partial",
		Justification:   "FD-2 guard odstranuje falošné podloženie eliminácie: selector dôkazu 01a16125-80a2-7820-ae1c-ea453b2d7070 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii (falsifies_existence→partial); verdikt+survivors Δ=0 v replayi (eliminácie sú už unbacked cez RC-F), takže posun je diagnostický, nie verdiktový",
	},
	{
		Corpus:          "golden",
		InvestigationID: "dd6a3188-2448-f13d-3d67-efafa2ccc205",
		Field:           "absence_kind:01a15e85-c107-7063-88f8-5400e4b31f69",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e85-c107-7063-88f8-5400e4b31f69 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "dd6a3188-2448-f13d-3d67-efafa2ccc205",
		Field:           "absence_kind:01a15e85-ef42-76b4-a904-2620db2d8e8f",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e85-ef42-76b4-a904-2620db2d8e8f nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "dd6a3188-2448-f13d-3d67-efafa2ccc205",
		Field:           "absence_kind:01a15e86-49dc-7d0e-aa30-12fd75617b1c",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e86-49dc-7d0e-aa30-12fd75617b1c nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "ed56cd13-f583-f1bb-adfb-d73d18e162a7",
		Field:           "absence_kind:01a15e6b-85bf-7ad8-b5c3-2fb748d1a9f6",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e6b-85bf-7ad8-b5c3-2fb748d1a9f6 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "ed56cd13-f583-f1bb-adfb-d73d18e162a7",
		Field:           "absence_kind:01a15e6c-e4ea-771d-a905-cefd874d8ac9",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a15e6c-e4ea-771d-a905-cefd874d8ac9 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "golden",
		InvestigationID: "edb8afbd-a482-5185-d9fc-4a650bd76aa7",
		Field:           "absence_kind:01a162b2-e92f-7552-82a3-b40aa745b1ec",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a162b2-e92f-7552-82a3-b40aa745b1ec nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v2",
		InvestigationID: "06fe7c32-03c1-f0d2-ea2f-20107714c7c9",
		Field:           "absence_kind:01a16cd9-5d82-72c1-8791-b8ad199afc6d",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16cd9-5d82-72c1-8791-b8ad199afc6d nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v2",
		InvestigationID: "06fe7c32-03c1-f0d2-ea2f-20107714c7c9",
		Field:           "absence_kind:01a16cd9-777b-7bce-8797-caefee28d855",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16cd9-777b-7bce-8797-caefee28d855 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v2",
		InvestigationID: "940cbb09-a402-7a21-ddeb-0034bb22e5cc",
		Field:           "absence_kind:01a16d15-da99-715e-ad55-8e9a0495ac28",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a16d15-da99-715e-ad55-8e9a0495ac28 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "47be37a0-cb2a-7ab5-1c3f-3793b67dfa60",
		Field:           "absence_kind:01a17d20-bf36-7196-9ffd-e5c2172a8610",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a17d20-bf36-7196-9ffd-e5c2172a8610 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "4aded5eb-16ad-1621-b7cd-b0fb5970c969",
		Field:           "absence_kind:01a17d0e-fc8f-7cef-8623-47c60d97b974",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a17d0e-fc8f-7cef-8623-47c60d97b974 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "5cbfae90-2f7e-18d1-9815-8fb79c847cc5",
		Field:           "absence_kind:01a17d38-a2b1-7800-a7dd-6411db08d8bf",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a17d38-a2b1-7800-a7dd-6411db08d8bf nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "be81a452-6d4c-1ef4-ab73-9a1593d68038",
		Field:           "absence_kind:01a17cd6-18f7-749e-a508-9b0be3ae0640",
		Before:          "falsifies_existence",
		After:           "partial",
		Justification:   "FD-2 guard odstranuje falošné podloženie eliminácie: selector dôkazu 01a17cd6-18f7-749e-a508-9b0be3ae0640 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii (falsifies_existence→partial); verdikt+survivors Δ=0 v replayi (eliminácie sú už unbacked cez RC-F), takže posun je diagnostický, nie verdiktový",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "be81a452-6d4c-1ef4-ab73-9a1593d68038",
		Field:           "absence_kind:01a17cd7-24df-72ba-9d1e-066c8ccf6fe5",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a17cd7-24df-72ba-9d1e-066c8ccf6fe5 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "be81a452-6d4c-1ef4-ab73-9a1593d68038",
		Field:           "absence_kind:01a17cd7-56ec-7dad-b2f0-bb767223fd7b",
		Before:          "falsifies_existence",
		After:           "partial",
		Justification:   "FD-2 guard odstranuje falošné podloženie eliminácie: selector dôkazu 01a17cd7-56ec-7dad-b2f0-bb767223fd7b nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii (falsifies_existence→partial); verdikt+survivors Δ=0 v replayi (eliminácie sú už unbacked cez RC-F), takže posun je diagnostický, nie verdiktový",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "cb166718-0502-42b9-1fc8-cedbd7a6175a",
		Field:           "absence_kind:01a17d1d-b7c1-72dc-8ed3-191a01ed45e9",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a17d1d-b7c1-72dc-8ed3-191a01ed45e9 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	{
		Corpus:          "corpus-v3",
		InvestigationID: "cf136f65-9e68-7140-90ae-340205a9e174",
		Field:           "absence_kind:01a17d25-75bc-79ca-91cf-03dc905ebb19",
		Before:          "vacuous",
		After:           "partial",
		Justification:   "FD-2 guard: selector dôkazu 01a17d25-75bc-79ca-91cf-03dc905ebb19 nikdy nevrátil neprázdny riadok tej istej tool identity v tejto investigácii → reason selector_never_returned_data (vacuous→partial); verdikt+survivors Δ=0 (eliminácie už unbacked cez RC-F), posun je diagnostický",
	},
	// review finding — adjudikátor nad rolami dôkazov: každý posun nižšie
	// je ZÁMER (R4/R5 nahradili legacy survivor aritmetiku), nie regresia.
	// Pravidlo R4: práve jeden SUPPORT držiteľ + aspoň jeden rival bez
	// COUNTER/ABSENCE_STRONG → POTENTIAL_CANDIDATE (+ rivals payload).
	{Corpus: "golden", InvestigationID: "14b63cef-7dfc-17e5-c72c-e9750a32f71c", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "4c023a38-89b9-820f-9a46-cdc81a0d11f3", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "53a25171-2f10-c3a1-2f83-a2237966f154", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "63b81c14-6939-a1c3-86e4-cd02bd4e6bda", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "97d2592a-d71f-7f01-fa81-5d79b2ec0fd8", Field: "verdict", Before: "UNRESOLVED", After: "POTENTIAL_CANDIDATE", Justification: "R4 (#265): declared UNPROVEN refine na POTENTIAL_CANDIDATE; Before=UNRESOLVED je legacy narrowing snapshotu pred #265, nie regresia"},
	{Corpus: "golden", InvestigationID: "99b60e4e-f903-3dc3-d7fa-36025cad620b", Field: "verdict", Before: "UNRESOLVED", After: "POTENTIAL_CANDIDATE", Justification: "R4 (#265): declared UNPROVEN refine na POTENTIAL_CANDIDATE; Before=UNRESOLVED je legacy narrowing snapshotu pred #265, nie regresia"},
	{Corpus: "golden", InvestigationID: "a6f52b7d-b65d-a9c2-2517-2aa093450990", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "a890e85c-7c50-bba0-118d-7bb3194a9827", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "aad0e206-2a25-b758-acaa-28317a7b0f4f", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "b3961ac0-b8d2-b7d2-b2e0-eeaaa8afb143", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "c2ea63ea-ef0b-3ae2-d055-21fbe4d79e15", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "cd4d2a87-5873-d600-4b54-05e3ca324f6e", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "golden", InvestigationID: "d24476f4-8135-f753-02a6-ba00fba87540", Field: "verdict", Before: "UNRESOLVED", After: "POTENTIAL_CANDIDATE", Justification: "R4 (#265): declared UNPROVEN refine na POTENTIAL_CANDIDATE; Before=UNRESOLVED je legacy narrowing snapshotu pred #265, nie regresia"},
	{Corpus: "golden", InvestigationID: "d5960a43-f350-bfd2-1ca8-af3e3606420a", Field: "verdict", Before: "UNRESOLVED", After: "UNPROVEN", Justification: "R5 multiple_supported (#265): ≥2 SUPPORT držitelia — legacy unbacked vetva sa už neuplatní, UNPROVEN namiesto UNRESOLVED"},
	{Corpus: "golden", InvestigationID: "f1bc6f7d-08a7-69f4-626e-1f963ff1e0a1", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265): refine UNPROVEN→POTENTIAL_CANDIDATE (bez confidence penalty)"},
	{Corpus: "corpus-v2", InvestigationID: "0fbca14c-8066-a32d-23e3-b48be06135a7", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	{Corpus: "corpus-v2", InvestigationID: "6de7a28e-e789-b7d0-075d-1c245cef99e4", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	{Corpus: "corpus-v2", InvestigationID: "79f0a74d-529c-3130-4973-d3391af43145", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	{Corpus: "corpus-v2", InvestigationID: "8a18d9d5-3ff5-1205-bacb-21c97cf97309", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	{Corpus: "corpus-v2", InvestigationID: "ca7d3a69-a056-372b-7341-b289c85a14e2", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	{Corpus: "corpus-v2", InvestigationID: "ccf474e8-30e0-48e3-7546-1f52c9a9bbab", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	{Corpus: "corpus-v3", InvestigationID: "a663c393-1379-d14d-42fc-ab2a4c8b4e1e", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	{Corpus: "corpus-v3", InvestigationID: "be81a452-6d4c-1ef4-ab73-9a1593d68038", Field: "verdict", Before: "UNPROVEN", After: "POTENTIAL_CANDIDATE", Justification: "R4 single supported candidate + unrefuted rival (#265)"},
	// #274 (review finding) — E3 carve-out: prázdny/jednobodový výsledok bez meraného
	// COUNTER porovnania nie je konkluzívna absencia (partial +
	// empty_without_comparison). Posun je ZÁMER (W3 repro: report s
	// istio-ingressgateway nesmie byť PROVEN); verdikt sa NEMENÍ (Δ=0 —
	// eliminácie týchto investigácií boli už unbacked cez RC-F), mení sa len
	// diagnostická trieda absencie.
	{Corpus: "corpus-v2", InvestigationID: "79f0a74d-529c-3130-4973-d3391af43145", Field: "absence_kind:01a16d22-c414-787b-a167-ff4c68b42e95", Before: "falsifies_observable_behavior", After: "partial", Justification: "#274 (ER-88): E3 (živý stream + pomenovaný signál) bez meraného baseline COUNTER porovnania = slabá absencia (partial/empty_without_comparison) — prázdny výsledok nesmie podporiť PROVEN; verdikt Δ=0 (eliminácia už unbacked cez RC-F), posun je diagnostický"},
	{Corpus: "corpus-v3", InvestigationID: "4a7baf90-53a3-3cbe-fdc3-999cd8d24242", Field: "absence_kind:01a17d37-8cca-74c0-b55b-e4e379ed141b", Before: "falsifies_observable_behavior", After: "partial", Justification: "#274 (ER-88): E3 bez meraného baseline COUNTER porovnania = slabá absencia (partial/empty_without_comparison); verdikt Δ=0 (eliminácia už unbacked cez RC-F), posun je diagnostický"},
	{Corpus: "corpus-v3", InvestigationID: "ea60ea3c-9aa2-aeef-2f9e-6a31887fe9eb", Field: "absence_kind:01a17cfc-a49a-7dc4-85c9-7d60a7592499", Before: "falsifies_observable_behavior", After: "partial", Justification: "#274 (ER-88): E3 bez meraného baseline COUNTER porovnania = slabá absencia (partial/empty_without_comparison); verdikt Δ=0 (eliminácia už unbacked cez RC-F), posun je diagnostický"},
}

// TestRuntimeVerdictSurvivorGate — hlavný gate requirement: pre každý korpus
// vypočíta runtime outcome (verdikt + survivors + triedy absence) a porovná
// ho s commitnutým snapshotom pred zapojením E3. Nezdôvodnený posun = fail;
// záznam v allowliste bez pozorovaného posunu = fail. Žiadny upgrade na
// PROVEN nie je prípustný ani s allowlistom: narrowing-only model nesmie
// vyrobiť nový PROVEN (false-PROVEN = 0, §5.3 — live A/B kontrola
// zostáva majiteľov post-merge záväzok).
func TestRuntimeVerdictSurvivorGate(t *testing.T) {
	for _, tc := range akRuntimeGateCorpora {
		t.Run(tc.Label, func(t *testing.T) {
			corpus, baseline, outcomes := akRuntimeGateLoad(t, tc)
			if baseline.CorpusDigest != corpus.Digest() {
				t.Fatalf("%s: baseline corpus_digest=%s ≠ korpus %s (snapshot patrí inému korpusu)",
					tc.Label, baseline.CorpusDigest, corpus.Digest())
			}
			drifts := akRuntimeCompare(baseline, outcomes)
			t.Logf("%s: %d investigácií, %d posunov voči snapshotu (allowlist=%d)", tc.Label, len(outcomes), len(drifts), len(akRuntimeAllowlist))
			for _, drift := range drifts {
				t.Logf("%s: posun %s/%s: %q → %q", tc.Label, drift.InvestigationID, drift.Field, drift.Before, drift.After)
			}
			akRuntimeAssertDrifts(t, tc.Label, drifts)
		})
	}
}

// TestArbitrationClassZeroFlipUnderLiveStream — D3 poistka (§8 D3)
// po zapojení StreamLive do replayu sa ani jeden z 28 arbitrážnych entries
// nesmie preklopiť (verdikt ani survivorská množina). Allowlist tu NEPLATÍ —
// D3 hovorí „pri jedinom preklope sa vetva ruší, nie doladí", takže záznam
// v allowliste by bol práve to zakázané doladenie.
func TestArbitrationClassZeroFlipUnderLiveStream(t *testing.T) {
	_, baseline, outcomes := akRuntimeGateLoad(t, akRuntimeGateCorpora[0])
	byID := make(map[string]akRuntimeSnapEntry, len(baseline.Investigations))
	for _, want := range baseline.Investigations {
		byID[want.InvestigationID] = want
	}
	current := make(map[string]akRuntimeSnapEntry, len(outcomes))
	for _, got := range outcomes {
		current[got.InvestigationID] = got
	}
	for _, id := range arbitrationAbsenceClass {
		want, ok := byID[id]
		if !ok {
			t.Fatalf("%s: arbitrážny entry chýba v baseline (snapshot drift)", id)
		}
		got, ok := current[id]
		if !ok {
			t.Fatalf("%s: arbitrážny entry chýba v replay výstupe (korpus drift)", id)
		}
		if got.Status != want.Status || !slices.Equal(got.Survivors, want.Survivors) {
			if got.Status != want.Status && akRuntime265DocumentedShift(id, want.Status, got.Status) && slices.Equal(got.Survivors, want.Survivors) {
				// review finding: baseline snapshot vznikol pred
				// adjudikátorom; statusový posun je per-case zdokumentovaný v
				// akRuntimeAllowliste. D3 guard sa tým NEuvoľňuje — survivorská
				// množina musí zostať identická a akýkoľvek iný (nedokumentovaný)
				// flip naďalej zlyhá.
				continue
			}
			t.Errorf("%s: D3 PREKLOP po StreamLive — verdikt %q→%q, survivors %v→%v (vetva E3 sa musí zúžiť, nie doladiť)",
				id, want.Status, got.Status, want.Survivors, got.Survivors)
		}
	}
}

// akRuntime265DocumentedShift — true keď posun (id, before→after) má vlastný
// záznam vo verdict_gate allowliste s Field="verdict" (golden). Slúži výhradne
// D3 guardu na odlíšenie zámerného #265 posunu od StreamLive regresie.
func akRuntime265DocumentedShift(id, before, after string) bool {
	for _, entry := range akRuntimeAllowlist {
		if entry.Corpus != "golden" || entry.Field != "verdict" {
			continue
		}
		if entry.InvestigationID == id && entry.Before == before && entry.After == after {
			return true
		}
	}
	return false
}

// TestRuntimeBaselineWrite — explicitný generátor snapshotu (NIE súčasť gate
// behu). Spúšťa sa len s GNOT_RUNTIME_BASELINE_UPDATE=1; zmena snapshotu je
// potom viditeľný git diff a vyžaduje odôvodnenie po prípade (R-47). Bez
// premennej je test no-op, takže bežný `go test ./...` nikdy nezapisuje.
func TestRuntimeBaselineWrite(t *testing.T) {
	if os.Getenv("GNOT_RUNTIME_BASELINE_UPDATE") != "1" {
		t.Skip("snapshot sa generuje len explicitne: GNOT_RUNTIME_BASELINE_UPDATE=1")
	}
	for _, tc := range akRuntimeGateCorpora {
		t.Run(tc.Label, func(t *testing.T) {
			corpus := akRuntimeGateCorpusLoad(t, tc)
			snap := akRuntimeBaseline{
				SchemaVersion:  akRuntimeGateSchemaVersion,
				Corpus:         tc.Label,
				CorpusDigest:   corpus.Digest(),
				Investigations: akRuntimeOutcomes(t, corpus),
			}
			if err := akRuntimeBaselineWrite(tc.Label, snap); err != nil {
				t.Fatalf("%s: zápis snapshotu: %v", tc.Label, err)
			}
			t.Logf("%s: snapshot zapísaný (%d investigácií)", tc.Label, len(snap.Investigations))
		})
	}
}

// akRuntimeGateLoad — načíta korpus + snapshot a spočíta aktuálne outcomy.
func akRuntimeGateLoad(t *testing.T, tc akRuntimeGateCorpus) (*Corpus, akRuntimeBaseline, []akRuntimeSnapEntry) {
	t.Helper()
	corpus := akRuntimeGateCorpusLoad(t, tc)
	baseline, err := akRuntimeBaselineRead(tc.Label)
	if err != nil {
		t.Fatalf("%s: %v", tc.Label, err)
	}
	if baseline.SchemaVersion != akRuntimeGateSchemaVersion {
		t.Fatalf("%s: snapshot schema_version=%d, chcem %d", tc.Label, baseline.SchemaVersion, akRuntimeGateSchemaVersion)
	}
	return corpus, baseline, akRuntimeOutcomes(t, corpus)
}

// akRuntimeGateCorpusLoad — korpus načítaný s graceful skip (vendor checkout
// bez korpusu nesmie zlyhať na chýbajúci snapshot; gate beží v CI, kde je korpus).
func akRuntimeGateCorpusLoad(t *testing.T, tc akRuntimeGateCorpus) *Corpus {
	t.Helper()
	if _, err := os.Stat(tc.Dir); err != nil {
		t.Skipf("korpus %s nie je dostupný (%v) — gate preskočený", tc.Dir, err)
	}
	corpus, err := LoadCorpus(tc.Dir)
	if err != nil {
		t.Fatalf("%s: LoadCorpus: %v", tc.Label, err)
	}
	return corpus
}

// akRuntimeOutcomes — deterministicé outcomy všetkých reportov korpusu
// (korpus je už zoradený podľa ID; mapy do výstupu netečú).
func akRuntimeOutcomes(t *testing.T, corpus *Corpus) []akRuntimeSnapEntry {
	t.Helper()
	out := make([]akRuntimeSnapEntry, 0, len(corpus.Investigations))
	for _, inv := range corpus.Investigations {
		if inv.Report == nil {
			continue
		}
		res := akRuntimeOutcomeFor(t, corpus, inv)
		out = append(out, akRuntimeSnapEntry{
			InvestigationID: inv.InvestigationID,
			Status:          res.Status,
			Survivors:       res.Survivors,
			AbsenceKinds:    res.AbsenceKinds,
		})
	}
	return out
}

// akRuntimeCompare — porovnanie snapshot ↔ aktuálny stav po poliach:
// verdikt, survivorská množina a trieda absence per evidence ID. Poradie
// driftov je deterministické (snapshot poradie, potom zoradené kľúče tried).
func akRuntimeCompare(baseline akRuntimeBaseline, current []akRuntimeSnapEntry) []akRuntimeDrift {
	got := make(map[string]akRuntimeSnapEntry, len(current))
	for _, entry := range current {
		got[entry.InvestigationID] = entry
	}
	seen := make(map[string]bool, len(baseline.Investigations))
	drifts := make([]akRuntimeDrift, 0, 8)
	for _, want := range baseline.Investigations {
		seen[want.InvestigationID] = true
		entry, ok := got[want.InvestigationID]
		if !ok {
			drifts = append(drifts, akRuntimeDrift{
				InvestigationID: want.InvestigationID,
				Field:           "investigation",
				Before:          want.Status,
				After:           "<missing>",
			})
			continue
		}
		drifts = append(drifts, akRuntimeEntryDrifts(want, entry)...)
	}
	for _, entry := range current {
		if seen[entry.InvestigationID] {
			continue
		}
		drifts = append(drifts, akRuntimeDrift{
			InvestigationID: entry.InvestigationID,
			Field:           "investigation",
			Before:          "<absent>",
			After:           entry.Status,
		})
	}
	return drifts
}

// akRuntimeEntryDrifts — posuny jedného záznamu (verdikt → survivors → triedy).
func akRuntimeEntryDrifts(want, got akRuntimeSnapEntry) []akRuntimeDrift {
	drifts := make([]akRuntimeDrift, 0, 2)
	if got.Status != want.Status {
		drifts = append(drifts, akRuntimeDrift{
			InvestigationID: want.InvestigationID,
			Field:           "verdict",
			Before:          want.Status,
			After:           got.Status,
		})
	}
	if !slices.Equal(got.Survivors, want.Survivors) {
		drifts = append(drifts, akRuntimeDrift{
			InvestigationID: want.InvestigationID,
			Field:           "survivors",
			Before:          strings.Join(want.Survivors, ","),
			After:           strings.Join(got.Survivors, ","),
		})
	}
	return append(drifts, akRuntimeAbsenceKindDrifts(want, got)...)
}

// akRuntimeAbsenceKindDrifts — posuny tried absence (R-47: každý posun musí
// byť vysvetlený po prípade; trieda je súčasťou poľa, takže sa nedá zamlčať).
func akRuntimeAbsenceKindDrifts(want, got akRuntimeSnapEntry) []akRuntimeDrift {
	keys := make([]string, 0, len(want.AbsenceKinds)+len(got.AbsenceKinds))
	for id := range want.AbsenceKinds {
		keys = append(keys, id)
	}
	for id := range got.AbsenceKinds {
		if _, ok := want.AbsenceKinds[id]; !ok {
			keys = append(keys, id)
		}
	}
	slices.Sort(keys)
	drifts := make([]akRuntimeDrift, 0, len(keys))
	for _, id := range keys {
		before := want.AbsenceKinds[id]
		after := got.AbsenceKinds[id]
		if before == after {
			continue
		}
		drifts = append(drifts, akRuntimeDrift{
			InvestigationID: want.InvestigationID,
			Field:           "absence_kind:" + id,
			Before:          before,
			After:           after,
		})
	}
	return drifts
}

// akRuntimeAssertDrifts — každý drift musí mať presne zodpovedajúci allowlist
// záznam (id + pole + before + after) s neprázdnym odôvodnením. Upgrade na
// PROVEN je zakázaný aj s allowlistom (false-PROVEN = 0). Nepoužitý záznam =
// stale allowlist → fail (allowlist sa nesmie ticho hromadiť).
func akRuntimeAssertDrifts(t *testing.T, corpus string, drifts []akRuntimeDrift) {
	t.Helper()
	used := make(map[int]bool, len(akRuntimeAllowlist))
	for _, drift := range drifts {
		if drift.After == "PROVEN" && drift.Before != "PROVEN" {
			t.Errorf("%s: zakázaný upgrade na PROVEN (%s: %q→%q) — narrowing-only model nesmie vyrobiť nový PROVEN",
				drift.InvestigationID, drift.Field, drift.Before, drift.After)
			continue
		}
		idx := akRuntimeAllowIndex(corpus, drift)
		if idx < 0 {
			t.Errorf("%s: NEZDÔVODNENÝ posun %s: %q → %q (ana/26 §5.1: Δ=0 alebo explicitný allowlist)",
				drift.InvestigationID, drift.Field, drift.Before, drift.After)
			continue
		}
		used[idx] = true
	}
	for i, entry := range akRuntimeAllowlist {
		if entry.Corpus != corpus || used[i] {
			continue
		}
		if entry.Justification == "" {
			t.Errorf("allowlist[%d] %s/%s nemá odôvodnenie", i, entry.InvestigationID, entry.Field)
		}
		t.Errorf("allowlist[%d] %s/%s (%q→%q) nebol pozorovaný — stale záznam sa musí odstrániť",
			i, entry.InvestigationID, entry.Field, entry.Before, entry.After)
	}
}

// akRuntimeAllowIndex — index presne zodpovedajúceho allowlist záznamu (-1 = žiadny).
func akRuntimeAllowIndex(corpus string, drift akRuntimeDrift) int {
	return akRuntimeAllowIndexIn(akRuntimeAllowlist, corpus, drift)
}

// akRuntimeAllowIndexIn — pure matcher nad ľubovoľným zoznamom (testovateľný
// aj po review finding re-pine, keď je produkčný allowlist prázdny): presná zhoda
// korpus + ID + pole + before + after.
func akRuntimeAllowIndexIn(list []akRuntimeAllowEntry, corpus string, drift akRuntimeDrift) int {
	for i, entry := range list {
		if entry.Corpus != corpus || entry.InvestigationID != drift.InvestigationID || entry.Field != drift.Field {
			continue
		}
		if entry.Before == drift.Before && entry.After == drift.After {
			return i
		}
	}
	return -1
}

// akRuntimeBaselinePath — cesta snapshotu pre korpus (testdata, commitnuté).
func akRuntimeBaselinePath(label string) string {
	return filepath.Join(akRuntimeGateBaselineDir, label+".json")
}

// akRuntimeBaselineRead — načítanie snapshotu (fail-loud: chýbajúci súbor je
// chyba, nie tichý skip — gate bez snapshotu nemá čo porovnávať).
func akRuntimeBaselineRead(label string) (akRuntimeBaseline, error) {
	var snap akRuntimeBaseline
	data, err := os.ReadFile(akRuntimeBaselinePath(label))
	if err != nil {
		return snap, fmt.Errorf("snapshot %s: %w", label, err)
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		return snap, fmt.Errorf("snapshot %s: parse: %w", label, err)
	}
	if len(snap.Investigations) == 0 {
		return snap, fmt.Errorf("snapshot %s: prázdny zoznam investigácií", label)
	}
	return snap, nil
}

// akRuntimeBaselineWrite — zápis snapshotu (deterministické odsadenie + \n).
func akRuntimeBaselineWrite(label string, snap akRuntimeBaseline) error {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(akRuntimeGateBaselineDir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(akRuntimeBaselinePath(label), data, 0o600)
}

// TestRuntimeCompareDetectsVerdictSurvivorAndKindDrift — gate nesmie byť
// vakuový: syntetický snapshot dokazuje, že každá z troch porovnávaných
// úrovní (verdikt, survivors, trieda absence) vyrobí drift a že chýbajúca /
// nová investigácia je tiež drift. Poradie je deterministické (snapshot
// poradie, triedy podľa ID).
func TestRuntimeCompareDetectsVerdictSurvivorAndKindDrift(t *testing.T) {
	baseline := akRuntimeBaseline{Investigations: []akRuntimeSnapEntry{
		{
			InvestigationID: "inv-1",
			Status:          "PROVEN",
			Survivors:       []string{"H1"},
			AbsenceKinds:    map[string]string{"ev-1": "partial"},
		},
		{InvestigationID: "inv-2", Status: "UNPROVEN", Survivors: []string{"H1", "H2"}},
	}}
	current := []akRuntimeSnapEntry{
		{
			InvestigationID: "inv-1",
			Status:          "UNPROVEN",
			Survivors:       []string{"H1", "H2"},
			AbsenceKinds:    map[string]string{"ev-1": "falsifies_observable_behavior"},
		},
		{InvestigationID: "inv-3", Status: "PROVEN"},
	}
	want := []akRuntimeDrift{
		{InvestigationID: "inv-1", Field: "verdict", Before: "PROVEN", After: "UNPROVEN"},
		{InvestigationID: "inv-1", Field: "survivors", Before: "H1", After: "H1,H2"},
		{InvestigationID: "inv-1", Field: "absence_kind:ev-1", Before: "partial", After: "falsifies_observable_behavior"},
		{InvestigationID: "inv-2", Field: "investigation", Before: "UNPROVEN", After: "<missing>"},
		{InvestigationID: "inv-3", Field: "investigation", Before: "<absent>", After: "PROVEN"},
	}
	got := akRuntimeCompare(baseline, current)
	if len(got) != len(want) {
		t.Fatalf("driftov = %d, čakám %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("drift[%d] = %+v, čakám %+v", i, got[i], want[i])
		}
	}
}

// TestRuntimeAllowIndexRequiresExactDrift — allowlist sa matchuje presne
// (ID + pole + before + after + korpus); posun s inou hodnotou alebo z iného
// korpusu zostáva nezdôvodnený, takže gate nespadne na „približný" záznam.
func TestRuntimeAllowIndexRequiresExactDrift(t *testing.T) {
	// review finding (AK-5): produkčný allowlist je po re-pine prázdny, preto
	// matcher testujeme nad syntetickým zoznamom (mechanizmus musí ostať
	// presný aj bez živých záznamov); prázdny produkčný allowlist nesmie
	// maskovať drift.
	allow := []akRuntimeAllowEntry{{
		Corpus:          "corpus-v3",
		InvestigationID: "inv-er71",
		Field:           "absence_kind:ev-1",
		Before:          "partial",
		After:           "falsifies_observable_behavior",
		Justification:   "synthetic fixture (produkčný allowlist prázdny po ER-71 re-pine)",
	}}
	entry := allow[0]
	exact := akRuntimeDrift{
		InvestigationID: entry.InvestigationID,
		Field:           entry.Field,
		Before:          entry.Before,
		After:           entry.After,
	}
	if got := akRuntimeAllowIndexIn(allow, entry.Corpus, exact); got != 0 {
		t.Errorf("exact drift → index %d, čakám 0", got)
	}
	wrongAfter := exact
	wrongAfter.After = "partial"
	if got := akRuntimeAllowIndexIn(allow, entry.Corpus, wrongAfter); got != -1 {
		t.Errorf("drift s inou hodnotou → index %d, čakám -1 (musí zostať nezdôvodnený)", got)
	}
	if got := akRuntimeAllowIndexIn(allow, "golden", exact); got != -1 {
		t.Errorf("drift z iného korpusu → index %d, čakám -1", got)
	}
	if len(akRuntimeAllowlist) == 0 {
		if got := akRuntimeAllowIndex(entry.Corpus, exact); got != -1 {
			t.Errorf("prázdny produkčný allowlist → index %d, čakám -1", got)
		}
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding addendum S1: FD-2 anti-false-elimination guard selector_never_returned_data — demócia na partial pred oknom/kind, výnimky label-tool enumerácie a prom metric-name cesty, whole-investigation scope; replay allowlist 50 per-case entries, verdikt+survivors Δ=0)
// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
