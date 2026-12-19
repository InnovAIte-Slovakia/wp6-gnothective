// SSE stream endpoint (requirement) — kontraktové testy.
//
// Čo testujeme a PREČO:
//   - HTTP cesty (401/410/404/400) sú kontrakt (poradie rozhodnutí v handleStream);
//     overujeme ich cez reálny handler + httptest, nie priamo (then-then).
//   - Ticket flow (AK2) ide cez SKUTOČNÚ StreamTicketStore s fake clockom — nie
//     fake ticket store, lebo práve správanie store (single-use, krížová väzba,
//     expirácia) je to, čo handler mapuje na 401/410.
//   - Replay (AK1) a rámec (framing) meriame na SUROVOM SSE výstupe: rozdelíme
//     telo na \n\n rámce a čítame id:/event:/data: ako na drôte (nie Go štruktúru).
//   - Live-tail heartbeat a pribratie nového eventu: žiadne time.Sleep — fake
//     zdroj signalizuje replay kanálom a test prilieva event až PO replay, takže
//     poll ho zachytí deterministicky (malé injectované intervaly, nie čakanie).
//
// Intervaly (poll 5 ms / heartbeat 10 ms / max 60 ms) sú injectované priamo do
// Server polí (test v balíku), takže live-tail beží rýchlo; produkčné hodnoty
// (1 s / 15 s / 45 min) sú v stream.go a tieto testy ich nikdy nečakajú.
package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// testStreamInvID — kanonický UUIDv7 pre cesty (pathCanonicalID vyžaduje
// kanonický tvar, inak by 400 prehlušilo ticket/inv testy).
const testStreamInvID = "019a5f47-1d2e-7a4c-9f60-3b1c0d9e2f77"

// fakeStreamSource — StreamEventSource nad pamäťou. replay (ListAfter) je čistý
// filter seq > afterSeq; rastúca história (live-tail) sa simuluje prilievaním
// eventov z testu po replay signáli (replaySignaled), nie časovaním.
type fakeStreamSource struct {
	mu             sync.Mutex
	events         []StreamEventRecord
	replaySignaled chan struct{}
	replayOnce     sync.Once
	listErr        error
}

func newFakeStreamSource(events ...StreamEventRecord) *fakeStreamSource {
	return &fakeStreamSource{events: events, replaySignaled: make(chan struct{})}
}

// appendEvent — prilieva nový event do histórie (testovací live-tail rast).
func (f *fakeStreamSource) appendEvent(seq int64, typ string, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, StreamEventRecord{Seq: seq, Type: typ, Payload: []byte(payload)})
}

func (f *fakeStreamSource) LastSeq(_ context.Context, _ string) (int64, error) {
	if f.listErr != nil {
		return 0, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.events) == 0 {
		return -1, nil
	}
	return f.events[len(f.events)-1].Seq, nil
}

func (f *fakeStreamSource) ListAfter(_ context.Context, _ string, afterSeq int64) ([]StreamEventRecord, error) {
	// Prvý ListAfter = replay; signalizujeme testu, že história sa už prepísala,
	// aby mohol prilialiť ďalší event (live-tail rast) bez time.Sleep.
	f.replayOnce.Do(func() { close(f.replaySignaled) })
	if f.listErr != nil {
		return nil, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []StreamEventRecord
	for _, e := range f.events {
		if e.Seq > afterSeq {
			out = append(out, e)
		}
	}
	return out, nil
}

// fakeStreamInvRead — InvestigationReadProvider, kde „známosť" investigácie
// určuje 404 vetu. Zvyšok metód vracia prázdno (handler ich v streame nepoužíva).
type fakeStreamInvRead struct {
	known map[string]bool
}

func (f fakeStreamInvRead) ListInvestigations(context.Context, InvestigationListQuery) ([]InvestigationRow, error) {
	return nil, nil
}

func (f fakeStreamInvRead) GetInvestigation(_ context.Context, id string) (InvestigationRow, bool, error) {
	return InvestigationRow{ID: id}, f.known[id], nil
}

func (f fakeStreamInvRead) ListHypotheses(context.Context, string) ([]HypothesisRow, error) {
	return nil, nil
}

func (f fakeStreamInvRead) ListEvidence(context.Context, string) ([]EvidenceRow, error) {
	return nil, nil
}

func (f fakeStreamInvRead) ListInvestigationMemory(context.Context, string) ([]MemoryRow, error) {
	return nil, nil
}

func (f fakeStreamInvRead) GetReport(context.Context, string) (ReportRow, bool, error) {
	return ReportRow{}, false, nil
}

var _ InvestigationReadProvider = (*fakeStreamInvRead)(nil)

// newStreamTestServer — montáž servera pre stream testy: zdroj + lístky +
// investigation reader, so stlačenými intervalmi (live-tail bez čakania).
func newStreamTestServer(src StreamEventSource, inv InvestigationReadProvider, tickets *StreamTicketStore) *Server {
	s := NewServer(domain.Config{Version: "test"},
		WithStreamEventSource(src),
		WithStreamTicketStore(tickets),
		WithInvestigationReader(inv))
	s.streamPollInterval = 5 * time.Millisecond
	s.streamHeartbeatInterval = 10 * time.Millisecond
	s.streamMaxDuration = 60 * time.Millisecond
	return s
}

// newStreamTestTickets — lístky s fake clockom (anchor 12:00:00 UTC).
func newStreamTestTickets() (*StreamTicketStore, func(time.Time)) {
	base := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	now := base
	s := NewStreamTicketStore(func() time.Time { return now })
	set := func(t time.Time) { now = t }
	return s, set
}

// streamDo — GET na stream route s voliteľnými hlavičkami (Last-Event-ID).
func streamDo(t *testing.T, s *Server, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// parseSSEFrames — surové SSE telo na rámce (\n\n oddeľovač). Prázdne rámce
// (koncový prebytok po poslednom \n\n) zahadzuje; „: ping" a dátové rámce zostávajú.
func parseSSEFrames(body string) []string {
	var out []string
	for _, p := range strings.Split(body, "\n\n") {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// sseField — hodnota prvého riadku „<field>: ..." v rámci (id/event/data).
func sseField(frame, field string) string {
	prefix := field + ": "
	for _, line := range strings.Split(frame, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return ""
}

// sseFrameIDs — všetky id:/event: hodnoty v rámcoch (poradie zachované).
func sseFrameIDs(frames []string, field string) []string {
	var out []string
	for _, f := range frames {
		if v := sseField(f, field); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// containsString — pomocník už je v readcontract_acks_stats_test.go (rovnaký
// balík), takže ho tu znovu nedefinujeme (využíva sa v sseFrameIDs výsledkoch).

// ---- HTTP cesty ----------------------------------------------------------------

// Chýbajúci stream_ticket = 401 problem+json (pre-auth; requirement príde neskôr).
func TestStream_MissingTicket(t *testing.T) {
	src := newFakeStreamSource()
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	tickets, _ := newStreamTestTickets()
	s := newStreamTestServer(src, inv, tickets)

	rec := streamDo(t, s, "/api/v1/investigations/"+testStreamInvID+"/stream", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, chceme 401 (chýbajúci ticket)", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, chceme application/problem+json", ct)
	}
}

// Predložený ale nepoužiteľný lístok = 410 Gone (NotFound/Expired/CrossBound).
// Cesta cez SKUTOČNÚ StreamTicketStore (nie fake), lebo správanie store je predmet testu.
func TestStream_TicketRejectionsGone(t *testing.T) {
	otherInv := "019a5f47-1d2e-7b5d-8a71-4c2d1e3f5a6b"
	cases := []struct {
		name    string
		tickets func() (*StreamTicketStore, func(time.Time))
		mintInv string
		mintSub string
		useInv  string
		known   map[string]bool
	}{
		{
			name:    "neznámy lístok",
			tickets: newStreamTestTickets,
			useInv:  testStreamInvID,
			known:   map[string]bool{testStreamInvID: true},
		},
		{
			name:    "expirovaný lístok",
			tickets: newStreamTestTickets,
			mintInv: testStreamInvID, mintSub: "anonymous", useInv: testStreamInvID,
			known: map[string]bool{testStreamInvID: true},
		},
		{
			name:    "krížová väzba (iný investigation)",
			tickets: newStreamTestTickets,
			mintInv: testStreamInvID, mintSub: "anonymous", useInv: otherInv,
			known: map[string]bool{otherInv: true},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store, set := c.tickets()
			ticket := "deadbeef-0000-0000-0000-000000000000" // neznámy token
			if c.mintInv != "" {
				tk, err := store.Mint(c.mintInv, c.mintSub)
				if err != nil {
					t.Fatalf("Mint zlyhal: %v", err)
				}
				ticket = tk
			}
			if c.name == "expirovaný lístok" {
				set(base.Add(StreamTicketTTL + time.Second)) // posun za TTL
			}
			src := newFakeStreamSource()
			inv := fakeStreamInvRead{known: c.known}
			s := newStreamTestServer(src, inv, store)

			rec := streamDo(t, s, "/api/v1/investigations/"+c.useInv+"/stream?stream_ticket="+ticket, nil)
			if rec.Code != http.StatusGone {
				t.Fatalf("status = %d, chceme 410 (nepoužiteľný lístok)", rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
				t.Errorf("Content-Type = %q, chceme application/problem+json", ct)
			}
		})
	}
}

// Neznáma investigácia = 404 (cez InvestigationReadProvider.GetInvestigation),
// až PO úspešnej konzumácii lístka (platný lístok viazaný na túto investigáciu).
func TestStream_UnknownInvestigation(t *testing.T) {
	store, _ := newStreamTestTickets()
	ticket, err := store.Mint(testStreamInvID, "anonymous")
	if err != nil {
		t.Fatalf("Mint zlyhal: %v", err)
	}
	// investigácia nie je „známa" → 404
	src := newFakeStreamSource()
	inv := fakeStreamInvRead{known: map[string]bool{}}
	s := newStreamTestServer(src, inv, store)

	rec := streamDo(t, s, "/api/v1/investigations/"+testStreamInvID+"/stream?stream_ticket="+ticket, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, chceme 404 (neznáma investigácia)", rec.Code)
	}
	// lístok sa pri 404 NEmíňa: druhý pokus (už by mohol nájsť) stále platí
	if got := store.Consume(ticket, testStreamInvID, "anonymous"); got != ConsumeOK {
		t.Errorf("lístok sa spotreboval aj pri 404: outcome = %v, chceme ok", got)
	}
}

// Neplatný after_event = 400 (header Last-Event-ID aj query after_event).
func TestStream_InvalidAfterEvent(t *testing.T) {
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}

	cases := []struct {
		name    string
		target  string
		headers map[string]string
	}{
		{"nečíselný after_event", "/api/v1/investigations/" + testStreamInvID + "/stream?stream_ticket=T&after_event=abc", nil},
		{"záporné pod -1", "/api/v1/investigations/" + testStreamInvID + "/stream?stream_ticket=T&after_event=-5", nil},
		{"nečíselný Last-Event-ID", "/api/v1/investigations/" + testStreamInvID + "/stream?stream_ticket=T", map[string]string{"Last-Event-ID": "x"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// čerstvý lístok pre každý prípad: lístok je single-use, takže po
			// prvom subteste by bol už použitý a vyhodil by 410 namiesto 400.
			store, _ := newStreamTestTickets()
			ticket, _ := store.Mint(testStreamInvID, "anonymous")
			target := strings.ReplaceAll(c.target, "stream_ticket=T", "stream_ticket="+ticket)
			s := newStreamTestServer(newFakeStreamSource(), inv, store)
			rec := streamDo(t, s, target, c.headers)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, chceme 400 (neplatný after_event)", rec.Code)
			}
		})
	}
}

// Neznámy id parameter cesty = 400 (pathCanonicalID).
func TestStream_InvalidID(t *testing.T) {
	store, _ := newStreamTestTickets()
	ticket, _ := store.Mint(testStreamInvID, "anonymous")
	s := newStreamTestServer(newFakeStreamSource(), fakeStreamInvRead{known: map[string]bool{}}, store)

	rec := streamDo(t, s, "/api/v1/investigations/not-a-uuid/stream?stream_ticket="+ticket, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, chceme 400 (nekanonický id)", rec.Code)
	}
}

// ---- Replay (AK1) ---------------------------------------------------------------

// after_event=1 prepíše len eventy po pozícii 1 (seq 2 a 3), nie celú históriu.
func TestStream_Replay_AfterEvent(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 1, Type: "phase", Payload: []byte(`{"phase":"ingest"}`)},
		{Seq: 2, Type: "phase", Payload: []byte(`{"phase":"triage"}`)},
		{Seq: 3, Type: "phase", Payload: []byte(`{"phase":"agent"}`)},
	}
	src := newFakeStreamSource(events...)
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	store, _ := newStreamTestTickets()
	ticket, _ := store.Mint(testStreamInvID, "anonymous")
	s := newStreamTestServer(src, inv, store)

	rec := streamDo(t, s, "/api/v1/investigations/"+testStreamInvID+"/stream?stream_ticket="+ticket+"&after_event=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200", rec.Code)
	}
	ids := sseFrameIDs(parseSSEFrames(rec.Body.String()), "id")
	if containsString(ids, "1") {
		t.Errorf("replay vrátil seq 1 (after_event=1): id = %v, seq 1 tam nemá byť", ids)
	}
	if !containsString(ids, "2") || !containsString(ids, "3") {
		t.Errorf("replay chýbajú seq 2,3: id = %v, chceme obsahuje 2 aj 3", ids)
	}
}

// Last-Event-ID hlavička má prednosť pred ?after_event query parametrom.
func TestStream_Replay_LastEventIDWins(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 1, Type: "phase", Payload: []byte(`{}`)},
		{Seq: 2, Type: "phase", Payload: []byte(`{}`)},
		{Seq: 3, Type: "phase", Payload: []byte(`{}`)},
	}
	src := newFakeStreamSource(events...)
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	store, _ := newStreamTestTickets()
	ticket, _ := store.Mint(testStreamInvID, "anonymous")
	s := newStreamTestServer(src, inv, store)

	// after_event=1 (query) by dal seq 2,3; Last-Event-ID=2 (header) dá iba seq 3.
	rec := streamDo(t, s, "/api/v1/investigations/"+testStreamInvID+"/stream?stream_ticket="+ticket+"&after_event=1",
		map[string]string{"Last-Event-ID": "2"})
	ids := sseFrameIDs(parseSSEFrames(rec.Body.String()), "id")
	if containsString(ids, "2") {
		t.Errorf("after_event prehlušil Last-Event-ID: id = %v, má vyhrať header (iba seq 3)", ids)
	}
	if !containsString(ids, "3") {
		t.Errorf("Last-Event-ID=2 neodpíšalo seq 3: id = %v", ids)
	}
}

// ---- Framing --------------------------------------------------------------------

// Prvý rámec je retry: 5000; dátový rámec má id:/event:/data: a blank-line
// oddeľovač; počas idle live-tail sa objaví heartbeat „: ping".
func TestStream_Framing(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 1, Type: "phase", Payload: []byte(`{"phase":"triage"}`)},
	}
	src := newFakeStreamSource(events...)
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	store, _ := newStreamTestTickets()
	ticket, _ := store.Mint(testStreamInvID, "anonymous")
	s := newStreamTestServer(src, inv, store)

	rec := streamDo(t, s, "/api/v1/investigations/"+testStreamInvID+"/stream?stream_ticket="+ticket+"&after_event=0", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, chceme text/event-stream", ct)
	}
	frames := parseSSEFrames(rec.Body.String())
	if len(frames) == 0 || frames[0] != "retry: 5000" {
		t.Fatalf("prvý rámec = %q, chceme \"retry: 5000\"", frames)
	}
	// Dátový rámec: nájdi rámec s id: 1 a over event:/data: obsah.
	var dataFrame string
	for _, f := range frames {
		if sseField(f, "id") == "1" {
			dataFrame = f
			break
		}
	}
	if dataFrame == "" {
		t.Fatalf("nenašiel sa rámec s id: 1 (frames = %v)", frames)
	}
	if got := sseField(dataFrame, "event"); got != "phase" {
		t.Errorf("event = %q, chceme phase", got)
	}
	if got := sseField(dataFrame, "data"); got != `{"phase":"triage"}` {
		t.Errorf("data = %q, chceme {\"phase\":\"triage\"}", got)
	}
	// Heartbeat prítomný počas idle (malý heartbeat interval, max trvanie beží).
	if !containsString(frames, ": ping") {
		t.Errorf("heartbeat : ping sa neobjavil pocas idle: frames = %v", frames)
	}
}

// ---- Terminálny event -----------------------------------------------------------

// Mapper označí „done" za terminálny → handler uzavrie prúd sám (bez čakania na
// max trvanie, bez heartbeatu — test neblokuje).
func TestStream_TerminalCloses(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 1, Type: "phase", Payload: []byte(`{}`)},
		{Seq: 2, Type: "done", Payload: []byte(`{"verdict":"root_cause"}`)},
	}
	src := newFakeStreamSource(events...)
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	store, _ := newStreamTestTickets()
	ticket, _ := store.Mint(testStreamInvID, "anonymous")
	s := newStreamTestServer(src, inv, store)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/investigations/"+testStreamInvID+"/stream?stream_ticket="+ticket+"&after_event=0", nil)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		done <- rec
	}()
	select {
	case rec := <-done:
		ids := sseFrameIDs(parseSSEFrames(rec.Body.String()), "id")
		if !containsString(ids, "1") || !containsString(ids, "2") {
			t.Errorf("terminálny replay chýbajú seq: id = %v, chceme 1 aj 2", ids)
		}
		events := sseFrameIDs(parseSSEFrames(rec.Body.String()), "event")
		if !containsString(events, "done") {
			t.Errorf("terminálny event sa neobjavil: events = %v", events)
		}
		// uzavreté počas replay → live-tail sa nespustil, teda žiadny heartbeat
		if containsString(parseSSEFrames(rec.Body.String()), ": ping") {
			t.Errorf("po terminálnom evente nemá byť heartbeat (prúd sa uzavrel počas replay)")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream sa neuzavrel po terminálnom evente (blokuje)")
	}
}

// ---- Live-tail rast (deterministický, bez time.Sleep) ---------------------------

// Nový event prilievaný PO replay sa objaví v live-tail a (ak terminálny) prúd
// uzavrie. fake zdroj signalizuje replay kanálom, takže test nepriliali príliš
// skoro (inak by sa stal súčasťou replay) ani nepoužíva čakanie.
func TestStream_LiveTailPicksUpNewEvent(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 0, Type: "phase", Payload: []byte(`{"phase":"ingest"}`)},
	}
	src := newFakeStreamSource(events...)
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	store, _ := newStreamTestTickets()
	ticket, _ := store.Mint(testStreamInvID, "anonymous")
	s := newStreamTestServer(src, inv, store)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/investigations/"+testStreamInvID+"/stream?stream_ticket="+ticket+"&after_event=-1", nil)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		done <- rec
	}()

	// Počkaj na replay (prvý ListAfter), potom priliej terminálny event.
	<-src.replaySignaled
	src.appendEvent(1, "done", `{"verdict":"root_cause"}`)

	select {
	case rec := <-done:
		ids := sseFrameIDs(parseSSEFrames(rec.Body.String()), "id")
		if !containsString(ids, "0") || !containsString(ids, "1") {
			t.Errorf("live-tail nepriniesol seq 0 a 1: id = %v", ids)
		}
		if !containsString(sseFrameIDs(parseSSEFrames(rec.Body.String()), "event"), "done") {
			t.Errorf("live-tail terminálny event done sa neobjavil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live-tail nezachytil prilialy event (blokuje)")
	}
}

// ---- Konkurencia ----------------------------------------------------------------

// Dva paralelné prúdy na tom istom zdroji aj úložisku lístkov — oba prečítajú
// replay a žijú nezávisle (shared store je mutex-chránený, -race to stráži).
func TestStream_Concurrency(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 1, Type: "phase", Payload: []byte(`{}`)},
		{Seq: 2, Type: "phase", Payload: []byte(`{}`)},
	}
	src := newFakeStreamSource(events...)
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	tkStore, _ := newStreamTestTickets()
	s := newStreamTestServer(src, inv, tkStore)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// každý prúd si mintne VLASTNÝ lístok: lístok je single-use, takže
			// zdieľaný lístok by druhý prúd vyhodil ako 410 (nie je to chyba
			// konkurencie, ale zámernej single-use revokácie).
			tk, _ := tkStore.Mint(testStreamInvID, "anonymous")
			rec := streamDo(t, s, "/api/v1/investigations/"+testStreamInvID+"/stream?stream_ticket="+tk+"&after_event=0", nil)
			if rec.Code != http.StatusOK {
				t.Errorf("parallel stream status = %d, chceme 200", rec.Code)
			}
			ids := sseFrameIDs(parseSSEFrames(rec.Body.String()), "id")
			if !containsString(ids, "1") || !containsString(ids, "2") {
				t.Errorf("parallel stream replay chýba: id = %v, chceme 1 aj 2", ids)
			}
		}()
	}
	wg.Wait()
}

// base — časová kotva pre testy s fake clockom (definovaná v
// stream_ticket_test.go, rovnaký balík). Použitá v TestStream_TicketRejectionsGone
// na posun za TTL pri expiračnom prípade.

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
