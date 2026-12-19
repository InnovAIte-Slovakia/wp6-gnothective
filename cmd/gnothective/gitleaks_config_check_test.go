// Gitleaks config invariant check (#308, audit F7 + nezávislý audit 2026-11-25
// gemini-4-neon DOBRE_S_REZERVOU): bráni regresii triedy F7 — konfig bez
// [extend] useDefault = 0 pravidiel a blocking gate prepustí všetko. Bez
// tohto testu sa F7 môže vrátiť tichým zmazaním 2 riadkov v .gitleaks.toml.
//
// Netagovaný (beží v default `go test ./...`, žiadna DB, žiadny gitleaks
// binary — číta len ../../.gitleaks.toml relatívne k cmd/gnothective, rovnaký
// vzor relativnych ciest ako ct1MigrationsDir v ct1_wiring_check_test.go).
// Line-based parse zámerne (go.mod nemá toml knižnicu; konfig je plochý).
//
// Invarianty (všetky triedne, nielen miestne):
//  1. [extend] useDefault = true existuje (bez toho --config nahradí default
//     ruleset — 0 pravidiel; F7 reprodukcia: 2 vsadené syntetické sekrety,
//     bez extendu exit=0, s extendom exit=1).
//  2. Každý paths regex končí kotvou $ — nekotvený Go regexp matchuje
//     podreťazec kdekoľvek (jwt_test\.go zavolá aj jwt_test.go.bak;
//     corpus/.*\.json matchuje ľubovoľný budúci súbor v strome bez revízie).
//  3. Každý paths vstup má nad sebou komentár s dátumom revízie („Revidované")
//     — §7 kultúra: žiadna večná výnimka.
//
// Generated/modified by AI Hermes, used model glm-5.3
package main

import (
	"os"
	"strings"
	"testing"
)

const gitleaksConfigPath = "../../.gitleaks.toml"

func TestGitleaksConfigCheck(t *testing.T) {
	raw, err := os.ReadFile(gitleaksConfigPath)
	if err != nil {
		t.Fatalf(".gitleaks.toml nedostupný (CWD má byť cmd/gnothective): %v", err)
	}
	lines := strings.Split(string(raw), "\n")

	t.Run("extend useDefault=true (F7: inak 0 pravidiel)", func(t *testing.T) {
		inExtend := false
		found := false
		for _, l := range lines {
			tl := strings.TrimSpace(l)
			if strings.HasPrefix(tl, "[extend]") {
				inExtend = true
				continue
			}
			if strings.HasPrefix(tl, "[") && !strings.HasPrefix(tl, "[extend]") {
				inExtend = false
			}
			if inExtend && strings.HasPrefix(tl, "useDefault") {
				if !strings.Contains(tl, "true") {
					t.Errorf("[extend] useDefault = %s — musí byť true (inak --config nahradí default ruleset → 0 pravidiel → gate no-op, audit F7)", tl)
				}
				found = true
			}
		}
		if !found {
			t.Error("chýba [extend] useDefault = true — gitleaks dir --config bez neho skenuje s 0 pravidlami (audit F7, issue #308)")
		}
	})

	t.Run("paths regexy sú kotvené ($ na konci)", func(t *testing.T) {
		for i, l := range lines {
			tl := strings.TrimSpace(l)
			if !strings.HasPrefix(tl, "'''") || !strings.HasSuffix(tl, "''',") {
				continue
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(tl, "'''"), "''',")
			if !strings.HasSuffix(inner, "$") {
				t.Errorf(".gitleaks.toml:%d path „%s“ nemá koncovú kotvu $ — nekotvený regexp matchuje aj jwt_test.go.bak / budúce súbory v strome (nezávislý audit #308)", i+1, inner)
			}
		}
	})

	t.Run("paths vstupy majú dátum revízie (docs/05 §7)", func(t *testing.T) {
		for i, l := range lines {
			tl := strings.TrimSpace(l)
			if !strings.HasPrefix(tl, "'''") || !strings.HasSuffix(tl, "''',") {
				continue
			}
			// hľadaj najbližší nadradený komentár (povoľujeme prázdne riadky
			// medzi komentárom a path vstupom, ale komentár musí existovať)
			seenComment := false
			for j := i - 1; j >= 0; j-- {
				p := strings.TrimSpace(lines[j])
				if p == "" {
					continue
				}
				if strings.HasPrefix(p, "[") { // sekcia bez komentára = fail
					break
				}
				if strings.HasPrefix(p, "#") {
					seenComment = strings.Contains(p, "Revidované") || strings.Contains(p, "revidované")
				}
				break
			}
			if !seenComment {
				t.Errorf(".gitleaks.toml:%d path „%s“ nemá komentár s dátumom revízie („Revidované …“) — docs/05 §7: žiadna večná výnimka", i+1, strings.TrimSpace(l))
			}
		}
	})
}
