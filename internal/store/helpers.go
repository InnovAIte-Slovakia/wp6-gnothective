package store

import (
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// rowScanner — spoločný menovateľ pgx.Row a pgx.Rows (scan pomôcky fungujú
// pre jeden záznam aj pre iteráciu).
type rowScanner interface {
	Scan(dest ...any) error
}

// rowIterator — pgx.Rows: scan + iterácia + zavretie (zbierače zoznamov).
type rowIterator interface {
	rowScanner
	Next() bool
	Err() error
	Close()
}

// jsonbParam — prázdne []byte by sa enkódovalo ako NULL a narazilo na
// NOT NULL stĺpec; jsonb polia majú v schéme default '{}' → posielame '{}'.
func jsonbParam(b []byte) []byte {
	if len(b) == 0 {
		return []byte("{}")
	}
	return b
}

// jsonbArrayParam — obdoba jsonbParam pre jsonb polia s defaultom '[]'
// (report.data_limited_sources, 000031): prázdne []byte by sa enkódovalo ako
// NULL a narazilo na NOT NULL stĺpec; '{}' by bol nesprávny tvar (stĺpec nesie
// POLE {name, provenance}, nie objekt) → posielame '[]'.
func jsonbArrayParam(b []byte) []byte {
	if len(b) == 0 {
		return []byte("[]")
	}
	return b
}

// uuidArrayParam — toties pre uuid[] (NULL pole → prázdne pole).
func uuidArrayParam(ids []pgtype.UUID) []pgtype.UUID {
	if ids == nil {
		return []pgtype.UUID{}
	}
	return ids
}

// textArrayParam — NULL text[] → prázdne pole. NOT NULL text[] stĺpce (napr.
// notification_outbox.recipients) majú v schéme DEFAULT '{}', preto sa nil
// nikdy neposiela ako NULL: prázdny zoznam príjemcov je stav „bez príjemcu",
// nie chýbajúca hodnota.
func textArrayParam(vals []string) []string {
	if vals == nil {
		return []string{}
	}
	return vals
}

// Text — pgtype.Text pre nenulovú hodnotu.
func Text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

// NullText — explicitný NULL do NULL-able text stĺpca.
func NullText() pgtype.Text { return pgtype.Text{} }

// F8 — pgtype.Float8 pre nenulovú hodnotu (confidence, ...).
func F8(v float64) pgtype.Float8 { return pgtype.Float8{Float64: v, Valid: true} }

// NullF8 — explicitný NULL do NULL-able double precision stĺpca.
func NullF8() pgtype.Float8 { return pgtype.Float8{} }

// OptF8 — pgtype.Float8 z *float64 (nil = NULL). Model drží *float64,
// pgtype ostáva vnútri balíka (konvencia hlavičky models.go).
func OptF8(v *float64) pgtype.Float8 {
	if v == nil {
		return pgtype.Float8{}
	}
	return pgtype.Float8{Float64: *v, Valid: true}
}

// TstzOr — pgtype.Timestamptz, kde nulový time.Time znamená SQL NULL.
// Nulový time.Time by in do timestamptz napísal rok 1 a falošne
// "zmladil" staleness kotvu (F-206), preto sa nikde neposiela nulovalý.
func TstzOr(ts time.Time) pgtype.Timestamptz {
	if ts.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: ts, Valid: true}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
