package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// evidenceExcerptCapBytes — strop na JEDNU materializovanú excerptu v report.json
// (DS-08: raw_result má 256 KB strop, excerpt je jeho čitateľná kópia v reporte).
// Väčšina tool outputov je menšia → excerpt = celý raw_result verbatim; väčšie
// položky sa reznú na tento strop s príznakom excerpt_truncated (result_hash
// ostáva verbatim odtlačok CELÉHO raw_result, nie truncovanej excerptu).
const evidenceExcerptCapBytes = 32 * 1024

// evidenceMaterializeBatch — granularita spracovania evidence riadkov pri
// materializácii (DS-02 batchovaný cleanup precedent). pgx Query result je
// streamovaný (riadok-po-riadku), takže pamäť počas scanu je ohraničená;
// konštanta dokumentuje zamýšľaný batch a slúži na predbežnú alokáciu poľa.
const evidenceMaterializeBatch = 1000

// evidenceExcerptDoc — obálka evidence_excerpts v report.json. Merge (json ||
// táto obálka) prepíše iba kľúč "evidence_excerpts", ostatné kľúče reportu
// (budget_used, root_cause, …) zachová — report.json je jeden dokument (E-07).
type evidenceExcerptDoc struct {
	EvidenceExcerpts []evidenceExcerpt `json:"evidence_excerpts"`
}

// evidenceExcerpt — jedna materializovaná excerpta (F-401/DS-02/E-07): kópia
// raw_result dôkazu priamo v report.json, aby report prežil expiráciu evidence
// tabuľky (self-contained po 90 dňoch, AK).
type evidenceExcerpt struct {
	EvidenceID       string          `json:"evidence_id"`
	Tool             string          `json:"tool"`
	Query            string          `json:"query"`
	Ts               string          `json:"ts"` // RFC3339 (self-contained string)
	ResultHash       string          `json:"result_hash"`
	Excerpt          json.RawMessage `json:"excerpt"`
	ExcerptTruncated bool            `json:"excerpt_truncated"`
}

// MaterializeExcerpts — skopíruj excerpty všetkých dôkazov investigácie do
// report.json pod kľúč "evidence_excerpts" (requirement, F-401). Volané
// pri uzavretí investigácie (housekeeping close) — cmd adaptér cez OnClosed hook.
//
// Návrat: reportFound. false = reportový riadok pre túto investigáciu neexistuje
// (1:1 väzba E-07; requirement vlastní poradie vytvorenia reportu) → idempotentný skip
// caller rozhodne (log). true = excerpt zapísaný.
//
// Atomickosť: jeden UPDATE s JSONB merge `report."json" = report."json" || $2`,
// kde $2 = {"evidence_excerpts":[…]}. Operátor || prepíše len kľúč
// "evidence_excerpts" (full overwrite tejto položky → idempotentný re-run),
// ostatné kľúče zachová. Nevyžaduje transakciu (store.DB nemá Begin; jedno-
// príkazový UPDATE je sám o sebe atomický).
//
// Excerpt každého dôkazu: raw_result ≤ cap → verbatim kópia; > cap → platná JSON
// obálka s UTF-8 prefixom + excerpt_truncated=true (result_hash = odtlačok celku).
func (r *PgxEvidenceRepository) MaterializeExcerpts(ctx context.Context, investigationID pgtype.UUID) (bool, error) {
	excerpts, err := r.collectEvidenceExcerpts(ctx, investigationID)
	if err != nil {
		return false, err
	}
	doc, err := json.Marshal(evidenceExcerptDoc{EvidenceExcerpts: excerpts})
	if err != nil {
		return false, fmt.Errorf("store: evidence materialize marshal: %w", err)
	}

	// JSONB merge: prepíše len "evidence_excerpts", ostatné kľúče zachová.
	const q = `UPDATE report SET "json" = report."json" || $2::jsonb WHERE investigation_id = $1`
	tag, err := r.db.Exec(ctx, q, investigationID, doc)
	if err != nil {
		return false, fmt.Errorf("store: evidence materialize update: %w", err)
	}
	// 0 riadkov = report pre túto investigáciu neexistuje (1:1, unique index).
	return tag.RowsAffected() > 0, nil
}

// collectEvidenceExcerpts — zoznam evidence investigácie → excerpt pole
// (ORDER BY ts, id = deterministické; evidenceMaterializeBatch predbežná alokácia).
func (r *PgxEvidenceRepository) collectEvidenceExcerpts(ctx context.Context, investigationID pgtype.UUID) ([]evidenceExcerpt, error) {
	const q = `SELECT id, tool, query, ts, result_hash, raw_result FROM evidence
	           WHERE investigation_id = $1 ORDER BY ts, id`
	rows, err := r.db.Query(ctx, q, investigationID)
	if err != nil {
		return nil, fmt.Errorf("store: evidence materialize list: %w", err)
	}
	defer rows.Close()

	excerpts := make([]evidenceExcerpt, 0, evidenceMaterializeBatch)
	for rows.Next() {
		var (
			id    pgtype.UUID
			tool  string
			query string
			ts    time.Time
			hash  string
			raw   []byte
		)
		if err := rows.Scan(&id, &tool, &query, &ts, &hash, &raw); err != nil {
			return nil, fmt.Errorf("store: evidence materialize scan: %w", err)
		}
		excerpt, truncated := evidenceExcerptFromRaw(raw)
		excerpts = append(excerpts, evidenceExcerpt{
			EvidenceID:       id.String(),
			Tool:             tool,
			Query:            query,
			Ts:               ts.UTC().Format(time.RFC3339Nano),
			ResultHash:       hash,
			Excerpt:          excerpt,
			ExcerptTruncated: truncated,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: evidence materialize iter: %w", err)
	}
	return excerpts, nil
}

// evidenceExcerptFromRaw — excerpt z raw_result: malý → verbatim kópia (platný
// JSON z jsonb stĺpca); prekročenie capu → platná JSON obálka s UTF-8 prefixom
// (byte-rez by pokazil JSON) + príznak. result_hash (uložený v riadku) ostáva
// verbatim odtlačok CELÉHO raw_result, takže report dokladá aj obsah, ktorý sa
// do excerptu nezmestil (self-contained + fingerprint, DS-08).
func evidenceExcerptFromRaw(raw []byte) (excerpt json.RawMessage, truncated bool) {
	if len(raw) <= evidenceExcerptCapBytes {
		out := make([]byte, len(raw))
		copy(out, raw)
		return json.RawMessage(out), false
	}
	// truncated: prefix reznutý tesne pod cap (rezerva na escaping), UTF-8-safe.
	head := safeUTF8PrefixExcerpt(raw, evidenceExcerptCapBytes-256)
	wrapped, err := json.Marshal(struct {
		TruncatedHead string `json:"_truncated_head"`
	}{TruncatedHead: string(head)})
	if err != nil {
		// Fallback: prázdny head, príznak ostáva (výnimočná cesta).
		return json.RawMessage(`{"_truncated_head":""}`), true
	}
	return json.RawMessage(wrapped), true
}

// safeUTF8PrefixExcerpt — UTF-8-safe prefix pre excerpt (nezlomí viac-bajtový
// znak); identická myšlienka ako safeUTF8Prefix v agentloop, lokálna kópia lebo
// store balík NESMIE importovať core (D5 layering).
func safeUTF8PrefixExcerpt(b []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return []byte{}
	}
	if len(b) <= maxBytes {
		return b
	}
	i := maxBytes
	for i > 0 && (b[i]&0xc0) == 0x80 {
		i--
	}
	return b[:i]
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
