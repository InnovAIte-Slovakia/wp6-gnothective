// fast-path aktivácia VÝHRADNE source=human_confirmed (S-07 / E-09
// requirement S2): llm_candidate NEMÔŽE aktivovať fast-path bez editor/admin
// potvrdenia (žiadna self-confirmation slučka). Dvojitá poistka:
//
//  1. kód gate v Activate (repo_memory.go) vráti store.ErrPatternSourceGate
//     ešte pred SQL — volajúci dostane zmysluplnú doménovú chybu;
//  2. DB CHECK known_pattern_activation_source_gate (migrácia 000028) ako
//     posledná obranná vrstva aj pri obídení repository priamym SQL.
//
// Testy bežia vo vlastnej transakcii s rollbackom (withTx), DB gate cesta
// cez withTxWantErr (očakávaná constraint chyba).
package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestKnownPatternActivateSourceGate — kód gate: llm_candidate aktivácia
// vracia ErrPatternSourceGate a NEaplikuje sa; human_confirmed aktivácia
// funguje (regresia); deactivate je funkčný pre oba source; neznáme id vracia
// ErrNotFound (nie source gate).
func TestKnownPatternActivateSourceGate(t *testing.T) {
	// llm_candidate NEMÔŽE aktivovať fast-path (code gate, lepšia hláška než DB).
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		sig := "sig-" + store.NewID().String()
		pat := store.KnownPattern{
			ID: store.NewID(), PatternSignature: sig, Category: "dns",
			Resolution: "restart coredns", Confidence: store.F8(0.6),
			Source: "llm_candidate", CreatedAt: now, UpdatedAt: now,
		}
		if err := repos.KnownPatterns.Create(ctx, pat); err != nil {
			return fmt.Errorf("create: %w", err)
		}
		err := repos.KnownPatterns.Activate(ctx, pat.ID, "llm-system")
		if !errors.Is(err, store.ErrPatternSourceGate) {
			return fmt.Errorf("llm_candidate activate: got %v, want store.ErrPatternSourceGate", err)
		}
		// aktivácia sa neaplikovala: riadok ostáva neaktivovaný + confirmed_by NULL
		got, err := repos.KnownPatterns.Get(ctx, pat.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "llm_candidate ostáva neaktivovaný", got.Activated, false)
		eq(t, "llm_candidate confirmed_by ostáva NULL", got.ConfirmedBy, store.NullText())
		return nil
	})

	// human_confirmed MÔŽE aktivovať — regresia existujúceho CRUD kontraktu.
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		sig := "sig-" + store.NewID().String()
		pat := store.KnownPattern{
			ID: store.NewID(), PatternSignature: sig, Category: "dns",
			Resolution: "restart coredns", Confidence: store.F8(0.6),
			Source: "human_confirmed", CreatedAt: now, UpdatedAt: now,
		}
		if err := repos.KnownPatterns.Create(ctx, pat); err != nil {
			return fmt.Errorf("create: %w", err)
		}
		if err := repos.KnownPatterns.Activate(ctx, pat.ID, "editor-1"); err != nil {
			return fmt.Errorf("human_confirmed activate: %w", err)
		}
		active, err := repos.KnownPatterns.Get(ctx, pat.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "human_confirmed activated", active.Activated, true)
		eq(t, "human_confirmed confirmed_by", active.ConfirmedBy, store.Text("editor-1"))
		// deactivate funkčný pre human_confirmed
		if err := repos.KnownPatterns.Deactivate(ctx, pat.ID); err != nil {
			return fmt.Errorf("deactivate human_confirmed: %w", err)
		}
		off, err := repos.KnownPatterns.Get(ctx, pat.ID)
		if err != nil {
			return fmt.Errorf("get po deactivate: %w", err)
		}
		eq(t, "human_confirmed deactivated", off.Activated, false)
		return nil
	})

	// deactivate funkčný aj pre llm_candidate (aj keď aktivovať ho nemožno);
	// neznáme id = ErrNotFound (nie source gate).
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		sig := "sig-" + store.NewID().String()
		pat := store.KnownPattern{
			ID: store.NewID(), PatternSignature: sig, Category: "dns",
			Resolution: "r", Source: "llm_candidate", CreatedAt: now, UpdatedAt: now,
		}
		if err := repos.KnownPatterns.Create(ctx, pat); err != nil {
			return fmt.Errorf("create: %w", err)
		}
		// Deactivate neznámy id = ErrNotFound (regresia)
		notFound(t, "pattern.deactivate neznámy id", repos.KnownPatterns.Deactivate(ctx, store.NewID()))
		// Activate neznámy id = ErrNotFound (najprv neznáme id, nie source gate)
		if err := repos.KnownPatterns.Activate(ctx, store.NewID(), "editor-1"); !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("activate neznámy id: got %v, want ErrNotFound", err)
		}
		return nil
	})

	// DB gate: priamy UPDATE (obídenie repository) na llm_candidate narazí na
	// CHECK known_pattern_activation_source_gate — posledná obranná vrstva.
	withTxWantErr(t, "known_pattern_activation_source_gate", func(ctx context.Context, db store.DB) error {
		now := testTime(0)
		sig := "sig-" + store.NewID().String()
		pat := store.KnownPattern{
			ID: store.NewID(), PatternSignature: sig, Category: "dns",
			Resolution: "r", Source: "llm_candidate", CreatedAt: now, UpdatedAt: now,
		}
		if err := store.NewRepos(db).KnownPatterns.Create(ctx, pat); err != nil {
			return fmt.Errorf("create: %w", err)
		}
		// priamy UPDATE obchádza code gate → musí ho zastaviť DB constraint
		_, err := db.Exec(ctx,
			"UPDATE known_pattern SET activated = true, confirmed_by = 'x' WHERE id = $1", pat.ID)
		return err
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
