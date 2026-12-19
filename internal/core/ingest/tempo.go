// Tempo raw-query klient (requirement S2) — read-only, bez auth headerov
// (AuthInCluster, caller in-cluster; rovnaký princíp ako LokiQueryClient/
// PromQueryClient v obsquery.go). Thin klient pre tempo_trace/tempo_search
// tool handlery, modelovaný na house konštruktor-pattern (baseURL +
// *http.Client, nil ⇒ default s 30 s timeoutom):
//
//   - TraceByID: GET /api/traces/{traceID} s Accept: application/json
//     (protojson {"batches":[{"resource":…,"scopeSpans":…}]}). 404 = neexistujúci
//     trace = NORMÁLNY prázdny výsledok, nie chyba.
//   - Search: GET /api/search?query=<TraceQL>&limit=N →
//     {"traces":[{traceID,rootServiceName,rootTraceName,startTimeUnixNano,
//     durationMs}],"metrics":{…}} (live shape overená 2026-10-13).
//   - Tags/TagValues (P-1): v2-first — GET /api/v2/search/tags →
//     {"scopes":[{"name","tags"}]}; GET /api/v2/search/tag/{k}/values →
//     {"tagValues":[…]}. Fallback na v1 (GET /api/search/tags → {"tagNames":…};
//     GET /api/search/tag/{k}/values) pri 404 alebo neznámom tvare tela —
//     staršie Tempo v2 endpoint nemá. tagValues decode je tolerantný ([]string
//     aj {"type","value"} obálka).
//
// Výstup je kompaktný text (bounded riadky, per-riadok ~512 bajtov, rovnaký
// štýl ako QueryRange výstup — " | " oddeľovač, tail-keep strop), nie JSON
// blob. Červená chyba: prenos/decode/status, wrapped "ingest: tempo trace: %w"
// / "ingest: tempo search: %w" / "ingest: tempo tags: %w" (house štýl).
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

// SonarQube go:S1192 (requirement): wrap literály TraceByID/Search boli
// v tele metód duplikované 3× (trace) a 3× (search) — extrakcia do konštánt,
// text wrapu sa NEMENÍ (rovnaké fmt reťazce, len jediné miesto zmeny).
const (
	// tempoTraceErrFmt — wrap formát chýb TraceByID (house štýl "ingest: tempo trace").
	tempoTraceErrFmt = "ingest: tempo trace: %w"
	// tempoSearchErrFmt — wrap formát chýb Search (house štýl "ingest: tempo search").
	tempoSearchErrFmt = "ingest: tempo search: %w"
	// tempoTagsErrFmt/tempoTagValuesErrFmt — wrap formáty tag discovery chýb
	// (P-1: jediná tabuľka literálov, S1192).
	tempoTagsErrFmt      = "ingest: tempo tags: %w"
	tempoTagValuesErrFmt = "ingest: tempo tag values: %w"
	// tempoTagsPathV2/tempoTagsPathV1 — tag-names endpointy: v2-first, v1
	// fallback (staršie Tempo v2 nemá).
	tempoTagsPathV2 = "/api/v2/search/tags"
	tempoTagsPathV1 = "/api/search/tags"
	// tempoTagValuesPathV2/tempoTagValuesPathV1 — tag-values endpointy (fmt s
	// PathEscape menom tagu): v2-first, v1 fallback.
	tempoTagValuesPathV2 = "/api/v2/search/tag/%s/values"
	tempoTagValuesPathV1 = "/api/search/tag/%s/values"
	// tempoUnknownShapeText — posledná chyba, keď ani v2 ani v1 telo
	// nezodpovedá známemu tvaru (honest decode error, nie tiché prázdno).
	tempoUnknownShapeText = "decode: neznámy tvar odpovede (v2 aj v1)"
)

// TempoClient — raw Tempo HTTP API klient (read-only, bez auth).
type TempoClient struct {
	baseURL string
	client  *http.Client
}

// NewTempoClient — konštruktor (house pattern: baseURL + *http.Client,
// nil klient ⇒ default s 30 s timeoutom, rovnako ako NewLokiQueryClient).
func NewTempoClient(baseURL string, client *http.Client) *TempoClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &TempoClient{baseURL: strings.TrimSuffix(baseURL, "/"), client: client}
}

// TraceByID — GET /api/traces/{traceID} (Accept: application/json, protojson).
// 404 = neexistujúci trace = normálny prázdny výsledok ("", nil) —
// iný ne-200 status / decode chyba → honest error. Spany sa renderujú ako
// bounded kompaktné riadky (limit ≤ 0 → obsQueryDefaultLimit, tail-keep).
func (c *TempoClient) TraceByID(ctx context.Context, traceID string, limit int) (string, error) {
	if limit <= 0 {
		limit = obsQueryDefaultLimit
	}
	u := c.baseURL + "/api/traces/" + url.PathEscape(traceID)
	raw, status, err := tempoGet(ctx, c.client, u)
	if err != nil {
		return "", fmt.Errorf(tempoTraceErrFmt, err)
	}
	if status == http.StatusNotFound {
		return "", nil // neexistujúci trace = prázdny výsledok (nie chyba)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf(tempoTraceErrFmt, tempoStatusError("tempo trace", status, raw))
	}
	out, derr := tempoTraceToText(raw, limit)
	if derr != nil {
		return "", fmt.Errorf(tempoTraceErrFmt, derr)
	}
	return out, nil
}

// Search — GET /api/search?query=<TraceQL>&limit=N; kompaktný zoznam trace
// riadkov (ts | service | trace name | traceID | duration) bounded na limit.
func (c *TempoClient) Search(ctx context.Context, query string, limit int) (string, error) {
	if limit <= 0 {
		limit = obsQueryDefaultLimit
	}
	u := c.baseURL + "/api/search?" + tempoSearchParams(query, limit)
	raw, status, err := tempoGet(ctx, c.client, u)
	if err != nil {
		return "", fmt.Errorf(tempoSearchErrFmt, err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf(tempoSearchErrFmt, tempoStatusError("tempo search", status, raw))
	}
	out, derr := tempoSearchToText(raw, limit)
	if derr != nil {
		return "", fmt.Errorf(tempoSearchErrFmt, derr)
	}
	return out, nil
}

// Tags — zoznam objavených tag mien (bounded render). P-1: v2-first
// — GET /api/v2/search/tags ({"scopes":[{"name","tags"}]}) s fallbackom na v1
// GET /api/search/tags ({"tagNames":[…]}) pri 404 alebo neznámom tvare tela
// (staršie Tempo v2 endpoint nemá). Poradie = poradie zo servera.
func (c *TempoClient) Tags(ctx context.Context, limit int) (string, error) {
	if limit <= 0 {
		limit = obsQueryDefaultLimit
	}
	names, err := c.TagNames(ctx)
	if err != nil {
		return "", err
	}
	return obsRenderBounded(names, limit), nil
}

// TagNames — štruktúrovaný zoznam tag mien (P-1: zdroj pre
// `tag help:` blok; v2-first + v1 fallback, viď Tags). Prázdna množina je
// legitímny stav (volajúci degradáciu rieši vynechaním bloku), nie chyba.
func (c *TempoClient) TagNames(ctx context.Context) ([]string, error) {
	names, ok, err := c.tempoTagNamesAt(ctx, tempoTagsPathV2)
	if err != nil {
		return nil, err
	}
	if ok {
		return names, nil
	}
	names, ok, err = c.tempoTagNamesAt(ctx, tempoTagsPathV1)
	if err != nil {
		return nil, err
	}
	if ok {
		return names, nil
	}
	return nil, fmt.Errorf(tempoTagsErrFmt, errors.New(tempoUnknownShapeText))
}

// TagValues — hodnoty jedného tagu (bounded render). P-1: v2-first
// — GET /api/v2/search/tag/{tag}/values s fallbackom na v1
// GET /api/search/tag/{tag}/values pri 404/neznámom tvare. Meno tagu ide do
// cesty URL-escaped (PathEscape — meno s "/" by inak rozdelilo segmenty cesty).
// Toleruje live tvar ([]string) aj {"type","value"} obálkový tvar (v2).
func (c *TempoClient) TagValues(ctx context.Context, tag string, limit int) (string, error) {
	if limit <= 0 {
		limit = obsQueryDefaultLimit
	}
	values, err := c.TagValueList(ctx, tag, 0)
	if err != nil {
		return "", err
	}
	return obsRenderBounded(values, limit), nil
}

// TagValueList — štruktúrované hodnoty jedného tagu (P-1: zdroj pre
// `tag help:` blok). limit > 0 → `?limit=N` (server-side strop počtu hodnôt,
// invariant "no large value sets without limit"); limit <= 0 → parameter sa
// neposiela (pôvodné správanie TagValues: strop až client-side renderom).
func (c *TempoClient) TagValueList(ctx context.Context, tag string, limit int) ([]string, error) {
	values, ok, err := c.tempoTagValuesAt(ctx, tempoTagValuesPathV2, tag, limit)
	if err != nil {
		return nil, err
	}
	if ok {
		return values, nil
	}
	values, ok, err = c.tempoTagValuesAt(ctx, tempoTagValuesPathV1, tag, limit)
	if err != nil {
		return nil, err
	}
	if ok {
		return values, nil
	}
	return nil, fmt.Errorf(tempoTagValuesErrFmt, errors.New(tempoUnknownShapeText))
}

// tempoTagNamesAt — jeden GET na tag-names endpoint danej verzie. ok=false =
// "vrstva nepoznaná" (404 alebo neznámy tvar tela — volajúci skúsi fallback);
// iný ne-200 status je honest error (rovnaký wrap ako pôvodné Tags).
func (c *TempoClient) tempoTagNamesAt(ctx context.Context, path string) ([]string, bool, error) {
	raw, status, err := tempoGet(ctx, c.client, c.baseURL+path)
	if err != nil {
		return nil, false, fmt.Errorf(tempoTagsErrFmt, err)
	}
	if status == http.StatusNotFound {
		return nil, false, nil
	}
	if status != http.StatusOK {
		return nil, false, fmt.Errorf(tempoTagsErrFmt, tempoStatusError("tempo tags", status, raw))
	}
	names, ok := decodeTempoTagNamesV2(raw)
	if path == tempoTagsPathV1 {
		names, ok = decodeTempoTagNamesV1(raw)
	}
	return names, ok, nil
}

// tempoTagValuesAt — jeden GET na tag-values endpoint danej verzie; rovnaký
// kontrakt "ok=false = fallback" ako tempoTagNamesAt.
func (c *TempoClient) tempoTagValuesAt(ctx context.Context, path, tag string, limit int) ([]string, bool, error) {
	u := c.baseURL + fmt.Sprintf(path, url.PathEscape(tag))
	if limit > 0 {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(limit))
		u += "?" + q.Encode()
	}
	raw, status, err := tempoGet(ctx, c.client, u)
	if err != nil {
		return nil, false, fmt.Errorf(tempoTagValuesErrFmt, err)
	}
	if status == http.StatusNotFound {
		return nil, false, nil
	}
	if status != http.StatusOK {
		return nil, false, fmt.Errorf(tempoTagValuesErrFmt, tempoStatusError("tempo tag values", status, raw))
	}
	values, ok := decodeTempoTagValues(raw)
	return values, ok, nil
}

// decodeTempoTagNamesV2 — v2 tvar {"scopes":[{"name","tags"}]} → mená tagov
// (flatten scopeov, dedup v poradí výskytu). ok=false = tvar nepoznaný
// (nevalidný JSON alebo chýbajúce "scopes") → volajúci skúsi v1.
func decodeTempoTagNamesV2(raw []byte) ([]string, bool) {
	var env struct {
		Scopes []struct {
			Name string   `json:"name"`
			Tags []string `json:"tags"`
		} `json:"scopes"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Scopes == nil {
		return nil, false
	}
	names := make([]string, 0, len(env.Scopes))
	seen := make(map[string]struct{}, len(env.Scopes))
	for _, sc := range env.Scopes {
		for _, t := range sc.Tags {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			if _, dup := seen[t]; dup {
				continue
			}
			seen[t] = struct{}{}
			names = append(names, t)
		}
	}
	return names, true
}

// decodeTempoTagNamesV1 — v1 tvar {"tagNames":[…]} → mená tagov; ok=false =
// tvar nepoznaný.
func decodeTempoTagNamesV1(raw []byte) ([]string, bool) {
	var env struct {
		TagNames []string `json:"tagNames"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.TagNames == nil {
		return nil, false
	}
	return env.TagNames, true
}

// decodeTempoTagValues — spoločný tolerantný decode tagValues (v1 aj v2 držia
// kľúč "tagValues"; v2 hodnoty nesú {"type","value"} obálku); ok=false = tvar
// nepoznaný.
func decodeTempoTagValues(raw []byte) ([]string, bool) {
	var env struct {
		TagValues []json.RawMessage `json:"tagValues"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.TagValues == nil {
		return nil, false
	}
	values := make([]string, 0, len(env.TagValues))
	for _, item := range env.TagValues {
		if s, ok := tempoTagValueString(item); ok {
			values = append(values, s)
		}
	}
	return values, true
}

// tempoGet — GET s Accept: application/json; vracia telo + status. Chyba len
// pre transport/čítanie (status kontroluje volajúci — TraceByID potrebuje
// 404 vetvu). Telo je vždy čítané s obranným stropom obsMaxBody.
func tempoGet(ctx context.Context, client *http.Client, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("GET: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, rerr := httpfetch.ReadBounded(resp.Body, obsMaxBody)
	if rerr != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", rerr)
	}
	return body, resp.StatusCode, nil
}

// tempoStatusError — ne-200 status → honest error s krátkym výrezom tela
// (max 512 B, house tvar "HTTP %d: <body>" ako obsHTTPGet).
func tempoStatusError(op string, status int, body []byte) error {
	if len(body) > 512 {
		body = body[:512]
	}
	return fmt.Errorf("%s: HTTP %d: %s", op, status, strings.TrimSpace(string(body)))
}

// tempoSearchParams — query string pre /api/search (TraceQL + limit).
func tempoSearchParams(query string, limit int) string {
	q := url.Values{}
	q.Set("query", query)
	q.Set("limit", strconv.Itoa(limit))
	return q.Encode()
}

// tempoTraceEnvelope — protojson trace: batche → resource atribúty + scopeSpans
// → spans. Polia, ktoré handler nepotrebuje, zámerne vynechané (tolerantný
// decode neznámych polí).
type tempoTraceEnvelope struct {
	Batches []struct {
		Resource struct {
			Attributes []tempoKeyValue `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Spans []tempoSpan `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"batches"`
}

// tempoKeyValue — protojson KeyValue (atribút); zaujíma nás len stringValue.
type tempoKeyValue struct {
	Key   string `json:"key"`
	Value struct {
		StringValue string `json:"stringValue"`
	} `json:"value"`
}

// tempoSpan — protojson span (start/end ako string nanos, house live shape).
type tempoSpan struct {
	Name              string `json:"name"`
	SpanID            string `json:"spanId"`
	StartTimeUnixNano string `json:"startTimeUnixNano"`
	EndTimeUnixNano   string `json:"endTimeUnixNano"`
	Status            struct {
		Code string `json:"code"`
	} `json:"status"`
}

// tempoTraceToText — trace envelope → kompaktné span riadky (tail-keep strop).
func tempoTraceToText(raw []byte, limit int) (string, error) {
	var env tempoTraceEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("decode: %w", err)
	}
	var lines []string
	for _, b := range env.Batches {
		service := tempoAttrValue(b.Resource.Attributes, "service.name")
		for _, ss := range b.ScopeSpans {
			for _, sp := range ss.Spans {
				lines = append(lines, tempoFormatSpan(service, sp))
			}
		}
	}
	return obsRenderBounded(lines, limit), nil
}

// tempoAttrValue — hodnota atribútu podľa mena (prázdna keď chýba).
func tempoAttrValue(attrs []tempoKeyValue, key string) string {
	for _, a := range attrs {
		if a.Key == key {
			return a.Value.StringValue
		}
	}
	return ""
}

// tempoFormatSpan — jeden span: "ts | service | name | durácia | spanID |
// status" (prázdne segmenty sa vynechajú; per-riadok strop 512 B).
func tempoFormatSpan(service string, sp tempoSpan) string {
	segs := appendNonEmpty(nil, obsFormatTS(sp.StartTimeUnixNano), service, sp.Name,
		tempoSpanDuration(sp), sp.SpanID, sp.Status.Code)
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// tempoSpanDuration — end-start nanos → čitateľná durácia (zaokrúhlené na µs;
// neparsovateľné/prázdne/negatívne → "" — segment sa vynechá, span ostáva).
func tempoSpanDuration(sp tempoSpan) string {
	start, err1 := strconv.ParseUint(sp.StartTimeUnixNano, 10, 64)
	end, err2 := strconv.ParseUint(sp.EndTimeUnixNano, 10, 64)
	if err1 != nil || err2 != nil || end < start {
		return ""
	}
	d := end - start
	if d > math.MaxInt64 {
		return "" // obrana proti pretečeniu time.Duration (gosec G115)
	}
	return time.Duration(d).Round(time.Microsecond).String()
}

// tempoSearchTrace — jeden trace zo /api/search (live shape; rootTraceName a
// durationMs môžu chýbať — tolerantne).
type tempoSearchTrace struct {
	TraceID           string  `json:"traceID"`
	RootServiceName   string  `json:"rootServiceName"`
	RootTraceName     string  `json:"rootTraceName"`
	StartTimeUnixNano string  `json:"startTimeUnixNano"`
	DurationMs        float64 `json:"durationMs"`
}

// tempoSearchToText — search envelope → kompaktné trace riadky (bounded).
func tempoSearchToText(raw []byte, limit int) (string, error) {
	var env struct {
		Traces []tempoSearchTrace `json:"traces"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("decode: %w", err)
	}
	lines := make([]string, 0, len(env.Traces))
	for _, tr := range env.Traces {
		lines = append(lines, tempoFormatSearchTrace(tr))
	}
	return obsRenderBounded(lines, limit), nil
}

// tempoFormatSearchTrace — jeden trace: "ts | service | trace name | traceID |
// durácia" (prázdne segmenty sa vynechajú; per-riadok strop 512 B).
func tempoFormatSearchTrace(tr tempoSearchTrace) string {
	segs := appendNonEmpty(nil, obsFormatTS(tr.StartTimeUnixNano),
		tr.RootServiceName, tr.RootTraceName, tr.TraceID)
	if tr.DurationMs > 0 {
		segs = append(segs, strconv.FormatFloat(tr.DurationMs, 'f', -1, 64)+"ms")
	}
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// tempoTagValueString — tolerantný prvok tagValues: priamy string (live tvar)
// alebo {"type":…,"value":string|number} (novší tvar). Neznámy tvar → skip.
func tempoTagValueString(item json.RawMessage) (string, bool) {
	var s string
	if err := json.Unmarshal(item, &s); err == nil {
		return s, s != ""
	}
	var obj struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(item, &obj); err != nil || len(obj.Value) == 0 {
		return "", false
	}
	if err := json.Unmarshal(obj.Value, &s); err == nil {
		return s, s != ""
	}
	var n float64
	if err := json.Unmarshal(obj.Value, &n); err == nil {
		return strconv.FormatFloat(n, 'f', -1, 64), true
	}
	return "", false
}

// appendNonEmpty — pripojí len neprázdne segmenty (stĺpce kompaktného riadku).
func appendNonEmpty(segs []string, vals ...string) []string {
	for _, v := range vals {
		if v != "" {
			segs = append(segs, v)
		}
	}
	return segs
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
