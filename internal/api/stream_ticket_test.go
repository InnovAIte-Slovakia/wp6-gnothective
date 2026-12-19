// Jednorázové stream-lístky (requirement) — unit testy.
//
// Čas je vstreknutý cez NewStreamTicketStore(funkcia), takže expirácia sa testuje
// posunom hodín, NIE reálnym čakaním (žiadne time.Sleep — testy sú rýchle a
// deterministické). Testy sú v tom istom balíku, preto siahajú priamo na
// neexportované polia (m.tickets) aj helper (newStreamTicketID).
package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// newStreamTicketTestStore — store s pevným časovým základom + setter na posun
// hodín (fake clock). Vrátený setter prepína spoločnú premennú zachytenú
// v closure, takže m.now() vracia aktuálny testovací čas.
func newStreamTicketTestStore() (*StreamTicketStore, func(time.Time)) {
	base := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	now := base
	s := NewStreamTicketStore(func() time.Time { return now })
	set := func(t time.Time) { now = t }
	return s, set
}

// Mint + Consume so správnou väzbou = OK, a po konzumácii je lístok single-use
// (druhý pokus = NotFound).
func TestStreamTicket_MintConsumeOK(t *testing.T) {
	s, _ := newStreamTicketTestStore()

	tk, err := s.Mint("inv-1", "user-a")
	if err != nil {
		t.Fatalf("Mint zlyhal: %v", err)
	}
	if tk == "" {
		t.Fatal("Mint vrátil prázdny lístok, chceme neprázdne UUID")
	}

	if got := s.Consume(tk, "inv-1", "user-a"); got != ConsumeOK {
		t.Fatalf("prvá konzumácia: outcome = %v, chceme %v", got, ConsumeOK)
	}
	// single-use: po OK konzumácii lístok neexistuje
	if got := s.Consume(tk, "inv-1", "user-a"); got != ConsumeNotFound {
		t.Errorf("druhá konzumácia: outcome = %v, chceme %v (single-use)", got, ConsumeNotFound)
	}
}

// Zamietnutia: neznámy/prázdny lístok a krížová väzba (AK2). Každý prípad pracuje
// s vlastným store, takže single-use revokácia medzi prípadmi nekoliduje.

// Mint viaže reálny subject z overenej identity požiadavky (requirement F-604, AC4
// „Mint/Consume viaže reálny subject"): request s montovaným authenticatorom +
// platný viewer token ⇒ identityFromRequest vráti subject Z TOKENU (nie
// anonymousSubject); mintnutý lístok je naň viazaný, konzumácia tým istým
// subjectom prejde (OK) a konzumácia iným subjectom je zamietnutá (krížová
// väzba). Lístok sa mintuje priamo store metódou (rovnaký prístup ako ostatné
// stream_ticket_test — Mint nemá produkčný HTTP endpoint, requirement), subject berieme
// z identityFromRequest nad requestom prebehnutým cez RequireLevel.
func TestStreamTicket_MintBindsRealSubjectFromToken(t *testing.T) {
	// Montovaný authenticator nad JWKS s pinned test kľúčom (statický zdroj,
	// fixedClock — žiadny time.Sleep, deterministické).
	k1 := newTestRSAKey(t, "kid-1")
	viewerClaims := baseClaims()
	viewerClaims.Subject = "user-viewer"
	viewerClaims.RealmAccess.Roles = []string{"gnothective:viewer"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)

	// viewer token prejde RequireLevel(LevelViewer) ⇒ identita v contexte;
	// subject, ktorý by Mint použil, je identityFromRequest z tejto identity.
	viewerToken := signRS256(t, k1, viewerClaims)
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+viewerToken)
	var mintSubject string
	h := a.RequireLevel(LevelViewer)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mintSubject = identityFromRequest(r)
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("RequireLevel(viewer) = %d, očakávam 200", rec.Code)
	}
	if mintSubject == "" || mintSubject == anonymousSubject {
		t.Fatalf("mint subject = %q — lístok by neviazal reálneho diváka (z tokenu)", mintSubject)
	}
	if mintSubject != "user-viewer" {
		t.Errorf("mint subject = %q, očakávam user-viewer (subject z tokenu)", mintSubject)
	}

	// Mint viaže tento reálny subject.
	s, _ := newStreamTicketTestStore()
	tk, err := s.Mint("inv-1", mintSubject)
	if err != nil {
		t.Fatalf("Mint zlyhal: %v", err)
	}

	// Consume tým istým subjectom ⇒ OK (single-use).
	if got := s.Consume(tk, "inv-1", mintSubject); got != ConsumeOK {
		t.Errorf("konzumácia rovnakým subjectom = %v, chceme ok", got)
	}

	// Negatívna väzba: lístok mintnutý user-viewer, konzumovaný iným subjectom
	// ⇒ krížová väzba (lístok sa NEspáli legitímnemu držiteľovi).
	tk2, err := s.Mint("inv-1", "user-viewer")
	if err != nil {
		t.Fatalf("Mint (2) zlyhal: %v", err)
	}
	if got := s.Consume(tk2, "inv-1", "user-other"); got != ConsumeCrossBound {
		t.Errorf("krížová konzumácia (iný subject) = %v, chceme cross-bound", got)
	}
}
func TestStreamTicket_ConsumeRejections(t *testing.T) {
	cases := []struct {
		name    string
		ticket  string // prázdne = mintne sa nižšie; inak literal (neznámy token)
		mintInv string
		mintSub string
		useInv  string
		useSubj string
		want    ConsumeOutcome
	}{
		{"neznámy lístok", "deadbeef-0000", "", "", "inv-1", "user-a", ConsumeNotFound},
		{"prázdny lístok", "", "", "", "", "", ConsumeNotFound},
		{"krížový investigation", "", "inv-1", "user-a", "inv-2", "user-a", ConsumeCrossBound},
		{"krížový subject", "", "inv-1", "user-a", "inv-1", "user-b", ConsumeCrossBound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _ := newStreamTicketTestStore()
			ticket := c.ticket
			if ticket == "" && c.mintInv != "" {
				tk, err := s.Mint(c.mintInv, c.mintSub)
				if err != nil {
					t.Fatalf("Mint zlyhal: %v", err)
				}
				ticket = tk
			}
			if got := s.Consume(ticket, c.useInv, c.useSubj); got != c.want {
				t.Errorf("outcome = %v, chceme %v", got, c.want)
			}
			// krížová väzba lístok NEspáli — legitímny držiteľ ho stále použije
			if c.want == ConsumeCrossBound {
				if got := s.Consume(ticket, c.mintInv, c.mintSub); got != ConsumeOK {
					t.Errorf("po krížovom pokuse: outcome = %v, chceme %v (lístok ostal platný)", got, ConsumeOK)
				}
			}
		})
	}
}

// Expirácia: tesne pred TTL = OK, za TTL = Expired (posun fake clockom). Oba
// lístky sú mintnuté v base (12:00:00), takže expirujú v 12:45:00 — druhý lístok
// sa preto mintne SKÔR, než sa hodiny posunú (inak by bežal od posunutej chvíle).
func TestStreamTicket_Expiry(t *testing.T) {
	s, set := newStreamTicketTestStore()

	tk, err := s.Mint("inv-1", "user-a")
	if err != nil {
		t.Fatalf("Mint zlyhal: %v", err)
	}
	tk2, err := s.Mint("inv-1", "user-a")
	if err != nil {
		t.Fatalf("Mint (2) zlyhal: %v", err)
	}

	// tesne pred expiráciu (base + 44 min 59 s) — stále platí
	set(base.Add(44*time.Minute + 59*time.Second))
	if got := s.Consume(tk, "inv-1", "user-a"); got != ConsumeOK {
		t.Fatalf("pred expiráciou: outcome = %v, chceme %v", got, ConsumeOK)
	}

	// posun za TTL (base + 45 min 01 s) — expirovaný
	set(base.Add(45*time.Minute + 1*time.Second))
	if got := s.Consume(tk2, "inv-1", "user-a"); got != ConsumeExpired {
		t.Errorf("po expirácii: outcome = %v, chceme %v", got, ConsumeExpired)
	}
}

// base — pomocná kotva času (12:00:00 UTC) pre testy s fake clockom.
var base = time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)

// Mint generuje unikátne kanonické UUID aj pri veľkom počte volaní (kolízna
// poistka + canonical lowercase tvar).
func TestStreamTicket_MintUniqueCanonical(t *testing.T) {
	s := NewStreamTicketStore(nil) // produkčný čas; na jedinečnosť nemá vplyv
	seen := make(map[string]bool)
	const n = 2000
	for i := 0; i < n; i++ {
		tk, err := s.Mint("inv", "subj")
		if err != nil {
			t.Fatalf("Mint zlyhal pri %d. pokuse: %v", i, err)
		}
		if !isCanonicalUUIDText(tk) {
			t.Errorf("ticket %q nie je kanonický lowercase UUID", tk)
		}
		if seen[tk] {
			t.Fatalf("duplicitné UUID po %d mintoch: %s", i, tk)
		}
		seen[tk] = true
	}
}

// newStreamTicketID vracia korektný version-4 UUID (overenie priamo helpera).
func TestStreamTicket_NewIDShape(t *testing.T) {
	for i := 0; i < 100; i++ {
		id, err := newStreamTicketID()
		if err != nil {
			t.Fatalf("newStreamTicketID zlyhalo: %v", err)
		}
		if !isCanonicalUUIDText(id) {
			t.Errorf("id %q nie je kanonický lowercase UUID", id)
		}
		// version 4: 13. hex znak (index 14) je '4'
		if len(id) == 36 && id[14] != '4' {
			t.Errorf("id %q: version nibble = %c, chceme '4'", id, id[14])
		}
		// variant: 19. hex znak (index 19) je 8,9,a,b
		if len(id) == 36 && (id[19] < '8' || id[19] > 'b') {
			t.Errorf("id %q: variant nibble = %c, chceme 8..b", id, id[19])
		}
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #45 rem-c1 D-2/AC4: Mint viaže reálny subject z overenej identity (montovaný authenticator + viewer token ⇒ identityFromRequest, nie anonymousSubject); mint/consume OK + krížová väzba zamietnutá; Mint bez produkčného HTTP endpointu = requirement, test dokumentuje priamym store usage)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
