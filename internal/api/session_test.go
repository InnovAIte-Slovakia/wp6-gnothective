// GUI Session úložisko + middleware (requirement) — unit testy.
//
// Čas je vstreknutý cez NewSessionStore(funkcia), takže absolute TTL aj idle
// expirácia sa testujú posunom hodín, NIE reálnym čakaniem (žiadne time.Sleep).
// Testy sú v tom istom balíku, preto siahajú priamo na neexportované polia a
// helper (newSessionID). Middleware testuje injectnú identitu do identityKey{}
// (auth.go) — rovnaký kľúč ako RequireLevel, takže IdentityFrom funguje.
package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// newSessionTestStore — store s pevným časovým základom + setter na posun hodín
// (fake clock). Používa shared `base` kotvu (stream_ticket_test.go), takže
// testy posúvajú hodiny relatívne k tej istej kotve (set(base.Add(...))).
func newSessionTestStore() (*SessionStore, func(time.Time)) {
	now := base
	s := NewSessionStore(func() time.Time { return now })
	set := func(t time.Time) { now = t }
	return s, set
}

// testIdentity — helper: overená identita pre Mint (subject + email + level).
func testIdentity(level RoleLevel) *identity {
	return &identity{Subject: "user-a", Email: "a@example.com", Level: level}
}

// Mint vráti neprázdne opaque ID a Get ho po minte nájde (ešte pred expiráciou).
func TestSession_MintGet(t *testing.T) {
	s, _ := newSessionTestStore()

	id, err := s.Mint(testIdentity(LevelViewer), "idtok", "atok", "rtok")
	if err != nil {
		t.Fatalf("Mint zlyhal: %v", err)
	}
	if id == "" {
		t.Fatal("Mint vrátil prázdne session ID")
	}
	rec, ok := s.Get(id)
	if !ok {
		t.Fatal("Get po Mint = false, očakávame platné sedenie")
	}
	if rec.subject != "user-a" || rec.email != "a@example.com" || rec.level != LevelViewer {
		t.Errorf("záznam: subject=%q email=%q level=%v, očakávame user-a/a@example.com/viewer",
			rec.subject, rec.email, rec.level)
	}
	if rec.idToken != "idtok" || rec.accessToken != "atok" || rec.refreshToken != "rtok" {
		t.Errorf("tokeny sa neuložili server-side: id=%q access=%q refresh=%q",
			rec.idToken, rec.accessToken, rec.refreshToken)
	}
}

// Idle expirácia: request po SessionIdleTimeout nečinnosti = sedenie padne, aj
// keď absolute TTL ešte neuplynul. Aktivita (Get) posúva lastActivity (sliding).
func TestSession_IdleExpiry(t *testing.T) {
	s, set := newSessionTestStore()
	id, _ := s.Mint(testIdentity(LevelViewer), "i", "a", "r")

	// tesne pred idle (base + 29 min) — stále platí
	set(base.Add(29 * time.Minute))
	if _, ok := s.Get(id); !ok {
		t.Fatal("pred idle timeout: Get = false, očakávame true")
	}
	// Get refreshne lastActivity na teraz (29 min); ďalších 29 min = stále OK
	// (sliding window, nie fixed od mintu).
	set(base.Add(58 * time.Minute))
	if _, ok := s.Get(id); !ok {
		t.Fatal("po sliding idle refresh: Get = false, očakávame true")
	}
	// za idle bez aktivity (58 min + 31 min = 89 min od mintu, 31 min od
	// poslednej aktivity) — expirované.
	set(base.Add(89 * time.Minute))
	if _, ok := s.Get(id); ok {
		t.Fatal("za idle timeout: Get = true, očakávame false (idle expirácia)")
	}
}

// Absolute TTL: sedenie padne po SessionAbsoluteTTL od mintu, aj keď bola aktivita
// neustála (idle sa resetuje každým Get, takže idle nikdy nevyprší pod 8 h).
func TestSession_AbsoluteTTL(t *testing.T) {
	s, set := newSessionTestStore()
	id, _ := s.Mint(testIdentity(LevelViewer), "i", "a", "r")

	// neustála aktivita: Get každých 20 min (< SessionIdleTimeout) až tesne pred
	// absolute TTL — lastActivity ostáva čerstvá, takže sedenie padne až na
	// absolute hranicu, nie na idle (dôkaz že absolute TTL je nezávislý strop).
	for d := 20 * time.Minute; d < 8*time.Hour-time.Minute; d += 20 * time.Minute {
		set(base.Add(d))
		if _, ok := s.Get(id); !ok {
			t.Fatalf("počas aktivity (t=base+%v): Get = false, očakávame true", d)
		}
	}
	// tesne pred absolute TTL (posledná aktivita obnovila lastActivity) — stále platí
	set(base.Add(8*time.Hour - time.Second))
	if _, ok := s.Get(id); !ok {
		t.Fatal("tesne pred absolute TTL (s aktivitou): Get = false, očakávame true")
	}
	// za absolute TTL — padne (idle by nevypršal: posledná aktivita bola 1 s pred
	// hranicou; `.After` je ostré, takže expirácia je až tesne ZA expiresAt).
	set(base.Add(8*time.Hour + time.Second))
	if _, ok := s.Get(id); ok {
		t.Fatal("za absolute TTL: Get = true, očakávame false (absolútna expirácia)")
	}
}

// Destroy revokuje sedenie; druhý Get = false, druhý Destroy = no-op (idempotentné).
func TestSession_Destroy(t *testing.T) {
	s, _ := newSessionTestStore()
	id, _ := s.Mint(testIdentity(LevelViewer), "i", "a", "r")
	if _, ok := s.Get(id); !ok {
		t.Fatal("pred Destroy: Get = false")
	}
	s.Destroy(id)
	if _, ok := s.Get(id); ok {
		t.Fatal("po Destroy: Get = true, očakávame false")
	}
	s.Destroy(id) // druhýkrát = no-op, bez panic
	if s.Count() != 0 {
		t.Errorf("Count po Destroy = %d, očakávame 0", s.Count())
	}
}

// Neznáme / prázdne ID ⇒ Get false (bez panic), Destroy no-op.
func TestSession_UnknownID(t *testing.T) {
	s, _ := newSessionTestStore()
	if _, ok := s.Get("deadbeef"); ok {
		t.Error("Get(neznáme) = true, očakávame false")
	}
	if _, ok := s.Get(""); ok {
		t.Error("Get(\"\") = true, očakávame false")
	}
	s.Destroy("") // no-op
	if s.Count() != 0 {
		t.Errorf("Count = %d, očakávame 0", s.Count())
	}
}

// Mint generuje unikátne opaque ID aj pri veľkom počte volaní (kolízna poistka).
func TestSession_MintUnique(t *testing.T) {
	s, _ := newSessionTestStore()
	seen := make(map[string]bool)
	const n = 2000
	for i := 0; i < n; i++ {
		id, err := s.Mint(testIdentity(LevelViewer), "i", "a", "r")
		if err != nil {
			t.Fatalf("Mint zlyhal pri %d: %v", i, err)
		}
		if seen[id] {
			t.Fatalf("duplicitné session ID po %d mintoch", i)
		}
		seen[id] = true
	}
}

// newSessionID vracia lowercase hex, dĺžka 32 znakov (16 B).
func TestSession_NewIDShape(t *testing.T) {
	for i := 0; i < 100; i++ {
		id, err := newSessionID()
		if err != nil {
			t.Fatalf("newSessionID zlyhalo: %v", err)
		}
		if len(id) != 32 {
			t.Errorf("id dĺžka = %d, očakávame 32 (16 B hex)", len(id))
		}
		for _, c := range id {
			if c < '0' || c > '9' && c < 'a' || c > 'f' {
				t.Errorf("id %q: nekanonický hex znak %q", id, c)
			}
		}
	}
}

// Evikcia: po prekročení sessionMaxCount sa vyhodí najstaršie sedenie (FIFO
// podľa createdAt). Store drží presne sessionMaxCount záznamov.
func TestSession_Eviction(t *testing.T) {
	s, set := newSessionTestStore()
	firstID, _ := s.Mint(testIdentity(LevelViewer), "i", "a", "r") // najstarší: createdAt = base
	// naplníme na sessionMaxCount + 1, každý o krok neskôr (rôzne createdAt ⇒
	// FIFO deterministické; inak by mapa s rovnakými createdAt evikovala náhodne).
	set(base.Add(time.Minute))
	for i := 0; i < sessionMaxCount; i++ {
		if _, err := s.Mint(testIdentity(LevelViewer), "i", "a", "r"); err != nil {
			t.Fatalf("Mint zlyhal: %v", err)
		}
	}
	if got := s.Count(); got != sessionMaxCount {
		t.Fatalf("Count = %d, očakávame %d (evikcia prekročenia)", got, sessionMaxCount)
	}
	// najstarší (firstID, createdAt = base) bol evikovaný ⇒ Get = false
	if _, ok := s.Get(firstID); ok {
		t.Fatal("najstaršie sedenie nebolo evikované po prekročení sessionMaxCount")
	}
}

// SessionMiddleware: platná cookie ⇒ injectne identitu do identityKey{}
// (IdentityFrom ju číta), lastActivity sa refreshne.
func TestSession_MiddlewareInjectsIdentity(t *testing.T) {
	s, _ := newSessionTestStore()
	id, _ := s.Mint(testIdentity(LevelEditor), "i", "a", "r")

	var gotLevel RoleLevel
	var gotSubject string
	h := s.SessionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := IdentityFrom(r.Context())
		gotLevel = got.Level
		gotSubject = got.Subject
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: id})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("kód = %d, očakávame 200", rec.Code)
	}
	if gotLevel != LevelEditor {
		t.Errorf("úroveň z cookie sedenia = %v, očakávame editor", gotLevel)
	}
	if gotSubject != "user-a" {
		t.Errorf("subject z cookie sedenia = %q, očakávame user-a", gotSubject)
	}
}

// SessionMiddleware: neznáma cookie ⇒ pokračuje ako guest (zero identity,
// LevelGuest, prázdny subject), handler dostane pôvodný context.
func TestSession_MiddlewareGuest(t *testing.T) {
	s, _ := newSessionTestStore()
	h := s.SessionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := IdentityFrom(r.Context())
		if got.Level != LevelGuest {
			t.Errorf("úroveň bez sedenia = %v, očakávame guest", got.Level)
		}
		if got.Subject != "" {
			t.Errorf("subject bez sedenia = %q, očakávame prázdne", got.Subject)
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "deadbeef"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("kód = %d, očakávame 200 (guest pokračuje)", rec.Code)
	}
}

// SessionMiddleware: žiadna cookie ⇒ guest, handler beží.
func TestSession_MiddlewareNoCookie(t *testing.T) {
	s, _ := newSessionTestStore()
	ran := false
	h := s.SessionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran = true
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !ran {
		t.Fatal("handler nebežal bez cookie (guest mal pokračovať)")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
