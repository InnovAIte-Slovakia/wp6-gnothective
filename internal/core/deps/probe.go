// Health pingers (requirement §2.10 stĺpec „Metóda detekcie"
// F-801).
//
// Metóda je viazaná na Typ — nie je to operátorská voľba: matica degradácie
// predpisuje, ČO sa pinguje, aby degradácia neznamenala „niečo odpovedá":
//   - loki     GET {endpoint}/ready                  (Loki readyz)
//   - llm      GET {endpoint}/health/liveliness       (LiteLLM proxy)
//   - keycloak GET {endpoint}                          (realm root = issuer)
//   - db       pgx pool.Ping — pinger dodáva kompozičný koreň (cmd),
//     lebo jediná korektná implikácia je REUSE existujúceho
//     pgxpool.Pool (žiadny druhý pool, žiadne DSN v registry)
//
// 2xx = ok, hocijaká iná odpoveď/chyba/timeout = zlyhanie. Obsah tela sa
// NEČÍTA a NELOGUJE: health check dokazuje dostupnosť, nie správnosť
// odpovede (obsah by bol tajomstvo, keby bol — a tajomstvá sa nelogujú).
//
// Timeout jedného pokusu = ProbeTimeout: strop na KAŽDÝ externý call
// (§2.10 pravidlo 2 / F-802 „tool timeout 10 s default"). Väzba ide cez
// kontext, nie cez http.Client.Timeout — ping musí rešpektovať aj
// zrušenie shutdown kontextu (K8s grace 30 s, §4.4).
package deps

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"time"
)

// ProbeTimeout — strop jedného health pokusu. NIE je to ladenie: je to
// normovaný strop externého volania (F-802 tool timeout 10 s, §2.10
// pravidlo 2). Interval závislosti je vždy dlhší (najkratší normovaný DB
// ping 30 s), takže timeout nikdy neukorí viac než jeden tick.
const ProbeTimeout = 10 * time.Second

// checkPath — cesta health-checku pre daný typ (prázdna = endpoint sám je
// check cieľ — Keycloak: issuer URL už cestu /realms/ashlin obsahuje).
// Neznámy typ je error, nie prázdna cesta: tichá fallback cesta by
// produkovala falošné ok.
func checkPath(t Type) (string, error) {
	switch t {
	case TypeLoki:
		return "/ready", nil
	case TypeLLM:
		return "/health/liveliness", nil
	case TypeKeycloak:
		return "", nil
	case TypeDB:
		return "", fmt.Errorf("deps: typ %q nemá HTTP check — pinger musí byť pgx pool (cmd adaptér)", t)
	case TypeSMTP:
		return "", fmt.Errorf("deps: typ %q nemá HTTP check — pinger je transport-backed (cmd adaptér, T-503)", t)
	default:
		return "", fmt.Errorf("deps: typ %q nepozná health check metódu", t)
	}
}

// checkURL — absolútna URL checku z endpointu a cesty typu. path.Join
// normalizuje duplicitné lomítka (endpoint „http://x:3100/" + cesta „/ready");
// query a fragment endpointu sa zachovávajú (endpoint je platná URL,
// validovaná Spec.validate).
func checkURL(endpoint string, t Type) (string, error) {
	p, err := checkPath(t)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("deps: endpoint %q: %w", endpoint, err)
	}
	u.Path = path.Join(u.Path, p)
	return u.String(), nil
}

// httpPinger — GET kontrola jednej URL s 2xx práhom. client nil →
// http.DefaultClient (timeout NIE JE vlastnosťou clienta: väzba ide cez
// per-tick kontext, inak by http.Client.Timeout obišiel väzbu na kontext).
type httpPinger struct {
	client *http.Client
	url    string
}

func (p httpPinger) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return fmt.Errorf("deps: request %s: %w", p.url, err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("deps: ping %s: %w", p.url, err)
	}
	defer func() {
		// Telo sa vyprázdni (nie číta do pamäte) a zavrie — inak keep-alive
		// spojka ostane nepoužiteľná a spojzenie uniká. Limit 4 KiB: zdravej
		// odpovede stačí, nezdravé telo (chybný server) nesmie naplniť pamäť.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("deps: ping %s: status %d (očakávam 2xx)", p.url, resp.StatusCode)
	}
	return nil
}

// HTTPPinger — pinger pre HTTP typy (loki/llm/keycloak). Metódu volí Typ,
// NIE volajúci: poslať loki endpoint s TypeLLM by pingoval zlú cestu a
// klamal o degradácii — preto sa cesta odvodzuje, nie prijíma.
func HTTPPinger(t Type, endpoint string, client *http.Client) (Pinger, error) {
	u, err := checkURL(endpoint, t)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	return httpPinger{client: client, url: u}, nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)
