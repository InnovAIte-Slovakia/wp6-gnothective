package deps

// Testy HTTP pingerov (requirement). Žiadne reálne endpointy ani
// kredenciály: httptest stub, cesty = matica §2.10. Timeout a
// zlyhanie transportu sa testujú na lokálnom serveri (uzavretý / pomalý),
// nikdy na externom servise.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestCheckURLTable — cesta health checku sa ODVODZUJE od typu (matica
// §2.10), volajúci ju nemôže inventovať. Tabuľka kryje normalizáciu
// lomítok aj to, že Keycloak issuer už cestu nesie.
func TestCheckURLTable(t *testing.T) {
	cases := []struct {
		typ      Type
		endpoint string
		want     string
		wantErr  string
	}{
		{TypeLoki, "http://loki.obs:3100", "http://loki.obs:3100/ready", ""},
		{TypeLoki, "http://loki.obs:3100/", "http://loki.obs:3100/ready", ""},
		{TypeLoki, "https://loki.local/loki", "https://loki.local/loki/ready", ""},
		{TypeLLM, "https://litellm.example.com", "https://litellm.example.com/health/liveliness", ""},
		{TypeLLM, "http://litellm:4000/", "http://litellm:4000/health/liveliness", ""},
		{TypeKeycloak, "https://kc.ashlin/realms/ashlin", "https://kc.ashlin/realms/ashlin", ""},
		{TypeKeycloak, "https://kc.ashlin/realms/ashlin/", "https://kc.ashlin/realms/ashlin", ""},
		{TypeDB, "postgres://user:pass@db:5432/gnot", "", "pgx"},
		{Type("etcd"), "http://etcd:2379", "", "nepozná"},
		{TypeLoki, "http://%zz", "", "endpoint"},
	}
	for _, tc := range cases {
		got, err := checkURL(tc.endpoint, tc.typ)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("checkURL(%s,%q): err=%v, očakávam chybu s %q", tc.typ, tc.endpoint, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("checkURL(%s,%q): %v", tc.typ, tc.endpoint, err)
			continue
		}
		if got != tc.want {
			t.Errorf("checkURL(%s,%q) = %q, očakávam %q", tc.typ, tc.endpoint, got, tc.want)
		}
	}
}

// Každý typ pinguje PRESNE cestu matice — otherwise degradácia Loki by
// mohla znamenať „LiteLLM neodpovedá" (klamlivý health).
func TestHTTPPingerHitsMatrixPath(t *testing.T) {
	cases := []struct {
		typ  Type
		path string
	}{
		{TypeLoki, "/ready"},
		{TypeLLM, "/health/liveliness"},
		{TypeKeycloak, "/realms/ashlin"},
	}
	for _, tc := range cases {
		t.Run(string(tc.typ), func(t *testing.T) {
			var gotPath, gotMethod string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotMethod = r.URL.Path, r.Method
				_, _ = io.WriteString(w, "ready")
			}))
			defer srv.Close()

			endpoint := srv.URL
			if tc.typ == TypeKeycloak {
				endpoint = srv.URL + "/realms/ashlin"
			}
			p, err := HTTPPinger(tc.typ, endpoint, srv.Client())
			if err != nil {
				t.Fatalf("HTTPPinger: %v", err)
			}
			if err := p.Ping(t.Context()); err != nil {
				t.Fatalf("Ping: %v", err)
			}
			if gotPath != tc.path {
				t.Errorf("cesta = %q, očakávam %q", gotPath, tc.path)
			}
			if gotMethod != http.MethodGet {
				t.Errorf("metóda = %s, očakávam GET", gotMethod)
			}
		})
	}
}

// 2xx = ok (aj 204 — Loki a LiteLLM odpovedajú rôzne), iný stav = zlyhanie.
// Telo odpovede sa nečíta: health odpoveď dokazuje dostupnosť, nie obsah.
func TestHTTPPingerStatusThreshold(t *testing.T) {
	cases := []struct {
		status  int
		wantOK  bool
		wantSub string
	}{
		{http.StatusOK, true, ""},
		{http.StatusNoContent, true, ""},
		{http.StatusAccepted, true, ""}, // celý 2xx pás, nielen 200
		{http.StatusMovedPermanently, false, "301"},
		{http.StatusBadRequest, false, "400"},
		{http.StatusUnauthorized, false, "401"}, // auth odmietnutie NIE JE health ok
		{http.StatusNotImplemented, false, "501"},
		{http.StatusServiceUnavailable, false, "503"},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, `{"status":"ignored"}`)
		}))

		p, err := HTTPPinger(TypeLoki, srv.URL, srv.Client())
		if err != nil {
			srv.Close()
			t.Fatalf("HTTPPinger: %v", err)
		}
		err = p.Ping(t.Context())
		srv.Close()

		if tc.wantOK && err != nil {
			t.Errorf("status %d musí byť ok, got %v", tc.status, err)
		}
		if !tc.wantOK {
			if err == nil {
				t.Fatalf("status %d musí zlyhať", tc.status)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("status %d: chyba neobsahuje kód: %v", tc.status, err)
			}
			if !strings.Contains(err.Error(), "/ready") {
				t.Errorf("chyba musí pomenovať cieľovú URL (operátor vie, čo pinguje): %v", err)
			}
		}
	}
}

// zavretý server = transport error (žiadny panic, žiadne falošné ok).
func TestHTTPPingerTransportFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // spojovanie odmietnuté

	p, err := HTTPPinger(TypeLLM, url, nil) // nil client → DefaultClient
	if err != nil {
		t.Fatalf("HTTPPinger: %v", err)
	}
	if err := p.Ping(t.Context()); err == nil {
		t.Fatal("ping na zavretý endpoint musí zlyhať")
	}
}

// Ping rešpektuje deadline kontextu: pomalý server sa MUSÍ odstrihnúť
// (K8s grace 30 s — ping, čo visí, blokuje shutdown celého workera).
func TestHTTPPingerHonorsContextDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p, err := HTTPPinger(TypeLoki, srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("HTTPPinger: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = p.Ping(ctx)
	if err == nil {
		t.Fatal("pomalý server musí odstrihnuť deadline")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("chyba = %v, očakávam context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("ping visel %v — deadline sa neuplatnil", elapsed)
	}
}

// ctx bez deadline je platný (Run posielal WithTimeout, ale API je
// všeobecné): ping prejde, žiadny deadline sa vnútri nekonštruuje.
func TestPingWithDeadlineOK(t *testing.T) {
	_, hasDeadline := t.Context().Deadline()
	if hasDeadline {
		t.Skip("t.Context() prekvapivo nesie deadline")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()

	p, err := HTTPPinger(TypeLoki, srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("HTTPPinger: %v", err)
	}
	if err := p.Ping(t.Context()); err != nil {
		t.Errorf("Ping bez deadline: %v", err)
	}
}

// db typ NEMÔŽE dostať HTTP pinger: pgx pool je jediná korektná
// implikácia (inak by "DB health" znamenala niečo iné než skutočná DB).
func TestDBTypeHasNoHTTPCheck(t *testing.T) {
	if _, err := HTTPPinger(TypeDB, "postgres://u:p@h:5432/db", nil); err == nil {
		t.Fatal("TypeDB musí odmietnuť HTTP pinger")
	} else if !strings.Contains(err.Error(), "pgx") {
		t.Errorf("chyba musí viesť operátora k poolu: %v", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
