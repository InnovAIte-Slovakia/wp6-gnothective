//go:build openapi

// gate.go — HTTP sonda na /openapi.json a skladba brány (requirement-prep).
//
// Brána je v Go teste (build tag openapi) nie v shelli, lebo potrebuje
// (a) sentinel chyby pre AK3, (b) fixtúrové testy validátora pre AK2,
// (c) jeden supply-chain kanál dependencií (go.mod pin, D4). Štýl =
// ci/approval-gate (stdlib net/http, žiadne extra závislosti okrem validátora).
//
// Listen binary je konštantný ":8080" (cmd/gnothective/main.go:50) —
// žiadny random port; kolízia je v kontajneri nemožná a mimo neho červená
// (nezámerné skipnutie by bol false-green, pitfall note).
package openapivalidate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// openapiPath — cesta, ktorú requirement (#42) nasadí. Na hlavnej vetve dnes nie je
// → brána je zámerné červená, kým requirement neexistuje (AK3).
const openapiPath = "/openapi.json"

// maxSpecBytes — strop tela odpovede. OpenAPI dokument je text kontraktu
// (nie dáta), pár MB bohatne stačí; strop bráni, aby cudzie telo naplnilo
// pamäť testu skôr, než ho validátor stačí odmietnuť.
const maxSpecBytes = 4 << 20

// ErrMissingEndpoint — AK3 sentinel. Presné znenie je súčasťou AK: musí
// obsahovať "OpenAPI endpoint neexistuje" a odkaz na #42, aby červený
// job v trace okamžite povedal, ktorá úloha ho otvára.
var ErrMissingEndpoint = errors.New("OpenAPI endpoint neexistuje — implementuj T-601 (#42)")

// fetchSpec — jednorazové GET na /openapi.json.
//
// Ne-200 je AK3 (sentinel), NIE chyba prekladu: binary bez OpenAPI route
// je súčasný stav main a brána to musí reportovať inou vetou než
// "dokument je neplatný". Chyba prenáša aj HTTP kód pre diagnostiku.
func fetchSpec(ctx context.Context, client *http.Client, baseURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+openapiPath, nil)
	if err != nil {
		return nil, fmt.Errorf("GET %s: poziadavok nie je možné zostaviť: %w", openapiPath, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", openapiPath, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSpecBytes))
	if err != nil {
		return nil, fmt.Errorf("GET %s: čítanie odpovede: %w", openapiPath, err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w (HTTP %d na %s)", ErrMissingEndpoint, resp.StatusCode, openapiPath)
	}

	return body, nil
}

// probeAndValidate — cele rozhodnutie brány na jednu HTTP cestu:
// fetch (AK3 vetva) → validácia (AK2 vetva). Vráti nil len pre 200 + valid.
func probeAndValidate(ctx context.Context, client *http.Client, baseURL string) error {
	spec, err := fetchSpec(ctx, client, baseURL)
	if err != nil {
		return err
	}
	return validateSpec(ctx, spec)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
