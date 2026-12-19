// Čítacie (read) prístupy repository pre requirement Read API (D1/D3/D5/D6).
//
// Vrstvenie (§4.5): store je dumb — žiadne HTTP, žiadne kurzy HMAC
// (to sú api starosti S2/S3). Tu len keyset paginácia nad existujúcim
// 21-migračným schémou: ORDER BY deterministický kľúčen + tie-break id
// (pitfall note) a row-value porovnanie kľúčena s kurzorom.
//
// PREDCHODCA: samostatné read rozhrania namiesto rozšírenia existujúcich
// (repo_events.go FlowFingerprintStatsRepository, requirement): pridaním metódy na
// EventRepository/ProblemRepository/InvestigationRepository by sme prerobili
// každého konzumenta vrátane fake-ov v cmd testoch. Nové rozhranie nikoho
// neviaže — implementujú ho tie isté Pgx typy.
//
// MAPovanie filtrov na stĺpce overené o migračnej schéme
// (000001..000021) a §2 — KANONICKÝ rozpor (nahlásený orchestratorovi
// nie tichá redukcia): filter `service` a `entity` z GET /api/v1/anomalies
// NEMAJÚ stĺpec v E-01 (migrácia 000001: orbit_event.affected_service je
// zámerne vynechaný, katalóg audit 2026-09-05 autoritatívny
// orbit_event.source = rodina zdroja loki/prometheus/tempo, nie afektovaná
// služba — domain.FlowRecord.Category). Tieto dva filtre tu vedome
// NIE SU implementované — vyžadujú rozhodnutie orchestratora (schema delta
// migráciou = mimo scope requirement, alebo redukcia filtra v).
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// KeysetCursor — dekódovaný kľúčen stránkovania (sort hodnota + id).
// api vrstva ho poskladá z HMAC kurzora (S2/S3); store vidí len hodnoty.
// Nil = prvá strana (pitfall note: nulová cesta je pokrytá, nie defaulta).
type KeysetCursor struct {
	Ts time.Time
	ID pgtype.UUID
}

// AnomalyQuery — filter+paginácia pre GET /api/v1/anomalies.
// Nulové hodnoty = filter vypnutý (pitfall note nulová cesta).
// Filtre `service`/`entity` z vedome chýbajú — nemajú stĺpec
// (hlavička súboru, odovzdané orchestratorovi).
type AnomalyQuery struct {
	Flow   string // lower(flow) = lower($1) — case-insensitive (konvencia FingerprintStats)
	Level  string // docs:378 "level" = stĺpec severity: critical|high|medium|low (presné porovnanie)
	Since  time.Time
	Until  time.Time // polootvorené okno [since, until) — dlaždice ako FingerprintStats
	Limit  int32     // <=0 = žiadne riadky (konvencia ListQueueOldest; defaultu 50 je api starosť)
	Cursor *KeysetCursor
}

// OccurrenceQuery — paginácia výskytov problému (GET /problems/{id}/occurrences,
// fixný filter fingerprint, fixné poradie ts ASC, id ASC (D5).
// Descending (S3 doplnok, D4): DESC režim ts DESC, id DESC + kľúčen
// (ts,id) < kurzor — „naposledy zaznamenané výskyty"
// detail problému berie najnovších N). Nulová hodnota = ASC (D5 list
// kontrakt sa nemení — pitfall note: nulová cesta je platný default).
type OccurrenceQuery struct {
	Limit      int32
	Cursor     *KeysetCursor
	Descending bool
}

// percentileBandWindow — zrkadlo triage.PercentileWindow (7 dní, l4.go:57).
// Duplicované preto, lebo store nesmie importovať core (§4.5) —
// tá istá konvencia ako lifecycleStaleAfter v repo_problem.go:36-39.
const percentileBandWindow = 7 * 24 * time.Hour

// pBandTopP1/pBandTopP2 — zrkadlo triage.TopFractionP1/TopFractionP2
// (internal/core/triage/l4.go:72-73, F-206 top-10 % / top-25 %). REUSE
// požadovaný krokom S1: konštanty SA NESMÚ meniť nezávisle — zmena na strane
// triage musí upraviť aj tento pár (test kotvy: TestProblemsListPriorityBands
// derivuje očakávania z tejto definície, l4.go:236-261).
const (
	pBandTopP1 = 0.10
	pBandTopP2 = 0.25
)

// pBands — povolené hodnoty priority filtra (triage.BandP1..BandP4, l4.go:230-233).
var pBands = []string{"P1", "P2", "P3", "P4"}

// pBandRecentWindow — D2 posuvné okno pre KPI sublabel „nové P1 24h" a jeho
// predchádzajúce okno: pred. 24h = [now-48h, now-24h).
const pBandRecentWindow = 24 * time.Hour

// pBandPopSQL — JEDINÁ definícia percentilovej populácie D1
// (percentileBandWindow): rank = poradie_0based/N priority_score nad
// state<>'resolved' AND last_seen >= now−7d. Zdieľa ju zoznam (ListProblems)
// aj počítadlo (BandCounts) — druhá kópia by bola druhá pravda (Blok K D1).
// $1 = cutoff (nulový = populácia prázdna, band padá na severity).
const pBandPopSQL = `SELECT id,
			       (ROW_NUMBER() OVER (ORDER BY priority_score DESC NULLS LAST, fingerprint) - 1)::float8
			         / COUNT(*) OVER () AS rank
			FROM problem_instance
			WHERE state <> 'resolved' AND $1::timestamptz IS NOT NULL
			  AND last_seen >= $1`

// pBandCaseSQL — JEDINÁ kópia band CASE výrazu D1 (critical ∨ rank<0,10 → P1;
// high ∨ rank<0,25 → P2; medium → P3; inak P4). Zdrojáky čítajúci test
// (gui_kpi_test.go) stráži práve jeden výskyt tejto definície (Blok K D1).
var pBandCaseSQL = `CASE
			WHEN p.severity_median = 'critical' OR COALESCE(b.rank < ` + fBand(pBandTopP1) + `, false) THEN 'P1'
			WHEN p.severity_median = 'high'     OR COALESCE(b.rank < ` + fBand(pBandTopP2) + `, false) THEN 'P2'
			WHEN p.severity_median = 'medium' THEN 'P3'
			ELSE 'P4' END`

// ProblemBandCounts — pravdivé počty P-bandov (D1) pre KPI (D3)
// každé číslo je COUNT(*) nad tou istou klasifikáciou ako zoznam — žiadny
// LIMIT (zákaz vzoru len(list) pri guiDashboardListLimit=10). P1New24h /
// P1Prev24h sú dve po sebe idúce 24h okná nad last_seen (D2).
type ProblemBandCounts struct {
	P1, P2, P3, P4 int64
	Total          int64
	P1New24h       int64
	P1Prev24h      int64
}

// problemBandCountsSQL — jeden dotaz pre všetky bandy + obe 24h okná
// (mitigácia rizika #291: percentilový CTE beží raz na render, nie raz per
// band). Počítadlo je state='active' — KPI karty odkazujú na
// /problems?state=active&priority=Pn (D3: číslo nad tým istým predikátom ako
// zoznam); rank populácia zostáva D1 (state<>'resolved' v 7d okne).
// $1 = cutoff populácie, $2 = now−24h, $3 = now−48h.
var problemBandCountsSQL = `WITH band_pop AS (` + pBandPopSQL + `),
		banded AS (
			SELECT p.last_seen, ` + pBandCaseSQL + ` AS band
			FROM problem_instance p
			LEFT JOIN band_pop b ON b.id = p.id
			WHERE p.state = 'active'
		)
		SELECT
			COUNT(*) FILTER (WHERE band = 'P1'),
			COUNT(*) FILTER (WHERE band = 'P2'),
			COUNT(*) FILTER (WHERE band = 'P3'),
			COUNT(*) FILTER (WHERE band = 'P4'),
			COUNT(*),
			COUNT(*) FILTER (WHERE band = 'P1' AND $2::timestamptz IS NOT NULL AND last_seen >= $2),
			COUNT(*) FILTER (WHERE band = 'P1' AND $3::timestamptz IS NOT NULL
				AND last_seen >= $3 AND ($2::timestamptz IS NULL OR last_seen < $2))
		FROM banded`

// BandCounts — pravdivé COUNT(*) P-bandov (D1) + D2 24h okná P1, jedným
// dotazom. now určuje percentilové okno aj 24h hranice
// (determinizmus, pitfall note — čas chodí cez parameter).
func (r *PgxProblemRepository) BandCounts(ctx context.Context, now time.Time) (ProblemBandCounts, error) {
	var c ProblemBandCounts
	var cutoff, newWindow, prevWindow any
	if !now.IsZero() {
		now = now.UTC()
		cutoff = now.Add(-percentileBandWindow)
		newWindow = now.Add(-pBandRecentWindow)
		prevWindow = now.Add(-2 * pBandRecentWindow)
	}
	err := r.db.QueryRow(ctx, problemBandCountsSQL, cutoff, newWindow, prevWindow).
		Scan(&c.P1, &c.P2, &c.P3, &c.P4, &c.Total, &c.P1New24h, &c.P1Prev24h)
	if err != nil {
		return ProblemBandCounts{}, fmt.Errorf("store: problem_instance band counts: %w", err)
	}
	return c, nil
}

// pPendingReviewSQL — pending bod fronty revízie nad investigáciami klastra
// problému (UI-7 ⚑). Jediná kópia výrazu: používa ju stĺpec zoznamu
// (problemListExtraCols), predikát filtra `review=1` v tom istom dotaze
// a grupovaný počítadlo chipov — druhá kópia by sa rozišla a ⚑
// v riadku by nesúhlasil s počtom v chipe.
var pPendingReviewSQL = `EXISTS (
			SELECT 1 FROM problem_cluster_member mp
			JOIN investigation ip ON ip.problem_cluster_id = mp.cluster_id
			JOIN review_queue rq ON rq.investigation_id = ip.id
			WHERE mp.problem_instance_id = p.id AND rq.status = 'pending'
		)`

// DefaultDayZone — zóna kalendárneho dňa pre okno "dnes", keď konfigurácia
// zónu nedodá (D2: kód defaultuje UTC).
const DefaultDayZone = "UTC"

// normalizeDayZone — prázdne alebo neplatné IANA meno padá na DefaultDayZone:
// store nesmie ticho počítať deň v neplatnej zóne (dotaz by ju odmietol).
func normalizeDayZone(name string) string {
	if name == "" {
		return DefaultDayZone
	}
	if _, err := time.LoadLocation(name); err != nil {
		return DefaultDayZone
	}
	return name
}

// pTimeWindowSQL — D2 časové okná ako SQL predikát, aby hranicu
// dňa počítala DATABÁZA v KONFIGUROVANEJ zóne (GNOT_TIMEZONE, default UTC —
// D2), nie proces
//
//	dnes — [00:00 lokálneho dňa v zóne, now): kalendárny deň, nie 24 h,
//	24h  — last_seen >= now − 24 h (reálne POSUVNÉ okno),
//	7d   — last_seen >= now − 7 d (default zoznamu),
//	iné  — NULL = bez časového filtra (BEZ LIMITU).
//
// Argumenty sú POZÍCIE placeholderov (windowArg, nowArg, zoneArg), lebo tie
// isté okná používajú viac dotazov s rôznym číslovaním. Zóna je bind
// parameter, nie literál — žiadna zapečená zóna v SQL. „teraz" ide parametrom
// (pitfall note), takže testy vedia okno zastaviť.
func pTimeWindowSQL(windowArg, nowArg, zoneArg string) string {
	return `CASE ` + windowArg + `::text
				WHEN 'dnes' THEN (date_trunc('day', ` + nowArg + `::timestamptz AT TIME ZONE ` + zoneArg + `::text)) AT TIME ZONE ` + zoneArg + `::text
				WHEN '24h' THEN ` + nowArg + `::timestamptz - interval '24 hours'
				WHEN '7d' THEN ` + nowArg + `::timestamptz - interval '7 days'
				ELSE NULL END`
}

// ProblemChipCounts — pravdivé počty segment chipov (D3): každé
// číslo je COUNT(*) nad tým istým predikátom ako zoznam v AKTUÁLNOM časovom
// okne (D2) — nikdy len(rows)/LIMIT stránky (zakázaný vzor K-8).
// Review = počet problémov s pending review bodom (⚑ chip).
type ProblemChipCounts struct {
	P1, P2, P3, P4 int64
	Total          int64
	Review         int64
}

// problemChipCountsSQL — JEDEN grupovaný count dotaz pre celý chip riadok
// (P1..P4 + VŠETKO + ⚑), aby render neposielal N dotazov. Populácia je presne
// tá istá ako v problemListSQL: rovnaká band_pop (percentilová populácia D1),
// rovnaký pBandCaseSQL (žiadna druhá kópia CASE) a rovnaký problémový predikát.
//
// $1 cutoff D1 populácie, $2 okno (D2), $3 now, $4 review filter (⚑), $5 zóna
// dňa (IANA, bind parameter — GNOT_TIMEZONE, default UTC). Band
// počty a VŠETKO rešpektujú review filter (potom sa číslo chipu rovná počtu
// riadkov, ktoré by zoznam s rovnakým filtrom ukázal), ⚑ počet ho nerešpektuje
// — je to počet cieľa toho chipu, nie výsledku.
var problemChipCountsSQL = `WITH band_pop AS (` + pBandPopSQL + `),
		banded AS (
			SELECT ` + pBandCaseSQL + ` AS band,
			       ` + pPendingReviewSQL + ` AS has_pending_review
			FROM problem_instance p
			LEFT JOIN band_pop b ON b.id = p.id
			WHERE ($2::text IN ('', 'all') OR p.last_seen >= (` + pTimeWindowSQL("$2", "$3", "$5") + `))
		)
		SELECT
			COUNT(*) FILTER (WHERE band = 'P1' AND (NOT $4::boolean OR has_pending_review)),
			COUNT(*) FILTER (WHERE band = 'P2' AND (NOT $4::boolean OR has_pending_review)),
			COUNT(*) FILTER (WHERE band = 'P3' AND (NOT $4::boolean OR has_pending_review)),
			COUNT(*) FILTER (WHERE band = 'P4' AND (NOT $4::boolean OR has_pending_review)),
			COUNT(*) FILTER (WHERE NOT $4::boolean OR has_pending_review),
			COUNT(*) FILTER (WHERE has_pending_review)
		FROM banded`

// ChipCounts — pravdivé počty chipov pre dané D2 okno (+ voliteľný review
// filter), jedným dotazom. now určuje hranice okna; nulové now
// znamená prázdnu populáciu D1 (rovnaká konvencia ako BandCounts).
func (r *PgxProblemRepository) ChipCounts(ctx context.Context, now time.Time,
	timeWindow string, reviewOnly bool) (ProblemChipCounts, error) {
	if err := validTimeWindow(timeWindow); err != nil {
		return ProblemChipCounts{}, err
	}
	var c ProblemChipCounts
	var cutoff, nowArg any
	if !now.IsZero() {
		now = now.UTC()
		cutoff, nowArg = now.Add(-percentileBandWindow), now
	}
	err := r.db.QueryRow(ctx, problemChipCountsSQL, cutoff, timeWindow, nowArg, reviewOnly, r.dayZone).
		Scan(&c.P1, &c.P2, &c.P3, &c.P4, &c.Total, &c.Review)
	if err != nil {
		return ProblemChipCounts{}, fmt.Errorf("store: problem_instance chip counts: %w", err)
	}
	return c, nil
}

// validTimeWindow — D2 okná sú uzavretý zoznam; neznáme okno je chyba
// volajúceho (tichá defaulta by vrátila iný rozsah, než operátor čaká).
func validTimeWindow(window string) error {
	switch window {
	case "", problemWindowAll, problemWindowToday, problemWindow24h, problemWindow7d:
		return nil
	}
	return fmt.Errorf("store: problem_list: neplatné časové okno %q (want dnes|24h|7d|all)", window)
}

// D2 okná — hodnoty sú súčasťou URL kontraktu (chip-time-*)
// preto konštanty, nie literály na viacerých miestach.
const (
	problemWindowToday = "dnes"
	problemWindow24h   = "24h"
	problemWindow7d    = "7d"
	problemWindowAll   = "all"
)

func validPBand(band string) bool {
	for _, b := range pBands {
		if b == band {
			return true
		}
	}
	return false
}

// ProblemQuery — filter+paginácia pre GET /api/v1/problems (D3).
//
// Odtoky priamo zo stĺpcov (E-02, 000002+000019): state, since→first_seen.
// Odvodené filtre (mäkká cesta, zdokumentované pri dopyte):
//   - EntityHost/EntityIP → anchors jsonb (domain.Anchor typy host/ip,
//     types.go:220-224) cez jsonb containing operátor @>.
//   - Flow → orbit_event cez fingerprint identitu (fingerprint = identita
//     problému, repo_problem.go:45; flow je vstup fingerprintu, l4/fingerprint.go:164).
//   - Band → P-band odvodený SQL derivation (AssignBands ekvivalent, nižšie).
//
// Sort: prvotriedne first_seen (sort=-first_seen_at); Ascending=false
// = default DESC (pitfall note: nulová hodnota = dokumentovaný default, nie chyba).
type ProblemQuery struct {
	State      string
	Flow       string
	EntityHost string
	EntityIP   string
	Since      time.Time // first_seen >= since (inkluzívne — konvencia CountCreated horná hranica nie je)
	Band       string    // P1..P4; iná hodnota = chyba volajúceho (nie prázdny výsledok)
	Now        time.Time // "teraz" pre percentilové okno (determinizmus, pitfall note); nulový = populácia prázdna
	// TimeWindow — D2 časové okno nad last_seen: "dnes" | "24h" |
	// "7d" | "all" | "" (= bez filtra, spätná kompatibilita volajúcich, ktorí
	// okno neriešia). Hranicu dňa počíta SQL v konfigurovanej zóne
	// (GNOT_TIMEZONE, default UTC —, D2).
	TimeWindow string
	// ReviewOnly — iba problémy s pending review bodom (⚑ chip).
	ReviewOnly bool
	Ascending  bool
	Limit      int32
	Cursor     *KeysetCursor
}

// InvestigationQuery — filter+paginácia pre GET /api/v1/investigations
// (D6).
type InvestigationQuery struct {
	State   string
	Verdict string // root_cause_status z E-07 (kanonické hodnoty PROVEN/ELIMINATED_ALL/UNRESOLVED, F-402)
	//          store hodnoty nevaliduje — CHECK v 000008 nie je, doména je core/api kontrakt.
	ProblemClusterID pgtype.UUID // Valid=false = bez filtra (docs:383 "problem_id" = unit of investigation = klaster, F-406)
	Since            time.Time   // started_at >= since; riadky so started_at NULL (nezačaté) sú pri nastavenom since vylúčené
	Limit            int32
	CursorID         pgtype.UUID // Valid=false = prvá strana; kľúčen je IBA id (UUIDv7 = chronologické)
}

// InvestigationRow — riadok zoznamu investigácií s verdictom z E-07
// (LEFT JOIN 1:1, report_investigation_key je UNIQUE — multiplicita ani
// poradie sa joinom nemení).
type InvestigationRow struct {
	Investigation
	RootCauseStatus pgtype.Text // NULL = zatiaľ bez reportu
	VerifierVerdict pgtype.Text
	// DataLimited — migrácia 000031 (requirement): honest verdict príznak
	// z E-07 report pre dashboard ("recently finished"). Riadok bez reportu
	// (LEFT JOIN) → false (COALESCE v SELECT). Sources sa NEjoinují — detail
	// badge číta ReportRow.Document (report.json) priamo.
	DataLimited bool
}

// validCursor — kurzor je DVOJICA (ts, id) vždy úplná: polovičný kurzor by
// v row-value porovnaní dostal SQL NULL a vrátil TICHO prázdnu stranu
// uprostred listu — hlasná chyba volajúceho je jediný bezpečný správanie.
func validCursor(c *KeysetCursor) error {
	if c == nil {
		return nil
	}
	if c.Ts.IsZero() || !c.ID.Valid {
		return fmt.Errorf("store: keyset kurzor musí mať Ts aj ID (ts=%v id_valid=%v)", c.Ts, c.ID.Valid)
	}
	return nil
}

// EventReadRepository — čítacie prístupy E-01 pre D1/D5 (requirement).
type EventReadRepository interface {
	// ListAnomalies — filtrovaný keyset zoznam anomalies.
	// Sort: ts DESC, id DESC (tie-break id — pitfall note). Kľúčen
	// (ts, id) je row-value porovnanie, takže aj výkyvy ts s rovnakou
	// pečiatkou prechádzajú stránkovaním bez duplikátov a medzier.
	ListAnomalies(ctx context.Context, q AnomalyQuery) ([]OrbitEvent, error)
	// ListOccurrences — výskytové zoznam jedného fingerprintu (D5, docs:382).
	// Sort: ts ASC, id ASC (krok S1; OccurrenceQuery.Descending=true pre
	// najnovších N — D4 detail, docs:381; krok S3 doplnok).
	ListOccurrences(ctx context.Context, fingerprint string, q OccurrenceQuery) ([]OrbitEvent, error)
}

// ProblemReadRepository — čítacie prístupy E-02 pre D3.
type ProblemReadRepository interface {
	ListProblems(ctx context.Context, q ProblemQuery) ([]ProblemInstance, error)
	// BandCounts — pravdivé COUNT(*) P-bandov (D1) pre KPI (D3)
	// žiadny LIMIT sa do počtu nesmie premietnuť; jeden dotaz pre všetky bandy
	// + D2 24h okná P1 (now = deterministické „teraz").
	BandCounts(ctx context.Context, now time.Time) (ProblemBandCounts, error)
	// ChipCounts — pravdivé počty segment chipov (D1 bandy, VŠETKO, ⚑ pending
	// review) v D2 časovom okne, jedným grupovaným dotazom
	// žiadny LIMIT sa do počtu nesmie premietnuť (D3, zákaz vzoru K-8).
	ChipCounts(ctx context.Context, now time.Time, timeWindow string, reviewOnly bool) (ProblemChipCounts, error)
}

// InvestigationReadRepository — čítacie prístupy E-04 (+ verdict join E-07) pre D6.
type InvestigationReadRepository interface {
	ListInvestigations(ctx context.Context, q InvestigationQuery) ([]InvestigationRow, error)
}

var (
	_ EventReadRepository         = (*PgxEventRepository)(nil)
	_ ProblemReadRepository       = (*PgxProblemRepository)(nil)
	_ InvestigationReadRepository = (*PgxInvestigationRepository)(nil)
)

// ListAnomalies — D1. Filtre a kľúčen idú ako NULL-posielateľné parametre
// (jeden plán, nie dynamický SQL reťazec — konvencia FingerprintStats).
//
// Cenový profil: flow/level nemajú index (000001 má dedup kľúč + fingerprint
// index) → pri nastavených filtroch ide o sken filtrovaný oknom; znesiteľné
// pri 30-dennej retencii (§DS-02), index (flow, ts) je vedomý
// budúcokrok, nie predčasná migrácia.
func (r *PgxEventRepository) ListAnomalies(ctx context.Context, q AnomalyQuery) ([]OrbitEvent, error) {
	if q.Limit <= 0 {
		return nil, nil
	}
	if err := validCursor(q.Cursor); err != nil {
		return nil, err
	}
	const cond = `WHERE ($1 = '' OR lower(flow) = lower($1))
		   AND ($2 = '' OR severity = $2)
		   AND ($3::timestamptz IS NULL OR ts >= $3)
		   AND ($4::timestamptz IS NULL OR ts <  $4)
		   AND ($5::timestamptz IS NULL OR (ts, id) < ($5, $6::uuid))`
	qb := selectPrefix + orbitEventCols + " FROM orbit_event " + cond + `
		ORDER BY ts DESC, id DESC LIMIT $7`

	var curTs, curID any
	if q.Cursor != nil {
		curTs, curID = q.Cursor.Ts, q.Cursor.ID
	}
	rows, err := r.db.Query(ctx, qb, q.Flow, q.Level, nullableTs(q.Since), nullableTs(q.Until),
		curTs, curID, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("store: orbit_event anomalies list: %w", err)
	}
	defer rows.Close()

	var out []OrbitEvent
	for rows.Next() {
		ev, err := scanOrbitEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: orbit_event anomalies list iter: %w", err)
	}
	return out, nil
}

// ListOccurrences — D5. fingerprint je fixný filter (index orbit_event_fingerprint_idx),
// poradie ts ASC, id ASC — výskytová kronika problému. Descending=true
// obracia ORDER BY aj kľúčenový operátor ((ts,id) < kurzor) — tá istá
// deterministická dvojica kľúčenov, len od najnovšieho (D4 „last
// occurrences"); jediná dynamická časť dopytu, predikáty
// ostávajú na fixných pozíciách (konvencia ListProblems).
func (r *PgxEventRepository) ListOccurrences(ctx context.Context, fingerprint string, q OccurrenceQuery) ([]OrbitEvent, error) {
	if q.Limit <= 0 {
		return nil, nil
	}
	if err := validCursor(q.Cursor); err != nil {
		return nil, err
	}
	cursorOp, order := ">", "ts, id"
	if q.Descending {
		cursorOp, order = "<", "ts DESC, id DESC"
	}
	qStr := selectPrefix + orbitEventCols + ` FROM orbit_event
		WHERE fingerprint = $1
		  AND ($2::timestamptz IS NULL OR (ts, id) ` + cursorOp + ` ($2, $3::uuid))
		ORDER BY ` + order + ` LIMIT $4`
	var curTs, curID any
	if q.Cursor != nil {
		curTs, curID = q.Cursor.Ts, q.Cursor.ID
	}
	rows, err := r.db.Query(ctx, qStr, fingerprint, curTs, curID, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("store: orbit_event occurrences list: %w", err)
	}
	defer rows.Close()

	var out []OrbitEvent
	for rows.Next() {
		ev, err := scanOrbitEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: orbit_event occurrences list iter: %w", err)
	}
	return out, nil
}

// problemListCols — problemInstanceCols s aliasom p (JOIN s band_pop CTE —
// nekvalifikované "id" by bolo nejednoznačné).
const problemListCols = "p.id, p.fingerprint, p.first_seen, p.last_seen, p.recurrence_count, p.severity_median, p.state, p.anchors, p.priority_score, p.last_change"

// problemListExtraCols — riadkové polia zoznamu (UI-7). Poradie je
// záväzné pre scanProblemListInstance:
//
//	band               D1 klasifikácia (pBandCaseSQL — jediná definícia, žiadna kópia)
//	inv_state          state POSLEDNEJ investigácie klastra, ktorého je problém členom
//	r.root_cause_status verdict poslednej investigácie (report je 1:1 — unique index)
//	has_pending_review EXISTS pending bod fronty revízie nad investigáciami klastra
//	occ_24h/occ_prev    trend: výskyty v 24 h vs predchádzajúcich 24 h
//
// Verdict aj inv stav idú z JEDNÉHO LATERAL joinu (ORDER BY i.id DESC — UUIDv7
// je časovo usporiadateľné), nie z dotazu per riadok: N+1 na verdict je riziko,
// ktoré výslovne zakazuje.
var problemListExtraCols = `, ` + pBandCaseSQL + ` AS band, li.state AS inv_state, r.root_cause_status,
		` + pPendingReviewSQL + ` AS has_pending_review,
		COALESCE(occ.occ_24h, 0) AS occ_24h,
		COALESCE(occ.occ_prev, 0) AS occ_prev`

// ListProblems — D3. Zloženie dopytu:
//
//	band_pop CTE — percentilová populácia (state ≠ resolved AND last_seen ≥
//	now−7d) a rank = (radenie_skóre_klesajúco+1)/veľkosť. Ekvivalent
//	triage.AssignBands (l4.go:305-356): poradie score DESC, fingerprint ASC
//	(l4.go:336-342), rank = poradie_0based/N (l4.go:346).
//	Priority_score NULL (neposkórovaný) → NULLS LAST: AssignBands nepozná
//	NULL (volajúci počítal Score() Live), DB aproximácia volí konzervatívnu
//	spodok — neposkórovaný problém nesmie dostať top band z NULLu.
//	Band CASE — doslovná ekvivalencia triage.Band (l4.go:250-261): critical
//	∨ rank<0,10 → P1; high ∨ rank<0,25 → P2; medium → P3; inak P4 (vrátane
//	NULL severity — l4.go vráti P4 pre neznámu váhu). mimo populácie (b.rank
//	IS NULL → COALESCE false) rozhoduje iba záchranná váha severity
//	(ExcludedRank=1,0, l4.go:75-79).
//
// Entity filtre: anchors @> [{"type":"host","value":...}] — jsonb containing;
// flow filter: EXISTS cez fingerprint→orbit_event (E-01 flow stĺpec +
// fingerprint index, žiadna schema delta).
//
// Riadok zoznamu nesie aj verdict-first polia (UI-7): band, stav
// poslednej investigácie, root_cause_status jej reportu, pending review a trend
// 24 h/pred. 24 h — všetko v TOMTO jednom dotaze (dva LATERAL joiny). Väzba ide
// cez problem_instance.id (problem_cluster_member), nikdy cez prefix
// fingerprintu (K-12); výskyty pre trend sú presná zhoda fingerprintu —
// fingerprint je identita problému (repo_problem.go:45).
func (r *PgxProblemRepository) ListProblems(ctx context.Context, q ProblemQuery) ([]ProblemInstance, error) {
	if q.Limit <= 0 {
		return nil, nil
	}
	if q.Band != "" && !validPBand(q.Band) {
		return nil, fmt.Errorf("store: problem_list: neplatný P-band %q (want P1|P2|P3|P4)", q.Band)
	}
	if err := validCursor(q.Cursor); err != nil {
		return nil, err
	}
	hostParam, err := anchorContainmentParam("host", q.EntityHost)
	if err != nil {
		return nil, err
	}
	ipParam, err := anchorContainmentParam("ip", q.EntityIP)
	if err != nil {
		return nil, err
	}

	rows, err := r.db.Query(ctx, problemListSQL(q.Ascending),
		problemListArgs(q, hostParam, ipParam, r.dayZone)...)
	if err != nil {
		return nil, fmt.Errorf("store: problem_instance read list: %w", err)
	}
	defer rows.Close()
	return scanProblemInstances(rows)
}

// problemListSQL — zostavenie dopytu opísaného v dokumentácii ListProblems
// (advisory funlen extrakcia, text dopytu je nezmenený). Smer triedenia mení
// OPERÁTOR kľúčena aj ORDER BY — jediná dynamická časť dopytu; všetky
// predikáty ostávajú na fixných pozíciách.
func problemListSQL(ascending bool) string {
	cursorOp, order := "<", "p.first_seen DESC, p.id DESC"
	if ascending {
		cursorOp, order = ">", "p.first_seen ASC, p.id ASC"
	}
	return `WITH band_pop AS (` + pBandPopSQL + `)
		SELECT ` + problemListCols + problemListExtraCols + `
		FROM problem_instance p
		LEFT JOIN band_pop b ON b.id = p.id
		LEFT JOIN LATERAL (
			SELECT i.id, i.state
			FROM problem_cluster_member m
			JOIN investigation i ON i.problem_cluster_id = m.cluster_id
			WHERE m.problem_instance_id = p.id
			ORDER BY i.id DESC
			LIMIT 1
		) li ON true
		LEFT JOIN report r ON r.investigation_id = li.id
		LEFT JOIN LATERAL (
			SELECT COUNT(*) FILTER (WHERE e.ts >= $11::timestamptz) AS occ_24h,
			       COUNT(*) FILTER (WHERE e.ts < $11::timestamptz) AS occ_prev
			FROM orbit_event e
			WHERE $12::timestamptz IS NOT NULL
			  AND e.fingerprint = p.fingerprint
			  AND e.ts >= $12::timestamptz
		) occ ON true
		WHERE ($2 = '' OR p.state = $2)
		  AND ($3::timestamptz IS NULL OR p.first_seen >= $3)
		  AND ($4::jsonb IS NULL OR p.anchors @> $4::jsonb)
		  AND ($5::jsonb IS NULL OR p.anchors @> $5::jsonb)
		  AND ($6 = '' OR EXISTS (
			SELECT 1 FROM orbit_event e
			WHERE e.fingerprint = p.fingerprint AND lower(e.flow) = lower($6)))
		  AND ($7 = '' OR ` + pBandCaseSQL + ` = $7)
		  AND ($13::text IN ('', 'all') OR ($14::timestamptz IS NOT NULL
			AND p.last_seen >= (` + pTimeWindowSQL("$13", "$14", "$16") + `)))
		  AND (NOT $15::boolean OR ` + pPendingReviewSQL + `)
		  AND ($8::timestamptz IS NULL OR (p.first_seen, p.id) ` + cursorOp + ` ($8, $9::uuid))
		ORDER BY ` + order + ` LIMIT $10`
}

// problemListArgs — pozícia po pozícii tá istá argumentová reťaz ako pred
// extrakciou ($1 cutoff percentilového okna … $10 limit) + dve okná trendu
// (UI-7: $11 = now−24 h, $12 = now−48 h; nulový Now ⇒ obe NULL a
// trend padá na 0/0 — populácia prázdna, pitfall note konvencia) + D2 okno
// a ⚑ filter ($13 okno, $14 now pre hranicu okna, $15 review) +
// $16 zóna dňa (D2: GNOT_TIMEZONE, default UTC).
// Nulové hodnoty = filter vypnutý (zdokumentované pri ProblemQuery).
func problemListArgs(q ProblemQuery, hostParam, ipParam []byte, dayZone string) []any {
	var cutoff, newWindow, prevWindow, nowArg any
	if !q.Now.IsZero() {
		cutoff = q.Now.UTC().Add(-percentileBandWindow)
		newWindow = q.Now.UTC().Add(-pBandRecentWindow)
		prevWindow = q.Now.UTC().Add(-2 * pBandRecentWindow)
		nowArg = q.Now.UTC()
	}
	var curTs, curID any
	if q.Cursor != nil {
		curTs, curID = q.Cursor.Ts, q.Cursor.ID
	}
	// $13 okno musí byť pri nulovom now prázdne: inak by hranica okna bola NULL
	// a filter by ticho vrátil nula riadkov (pitfall note konvencia — vypnutý
	// filter, nie falošná nula).
	window := q.TimeWindow
	if q.Now.IsZero() {
		window = ""
	}
	return []any{cutoff, q.State, nullableTs(q.Since), hostParam, ipParam,
		q.Flow, q.Band, curTs, curID, q.Limit, newWindow, prevWindow,
		window, nowArg, q.ReviewOnly, normalizeDayZone(dayZone)}
}

// scanProblemListInstance — riadok ListProblems (UI-7): základné
// stĺpce problemListCols + problemListExtraCols (band, inv_state,
// root_cause_status, has_pending_review, occ_24h, occ_prev). Ostatné cesty
// (scanProblemInstance v repo_problem.go) čítajú len základné stĺpce — model
// problémy nemení, takže Get/ListQueue* ostávajú bez extra joinov.
func scanProblemListInstance(s rowScanner) (ProblemInstance, error) {
	var p ProblemInstance
	var score pgtype.Float8
	var invState, verdict pgtype.Text
	err := s.Scan(&p.ID, &p.Fingerprint, &p.FirstSeen, &p.LastSeen, &p.RecurrenceCount,
		&p.SeverityMedian, &p.State, &p.Anchors, &score, &p.LastChange,
		&p.Band, &invState, &verdict, &p.HasPendingReview, &p.Occ24h, &p.OccPrev24h)
	p.InvestigationState, p.Verdict = invState, verdict
	if err == nil && score.Valid {
		v := score.Float64
		p.PriorityScore = &v
	}
	return p, wrapNoRows(err)
}

// scanProblemInstances — zbierka riadkov ListProblems (chybové texty
// zachované presne: iter chyba mapuje na tá istú hlášku ako pred extrakciou).
func scanProblemInstances(rows rowIterator) ([]ProblemInstance, error) {
	var out []ProblemInstance
	for rows.Next() {
		p, err := scanProblemListInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: problem_instance read list iter: %w", err)
	}
	return out, nil
}

// fBand — konštanta P-podu do SQL literálu. Hodnoty sú binárne presné
// (0.10/0.25 majú presný float64 text), PercentileRank delenie je float8.
func fBand(v float64) string {
	return fmt.Sprintf("%g", v)
}

// anchorContainmentParam — jsonb parametra pre @> obsahový filter anchorov.
// encoding/json (nie reťazcové skladanie) — hodnota hodnoty anchoru môže
// obsahovať úvodzovky/latky a nesmie otvoriť JSON injection dieru.
// Prázdny filter → nil → SQL NULL → predikát je vypnutý.
func anchorContainmentParam(anchorType, value string) ([]byte, error) {
	if value == "" {
		return nil, nil
	}
	b, err := json.Marshal([]map[string]string{{"type": anchorType, "value": value}})
	if err != nil {
		return nil, fmt.Errorf("store: anchor filter param: %w", err)
	}
	return b, nil
}

// investigationListCols — investigationCols s aliasom i (JOIN s report:
// "id"/"investigation_id" by boli bez aliasu nejednoznačné).
const investigationListCols = "i.id, i.problem_cluster_id, i.state, i.attempt, i.started_at, i.finished_at, i.agent_model, i.verifier_model, i.fallback_used, i.stall_reason, i.budget, i.budget_used, i.token_cost"

// ListInvestigations — D6. LEFT JOIN report je 1:1 (report_investigation_key
// UNIQUE, 000008) → nezvyšuje riadky ani NEMENÍ poradie; ORDER BY ide výhradne
// po stĺpcoch E-04 (i.id DESC) + kľúčen je id (UUIDv7 = časovo usporiadateľné,
// → determinizmus kľúčenovej paginácie je nezávislý od joinu
// (Požiadavka kroku S1: verdict join musí zachovať keyset order).
// data_limited (000031, requirement #177) ide cez COALESCE(r.data_limited, false) —
// riadok bez reportu nesmie padnúť na NULL→bool scan.
// Verdict filter (r.root_cause_status = $2) semantiicky zužuje LEFT JOIN na
// INNER (bez-reportu riadok nemá verdict) — dokumentované správanie,
// nie tichá zmena.
func (r *PgxInvestigationRepository) ListInvestigations(ctx context.Context, q InvestigationQuery) ([]InvestigationRow, error) {
	if q.Limit <= 0 {
		return nil, nil
	}
	const qStr = selectPrefix + investigationListCols + `, r.root_cause_status, r.verifier_verdict,
			COALESCE(r.data_limited, false)
		FROM investigation i
		LEFT JOIN report r ON r.investigation_id = i.id
		WHERE ($1 = '' OR i.state = $1)
		  AND ($2 = '' OR r.root_cause_status = $2)
		  AND ($3::uuid IS NULL OR i.problem_cluster_id = $3)
		  AND ($4::timestamptz IS NULL OR i.started_at >= $4)
		  AND ($5::uuid IS NULL OR i.id < $5)
		ORDER BY i.id DESC LIMIT $6`
	rows, err := r.db.Query(ctx, qStr, q.State, q.Verdict, nullableUUID(q.ProblemClusterID),
		nullableTs(q.Since), nullableUUID(q.CursorID), q.Limit)
	if err != nil {
		return nil, fmt.Errorf("store: investigation read list: %w", err)
	}
	defer rows.Close()

	var out []InvestigationRow
	for rows.Next() {
		var (
			inv  Investigation
			rcs  pgtype.Text
			verd pgtype.Text
			dlim bool
		)
		if err := rows.Scan(&inv.ID, &inv.ProblemClusterID, &inv.State, &inv.Attempt, &inv.StartedAt,
			&inv.FinishedAt, &inv.AgentModel, &inv.VerifierModel, &inv.FallbackUsed, &inv.StallReason,
			&inv.Budget, &inv.BudgetUsed, &inv.TokenCost, &rcs, &verd, &dlim); err != nil {
			return nil, fmt.Errorf("store: investigation read list scan: %w", err)
		}
		out = append(out, InvestigationRow{Investigation: inv, RootCauseStatus: rcs, VerifierVerdict: verd, DataLimited: dlim})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: investigation read list iter: %w", err)
	}
	return out, nil
}

// nullableUUID — neplatný pgtype.UUID → SQL NULL (filter vypnutý).
func nullableUUID(id pgtype.UUID) any {
	if !id.Valid {
		return nil
	}
	return id
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
