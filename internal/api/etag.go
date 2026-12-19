// Strong ETag helper — RFC 7232 (requirement D13).
//
// D13 viaže: ETag je NA všetkých 12 GET ops a 304 MUSÍ zopakovať ETag
// hlavičku s prázdnym telom. Toto sú jediné dve HTTP veci, ktoré helper
// garantuje; zvyšok (aký obsah kŕmi validátor) skladá volajúci handler —
// presne ako pri fp kurzora (cursormac.go: odtlačok skladá VOLAJÚCI,
// primitívum nepozná doménu).
//
// Silný validátor, žiadny W/ slabý prefix: služba SLABÝ validátor nikdy
// nevysielá, preto ho ani neprijíma — prijímať ho by znamenalo parsovať a
// porovnávať tvar, ktorý nevieme vyprodukovať (round-trip, ktorý nedefinujeme).
// Klientský token s „W/" sa preto ZÁMERNE nezhoduje (nie 400 — If-None-Match
// s neznámym tokenom je pre GET bežná cesta „nie je match", 200 s telom).
//
// Bez hodín: helper sa nedotýka času (validátor je obsahový hash — D13
// menovanie vstupov: E-01 row, E-02 last_seen, E-04 state hash, snapshot,
// E-10 row/expires_at, stats obsah). pitfall note (injectable Now) tu preto
// nie je čo riešiť — čas vstupuje jedine cez obsah, ktorý mu volajúci dá.
//
// Framing častí: pri hashovaní sa časti nesklepia priamo (concat by bol
// nejednoznačný: „ab"+"c" = „a"+"bc" — dva rôzne ETag vstupy by zdieľali
// validátor). Dĺžkový prefix robí zo sekvencie injectívne kódovanie.
//
// RFC 7232 §2.3 (list v If-None-Match): tokeny oddelené čiarkou; „*" sedí na
// ktorúkoľvek entitu. Naše validátory neobsahujú čiarky (hex v úvodzovkách),
// preto je delenie po čiarse bezpečné bez cite-parsingovej algebry.
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
)

// etagHeaderName — jediná konštanta názvu hlavičky (Set-cesty tu, nie
// literály na štyroch miestach).
const etagHeaderName = "ETag"

// weakValidatorPrefix — RFC 7232 slabý validátor. Server ho NEVYSIELA a
// NEPRIJÍMA (match s ním je vždy false) — hlavička súboru.
const weakValidatorPrefix = "W/"

// computeETag — silný validátor z ľubovoľného počtu kanonických častí
// (id + posledný čas + hash …, aký zmluvu D13 drží). Výstup je pripravený
// ísť priamo do hlavičky: quoted string, žiadny W/ prefix.
func computeETag(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strconv.Itoa(len(p))))
		h.Write([]byte{':'})
		h.Write([]byte(p))
	}
	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`
}

// setETag — nastaví ETag na 200 ceste (304 si hlavičku stará sama:
// writeNotModified).
func setETag(w http.ResponseWriter, etag string) {
	w.Header().Set(etagHeaderName, etag)
}

// etagIfNoneMatch — hodnotí If-None-Match voči aktuálnemu silnému
// validátoru. Prázdna hlavička = žiadna podmienka (false), „*" = match
// (RFC 7232 §3.2 — podmieňovací GET na existujúcu entitu je 304, nie 200),
// W/ token = nikdy match (hlavička súboru).
func etagIfNoneMatch(headerValue, etag string) bool {
	headerValue = strings.TrimSpace(headerValue)
	if headerValue == "" {
		return false
	}
	if headerValue == "*" {
		return true
	}
	for _, tok := range strings.Split(headerValue, ",") {
		tok = strings.TrimSpace(tok)
		if strings.HasPrefix(tok, weakValidatorPrefix) {
			continue
		}
		if tok == etag {
			return true
		}
	}
	return false
}

// writeNotModified — 304 s opakovanou ETag hlavičkou a PRÁZDNYM telom
// (D13 veta „304 MUST repeat ETag header + empty body"; RFC 7232 §4.1).
// Volajúci už NESMÍ napísať telo — po WriteHeader(304) by to bol len
// tichý rozpor s vlastným kontraktom.
func writeNotModified(w http.ResponseWriter, etag string) {
	w.Header().Set(etagHeaderName, etag)
	w.WriteHeader(http.StatusNotModified)
}

// etagNotModified — HTTP rozhodnutie „klient už má aktuálnu entitu?".
// Vráti true, ak handler MUSÍ skončiť bez tela (304 zapísané tu, ETag
// hlavička opakovaná); false = pokračuj 200 cestou a ETag nastav setETag.
func etagNotModified(w http.ResponseWriter, r *http.Request, etag string) bool {
	if !etagIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		return false
	}
	writeNotModified(w, etag)
	return true
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
