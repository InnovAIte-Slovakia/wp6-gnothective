// Session úložisko + middleware pre GUI (requirement
// §2.7.5 + §4.4 „server-side session httpOnly cookie + refresh token
// server-side").
//
// Prečo táto vrstva existuje: GUI je tenký HTMX klient (§2.7.5), ktorý
// NIKDY nedrží token v browser storage — miesto toho sa po PKCE logine
// (gui_login.go) vytvorí server-side sedenie a do browsera ide len krátky
// httpOnly cookie identifikátor. Tokeny (id/access/refresh) ostávajú výlučne
// na serveri (frozen-spec: token nikdy v browser storage), čím sa odstráni
// XSS exfiltračný povrch.
//
// ÚLOŽISKO JE IN-MEMORY (frozen_spec_v2 D2 rovnaký precedens ako
// StreamTicketStore, requirement): žiadna DB migrácia, sedenie žije len v procese.
// Single-replica v1 (F-911) toto zámerne stačí; perzistencia by bola nová
// závislosť mimo rozsah tejto úlohy. ŽIADNA nová env premenná (rule 1)
// parametre sedenia sú konštanty s normatívnym komentárom, nie config.
//
// VRSTVENIE (§4.5): táto vrstva je čistá dátová štruktúra + middleware.
// Middleware montuje overenú identitu do TOHO ISTÉHO identityKey{} (auth.go),
// takže IdentityFrom/identityFromRequest/audit (idempotency.go, audit.go)
// fungujú nezmenene — GUI sedenie je len iný ZDROJ identity než Bearer token,
// nie nová identita (rovnaký princíp ako stream.go S3 subject swap).
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	// SessionAbsoluteTTL — maximálna životnosť sedenia od mintu po expiráciu.
	// Nie je to ladenie: horná hranica životnosti access tokenu v realme (~8 h
	// pre dlhé sedenia, „TTL 45 min" je pre stream-lístok, nie pre
	// GUI sedenie) a §4.4 vyžaduje aby sedenie neprežilo platnosť tokenov, ktoré
	// drží server-side. 8 h pokrýva celý pracovný deň aj s rezervou; po nej je
	// divák poslaný späť na /login (tichá re-auth, nie lámajúca chyba).
	SessionAbsoluteTTL = 8 * time.Hour

	// SessionIdleTimeout — idle expirácia: ak divák neurobí request dlhšie než
	// toto okno, sedenie expiruje aj keď absolute TTL ešte neuplynul
	// §4.4 „idle session"). 30 min = bežná medzera aktivity v dashboard-e;
	// každá interakcia (HTMX request) posúva lastActivity (sliding window).
	SessionIdleTimeout = 30 * time.Minute

	// sessionMaxCount — strop sedení v úložisku. Nie je to ladenie: ochrana
	// proti neviazanému rastu in-memory mapy pri dlhom behu binárky bez
	// perzistentnej evikcie (single-replica v1). Po prekročení sa evikuje
	// NAJSTARŠIE sedenie podľa createdAt (FIFO), nie podľa aktivity — zámerne
	// jednoduché a deterministické (analogické poistky ako streamTicketMaxMint
	// Attempts precedent). 1024 sedení = stovky aktívnych divákov s rezervou; prekročenie
	// v produkcii by znamenalo buď attack, alebo chybu nasadenia (hlasné cez
	// count, nie tichý drop).
	sessionMaxCount = 1024

	// sessionIDBytes — dĺžka session ID v bajtoch (16 = 128 bitov náhodnosti
	// z crypto/rand). Kolízia je prakticky vylúčená; dostatočná entropia na to,
	// aby cookie identifikátor nebol uhádnuteľný (CWE-330, httpOnly session).
	sessionIDBytes = 16

	// sessionCookieName — meno httpOnly cookie (kanonické, prefix služby).
	// Hodnota cookie = session ID (opaque), NIE token: do browsera ide len
	// identifikátor, tokeny ostávajú server-side (frozen-spec).
	sessionCookieName = "gnothective_gui_session"
)

// session — vnútorný záznam sedenia. Tokeny (id/access/refresh) sú držané
// VÝHRADNE tu, na serveri; do cookie sa dostane iba opaque ID (session.id).
// expiresAt = absolute TTL (od Mint), lastActivity = sliding idle okno.
type session struct {
	id           string
	subject      string
	email        string
	level        RoleLevel
	idToken      string
	accessToken  string
	refreshToken string
	createdAt    time.Time
	expiresAt    time.Time
	lastActivity time.Time
}

// SessionStore — in-memory úložisko GUI sedení. Tvarom zrkadlí StreamTicketStore
// (RWMutex, injectnuteľný clock nil=time.Now, opaque crypto/rand ID, TTL
// konštanty) — rovnaká kultúra D2.
//
// PREČO sync.RWMutex: GUI obsluhuje viac divákov SÚČASNE (každý HTMX request beží
// vo vlastnej gorutine a volá Get nad zdieľaným úložiskom) a Mint prichádza z
// callback cesty. Bez zámku by konkurenčný zápis (Mint/evikcia) spôsobil
// „concurrent map writes" panic. Zámok zároveň garantuje atomicitu evikcie a
// single-writer lastActivity refresh.
type SessionStore struct {
	mu       sync.RWMutex
	now      func() time.Time // vkladateľné hodiny (testy posúvajú čas bez čakania)
	sessions map[string]*session
}

// NewSessionStore — zostaví prázdne úložisko. now = vkladateľné hodiny;
// nil = produkčný čas (time.Now), testy vkladajú pevný časový základ.
func NewSessionStore(now func() time.Time) *SessionStore {
	if now == nil {
		now = time.Now
	}
	return &SessionStore{
		now:      now,
		sessions: make(map[string]*session),
	}
}

// Mint — vytvorí server-side sedenie z overenej GUI identity + tokenov a vráti
// jeho opaque ID. Návratové ID sa používa VERBATIM ako hodnota httpOnly cookie
// (sessionCookieName) — do browsera ide len tento identifikátor, tokeny ostávajú
// server-side (frozen-spec: token nikdy v browser storage).
//
// KOLÍZNA POISTKA: ID sa generuje z crypto/rand (128 bitov). Nulové riziko
// kolízie je ošetrené opakovaným generovaním; ak by kolízilo opakovane
// (prakticky nemožné), vráti chybu namiesto tichej kolízie dvoch sedení pod
// jedným ID (CWE-330, single-owner invariant).
func (s *SessionStore) Mint(idt *identity, idToken, accessToken, refreshToken string) (string, error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for attempt := 0; attempt < 100; attempt++ {
		id, err := newSessionID()
		if err != nil {
			return "", err
		}
		if _, exists := s.sessions[id]; exists {
			continue
		}
		s.sessions[id] = &session{
			id:           id,
			subject:      idt.Subject,
			email:        idt.Email,
			level:        idt.Level,
			idToken:      idToken,
			accessToken:  accessToken,
			refreshToken: refreshToken,
			createdAt:    now,
			expiresAt:    now.Add(SessionAbsoluteTTL),
			lastActivity: now,
		}
		s.evictOldestLocked()
		return id, nil
	}
	return "", fmt.Errorf("api: session: nepodarilo sa vygenerovať unikátne ID po 100 pokusoch")
}

// Get — vráti sedenie podľa ID, alebo (zero session, false) ak neexistuje /
// expirovalo. Kontroluje OBE hranice: absolute TTL (now > expiresAt) aj idle
// (now - lastActivity > SessionIdleTimeout). Pri platnom sedení POSUNIE
// lastActivity (sliding idle okno, §4.4) — každý request teda predlžuje
// idle životnosť, kým absolute TTL ostáva pevná.
func (s *SessionStore) Get(id string) (session, bool) {
	if id == "" {
		return session{}, false
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.sessions[id]
	if !ok {
		return session{}, false
	}
	if now.After(rec.expiresAt) {
		delete(s.sessions, id)
		return session{}, false
	}
	if now.Sub(rec.lastActivity) > SessionIdleTimeout {
		delete(s.sessions, id)
		return session{}, false
	}
	rec.lastActivity = now
	return *rec, true
}

// Destroy — revokuje sedenie (logout, §4.4). Neznáme ID = no-op
// (idempotentné mazanie; rovnaký princíp ako single-use revokácia lístka).
func (s *SessionStore) Destroy(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, id)
}

// Count — počet aktívnych sedení (unit testy evikcie; nie hot-path API).
func (s *SessionStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}

// evictOldestLocked — prekročenie sessionMaxCount ⇒ evikcia najstaršieho
// sedenia (FIFO podľa createdAt). Volá sa POD zámkom po každom Mint; ak je
// sedení menej než strop, je no-op. Deterministická (analogická poistka ako
// streamTicketMaxMintAttempts), nie ladenie kapacity.
func (s *SessionStore) evictOldestLocked() {
	if len(s.sessions) <= sessionMaxCount {
		return
	}
	var oldestID string
	var oldest time.Time
	for id, rec := range s.sessions {
		if oldestID == "" || rec.createdAt.Before(oldest) {
			oldestID = id
			oldest = rec.createdAt
		}
	}
	if oldestID != "" {
		delete(s.sessions, oldestID)
	}
}

// newSessionID — opaque session ID: 16 náhodných bajtov z crypto/rand →
// lowercase hex (32 znakov). Čistá náhoda, nie časovo-usporiadateľné: sedenie
// nepotrebuje chronologické ID, viazacia informácia je v zázname.
func newSessionID() (string, error) {
	var b [sessionIDBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand zlyhanie = nepokračovateľný stav; žiadne deterministické
		// fallback ID (to by rozbilo single-owner invariant kolíziou kľúča).
		return "", fmt.Errorf("api: session crypto/rand zlyhalo: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// SessionMiddleware — chi-kompatibilný middleware: prečíta httpOnly cookie
// (sessionCookieName), vyhľadá sedenie v store a pri platnom sedení injektuje
// overenú identitu do TOHO ISTÉHO identityKey{} (auth.go) — IdentityFrom/
// identityFromRequest/audit tak fungujú nezmenene. Cookie atribúty: httpOnly
// (XSS ochrana), SameSite=Lax, Path=/, Secure=TRUE natvrdo (bez podmienky
// — statická garancia, O3/#119; deriváciu schémy rieši scheme() v gui_login.go
// pre redirect_uri, nie cookie). Pri chýbajúcom/neplatnom sedení pokračuje ako guest (zero
// identity) — handler si ošetrí redirect na /login (handler-level, nie tu).
func (s *SessionStore) SessionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookieName)
		if err == nil && c != nil {
			if rec, ok := s.Get(c.Value); ok {
				id := identity{
					Subject: rec.subject,
					Email:   rec.email,
					Level:   rec.level,
				}
				ctx := context.WithValue(r.Context(), identityKey{}, id)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}
		// guest: pokračujeme s pôvodným contextom (IdentityFrom vráti zero
		// identity = LevelGuest), handler rieši redirect na /login sám.
		next.ServeHTTP(w, r)
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
