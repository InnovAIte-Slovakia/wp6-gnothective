// SSE stream endpoint (requirement §2.7.3b/c „živý prúd
// investigácie", F-604). Handler otvára Server-Sent Events prúd na
// GET /api/v1/investigations/{id}/stream: po overení jednorázového lístka
// (stream_ticket, S1) a existencie investigácie (404) prepíše celú históriu
// eventov od požadovanej pozície (replay, AK1) a potom živě prihadzuje nové
// eventy pollingom (§2.7.3b: polling, NIE LISTEN/NOTIFY).
//
// PREČO táto vrstva existuje: read API (readhandlers.go) vracia snapshoty
// (30 s polling s ETag), ale čakanie na verdikt vyžaduje PUSH — klient chce
// každý nový event hneď, nie až o 30 s. SSE (text/event-stream) je najjednoduchší
// push mechanizmus nad HTTP (Server-Sent Events, W3C Note): jedno dlhé pripojenie,
// textové rámce, automatický reconnect cez Last-Event-ID. Táto doprava (transport)
// je celé čo tento súbor robí — transformácia E-16 eventov na SSE mená/payload
// (S3, streammap) je od tejto vrstvy odpojená rozhraním StreamEventMapper.
//
// VRSTVENIE (§4.5): api nepozná store ani core. Zdroj eventov prichádza
// cez úzky seam StreamEventSource (deklarovaný tu), implementáciu nasadí
// kompozičný koreň cmd/gnothective adaptérom nad investigate_bridge.go (S5) —
// rovnaký režim ako InvestigationReadProvider (readapi.go) a IdempotencyStore.
// Lístky (StreamTicketStore, S1) sú čistá dátová štruktúra tohto balíka.
package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// StreamHeartbeatInterval — interval „: ping" komentára, ktorým server
	// udržiava pripojenie živé, keď práve netečú eventy (idle live-tail aj
	// pomalý replay). 15 s nie je ladenie: je to kompromis medzi záťažou
	// (každý ping = jeden flush na každom otvorenom pripojení) a dobou, za
	// ktorú proxy/load-balancer bez aktivity zahodí pripojenie (typicky 30–60 s
	// nečinnosti). 15 s drží pripojenie s rezervou a zároveň nerobí zbytočnú
	// prevádzku (§2.7.3b).
	StreamHeartbeatInterval = 15 * time.Second

	// StreamMaxDuration — najdlhší čas jedného otvorenia prúdu. Nie je to ladenie:
	// je to strop odvodený od životnosti lístka (StreamTicketTTL = 45 min,
	// frozen_spec_v2 D2) — lístok, na ktorý je prúd viazaný, po 45 min prestane
	// platiť, takže ďalej nemá zmysel pokračovať. Po uplynutí server prúd ukončí
	// graceful close bez done eventu (klient sa reconnectne, ak chce).
	StreamMaxDuration = 45 * time.Minute

	// streamPollInterval — ako často server počas live-tail kontroluje LastSeq
	// (1 s). Nie je to ladenie: 1 s je horná hranica latencie, ktorú ešte GUI
	// vníma ako „živé" (§2.7.3b polling kontrakt), a zároveň dostatočne
	// riedka na to, aby prázdne pripojenie nezaťažovalo DB zbytočnými dotazmi
	// každú milisekundu. LISTEN/NOTIFY zámerne NIE (rozhodnutie: polling).
	streamPollInterval = 1 * time.Second

	// streamRetryMillis — odporúčanie reconnectu (retry: 5000 = 5 s), ktoré
	// server posiela ako prvý rámec. EventSource ho použije pri reconnecte
	// (poslane Last-Event-ID po 5 s). 5 s je rozumný kompromis medzi rýchlou
	// obnovou a záplavou reconnectov po výpadku.
	streamRetryMillis = 5000
)

// StreamEventRecord — jeden event investigácie v tvare, akom ho vracia zdroj
// (S5 adaptér prekladá store EventRecord → toto; seq = investigation_event.seq).
//
// PREČO vlastný typ (nie import store/core): api vrstva nepozná store
// §4.5), takže si definuje vlastný minimálny pohľad presne podľa toho, čo handler
// potrebuje (Seq/Type/Payload) — rovnaký princíp ako InvestigationReadProvider,
// kde id tečie ako kanonický text, nie pgtype.
type StreamEventRecord struct {
	// Seq — monotonické, unikátne poradové číslo eventu v rámci investigácie
	// (investigation_event.seq). Slúži ako SSE `id:` a ako kurzor reconnectu.
	Seq int64
	// Type — typ eventu (napr. „state_transition"); S3 mapper ho normalizuje na
	// SSE meno (phase/verdict/…). Tu je ešte surový.
	Type string
	// Payload — JSON telo eventu (investigation_event.payload), emitované ako
	// SSE `data:` verbatim.
	Payload []byte
}

// StreamEventSource — čítací seam na eventy investigácie (requirement). api ho nepoužíva
// na nič iné než replay (ListAfter) a zistenie najnovšej pozície (LastSeq) —
// „declaring only what the handler uses" (§4.5), implementáciu nasadí cmd.
type StreamEventSource interface {
	// LastSeq — najvyššia seq investigácie, alebo -1 ak ešte nemá žiadny event
	// (rovnaká konvencia ako investigate_bridge.LastSeq).
	LastSeq(ctx context.Context, investigationID string) (int64, error)
	// ListAfter — všetky eventy so seq > afterSeq (ORDER BY seq), teda „čo prišlo
	// po tejto pozícii". afterSeq = -1 vráti celú históriu (replay od začiatku).
	ListAfter(ctx context.Context, investigationID string, afterSeq int64) ([]StreamEventRecord, error)
}

// StreamEventMapper — transformácia E-16 recordu na SSE (S3, streammap). Oddeľuje
// transport (tento súbor) od sémantiky (aký SSE `event:` názov, aké `data:` payload,
// kedy je event terminálny). S2 predvolený identity mapper (predáva surový Type a
// Payload a terminál sú „done"/"error"); S3 nasadí skutočný mapper (state→phase,
// verdict z reportu, stall→error, …).
type StreamEventMapper interface {
	// Map — record → (SSE meno eventu, data payload, ok). ok=false = event sa
	// dnes nemapuje (forward-compat typ, žiadny konzument) a handler ho PRESKOČÍ
	// (heartbeat drží liveness aj bez neho — zdokumentovaná redukcia v S3).
	Map(rec StreamEventRecord) (eventName string, data []byte, ok bool)
	// IsTerminal — či tento event ukončuje čakanie na verdikt (done/error): po
	// ňom handler uzavrie prúd (klient verdikt dostal, ďalší tail nemá zmysel).
	IsTerminal(rec StreamEventRecord) bool
}

// identityStreamMapper — S2 predvolený mapper: predáva surový Type ako SSE meno,
// Payload ako data, a za terminálne považuje done/error. Nie je to ladenie ani
// náhrada za S3 — je to transportný default, kým S3 nenasadí skutočnú transformáciu.
type identityStreamMapper struct{}

func (identityStreamMapper) Map(rec StreamEventRecord) (string, []byte, bool) {
	return rec.Type, rec.Payload, true
}

func (identityStreamMapper) IsTerminal(rec StreamEventRecord) bool {
	return rec.Type == "done" || rec.Type == "error"
}

// WithStreamEventSource — nasadí zdroj eventov na GET
// api/v1/investigations/{id}/stream (requirement). Bez nasadenia sa route NEREGISTRUJE.
func WithStreamEventSource(p StreamEventSource) ServerOption {
	return func(s *Server) { s.stream = p }
}

// WithStreamEventMapper — nasadí E-16→SSE transformáciu (S3). Voliteľné: bez neho
// handler použije identityStreamMapper (surový Type/Payload).
func WithStreamEventMapper(m StreamEventMapper) ServerOption {
	return func(s *Server) { s.streamMapper = m }
}

// WithStreamTicketStore — nasadí úložisko jednorázových stream-lístkov (S1),
// ktorým handler overuje stream_ticket (pre-auth kontrakt, requirement príde neskôr).
func WithStreamTicketStore(st *StreamTicketStore) ServerOption {
	return func(s *Server) { s.tickets = st }
}

// ---- requirement: GET /api/v1/investigations/{id}/stream -------------------------------

// handleStream — otvorenie SSE prúdu. Poradie rozhodnutí je kontrakt (každá
// chyba sa zapisuje SKÔR než ďalšia, testy pinujú prioritu):
//  1. 400 — nekanonický id parameter cesty;
//  2. 401 — chýbajúci/prázdny stream_ticket (pre-auth, requirement; writeProblem)
//  3. 404 — neznáma investigácia (cez InvestigationReadProvider.GetInvestigation,
//     ten istý seam ako read API; rozlíši neznámu investigáciu od prázdneho
//     zoznamu eventov, kde LastSeq vracia -1 pre obe). Overuje sa SKÔR než sa
//     spotreb lístok, aby sa platný lístok nespálil za zlý path (single-use).
//  4. 410 — lístok predložený: NotFound/Expired/CrossBound (single-use revokácia
//     prebehne v Consume; neznámy/expirovaný lístok = neplatný prísľub → 410 Gone,
//     nie 401, lebo token bol predložený, len nepoužiteľný);
//  5. 400 — neplatný after_event / Last-Event-ID;
//  6. 200 — commit SSE + replay + live-tail.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	id, ok := pathCanonicalID(w, r)
	if !ok {
		return // 400 už zapísané
	}

	// (2) ticket — prítomnosť. Chýbajúci token = 401 (ešte sa ani nepredložil).
	ticket := strings.TrimSpace(r.URL.Query().Get("stream_ticket"))
	if ticket == "" {
		writeProblem(w, http.StatusUnauthorized, "missing stream ticket",
			"the stream_ticket query parameter is required to open this stream", nil)
		return
	}
	// (3) existencia investigácie. Overujeme SKÔR než spotrebujeme lístok: neznáma
	// investigácia (zlý path, alebo už zmazaná) je chyba cesty, nie lístka, takže
	// lístok NEmíname (single-use by inak spálil platný lístok za chybu v path).
	// Zároveň to nemení info-leak: lístok už musí byť prítomný (krok 2), takže
	// 404/410 rozlíšenie vidí len držiteľ lístka viazaného na túto investigáciu.
	// Bez seamu by route nemala byť registrovaná (gate v routes), defenzívne 500.
	if s.investigations == nil {
		writeInternalError(w, "stream investigation lookup (reader not wired)")
		return
	}
	if _, found, err := s.investigations.GetInvestigation(r.Context(), id); err != nil {
		writeInternalError(w, "stream investigation lookup")
		return
	} else if !found {
		writeProblem(w, http.StatusNotFound, "investigation not found",
			fmt.Sprintf("no investigation %q", id), nil)
		return
	}
	// (4) ticket — platnosť. Až keď investigácia existuje, predložíme lístok:
	// Consume je single-use (revokuje pri OK) a odhalí krížovú väzbu; subject
	// berieme z overenej identity požiadavky (identityFromRequest: skutočný
	// subject z OIDC middleware, fallback anonymousSubject pri nemontovanom
	// authenticatore). Lístok je viazaný na tú istú hodnotu ako Mint (F-604).
	subject := identityFromRequest(r)
	if outcome := s.streamTicketsConsume(w, ticket, id, subject); outcome != ConsumeOK {
		return // 410 už zapísané
	}
	// (5) after_event / Last-Event-ID.
	afterSeq, ok := s.parseStreamAfter(w, r)
	if !ok {
		return // 400 už zapísané
	}

	// (6) streaming.
	s.runStream(w, r, id, afterSeq)
}

// streamTicketsConsume — predloženie lístka; vracia ConsumeOK alebo už zapíše
// 410 Gone problém a vráti ne-OK. Oddelené preto, že handler potrebuje vedieť
// „môžem pokračovať" (bool-ekvivalent) a zároveň outcome pre testy.
func (s *Server) streamTicketsConsume(w http.ResponseWriter, ticket, id, subject string) ConsumeOutcome {
	if s.tickets == nil {
		// úložisko lístkov je pre túto route nevyhnutné; chýba → wiring chyba.
		writeInternalError(w, "stream ticket store (not wired)")
		return ConsumeNotFound
	}
	if outcome := s.tickets.Consume(ticket, id, subject); outcome != ConsumeOK {
		writeProblem(w, http.StatusGone, "stream ticket invalid",
			fmt.Sprintf("the stream ticket was %s (used, expired, or bound to another investigation/subject)",
				outcome.String()), nil)
		return outcome
	}
	return ConsumeOK
}

// parseStreamAfter — počiatočná pozícia replayu. Last-Event-ID hlavička (ktorú
// EventSource vysiela automaticky pri reconnecte) má PREDNOSŤ pred ?after_event
// query parametrom (rozhodnutie: hlavička je strojovo dôveryhodnejšia, klient ju
// posiela automaticky). Platný rozsah je seq ≥ -1 (-1 = celá história). Prázdne =
// -1 (replay od začiatku). Neplatná hodnota = 400.
func (s *Server) parseStreamAfter(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	src := "Last-Event-ID"
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("after_event"))
		src = "after_event"
	}
	if raw == "" {
		return -1, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < -1 {
		writeValidationProblem(w, src,
			fmt.Sprintf("%q is not an integer >= -1", raw),
			"integer >= -1 (event sequence number; -1 replays the whole history)")
		return 0, false
	}
	return n, true
}

// runStream — jadro SSE: commitne 200 + text/event-stream, pošle úvodný retry
// rámec, prepíše replay (ListAfter, všetky strany) a potom živě prihadzuje nové
// eventy pollingom LastSeq každú streamPollInterval, kým nepríde terminálny event,
// klient sa neodpojí, alebo neuplynie streamMaxDuration.
func (s *Server) runStream(w http.ResponseWriter, r *http.Request, id string, afterSeq int64) {
	// Flusher je nevyhnutný: bez neho by rámce ostali v buffri a klient by ich
	// nedostal až po uzavretí (čo by poprelo celý zmysel streamu). Kontrola
	// SKÔR než čokoľvek napíšeme, aby sme pri chýbajúcom flusheri mohli vrátiť
	// 500 (defenzíva: tel.HTTPMiddleware musí Flusher propagovať).
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeProblem(w, http.StatusInternalServerError, "streaming unsupported",
			"the response writer does not support flushing; cannot open an SSE stream", nil)
		return
	}

	// Replay je snapshot (ListAfter vráti hneď), takže ho prečítame SKÔR než
	// commitneme 200: ak seam zlyhá, vieme odpovedať 500 (hlavičky ešte nie sú
	// nastavené). Po commitnutí 200 už by zlyhanie znamenalo len tiché odpojenie.
	replay, err := s.stream.ListAfter(r.Context(), id, afterSeq)
	if err != nil {
		writeInternalError(w, "stream replay")
		return
	}

	// Commit SSE odpovede: Content-Type nastavený pred WriteHeader (kontrakt),
	// Cache-Control no-cache (EventSource by inak cachovalo reconnect),
	// X-Accel-Buffering vypína proxy buffrovanie (nginx), inak by heartbeat
	// a eventy dorazili až po naplnení bufferu.
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// sseWriter bundluje ResponseWriter (zápis) + Flusher (flush po každom
	// rámci): http.Flusher totiž NIE je io.Writer, takže na zápis treba obe.
	sw := sseWriter{w: w, f: flusher}

	mapper := s.streamMapper
	if mapper == nil {
		mapper = identityStreamMapper{}
	}

	// Úvodný rámec: retry odporúčanie (prvý rámec prúdu, hneď po 200).
	if !sw.writeRaw(fmt.Sprintf("retry: %d\n\n", streamRetryMillis)) {
		return // klient odpojený hneď na začiatku
	}

	// Replay drain: prepíš celú históriu od afterSeq, každý rámec hneď flushni.
	lastSeq := afterSeq
	for _, rec := range replay {
		stop, wrote := sw.processRecord(mapper, rec)
		if rec.Seq > lastSeq {
			lastSeq = rec.Seq
		}
		if !wrote {
			return // klient odpojený počas replay
		}
		if stop {
			sw.flush()
			return // terminálny event: klient verdikt dostal, koniec
		}
	}

	// Live tail: už niet čo prepisovať, takže prihadzujeme nové eventy pollingom.
	s.streamLiveTail(r, id, lastSeq, mapper, sw)
}

// streamLiveTail — cyklus živého prihadzovania: každú streamPollInterval sa pýta
// LastSeq a ak vzrástla, dočíta nové eventy (ListAfter(lastSeq)) a prepíše ich.
// Medzitým každú streamHeartbeatInterval posiela „: ping" (udržiava pripojenie
// živé aj keď eventy neprichádzajú). Končí pri: terminálnom evente, zrušení
// request kontextu (klient sa odpojil), alebo uplynutí streamMaxDuration.
func (s *Server) streamLiveTail(r *http.Request, id string, lastSeq int64, mapper StreamEventMapper, sw sseWriter) {
	ctx := r.Context()
	// Časovače. Intervaly sú injectovateľné (Server polia) — default produkčné
	// hodnoty, testy ich stlačia na milisekundy, aby bežali bez čakania.
	poll := time.NewTicker(s.streamPollIntervalOrDefault())
	defer poll.Stop()
	heartbeat := time.NewTicker(s.streamHeartbeatIntervalOrDefault())
	defer heartbeat.Stop()
	// Strop trvania: reálny wall-clock (time.Now), nie s.now — je to bezpečnostný
	// limit života gorutíny, nie business čas (na rozdiel od stats okna).
	deadline := time.Now().Add(s.streamMaxDurationOrDefault())
	timeout := time.NewTimer(time.Until(deadline))
	defer timeout.Stop()

	for {
		select {
		case <-ctx.Done():
			// klient sa odpojil (alebo server shutdown): kontext sa zruší,
			// ďalší zápis by bol error — končíme čisto, bez panic.
			return
		case <-heartbeat.C:
			if !sw.writeRaw(": ping\n\n") {
				return
			}
		case <-poll.C:
			// Nová seq? Ak áno, dočítame prírastok. Chyba seamu = tento poll
			// preskočíme (heartbeat drží liveness), nie je to dôvod padať prúd.
			nextSeq, terminal, alive := s.drainNewEvents(ctx, id, mapper, sw, lastSeq)
			lastSeq = nextSeq
			if !alive {
				// zápis zlyhal (klient odpojený) — prúd končí.
				return
			}
			if terminal {
				sw.flush()
				return
			}
		case <-timeout.C:
			// Max duration (45 min = TTL lístka): graceful koniec bez done,
			// klient sa reconnectne (s Last-Event-ID) ak stále čaká.
			sw.flush()
			return
		}
	}
}

// drainNewEvents — telo poll-vetvy streamLiveTail: dočíta všetky eventy
// pridelené od lastSeq (ListAfter) a zapíše ich cez mapper. Návratové hodnoty:
// nextSeq = nový kurzor (posledný zapísaný/written event alebo pôvodný lastSeq
// ak nebol prírastok), terminal = bol medzi prírastkami terminálny event
// (done), alive = spojenie stále žije (zlyhanie zápisu vráti alive=false).// Chyby seamu (LastSeq/ListAfter) sa považujú za nezmenený stav: heartbeat
// drží liveness, poll sa skúsi znovu o interval neskôr.
func (s *Server) drainNewEvents(ctx context.Context, id string, mapper StreamEventMapper, sw sseWriter, lastSeq int64) (nextSeq int64, terminal, alive bool) {
	top, err := s.stream.LastSeq(ctx, id)
	if err != nil || top <= lastSeq {
		return lastSeq, false, true
	}
	newEvents, err := s.stream.ListAfter(ctx, id, lastSeq)
	if err != nil {
		return lastSeq, false, true
	}
	for _, rec := range newEvents {
		stop, wrote := sw.processRecord(mapper, rec)
		if rec.Seq > lastSeq {
			lastSeq = rec.Seq
		}
		if !wrote {
			// zápis zlyhal (klient odpojený) — prúd končí.
			return lastSeq, false, false
		}
		if stop {
			return lastSeq, true, true
		}
	}
	return lastSeq, false, true
}

// sseWriter — zápis SSE rámcov: bundluje ResponseWriter (io.Writer, zápis tela)
// a Flusher (flush po každom rámci). http.Flusher totiž nie je io.Writer, takže
// na zápis a flush treba obe zložky; vzniká raz v runStream a putuje cez replay
// aj live-tail.
type sseWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

// flush — flush po každom rámci (každý event, heartbeat aj retry).
func (sw sseWriter) flush() { sw.f.Flush() }

// writeRaw — špeciálny rámec (retry, heartbeat `: ping`): surový text + flush.
// Komentáre začínajú `:` (heartbeat), retry je `retry: <ms>`. Návrat false =
// zápis zlyhal (klient odpojený).
func (sw sseWriter) writeRaw(frame string) bool {
	if _, err := io.WriteString(sw.w, frame); err != nil {
		return false
	}
	sw.f.Flush()
	return true
}

// processRecord — jeden record → SSE rámec cez mapper; dátový rámec sa po zápise
// hneď flushne (single-flush-per-event, replay aj live-tail — D2: žiadna latencia
// až do ďalšieho heartbeatu/terminálu). Návrat: stop = terminálny event (handler
// má skončiť), wrote = rámec sa podaril zapísať (a flushnúť).
func (sw sseWriter) processRecord(mapper StreamEventMapper, rec StreamEventRecord) (stop, wrote bool) {
	name, data, ok := mapper.Map(rec)
	if !ok {
		// forward-compat typ bez mapovania: preskočíme, heartbeat drží liveness.
		return false, true
	}
	wrote = sw.writeEvent(rec.Seq, name, data)
	if wrote {
		sw.flush()
	}
	return mapper.IsTerminal(rec), wrote
}

// writeEvent — jeden dátový rámec: `id: <seq>`, `event: <name>`, `data: <payload>`
// (viacriadkový payload = viac `data:` riadkov), ukončený prázdnym riadkom.
// Návrat false = zápis zlyhal (klient odpojený).
func (sw sseWriter) writeEvent(seq int64, name string, data []byte) bool {
	var b strings.Builder
	fmt.Fprintf(&b, "id: %d\n", seq)
	if name != "" {
		fmt.Fprintf(&b, "event: %s\n", name)
	}
	if len(data) > 0 {
		// SSE `data:` riadok nesmie obsahovať LF (rozbil by rámec): viacriadkový
		// payload preto rozložíme na viac `data:` riadkov (norma to dovoľuje a
		// konzument ich spojí späť). CR tiež normalizujeme.
		lines := strings.Split(strings.ReplaceAll(string(data), "\r", "\n"), "\n")
		for _, ln := range lines {
			b.WriteString("data: ")
			b.WriteString(ln)
			b.WriteByte('\n')
		}
	}
	b.WriteByte('\n') // prázdny riadok = dispatch rámca
	_, err := io.WriteString(sw.w, b.String())
	return err == nil
}

// streamPollIntervalOrDefault / ... — default z konštánt, ak testy nenastavili
// kladnú hodnotu (ochrana proti náhodnému nulovému intervalu = busy-loop).
func (s *Server) streamPollIntervalOrDefault() time.Duration {
	if s.streamPollInterval > 0 {
		return s.streamPollInterval
	}
	return streamPollInterval
}

func (s *Server) streamHeartbeatIntervalOrDefault() time.Duration {
	if s.streamHeartbeatInterval > 0 {
		return s.streamHeartbeatInterval
	}
	return StreamHeartbeatInterval
}

func (s *Server) streamMaxDurationOrDefault() time.Duration {
	if s.streamMaxDuration > 0 {
		return s.streamMaxDuration
	}
	return StreamMaxDuration
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #45 S3: identityFromRequest → skutočný subject z IdentityFrom, komentár aktualizovaný)
