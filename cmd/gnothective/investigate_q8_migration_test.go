// Migrácia 000035 — CHECK report_root_cause_status_check (review finding Q8).
//
// Schéma testovacieho zásobníka je na najnovšej migrácii (hpNewStack =
// startGoldenSchema → migrate up), takže test overuje PRESNE to, čo dostane
// produkcia: E-07 report.root_cause_status prijíma kanonickú množinu
// PROVEN|ELIMINATED_ALL|UNRESOLVED|UNPROVEN (protokol agentloop) a neznámu
// hodnotu odmietne na vpise (23514) — nikdy ticho v DB.
//
// Prečo test existuje: stĺpec bol od 000008:10 plain text bez CHECK, takže
// starý stav „čokoľvek prejde" sa nedal odlíšiť od nového doménového pravidla.
// Down/up cyklus celej schémy pokrýva internal/store TestMigrateDownToZeroThenReUp.
package main

import (
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

func TestQ8MigrationConstraint000035(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)

	var def string
	if err := s.pool.QueryRow(s.ctx,
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'report_root_cause_status_check'`).Scan(&def); err != nil {
		t.Fatalf("constraint report_root_cause_status_check: %v", err)
	}
	for _, want := range []string{
		agentloop.StatusProven, agentloop.StatusEliminatedAll,
		agentloop.StatusUnresolved, agentloop.StatusUnproven,
	} {
		if !strings.Contains(def, want) {
			t.Errorf("CHECK definícia %q neobsahuje %q (migrácia 000035 neprebehla)", def, want)
		}
	}

	insert := func(status string) error {
		_, err := s.pool.Exec(s.ctx,
			`INSERT INTO report (id, investigation_id, root_cause_status, markdown, "json", created_at)
			 VALUES ($1, $2, $3, $4, $5::jsonb, now())`,
			store.NewID(), invID, status, "migrácia 000035", `{}`)
		return err
	}
	if err := insert(agentloop.StatusUnproven); err != nil {
		t.Errorf("INSERT status UNPROVEN zlyhal (CHECK nerozšírený): %v", err)
	}
	err := insert("BOGUS")
	if err == nil {
		t.Fatal("INSERT neznámeho statusu prešiel — CHECK nefunguje")
	}
	if !strings.Contains(err.Error(), "23514") {
		t.Errorf("neznámy status: err = %v, očakávam check_violation 23514", err)
	}
	// Doména je uppercase kanonická (normalizeRootCauseStatus) — lowercase
	// 'proven' je mimo domény a musí padnúť, inak by CHECK ticho toleroval
	// dve reprezentácie toho istého stavu.
	if err := insert("proven"); err == nil {
		t.Error("INSERT lowercase 'proven' prešiel — doména CHECK nie je kanonická")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
