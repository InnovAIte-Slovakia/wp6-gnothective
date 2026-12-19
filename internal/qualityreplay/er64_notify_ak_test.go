package qualityreplay

// review finding — meranie akcieschopnosti notifikácií na zmrazených
// korpusoch (S5; D6: meranie na committed corpora, orbit-dev live-run
// re-meranie je follow-up bez DB prístupu). Pozn. k značeniu: „review finding AK-N"
// znamená acceptance criterion č. N — NIE replay-determinism gate
// AK-1 zo zero-drift protokolu (rovnaká disambiguácia ako
// docs/quality/empty-output-root-cause-2026-11-02.md).
//
// Merací povrch: deterministický render zo stored report jsonb + riadkových
// stĺpcov reportu — rovnaké polia ako cmd adaptér (bodyInput/reportBody):
// notify.ReportBodyFromJSON nad report.json + DataLimited/DataLimitedSources
// z DB stĺpcov (korpus ich NESIE, takže review finding AK-4 je merateľné priamo).
//
// Meracia postava (dokumentované obmedzenie, korpus je report-centric —
// žiadne E-02/E-03/E-08/outbox/tier_state riadky): MaxSeverity neznáma
// (Decide je pri nej fail-visible — verdict vetvy sú dosiahnuteľné, severity
// digest trigger sa NEaktivuje), RecurrenceCount 0, žiadne FP signály,
// nulový tier stav (Gate ≡ Decide), UILinkBase prázdne (GUI link fallback
// text), UnprovenSurvivors prázdne (#204 povrch je mimo review finding rozsahu).
// Subject/dopad tak nesú fallback z representation korpusových dát.
//
// Metriky (číslované podľa review finding AK)
//   - review finding AK-1: podiel WOULD-BE-SENT telách (tier1/tier2 emitted — digest
//     nemá per-kopa telo, viď applyTierDecision) s neprázdnou vetou nálezu
//     (root_cause.statement) — cieľ z issue ≥ 90 %;
//   - review finding AK-3: podiel alert telách s ≥1 claimom s doslovnou citáciou
//     (bodyClaims kontrakt: text+citácia neprázdne, žiadne holé UUID);
//   - review finding AK-2: podiel UNRESOLVED notifikácií potlačených send policy
//     (kroky prázdne alebo všetky no-action podľa D2 heuristiky);
//   - review finding AK-4: pokrytie data-limited sekcie (data_limited reporty
//     z ktorých telo vykreslí „Nevideli sme:" — aspoň 1 zdroj);
//   - review finding AK-5: počet okrajových claimov, ktorých demóciu by review finding zachránil
//     (peripheral demotions avoided) — klasifikácia historicky REJECTED
//     claimov (pre-gate populácia za claims[]) cez citation.IsDecisionBranchClaim
//     (D1: ∩ root_cause.evidence_ids; prázdne root ids = rozhodovacia vetva).
//
// Test je BEZ build tagu (vzor survivor_ak2_test.go / runtime_partition_ak_test.go):
// číta len verzovaný korpus, žiadny gate replay — rýchly, v CI beží vždy;
// bez korpusu v pracovnom strome sa graceful-skipne. Očakávané počty sú
// PINNUTÉ na immutable korpus (loader overuje SHA-256 proti manifestu) —
// zmena čísel zlyhá fail-loud, nie tichým posunom prahov.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
)

// er64StatementTarget — cieľ z (review finding AK-1): ≥ 90 % poslaných
// telách má niesť vetu nálezu. Namerané hodnoty sú PINNUTÉ nižšie; tento
// prah ostáva samostatný assert, aby cieľ prežil aj prípadný nový korpus.
const er64StatementTarget = 0.90

// er64CorpusMetrics — namerané veličiny jedného korpusu.
type er64CorpusMetrics struct {
	reports                int // investigácie s reportom (menovateľ merania)
	alertsEmitted          int // tier1/tier2 emitted (alert telá; digest nemá per-kopa telo)
	alertsStatement        int // alert telá s neprázdnou vetou nálezu (review finding AK-1)
	alertsWithClaims       int // alert telá s ≥1 claimom s citáciou (review finding AK-3)
	unresolved             int // UNRESOLVED verdiktové vetvy (menovateľ review finding AK-2)
	unresolvedSuppressed   int // z nich potlačených send policy (suppressed_no_action)
	dataLimited            int // data-limited reporty (menovateľ review finding AK-4)
	dataLimitedWithSources int // z nich s vykreslenou sekciou „Nevideli sme:"
	rejectedClaims         int // historicky REJECTED claimy (pre-gate populácia)
	peripheralAvoided      int // z nich okrajových = demócie zachránené review finding (review finding AK-5)
}

// er64TierInput — TierInput z korpusovej investigácie (row-equivalent plumbed
// polia ako cmd bodyInput + reportBody). Čas/história/feedback ostávajú
// nulové (meracia postava v hlavičke súboru).
func er64TierInput(inv Investigation) notify.TierInput {
	rep := inv.Report
	body := notify.ReportBodyFromJSON(rep.JSON)
	body.DataLimited = rep.DataLimited
	// Korpus nesie data_limited_sources ako pole json.RawMessage (per prvok),
	// store/cmd ako jeden jsonb dokument — marshal []json.RawMessage
	// materializuje rovnaký dokument `[{"name":…}]`, ktorý cmd podáva
	// DataLimitedSourcesFromJSON (best-effort: chyba = prázdne zdroje).
	if raw, err := json.Marshal(rep.DataLimitedSources); err == nil {
		body.DataLimitedSources = notify.DataLimitedSourcesFromJSON(raw)
	}
	return notify.TierInput{
		Ctx: domain.NotificationContext{
			// Meracia jednotka = investigácia (korpus nemá cluster riadky);
			// produkčná jednotka je kopa — dokumentované obmedzenie merania.
			ClusterID:       inv.InvestigationID,
			RootCauseStatus: rep.RootCauseStatus,
			QuorumDegraded:  rep.QuorumDegraded,
		},
		ReportSteps:        body.Steps,
		Statement:          body.Statement,
		Confidence:         body.Confidence,
		Claims:             body.Claims,
		DataLimited:        body.DataLimited,
		DataLimitedSources: body.DataLimitedSources,
		DataCoverage:       body.DataCoverageRatio,
		HasDataCoverage:    body.HasDataCoverage,
	}
}

// er64RejectedClaims — populácia historicky REJECTED claimov investigácie:
// pre-gate zoznam (claims[] ++ rejected) za prvými len(claims[]) prvkami
// (poradie preGateClaims je záväzné: claims[], rejected_claims[], potom
// REJECTED_CLAIM riadky). Toto sú claimy, ktoré citation gate (alebo fantómová
// demócia) v čase behu vyradil — jediný korpusový pohľad na review finding AK-5.
func er64RejectedClaims(inv Investigation) []agentloop.Claim {
	if inv.Report == nil {
		return nil
	}
	pre := preGateClaims(inv)
	if len(pre) <= len(inv.Report.Final.Claims) {
		return nil
	}
	return pre[len(inv.Report.Final.Claims):]
}

// er64MeasureCorpus — prebehne korpus a nameria review finding veličiny
// (deterministické poradie investigations = loader).
func er64MeasureCorpus(c *Corpus) er64CorpusMetrics {
	var m er64CorpusMetrics
	for _, inv := range c.Investigations {
		if inv.Report == nil {
			continue
		}
		m.reports++
		input := er64TierInput(inv)
		decision := notify.Decide(input)
		rejected := er64RejectedClaims(inv)
		m.rejectedClaims += len(rejected)
		for _, cl := range rejected {
			if !citation.IsDecisionBranchClaim(cl, inv.Report.Final.RootCause.EvidenceIDs) {
				m.peripheralAvoided++
			}
		}
		if inv.Report.RootCauseStatus == domain.RootCauseUnresolved {
			m.unresolved++
			if decision.Result == notify.ResultSuppressedNoAction {
				m.unresolvedSuppressed++
			}
		}
		if decision.Result != notify.ResultEmitted || decision.Tier == notify.TierDigest {
			continue
		}
		content := notify.BuildContent(decision, input)
		if content == nil {
			continue
		}
		m.alertsEmitted++
		if content.Finding != "" {
			m.alertsStatement++
		}
		if len(content.WhyBelieve) > 0 {
			m.alertsWithClaims++
		}
		if content.DataLimitedSources != nil {
			m.dataLimitedWithSources++
		}
		if inv.Report.DataLimited {
			m.dataLimited++
		}
	}
	return m
}

// TestER64NotificationActionability — meranie review finding na všetkých troch
// verzovaných korpusoch s PINNUTÝMI očakávaniami (korpusy sú SHA-256 zamknuté,
// čísla sú therefore stabilné) + samostatný assert cieľa ≥ 90 % (review finding AK-1).
func TestER64NotificationActionability(t *testing.T) {
	tt := []struct {
		dir  string
		want er64CorpusMetrics
	}{
		{
			dir: "../../tools/claim-audit/golden",
			// 80 reportov; 52 PROVEN + 26 UNRESOLVED alertov (2 ELIMINATED_ALL
			// digest); všetky s výrokom nálezu; 5b242b00 bez claimov s citáciou;
			// obe data-limited reporty (33c6c4de, ad8e3312) so zdrojmi; 9
			// REJECTED claimov, všetky rozhodovacia vetva (0 okrajových).
			want: er64CorpusMetrics{reports: 80, alertsEmitted: 78, alertsStatement: 78,
				alertsWithClaims: 77, unresolved: 26, unresolvedSuppressed: 0,
				dataLimited: 2, dataLimitedWithSources: 2, rejectedClaims: 9, peripheralAvoided: 0},
		},
		{
			dir: "../../tools/claim-audit/corpus-v2",
			// 28 reportov (2 bez reportu sa preskocia); 15 PROVEN + 11 UNRESOLVED
			// alertov; 2 UNRESOLVED bez claimov s citáciou; žiadne data-limited;
			// žiadne REJECTED claimy.
			want: er64CorpusMetrics{reports: 28, alertsEmitted: 26, alertsStatement: 26,
				alertsWithClaims: 24, unresolved: 11, unresolvedSuppressed: 0,
				dataLimited: 0, dataLimitedWithSources: 0, rejectedClaims: 0, peripheralAvoided: 0},
		},
		{
			dir: "../../tools/claim-audit/corpus-v3",
			// 26 reportov; 8 PROVEN + 6 UNPROVEN + 11 UNRESOLVED alertov; všetky
			// s claimy; 32157c65 má no-action krok, ale aj 2 reálne kroky →
			// emitted (D2: ALL kroky musia byť no-action); žiadne data-limited;
			// 15 REJECTED claimov, všetky rozhodovacia vetva.
			want: er64CorpusMetrics{reports: 26, alertsEmitted: 25, alertsStatement: 25,
				alertsWithClaims: 25, unresolved: 11, unresolvedSuppressed: 0,
				dataLimited: 0, dataLimitedWithSources: 0, rejectedClaims: 15, peripheralAvoided: 0},
		},
	}
	for _, tc := range tt {
		t.Run(filepath.Base(tc.dir), func(t *testing.T) {
			if _, err := os.Stat(filepath.Join(tc.dir, "manifest.json")); err != nil {
				t.Skipf("korpus nie je k dispozícii: %v", err)
			}
			c, err := LoadCorpus(tc.dir)
			if err != nil {
				t.Fatalf("LoadCorpus: %v", err)
			}
			got := er64MeasureCorpus(c)
			if got != tc.want {
				t.Fatalf("ER-64 metriky korpusu sa zmenili (korpus je immutable — regresia alebo nový korpus):\ngot  %+v\nwant %+v", got, tc.want)
			}
			if got.alertsEmitted == 0 {
				t.Fatalf("korpus bez jediného alertu — meranie ER-64 AK-1 by bolo prázdne")
			}
			pct := float64(got.alertsStatement) / float64(got.alertsEmitted)
			if pct < er64StatementTarget {
				t.Fatalf("ER-64 AK-1: veta nálezu v %.1f%% alert telách (< cieľ %.0f%%): %d/%d",
					pct*100, er64StatementTarget*100, got.alertsStatement, got.alertsEmitted)
			}
			t.Logf("ER-64 meranie %s: reports=%d alerts=%d statement=%d (%.1f%%) claims=%d (%.1f%%) "+
				"unresolved=%d suppressed=%d (%.1f%%) dataLimited=%d/%d rejected=%d peripheralAvoided=%d",
				filepath.Base(tc.dir), got.reports, got.alertsEmitted, got.alertsStatement, pct*100,
				got.alertsWithClaims, float64(got.alertsWithClaims)/float64(got.alertsEmitted)*100,
				got.unresolved, got.unresolvedSuppressed,
				float64(got.unresolvedSuppressed)/float64(got.unresolved)*100,
				got.dataLimitedWithSources, got.dataLimited, got.rejectedClaims, got.peripheralAvoided)
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
