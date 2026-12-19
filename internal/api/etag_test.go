// Unit testy strong ETag helpera (requirement S2, D13 RFC 7232).
//
// Kľúčové kontrasty testované explicitne (dispatch S2):
//   - 304 MUSÍ opakovať ETag hlavičku a niesť PRÁZDNE telo;
//   - If-None-Match list („a, b, c") a „*";
//   - slabý W/ validátor NEZHODUJE sa nikdy (server ho nevysielá ani
//     neprijíma — žiadny round-trip, ktorý by sme nevedeli vyprodukovať);
//   - framing: skratkám vstupu („ab","c" vs "a","bc") nesmie vzniknúť
//     zdieľaný validátor.
//
// Test je bez hodín — helper žiadne nedotýka času (hlavička etag.go);
// vstupy sú literály, determinizmus je súčasťou testu.
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestComputeETagDeterministicAndStrongQuoted(t *testing.T) {
	a := computeETag("inv-7", "2026-09-09T07:00:00Z")
	b := computeETag("inv-7", "2026-09-09T07:00:00Z")
	if a != b {
		t.Fatalf("rovnaké vstupy musia dať rovnaký validátor: %q vs %q", a, b)
	}
	if !strings.HasPrefix(a, `"`) || !strings.HasSuffix(a, `"`) {
		t.Errorf(`validátor musí byť quoted string, dostali sme %q`, a)
	}
	if strings.HasPrefix(a, weakValidatorPrefix) {
		t.Errorf("silný validátor nesmie začínať W/: %q", a)
	}
	// " + 64 hex + " — SHA-256 hex je fixnej dĺžky, formát je kontrakt.
	if len(a) != 66 {
		t.Errorf("dĺžka validátora = %d, očakávame 66 (quote+64hex+quote): %q", len(a), a)
	}
	if c := computeETag("inv-7", "2026-09-09T07:00:01Z"); a == c {
		t.Error("zmena obsahu musí zmeniť validátor")
	}
}

func TestComputeETagFramingAndOrder(t *testing.T) {
	if computeETag("ab", "c") == computeETag("a", "bc") {
		t.Error(`framing musí rozlíšiť „ab|c" od „a|bc" — concat-kolízia je dvojitý ETag pre dva rôzne stavy`)
	}
	if computeETag("a", "b") == computeETag("b", "a") {
		t.Error("poradie častí je súčasť validátora")
	}
	if computeETag() == computeETag("") {
		t.Error("žiadna časť a prázdna časť musia byť rozlíšiteľné")
	}
}

func TestETagIfNoneMatchSemantics(t *testing.T) {
	etag := computeETag("row-1", "2026-09-09T00:00:00Z")
	other := computeETag("row-2")

	cases := []struct {
		name   string
		header string
		want   bool
	}{
		{"bez hlavičky = žiadna podmienka", "", false},
		{"biely string", "   ", false},
		{"hviezdička sedí na všetko", "*", true},
		{"presná zhoda", etag, true},
		{"zhoda v liste na druhom mieste", `"a", other, ` + etag, true},
		{"zhoda s medzerami okolo tokenu", "  " + etag + "  ", true},
		{"cudzí token", other, false},
		{"cudzie listy", `"aaa", "bbb"`, false},
		{"slabý prefix sa zhodovať NESMIE", weakValidatorPrefix + etag, false},
		{"slabý token je ignorovaný, silný v liste stále platí", weakValidatorPrefix + `"x", ` + etag, true},
		{"neúplný quoted token", `"abc`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := etagIfNoneMatch(tc.header, etag); got != tc.want {
				t.Errorf("etagIfNoneMatch(%q) = %v, want %v", tc.header, got, tc.want)
			}
		})
	}
}

// TestWriteNotModifiedRepeatsHeaderEmptyBody — D13 veta „304 MUST repeat
// ETag header + empty body" testovaná na RecordingRecorder-e: nie domienka
// funkcie, ale to, čo reálne vidí HTTP klient.
func TestWriteNotModifiedRepeatsHeaderEmptyBody(t *testing.T) {
	rec := httptest.NewRecorder()
	etag := computeETag("stats", "2026-09-08", "2026-09-09")
	writeNotModified(rec, etag)

	if rec.Code != http.StatusNotModified {
		t.Errorf("status = %d, want 304", rec.Code)
	}
	if got := rec.Header().Get(etagHeaderName); got != etag {
		t.Errorf("304 musí opakovať ETag: got %q, want %q", got, etag)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("304 musí mať prázdne telo, got %d bajtov: %q", rec.Body.Len(), rec.Body.String())
	}
}

// TestETagNotModifiedEndToEnd — rozhodovací helper na skutočnom handleri:
// zhoda → 304 (hlavička + empty body), nezhoda/žiadna hlavička → 200 s ETag
// nastaveným cestou setETag a netknutým telom.
func TestETagNotModifiedEndToEnd(t *testing.T) {
	etag := computeETag("flow-list", "snapshot-hash")
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if etagNotModified(w, r, etag) {
			return
		}
		setETag(w, etag)
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})

	// 200 bez podmienky.
	rec := do(t, h, http.MethodGet, "/api/v1/anything")
	if rec.Code != http.StatusOK || rec.Header().Get(etagHeaderName) != etag {
		t.Fatalf("200 bez If-None-Match musí priniesť ETag, got %d hdr=%q", rec.Code, rec.Header().Get(etagHeaderName))
	}
	body200 := rec.Body.String()

	// 304 na zhodu (vrátane „*").
	for _, inm := range []string{etag, "*", `"zzz", ` + etag} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/anything", nil)
		req.Header.Set("If-None-Match", inm)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Errorf("If-None-Match %q: status = %d, want 304", inm, rec.Code)
		}
		if rec.Header().Get(etagHeaderName) != etag {
			t.Errorf("If-None-Match %q: 304 neopakuje ETag (%q)", inm, rec.Header().Get(etagHeaderName))
		}
		if rec.Body.Len() != 0 {
			t.Errorf("If-None-Match %q: 304 nesmie mať telo (%q)", inm, rec.Body.String())
		}
	}

	// 200 na nezhodu + telo ostáva.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/anything", nil)
	req.Header.Set("If-None-Match", `"stary-validantor"`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != body200 {
		t.Errorf("nezhoda musí prejsť 200 cestou bez poškodenia tela: %d %q", rec.Code, rec.Body.String())
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
