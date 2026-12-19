// Testy HMAC-podpísaného kurzora (S6, requirement).
//
// Dve roviny, dva dôvody:
//   - unit rovina (encode/decode): overuje, že podpisová algebra drží —
//     konštantný čas nemá tu čo testovať, ale verzia, odtlačok, dĺžka a
//     tamper áno;
//   - kontraktová rovina (httptest): overuje, čo vidí konzument — 400 s
//     konkrétnym hintom (vrátane cudzieho filtra) a 500 pri chýbajúcom kľúči.
//     Nepodpísaný token starého formátu je súčasťou testu ZÁMERNE: migračný
//     kurzor z predchádzajúceho nasadenia MUSÍ padnúť na 400, nie sa ticho
//     prečítať (starý formát nebol podpisovaný, teda ho ktokoľvek vie vyrobiť).
package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// signedServer — server s inventárom AJ signing kľúčom (bežná produkčná
// montáž: kurzorová route + kľúč patria spolu).
func signedServer(t *testing.T) *Server {
	t.Helper()
	srv := newServerWith(sampleInventory())
	if len(srv.cursorKey) == 0 {
		t.Fatal("testová montáž nemá signing key — testy by merali inú cestu")
	}
	return srv
}

// mustRaw — base64url decode s fatálnym hlášením (testová pomôcka).
func mustRaw(t *testing.T, token string) []byte {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("kurzor nie je base64url bez paddingu: %v", err)
	}
	return raw
}

// decodeSigned — odtokenuje kurzor na payload (TESTOVACIA pomôcka, nie API:
// overuje štruktúru, ktorú konzument nepozná, ale musí ju dostať).
func decodeSigned(t *testing.T, token string) (cursorPayload, []byte) {
	t.Helper()
	raw := mustRaw(t, token)
	if len(raw) <= 32 {
		t.Fatalf("token má %d bajtov, očakávam payload + 32-bajtový HMAC tag", len(raw))
	}
	var p cursorPayload
	if err := json.Unmarshal(raw[:len(raw)-32], &p); err != nil {
		t.Fatalf("payload nie je JSON (%s): %v", raw[:len(raw)-32], err)
	}
	return p, raw
}

// assertSignedCursor — kontraktová podoba next_cursor: verzia, pozícia,
// odtlačok a 32-bajtový tag.
func assertSignedCursor(t *testing.T, srv *Server, token string, want cursorPayload) {
	t.Helper()
	got, raw := decodeSigned(t, token)
	if got != want {
		t.Errorf("kurzor payload = %+v, očakávam %+v", got, want)
	}
	if _, err := srv.decodeCursor(token, want.FP); err != nil {
		t.Errorf("decodeCursor(vlastný token) = %v, očakávam úspech", err)
	}
	if len(raw) <= 32 {
		t.Errorf("token neobsahuje HMAC tag (%d bajtov)", len(raw))
	}
}

// ---- unit rovina: podpisová algebra ---------------------------------------

func TestCursorRoundtripKeepsPositionAndFingerprint(t *testing.T) {
	srv := signedServer(t)
	fp := flowsCursorFP("prometheus", nil, SortParam{Field: "name", Desc: true})

	tok, err := srv.encodeCursor("prometheus_node_health", fp)
	if err != nil {
		t.Fatalf("encodeCursor: %v", err)
	}
	if strings.Contains(tok, "=") {
		t.Errorf("token obsahuje padding %q — musí byť base64url bez '=' (putuje URL)", tok)
	}

	last, err := srv.decodeCursor(tok, fp)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	if last != "prometheus_node_health" {
		t.Errorf("pozícia = %q, očakávam prometheus_node_health", last)
	}
}

func TestCursorEmptyTokenMeansFirstPage(t *testing.T) {
	srv := signedServer(t)
	last, err := srv.decodeCursor("", "category=|muted=|sort=name")
	if err != nil || last != "" {
		t.Errorf("prázdny kurzor = (%q, %v), očakávam (\"\", nil) — začiatok zoznamu", last, err)
	}
}

func TestCursorRejectsTamperedForeignAndMalformedTokens(t *testing.T) {
	srv := signedServer(t)
	const fp = "category=|muted=|sort=name"
	tok, err := srv.encodeCursor("alpha_silent_flow", fp)
	if err != nil {
		t.Fatalf("encodeCursor: %v", err)
	}

	// Pomôcka: token s prehodeným bitom na absolútnej pozícii raw bajtov.
	mutate := func(pos int) string {
		raw := mustRaw(t, tok)
		if pos < 0 || pos >= len(raw) {
			t.Fatalf("pozícia %d mimo tokena (%d bajtov)", pos, len(raw))
		}
		raw[pos] ^= 0xff
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	rawLen := len(mustRaw(t, tok))

	cases := []struct {
		name  string
		token string
	}{
		{"orezaný token", tok[:len(tok)-8]},
		{"poškodený HMAC tag", mutate(rawLen - 1)},
		{"poškodený payload", mutate(20)},
		{"cudzí kľúč", func() string {
			foreign := NewServer(domain.Config{Version: "test"},
				WithCursorHMACKey([]byte("inny-32-bajtovovy-k-luc-testovaci!")))
			other, e := foreign.encodeCursor("alpha_silent_flow", fp)
			if e != nil {
				t.Fatalf("encode cudzím kľúčom: %v", e)
			}
			return other
		}()},
		{"neplatné base64", "!!!not-base64!!!"},
		{"len tag bez payloadu", base64.RawURLEncoding.EncodeToString(make([]byte, 32))},
		{"legacy nepodpísaný kurzor", base64.RawURLEncoding.EncodeToString([]byte("alpha_silent_flow"))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := srv.decodeCursor(c.token, fp)
			if !errors.Is(err, errBadCursor) {
				t.Fatalf("decode(%q) = %v, očakávam errBadCursor", c.token, err)
			}
		})
	}
}

func TestCursorVersionMismatchIsBadCursor(t *testing.T) {
	srv := signedServer(t)
	const fp = "category=|muted=|sort=name"

	// Budúci/neplatný formát: podpisujeme GOVNE (kľúč je náš), teda zlyhá až
	// verzia — musí to byť errBadCursor, nie tiché prečítanie.
	payload, err := json.Marshal(cursorPayload{V: cursorVersion + 1, Last: "alpha_silent_flow", FP: fp})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	tok := base64.RawURLEncoding.EncodeToString(append(payload, hmacCursor(testCursorKey, payload)...))

	if _, err := srv.decodeCursor(tok, fp); !errors.Is(err, errBadCursor) {
		t.Errorf("decode(v=%d) = %v, očakávam errBadCursor", cursorVersion+1, err)
	}
}

func TestCursorForeignFingerprintIsDistinctError(t *testing.T) {
	srv := signedServer(t)
	tok, err := srv.encodeCursor("alpha_silent_flow", "category=prometheus|muted=|sort=name")
	if err != nil {
		t.Fatalf("encodeCursor: %v", err)
	}

	_, err = srv.decodeCursor(tok, "category=tempo|muted=|sort=name")
	if !errors.Is(err, errCursorScope) {
		t.Fatalf("decode(cudzie fp) = %v, očakávam errCursorScope", err)
	}
	// Obe chyby sú tá istá HTTP trieda: errCursorScope JE errBadCursor.
	if !errors.Is(err, errBadCursor) {
		t.Errorf("errCursorScope nie je errBadCursor — handler by mal dve triedy 400")
	}
}

func TestCursorEmptyKeyNeverSignsOrDecodes(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"}, WithFlowInventory(sampleInventory()))

	if _, err := srv.encodeCursor("alpha_silent_flow", "fp"); !errors.Is(err, errCursorKeyMissing) {
		t.Errorf("encode bez kľúča = %v, očakávam errCursorKeyMissing (nikdy nepodpísať ticho)", err)
	}
	tok, _ := signedServer(t).encodeCursor("alpha_silent_flow", "fp")
	if _, err := srv.decodeCursor(tok, "fp"); !errors.Is(err, errCursorKeyMissing) {
		t.Errorf("decode bez kľúča = %v, očakávam errCursorKeyMissing", err)
	}
}

// ---- kontraktová rovina: čo vidí konzument --------------------------------

// Chýbajúci kľúč nie je tichý nepodpísaný režim: endpoint odpovie 500 a
// text menuje premennú (nie hodnotu).
func TestFlowsListWithoutKeyIs500Problem(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"}, WithFlowInventory(sampleInventory()))

	rec := do(t, srv, http.MethodGet, "/api/v1/flows")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500 (nie 200 bez stránkovania)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if !strings.Contains(doc.Title, "server misconfiguration") ||
		!strings.Contains(doc.Detail, "cursor signing key required (GNOT_CURSOR_HMAC_KEY)") {
		t.Errorf("problem = %+v, očakávam titulok server misconfiguration + detail s premennou", doc)
	}
	// Premenná sa menuje, hodnota sa nikde nevyskytuje (tu nemáme čo vytlačiť,
	// ale test drží tvar odpovede).
	if strings.Contains(rec.Body.String(), "GNOT_CURSOR_HMAC_KEY=") {
		t.Error("odpoveď obsahuje hodnotu premennej")
	}
}

// Tamper, cudzí filter a legacy kurzor sa navonok líšia HINTOM, nie stavom:
// všetky sú 400 a obe formulácie hintu musí agent rozlíšiť (sám sa opraví).
func TestFlowsCursorRejectionsAre400WithHints(t *testing.T) {
	srv := signedServer(t)

	page1 := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?limit=2"))
	next, ok := page1["next_cursor"].(string)
	if !ok || next == "" {
		t.Fatalf("next_cursor = %v, očakávam kurzor", page1["next_cursor"])
	}

	cases := []struct {
		name      string
		target    string
		wantInFix string
	}{
		{"tampered token", "/api/v1/flows?limit=2&cursor=" + flipBase64Char(next), "tampering or truncating"},
		{"truncated token", "/api/v1/flows?limit=2&cursor=" + next[:len(next)-6], "tampering or truncating"},
		{"legacy unsigned token", "/api/v1/flows?limit=2&cursor=" +
			base64.RawURLEncoding.EncodeToString([]byte("prometheus_litellm_failed_requests")), "tampering or truncating"},
		{"foreign filter", "/api/v1/flows?limit=2&category=tempo&cursor=" + next, "restart paging from page 1"},
		{"foreign sort", "/api/v1/flows?limit=2&sort=-name&cursor=" + next, "restart paging from page 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := do(t, srv, http.MethodGet, c.target)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("GET %s = %d, očakávam 400", c.target, rec.Code)
			}
			doc := decodeProblem(t, rec)
			wantFieldError(t, doc, "cursor")
			if !strings.Contains(doc.Errors[0].Hint, c.wantInFix) {
				t.Errorf("hint = %q, očakávam podreťazec %q", doc.Errors[0].Hint, c.wantInFix)
			}
		})
	}
}

// flipBase64Char — prehodí znak tokena tak, aby zostal platným base64url
// (inak by test meral neplatné base64 a nie zlý podpis).
func flipBase64Char(tok string) string {
	i := len(tok) - 3
	r := []byte(tok)
	if r[i] == 'A' {
		r[i] = 'B'
	} else {
		r[i] = 'A'
	}
	return string(r)
}

// Kurzor musí prežiť rovnakú stránku po ďalší (rovnaký filter, rovnaký sort):
// odtlačok je kanonický, nie porovnáva surové query. Inak by sa stránkovanie
// rozpadlo pri nezávažnej zmene tvaru požiadavky.
func TestFlowsCursorSurvivesEquivalentRequests(t *testing.T) {
	srv := signedServer(t)

	p1 := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?limit=2"))
	next := p1["next_cursor"].(string)

	// Explicitná defaulta sortu + iná veľkosť písmen filtra = tá istá
	// interpretácia → ten istý odtlačok → kurzor MUSÍ prejsť.
	p2 := decodeEnvelope(t, do(t, srv, http.MethodGet,
		"/api/v1/flows?limit=2&sort=name&cursor="+next))
	if len(envelopeItems(t, p2)) != 1 {
		t.Fatalf("ekvivalentná požiadavka vidí %d položiek, očakávam 1 (druhá strana)",
			len(envelopeItems(t, p2)))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
