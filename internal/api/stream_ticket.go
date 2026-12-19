// Jednorázové stream-lístky pre SSE endpoint (requirement
// §2.7.3c „jednorázový stream ticket", C3:899 + SD-05 normatívne).
//
// Prečo táto vrstva existuje: SSE prúd (stream.go, S2) sa pripája k živému
// priebehu investigácie, no skutočná autentifikácia diváka príde až s requirement.
// Dovtedy kontrakt vyžaduje pred-auth — klient si vopred vyžiada jednorázový
// lístok (Mint) a pri otvorení prúdu ho predloží (Consume). Lístok je viazaný
// na konkrétnu investigáciu aj subjekt (frozen_spec_v2 D2), takže ho nemožno
// preniesť na iný cieľ ani iného diváka (AK2: krížové použitie = zamietnutie).
//
// ÚLOŽISKO JE IN-MEMORY (frozen_spec_v2 D2, drift fix): žiadna DB
// migrácia, lístok žije len v procese, expiruje po TTL a po úspešnej konzumácii
// sa revokuje (single-use). To zámerne stačí — lístok je krátkožijúci pre-auth
// token, nie perzistentný artefakt; jeho jediná úloha je preniesť overený
// zámer z mint-miesta na otvorenie prúdu.
//
// VRSTVENIE (§4.5): táto služba je čistá dátová štruktúra bez HTTP.
// Výsledok Consume (ConsumeOutcome) mapuje na HTTP kódy až S2 handler
// (401 = chýbajúci/neplatný, 410 = použitý/expirovaný/krížový) — rovnaký
// režim ako identita chýb sídli v domain a api ju len prekladá (flowack.go).
package api

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

const (
	// StreamTicketTTL — životnosť lístka od mintu po expiráciu. Nie je to
	// ladenie: je to hodnota napísaná v norme („TTL 45 min"
	// frozen_spec_v2 D2). SSE čakanie na verdikt je max ~40 min (§2.7.3b
	// polling kontrakt), takže 45 min pokrýva celý životný cyklus investigácie
	// aj s rezervou na reconnect.
	StreamTicketTTL = 45 * time.Minute

	// streamTicketMaxMintAttempts — strop pokusov o unikátne ID. UUID má 122
	// bitov náhodnosti, takže kolízia je prakticky vylúčená; strop je poistka
	// proti nepokračovateľnému stavu, nie bežná cesta.
	streamTicketMaxMintAttempts = 100
)

// ConsumeOutcome — výsledok predloženia lístka. Caller (S2 handler) mapuje
// túto štvoricu na HTTP kódy; táto vrstva HTTP nepozná (single-responsibility,
// rovnaký princíp ako domain sentinel chyby vo flowack.go).
type ConsumeOutcome uint8

const (
	// ConsumeOK — lístok platný, viazaný na túto investigáciu aj subjekt;
	// konzumácia ho REVOKUJE (single-use, §2.7.3c).
	ConsumeOK ConsumeOutcome = iota
	// ConsumeNotFound — lístok neexistuje (neznámy, prázdny alebo už použitý).
	ConsumeNotFound
	// ConsumeExpired — lístok existoval, ale prekročil StreamTicketTTL.
	ConsumeExpired
	// ConsumeCrossBound — lístok platný časovo, no viazaný na INÚ investigáciu
	// alebo INÝ subjekt, než akú predkladá caller (AK2). Lístok sa NERevokuje:
	// zlomyseľný/omylný divák nesmie spáliť lístok legitímnemu držiteľovi.
	ConsumeCrossBound
)

// String — stabilný reťazec triedy chyby pre logy/testy; nie je to HTTP status
// ani RFC 9457 type (to zostáva na calleri).
func (o ConsumeOutcome) String() string {
	switch o {
	case ConsumeOK:
		return "ok"
	case ConsumeNotFound:
		return "not-found"
	case ConsumeExpired:
		return "expired"
	case ConsumeCrossBound:
		return "cross-bound"
	default:
		return "unknown"
	}
}

// ticketRecord — vnútorný záznam lístka. Viaže investigáciu aj subjekt v čase
// mintu (frozen_spec_v2 D2), takže Consume vie odhaliť krížové použitie.
type ticketRecord struct {
	investigationID string
	subject         string
	expiresAt       time.Time
}

// StreamTicketStore — in-memory single-use úložisko stream-lístkov.
//
// PREČO sync.RWMutex: SSE endpointy obsluhujú viac klientov SÚČASNE (každý
// pripojený divák beží vo vlastnej gorutine a volá Consume nad zdieľaným
// úložiskom) a Mint prichádza z inej cesty než Consume. Bez zámku by konkurenčný
// zápis do mapy (revokácia pri konzumácii) spôsobil „concurrent map
// writes" panic (Go mapy nie sú safe pre súbežný zápis). Zámok zároveň garantuje
// atomicitu single-use revokácie: kontrola platnosti + zmazanie sa deje pod
// jedným zámkom, takže dva súbežné Consume toho istého lístka nikdy nedostanú
// obe ConsumeOK (jeden vyhrá, druhý dostane NotFound).
type StreamTicketStore struct {
	mu      sync.RWMutex
	now     func() time.Time        // vkladateľné hodiny (testy posúvajú čas bez čakania)
	ttl     time.Duration           // životnosť lístka; default StreamTicketTTL
	tickets map[string]ticketRecord // ticket UUID → záznam; prístup len pod mu
}

// NewStreamTicketStore — zostaví prázdne úložisko. now = vkladateľné hodiny;
// nil = produkčný čas (time.Now), testy vkladajú pevný časový základ.
func NewStreamTicketStore(now func() time.Time) *StreamTicketStore {
	if now == nil {
		now = time.Now
	}
	return &StreamTicketStore{
		now:     now,
		ttl:     StreamTicketTTL,
		tickets: make(map[string]ticketRecord),
	}
}

// Mint — vytvorí jednorázový lístok viazaný na investigationID + subject a
// vráti jeho nečitateľné (opaque) UUID (kanonický lowercase text). Lístok začína platiť
// okamžite a expiruje po StreamTicketTTL.
//
// NÁVRAT: čistý reťazec (opaque UUID), nie štruktúra — caller si drží len token,
// záznam ostáva internal (S2 pracuje v tomto balíku, nepotrebuje polia).
//
// KOLÍZNA POISTKA: UUID sa generuje z crypto/rand (122 bitov náhodnosti). Nulové
// riziko kolízie je ošetrené opakovaným generovaním až po streamTicketMaxMintAttempts;
// ak by všetkých 100 po sebe kolízlo (prakticky nemožné), vráti chybu namiesto
// tichej kolízie dvoch lístkov pod jedným ID (CWE-330, single-use invariant).
func (m *StreamTicketStore) Mint(investigationID, subject string) (string, error) {
	for attempt := 0; attempt < streamTicketMaxMintAttempts; attempt++ {
		id, err := newStreamTicketID()
		if err != nil {
			return "", err
		}
		m.mu.Lock()
		_, collides := m.tickets[id]
		if !collides {
			m.tickets[id] = ticketRecord{
				investigationID: investigationID,
				subject:         subject,
				expiresAt:       m.now().Add(m.ttl),
			}
			m.mu.Unlock()
			return id, nil
		}
		m.mu.Unlock()
	}
	return "", fmt.Errorf("api: stream ticket: nepodarilo sa vygenerovať unikátne UUID po %d pokusoch", streamTicketMaxMintAttempts)
}

// Consume — predloží lístok proti nárokovanej investigácii a subjektu.
//
// Poradie kontrol (každá pod zámkom, single-use revokácia je atomická):
//  1. neznámy lístok → ConsumeNotFound (aj prázdny reťazec);
//  2. expirovaný lístok → ConsumeExpired (a jeho opportunistická revokácia —
//     mŕtvy lístok sa už nikdy neoverí, takže zmazanie nemení budúci výsledok);
//  3. krížová väzba (iný investigationID alebo iný subject) → ConsumeCrossBound
//     (lístok zostáva platný pre správneho držiteľa);
//  4. inak → ConsumeOK a lístok sa REVOKUJE (single-use, §2.7.3c).
func (m *StreamTicketStore) Consume(ticket, investigationID, subject string) ConsumeOutcome {
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.tickets[ticket]
	if !ok {
		return ConsumeNotFound
	}
	if m.now().After(rec.expiresAt) {
		delete(m.tickets, ticket)
		return ConsumeExpired
	}
	if rec.investigationID != investigationID || rec.subject != subject {
		return ConsumeCrossBound
	}
	delete(m.tickets, ticket)
	return ConsumeOK
}

// newStreamTicketID — nečitateľné (opaque) UUIDv4 (čistá náhoda, nie časovo-usporiadateľné:
// lístok nepotrebuje chronologické ID, viazacia informácia je v zázname, nie v tokene).
// 16 náhodných bajtov z crypto/rand, RFC 9562 version/variant bity.
func newStreamTicketID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand zlyhanie = nepokračovateľný stav; žiadne deterministické
		// fallback ID (to by rozbilo single-use invariant kolíziou kľúča).
		return "", fmt.Errorf("api: stream ticket crypto/rand zlyhalo: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant RFC 4122/9562
	return encodeStreamTicketUUID(b), nil
}

// encodeStreamTicketUUID — 16 bajtov → kanonický lowercase UUID text (8-4-4-4-12),
// rovnaký tvar ako kanonický text UUID inde v api vrstve (readhandlers.isCanonicalUUIDText).
func encodeStreamTicketUUID(b [16]byte) string {
	// RFC 9562 layout: 5 hex skupín oddelených pomlčkami (8-4-4-4-12 znakov =
	// 4-2-2-2-6 bajtov). hex.Encode píše lowercase, takže výsledok je kanonický.
	var dst [36]byte
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst[:])
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
