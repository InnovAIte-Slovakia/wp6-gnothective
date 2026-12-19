// repo_dashboard.go — dashboardové signály pre statusband (UI-16, S1).
//
// PREČO JEDEN SEAM: statusband potrebuje šesť údajov, ktoré dnes nikde neležia
// (najbližšia expirácia, P1 bez investigácie, top služba P1+P2 s 24h deltou,
// verdikty dnes, čerstvosť dát, stavy investigácií pre UI-17). Každý z nich je
// COUNT/MIN nad perzistenciou → patrí do store, nie do api (§4.5).
//
// R6 (Spec v2.0): verdikty dnes AJ funnel dneška (UI-17) musia vzniknúť v JEDNEJ
// REPEATABLE READ transakcii — dve po sebe idúce čítania v jednej snapshot
// izolácii, takže „dnes" v KPI a „dnes" vo funne nemôžu pochádzať z dvoch
// rôznych okamihov (midnight race). Preto BeginTx s pgx.RepeatableRead;
// DB bez tx-kapacity = hlasná chyba, nie tichý nekonzistentný pár.
//
// D1: percentilová populácia (pBandPopSQL) aj band CASE (pBandCaseSQL) sa
// REUSUJÚ z repo_readapi.go — žiadna druhá kópia klasifikácie. DNES okno sa
// reusuje cez pTimeWindowSQL (jediná definícia kalendárneho dňa v zóne
// GNOT_TIMEZONE —, D2).
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// txOptionsBeginner — DB, ktorý vie otvoriť transakciu s izoláciou (pgxpool.Pool).
// Rovnaký vzor ako txBeginner v investigate_bridge.go, len s TxOptions (R6 žiada
// REPEATABLE READ, čo bezparametrový Begin nevie).
type txOptionsBeginner interface {
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
}

// DashboardSignalsRepository — čítací seam dashboardových signálov.
// Implementuje ho PgxProblemRepository (JEDEN dotaz nad problem_instance + tri
// malé doplňujúce čítania v jednej snapshot transakcii).
type DashboardSignalsRepository interface {
	DashboardSignals(ctx context.Context, now time.Time) (DashboardSignals, error)
}

var _ DashboardSignalsRepository = (*PgxProblemRepository)(nil)

// DashboardSignals — surové signály statusbandu (UI-16) v jednom
// snapshote. Nulové hodnoty = prázdna populácia (pitfall note konvencia), NIE
// chyba; „neznáme dáta" rozlišuje HasProblems (žiadny riadok ⇒ api stav NEZNÁMY).
type DashboardSignals struct {
	// HasProblems — existuje aspoň jeden problem_instance riadok (bez ohľadu na
	// stav: resolved riadok je stále dôkaz, že dáta tickajú).
	HasProblems bool
	// NewestLastSeen — MAX(last_seen) celej tabuľky = vek najnovšej dátovej stopy
	// (čerstvosť statusbandu). problem_instance nemá updated_at — last_seen je
	// jediný ingest-signál, preto decision record-001 bod 2 meria prah na ňom.
	NewestLastSeen time.Time
	// NearestReviewExpiry — MIN(expires_at) pending fronty s TTL; nulový čas =
	// žiadny pending bod s TTL (fronta bez expirácie, šablóna ukáže „—").
	NearestReviewExpiry time.Time
	// P1WithoutInvestigation — aktívne P1 problémy (D1) bez akéhokoľvek
	// investigation riadku nad ich klastrom = KRITICKÉ pravidlo #301.
	P1WithoutInvestigation int64
	// TopService — najviac zasiahnutá služba (anchor type='svc') medzi P1+P2
	// (D1); "" = žiadna svc kotva (úprimná absencia, žiadna vymyslená služba).
	TopService string
	// TopServiceCount / TopServiceCount24h — počet P1+P2 problémov s kotvou tej
	// služby celkom / s last_seen v posledných 24 h (delta = nové za 24 h).
	TopServiceCount    int64
	TopServiceCount24h int64
	// VerdictsToday — počet reportov vytvorených v DNES okne (kalendárny deň
	// v zóne GNOT_TIMEZONE, default UTC —; NIE 24 h posuvné okno) +
	// rozpad podľa root_cause_status
	// („mix dnes" pre KPI kartu Verdicty dnes).
	VerdictsToday int64
	VerdictMix    map[string]int64
	// InvestigationStates — COUNT(*) investigácií podľa stavu v TOM ISTOM
	// snapshote. UI-16 ho nečíta; existuje preto, aby UI-17 funnel dneška mohol
	// rozšíriť ten istý seam bez druhej transakcie (R6 forward-kompatibilita).
	InvestigationStates map[string]int64
	// Funnel dneška (UI-17) — stage COUNT-y v TOM ISTOM snapshote
	// (R6): každý zdroj je lokálna tabuľka, okno je JEDNO (DNES = kalendárny
	// deň v zóne GNOT_TIMEZONE od 00:00, pTimeWindowSQL — žiadna druhá matematika
	// dňa). VerdictsToday/VerdictMix vyššie NIE JE druhé okno: vznikajú v tej
	// istej transakcii, preto súčet mixu == stage „verdikty" platí konštrukciou.
	OrbitToday    int64 // orbit_event.ts v dnešnom okne (udalosti dnes)
	ClustersToday int64 // problem_cluster.created_at dnes (klastre vzniknuté dnes)
	ProblemsToday int64 // problem_instance.first_seen dnes (nové problémy dnes)
	FinishedToday int64 // investigation.finished_at dnes (dokončené investigácie dnes)
}

// dashboardPlotSQL — problem_instance časť signálov: počet riadkov + najnovšia
// stopa + P1 bez investigácie + top svc kotva P1+P2 s 24h oknom. JEDEN dotaz,
// aby percentilové okno D1 bežalo raz (rovnaká mitigácia ako problemBandCountsSQL).
// $1 = cutoff D1 populácie (nulový = prázdna populácia), $2 = now−24 h.
var dashboardPlotSQL = `WITH band_pop AS (` + pBandPopSQL + `),
		banded AS (
			SELECT p.id, p.anchors, p.last_seen, ` + pBandCaseSQL + ` AS band
			FROM problem_instance p
			LEFT JOIN band_pop b ON b.id = p.id
			WHERE p.state = 'active'
		),
		svc AS (
			SELECT bd.id, bd.last_seen, a->>'value' AS svc
			FROM banded bd CROSS JOIN LATERAL jsonb_array_elements(bd.anchors) a
			WHERE bd.band IN ('P1', 'P2') AND a->>'type' = 'svc'
		),
		svc_rank AS (
			SELECT svc, count(*) AS n,
			       count(*) FILTER (WHERE last_seen >= $2::timestamptz) AS n24
			FROM svc GROUP BY svc ORDER BY count(*) DESC, svc ASC LIMIT 1
		)
		SELECT
			(SELECT count(*) FROM problem_instance),
			(SELECT min(last_seen) FROM (SELECT max(last_seen) AS last_seen FROM problem_instance) t),
			(SELECT count(*) FROM banded bd WHERE bd.band = 'P1' AND NOT EXISTS (
				SELECT 1 FROM problem_cluster_member m
				JOIN investigation i ON i.problem_cluster_id = m.cluster_id
				WHERE m.problem_instance_id = bd.id)),
			COALESCE((SELECT svc FROM svc_rank), ''),
			COALESCE((SELECT n FROM svc_rank), 0),
			COALESCE((SELECT n24 FROM svc_rank), 0)`

// dashboardVerdictsTodaySQL — verdikty dnes (R6): COUNT reportov v DNES okne +
// rozpad podľa verdictu v jednom čítaní; okno počíta pTimeWindowSQL (jediná
// definícia kalendárneho dňa v konfigurovanej zóne, GNOT_TIMEZONE — issue
// #386). $1 = 'dnes', $2 = now, $3 = zóna dňa.
var dashboardVerdictsTodaySQL = `SELECT root_cause_status, count(*) FROM report
		WHERE created_at >= (` + pTimeWindowSQL("$1", "$2", "$3") + `)
		GROUP BY root_cause_status`

// dashboardInvestigationStatesSQL — stavy investigácií v tom istom snapshote
// (UI-17 funnel rozšíri tento seam, R6 — žiadna druhá transakcia).
const dashboardInvestigationStatesSQL = `SELECT state, count(*) FROM investigation GROUP BY state`

// dashboardFunnelSQL — funnel dneška (UI-17 krok 1): štyri stage
// COUNT-y v JEDNOM čítaní a v JEDNOM okne. Okno počíta pTimeWindowSQL('dnes')
// — jediná definícia kalendárneho dňa v konfigurovanej zóne (GNOT_TIMEZONE,
// default UTC —; žiadne 24 h, žiadna druhá kópia matematiky).
// Keďže výsledok číta tá istá REPEATABLE READ
// transakcia ako verdict mix, funnel nemôže miešať okná ani snapshoty (chyba
// prototypu #7: „71 dnes" + „46 P · 36 U · 90 N total mix").
//
// Zdroj každej stage JE lokálna tabuľka (orbit_event sa ingestuje do tej istej
// DB), takže žiadna stage nie je „—" z dôvodu inej služby. Ak by zdroj v
// budúcnosti zmizol, čítanie zlyhá a api vykreslí „—" + tooltip (D3 úprimná
// absencia), nikdy vymyslenú nulu.
//
// $1 = okno (volá sa vždy s 'dnes'), $2 = now, $3 = zóna dňa.
var dashboardFunnelSQL = `WITH win AS (SELECT ` + pTimeWindowSQL("$1", "$2", "$3") + ` AS since)
	SELECT
		(SELECT count(*) FROM orbit_event o WHERE o.ts >= w.since),
		(SELECT count(*) FROM problem_cluster c WHERE c.created_at >= w.since),
		(SELECT count(*) FROM problem_instance p WHERE p.first_seen >= w.since),
		(SELECT count(*) FROM investigation i WHERE i.finished_at >= w.since)
	FROM win w`

// dashboardNearestExpirySQL — najbližšia expirácia pending fronty revízie
// („review pending + najbližšia expirácia"). Len riadky s TTL —
// unproven nález bez TTL expiráciu nemá (migrácia 000036).
const dashboardNearestExpirySQL = `SELECT MIN(expires_at) FROM review_queue
		WHERE status = 'pending' AND expires_at IS NOT NULL`

// DashboardSignals — R6 snapshot: všetky signály v jednej REPEATABLE READ
// transakcii (read-only), takže KPI „dnes" aj funnel „dnes" vidia ten istý
// okamih. now chodí parametrom (pitfall note — žiadne time.Now vnútri dotazu).
func (r *PgxProblemRepository) DashboardSignals(ctx context.Context, now time.Time) (DashboardSignals, error) {
	beginner, ok := r.db.(txOptionsBeginner)
	if !ok {
		return DashboardSignals{}, fmt.Errorf("store: dashboard signals require a tx-capable DB (pool), got %T", r.db)
	}
	tx, err := beginner.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return DashboardSignals{}, fmt.Errorf("store: dashboard signals begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // po Commit no-op

	sig, err := readDashboardSignals(ctx, tx, now, r.dayZone)
	if err != nil {
		return DashboardSignals{}, err
	}
	return sig, nil
}

// readDashboardSignals — telo snimku (vydelené, aby DashboardSignals ostal pod
// funlen limitom): štyri čítania v jednej transakcii, každé s vlastnou chybou.
func readDashboardSignals(ctx context.Context, tx pgx.Tx, now time.Time, dayZone string) (DashboardSignals, error) {
	var sig DashboardSignals
	var cutoff, recent any
	if !now.IsZero() {
		now = now.UTC()
		cutoff, recent = now.Add(-percentileBandWindow), now.Add(-pBandRecentWindow)
	}
	var newest *time.Time
	var rows int64
	var err error
	if err := tx.QueryRow(ctx, dashboardPlotSQL, cutoff, recent).
		Scan(&rows, &newest, &sig.P1WithoutInvestigation,
			&sig.TopService, &sig.TopServiceCount, &sig.TopServiceCount24h); err != nil {
		return DashboardSignals{}, fmt.Errorf("store: dashboard signals (problems): %w", err)
	}
	sig.HasProblems = rows > 0
	if newest != nil {
		sig.NewestLastSeen = *newest
	}

	if sig.VerdictMix, err = readVerdictMix(ctx, tx, now, dayZone); err != nil {
		return DashboardSignals{}, err
	}
	for _, n := range sig.VerdictMix {
		sig.VerdictsToday += n
	}

	if sig.InvestigationStates, err = readCounts(ctx, tx, dashboardInvestigationStatesSQL); err != nil {
		return DashboardSignals{}, fmt.Errorf("store: dashboard signals (investigation states): %w", err)
	}

	if err := readFunnelCounts(ctx, tx, now, dayZone, &sig); err != nil {
		return DashboardSignals{}, err
	}

	if err := tx.QueryRow(ctx, dashboardNearestExpirySQL).Scan(&sig.NearestReviewExpiry); err != nil {
		return DashboardSignals{}, fmt.Errorf("store: dashboard signals (review expiry): %w", err)
	}
	return sig, nil
}

// readFunnelCounts — stage COUNT-y funnelu dneška v tej istej
// transakcii. Nulové now = prázdne okno (rovnaká konvencia ako readVerdictMix).
func readFunnelCounts(ctx context.Context, tx pgx.Tx, now time.Time, dayZone string, sig *DashboardSignals) error {
	if now.IsZero() {
		return nil
	}
	if err := tx.QueryRow(ctx, dashboardFunnelSQL, problemWindowToday, now.UTC(), normalizeDayZone(dayZone)).
		Scan(&sig.OrbitToday, &sig.ClustersToday, &sig.ProblemsToday, &sig.FinishedToday); err != nil {
		return fmt.Errorf("store: dashboard signals (funnel today): %w", err)
	}
	return nil
}

// readVerdictMix — „verdikty dnes" rozpad (R6). Nulové now = prázdne okno
// (rovnaká konvencia ako BandCounts: nulový parameter ⇒ prázdna populácia).
func readVerdictMix(ctx context.Context, tx pgx.Tx, now time.Time, dayZone string) (map[string]int64, error) {
	out := map[string]int64{}
	if now.IsZero() {
		return out, nil
	}
	rows, err := tx.Query(ctx, dashboardVerdictsTodaySQL, problemWindowToday, now.UTC(), normalizeDayZone(dayZone))
	if err != nil {
		return nil, fmt.Errorf("store: dashboard signals (verdicts today): %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("store: dashboard signals (verdicts today scan): %w", err)
		}
		out[status] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: dashboard signals (verdicts today rows): %w", err)
	}
	return out, nil
}

// readCounts — pomocník „grupované COUNT do mapy" (stavy investigácií).
func readCounts(ctx context.Context, tx pgx.Tx, sql string) (map[string]int64, error) {
	out := map[string]int64{}
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var n int64
		if err := rows.Scan(&key, &n); err != nil {
			return nil, err
		}
		out[key] = n
	}
	return out, rows.Err()
}

// VerdictBandRepository — čítací seam bandov verdiktných riadkov prehľadu
// (UI-16 bod 4). Implementuje ho ten istý read repozitár problémov
// band riadku = D1 band klastra, na ktorom investigácia visí.
type VerdictBandRepository interface {
	InvestigationBands(ctx context.Context, now time.Time, investigationIDs []string) (map[string]string, error)
}

var _ VerdictBandRepository = (*PgxProblemRepository)(nil)

// verdictBandSQL — band pre verdiktné riadky (bod 4): investigácia →
// problem_cluster_member → problem_instance, klasifikácia pBandCaseSQL (D1 —
// jediná kópia CASE výrazu, žiadna druhá pravda). Klaster môže držať VIAC
// problémov ⇒ riadok nesie NAJHORŠÍ band spomedzi členov (min z textov P1..P4 je
// lexikograficky P1, teda najhorší) — deterministické pravidlo namiesto
// náhodného člena. Klaster bez členov nedá riadok ⇒ api nechá „—" (D3).
// $1 = cutoff D1 populácie (nulový = prázdna populácia, band padá na severity
// skratku — rovnaká konvencia ako problemBandCountsSQL), $2 = investigation ids.
var verdictBandSQL = `WITH band_pop AS (` + pBandPopSQL + `),
		banded AS (
			SELECT p.id, ` + pBandCaseSQL + ` AS band
			FROM problem_instance p
			LEFT JOIN band_pop b ON b.id = p.id
		),
		member AS (
			SELECT i.id AS inv_id, m.problem_instance_id
			FROM investigation i
			JOIN problem_cluster_member m ON m.cluster_id = i.problem_cluster_id
			WHERE i.id = ANY($2::uuid[])
		)
		SELECT mb.inv_id::text, min(bd.band)
		FROM member mb
		JOIN banded bd ON bd.id = mb.problem_instance_id
		GROUP BY mb.inv_id`

// InvestigationBands — D1 band klastra pre dané investigácie (UI-16
// bod 4): jeden dotaz pre celý verdiktný zoznam (N+1 na riadok je zakázané).
// now určuje percentilové okno D1 (pitfall note — čas parametrom, nie
// time.Now vnútri dotazu). Investícia bez členov klastra v mape chýba; api ju
// vykreslí ako „—".
func (r *PgxProblemRepository) InvestigationBands(ctx context.Context, now time.Time, investigationIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(investigationIDs) == 0 {
		return out, nil
	}
	var cutoff any
	if !now.IsZero() {
		cutoff = now.UTC().Add(-percentileBandWindow)
	}
	rows, err := r.db.Query(ctx, verdictBandSQL, cutoff, investigationIDs)
	if err != nil {
		return nil, fmt.Errorf("store: investigation bands: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, band string
		if err := rows.Scan(&id, &band); err != nil {
			return nil, fmt.Errorf("store: investigation bands scan: %w", err)
		}
		out[id] = band
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: investigation bands rows: %w", err)
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
