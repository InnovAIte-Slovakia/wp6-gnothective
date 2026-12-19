// HMAC-podpísaný kľúčový kurzor — platforma stránkovania (S6, requirement
// „kurzor viaže filter + sort + pozíciu").
//
// Prečo podpis (a nie len base64): kurzor je JEDINÝ stav, ktorý si konzument
// nesie medzi stranami. Nepodpísaný kurzor je vstup, ktorým klient mení svoju
// stránkovaciu pozíciu a — horšie — omylom aj filter: agent, ktorý si kurzor
// poskladá sám, dostane buď duplikáty, alebo zmes dvoch filtrov bez toho, že
// by mu to niekto povedal. Podpis mení obe na odmietnutú požiadavku.
//
// Formát tokenu: base64url( payload || HMAC-SHA256(key, payload) ), kde
// payload je kanonicky kompaktný JSON {v,last,fp}. RawURLEncoding BEZ paddingu
// — kurzor putuje URL bez percent-encodovania. Padding (znak „=") sa
// NETOLERUJE: tolerancia by bol druhý parser toho istého poľa a dva tvary
// tokenu sú začiatok format-driftu (pôvodná tolerantná cesta
// decodePaddedURLBase64 bola mŕtvy kód starého nepodpísaného kurzora,
// zrušený rozsahom S6).
//
// Verzia `v` je súčasťou payloadu, teda aj podpisu: konzumentovi, ktorému
// sa zmení formát, padne 400 (nie tiché prečítanie starých polí).
//
// `fp` (odtlačok) je reťazec, ktorého kanonickú podobu skladá VOLAJÚCI
// handler — cursormac nepozná doménu flowov ani anomálií. viaže
// kurzor na filter + sort + pozíciu; fp je táto väzba. Zmena filtrov/sortu so
// starým kurzorom sa odmieta iným hintom, aby agent vedel, ČO má opraviť
// (restart na strane 1), a nie len to, že niečo nesedí.
//
// Kľúč: server field cursorKey, nasadenie výhradne cez WithCursorHMACKey.
// Prázdny kľúč NIE JE režim „nepodpisovať" — kurzorový handler s ním odpovie
// 500 (kultúra fail-fast requirement; analógia s /metrics v server.go: nil handler
// sa neregistruje, lebo otvorená chyba je poctivejšia ako tichá illúzia).
// Signing key teda nemôže byť zabudnutá: bez nej endpoint nespaginuje ticho.
//
// Porovnanie tagu je hmac.Equal (konštantný čas). Vlastné `==` by z
// porovnávania HMAC tagu spravilo časovo merateľný kanál; konštantný čas je
// tu spravidla lacný a nemá dôvod ho nepoužiť.
package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// cursorVersion — jediná platná verzia payloadu. Zvyšuje sa pri zmene
// štruktúry (nie pri zmene textu hintov); staršia verzia = errBadCursor.
const cursorVersion = 1

// errBadCursor — jedna trieda odmietnutia kurzora (neplatný podpis, neplatné
// base64, skrátený token, neznáma verzia). Handler na ňu reaguje 400 s jediným
// hintom: „použi next_cursor z predchádzajúcej odpovede". Detaily sa navonok
// nelíšia, aby sa z odpovede nedala odvodiť vlastnosť kľúča ani presný dôvod
// zamietnutia (informačná hodnota pre útočníka).
var errBadCursor = errors.New("cursor is not a valid signed cursor")

// errCursorScope — kurzor je podpisovo v poriadku, ale patrí INEJ kombinácii
// filter + sort (fp nesedí). errors.Is(err, errBadCursor) je zároveň TRUE:
// obe sú tá istá HTTP trieda (400), líšia sa len hintom.
var errCursorScope = errors.New("cursor was issued for a different filter or sort")

// errCursorKeyMissing — server nemá signing key. Nie je to chyba konzumenta:
// handler z toho MUSÍ ísť na 500 (nie 400, nie tichý nepodpísaný režim).
var errCursorKeyMissing = errors.New("api: cursor signing key is not configured")

// cursorPayload — kanonicky kompaktný JSON (v, last, fp). Poradie polí je
// poradie deklarácie: json.Marshal ho generuje deterministicky a to je
// kanonický tvar, nad ktorým sa počíta podpis. Dekódovaný payload sa
// NEMARŠUJE znovu — porovnáva sa podpis nad originálnymi bajtami.
type cursorPayload struct {
	V    int    `json:"v"`
	Last string `json:"last"`
	FP   string `json:"fp"`
}

// WithCursorHMACKey — nasadí signing key pre podpisované kurzory (S6).
//
// Podpis NewServer NEMENÍ: kľúč je voliteľná súčasť montáže, lebo minimálna
// binárka bez kurzorových endpointov (CI brána ci/openapi-validate) ho
// nepotrebuje. Žiadna povinnosť tu nie je tichá: kurzorový handler s prázdym
// kľúčom odpovie 500 (cursorGuard), takže zabudnutie nie je illúzia.
func WithCursorHMACKey(key []byte) ServerOption {
	return func(s *Server) { s.cursorKey = key }
}

// cursorGuard — LOUD brána kurzorového handlera. Vráti false, ak handler MUSÍ
// okamžite skončiť 500 problémom (bez podpisového kľúča sa nespaginuje).
//
// Kultúra: requirement fail-fast. Klient sa tu sám neopraví — chyba je na strane
// servera, preto 500 a ani slovo o cursor parameteri ako o „neplatnom vstupe".
func (s *Server) cursorGuard(w http.ResponseWriter) bool {
	if len(s.cursorKey) > 0 {
		return true
	}
	writeCursorKeyMissing(w)
	return false
}

// writeCursorKeyMissing — jediné miesto, kde sa píše 500 o chýbajúcom kľúči.
// Text menuje PREMENNÚ, nikdy jej hodnotu (§4.4, AGENTS.md — secret sa
// nevypisuje ani vtedy, keby bola chyba len „premenovaná").
func writeCursorKeyMissing(w http.ResponseWriter) {
	writeProblem(w, http.StatusInternalServerError, "server misconfiguration",
		"cursor signing key required (GNOT_CURSOR_HMAC_KEY)", nil)
}

// encodeCursor — pozícia + odtlačok → podpísaný token. `last` je kanonická
// kľúčová pozícia (pre flows lowercase meno flowu); normalizáciu robí
// volajúci, cursormac ju neupravuje — inak by sa kanonizácia rozpadla na dvoch.
func (s *Server) encodeCursor(last, fp string) (string, error) {
	if len(s.cursorKey) == 0 {
		return "", errCursorKeyMissing
	}
	payload, err := json.Marshal(cursorPayload{V: cursorVersion, Last: last, FP: fp})
	if err != nil {
		// Štrukturálne neenkódovateľné pole = programová chyba, nie vstup.
		return "", fmt.Errorf("api: cursor payload: %w", err)
	}
	tok := make([]byte, 0, len(payload)+sha256.Size)
	tok = append(tok, payload...)
	tok = append(tok, hmacCursor(s.cursorKey, payload)...)
	return base64.RawURLEncoding.EncodeToString(tok), nil
}

// decodeCursor — token → kľúčová pozícia. Prázdny vstup = žiadny kurzor
// (začiatok zoznamu, nie chyba). Neplatná hodnota = CHYBA, nikdy tichý reset
// na začiatok: agent by bez varovania dostal duplikáty prvej strany.
// `fp` MUSÍ sedieť, inak errCursorScope.
//
// Poradie je zámerne „podpis skôr než obsah": najprv overujeme, že sme
// nepočítali s bajtmi, ktoré si zvolil klient (verzia aj fp sa overujú až po
// podpise, inak by z nich bol orákulum).
func (s *Server) decodeCursor(raw, fp string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(s.cursorKey) == 0 {
		return "", errCursorKeyMissing
	}
	body, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", badCursor(err)
	}
	if len(body) <= sha256.Size {
		// Token bez payloadu (alebo len payload bez tagu) — nedá sa overiť.
		return "", errBadCursor
	}
	payload, sig := body[:len(body)-sha256.Size], body[len(body)-sha256.Size:]
	if !hmac.Equal(sig, hmacCursor(s.cursorKey, payload)) {
		return "", errBadCursor
	}

	var p cursorPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", badCursor(err)
	}
	if p.V != cursorVersion {
		return "", errBadCursor
	}
	if p.FP != fp {
		return "", fmt.Errorf("%w: %w", errBadCursor, errCursorScope)
	}
	return p.Last, nil
}

// badCursor — zjednotená chyba „toto nie je platný podpisový kurzor".
// Príčina zo stdlibu sa zachováva pre logy a diagnostiku testov, navonok
// domino je vždy errBadCursor (jedna HTTP trieda, jeden hint).
func badCursor(cause error) error {
	return fmt.Errorf("%w: %w", errBadCursor, cause)
}

// hmacCursor — HMAC-SHA256 tag nad payloadom. sha256.Size je jeho dĺžka,
// preto decode vie bez ďalšieho kontextu rozrezať payload || tag.
func hmacCursor(key, payload []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(payload)
	return m.Sum(nil)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
