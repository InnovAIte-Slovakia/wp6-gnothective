// repo_investigation_event_internal_test.go — M2: mapovanie append
// chyby na core sentinel. Bez DB: stub DB vráti presne tú PgError, ktorú
// produkcia dostane pri súbežnom zápise eventov (SQLSTATE 23505 na unique
// investigation_event_investigation_seq_key). Core sa na sentinel spolieha
// (bounded re-alokácia seq v appendNextEvent), takže mapping musí byť presný —
// iná 23505 ani iná chyba sa na sentinel mapovať NESMIE.
package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// stubErrDB — DB, ktorého Exec vždy vráti zadanú chybu (event Append ide len
// cez Exec); Query/QueryRow test nevyužíva.
type stubErrDB struct{ err error }

func (d stubErrDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, d.err
}

func (d stubErrDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, d.err
}

func (d stubErrDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return stubErrRow(d)
}

type stubErrRow struct{ err error }

func (r stubErrRow) Scan(...any) error { return r.err }

// TestEventAppend_SeqConflictSentinel_Issue278 — 23505 na unique
// (investigation_id, seq) → investigate.ErrEventSeqConflict (core ho retryuje);
// iné chyby sa nemapujú.
func TestEventAppend_SeqConflictSentinel_Issue278(t *testing.T) {
	ctx := context.Background()
	ev := InvestigationEvent{
		ID:      NewID(),
		Seq:     4,
		Type:    investigate.EventTypeStateTransition,
		Payload: []byte(`{"from":"stalled","to":"failed"}`),
		Ts:      time.Now().UTC(),
	}

	seqConflict := &pgconn.PgError{Code: "23505", ConstraintName: eventSeqConflictConstraint}
	err := NewPgxInvestigationEventRepository(stubErrDB{err: seqConflict}).Append(ctx, ev)
	if !errors.Is(err, investigate.ErrEventSeqConflict) {
		t.Fatalf("Append(23505 na %s) = %v, čakám errors.Is(investigate.ErrEventSeqConflict)", eventSeqConflictConstraint, err)
	}
	if !strings.Contains(err.Error(), "23505") {
		t.Fatalf("chyba stráca pôvodný SQLSTATE text (diagnostika v job logu): %v", err)
	}

	cases := []struct {
		name string
		err  error
	}{
		{"iný unique index", &pgconn.PgError{Code: "23505", ConstraintName: "investigation_event_pkey"}},
		{"iný SQLSTATE", &pgconn.PgError{Code: "40001", ConstraintName: eventSeqConflictConstraint}},
		{"ne-pg chyba", errors.New("connection reset by peer")},
	}
	for _, c := range cases {
		err := NewPgxInvestigationEventRepository(stubErrDB{err: c.err}).Append(ctx, ev)
		if errors.Is(err, investigate.ErrEventSeqConflict) {
			t.Errorf("%s: chyba sa NESMIE mapovať na ErrEventSeqConflict (skrytý retry): %v", c.name, err)
		}
		if err == nil {
			t.Errorf("%s: Append musí vrátiť chybu", c.name)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
