package notify

import (
	"context"
	"errors"
	"time"
)

// Outbox engine (requirement;, F-503:199-200) — stavový
// automat doručenia: čerpanie naplánovaných správ, pokus, plánovanie ďalšieho
// pokusu, ukončenie doručením. REALNE odoslanie je vec adaptéra (M4b #67);
// tento balík drží len PORADIE a ČAS ďalšieho pokusu.
//
// Prečo je to v `notify` a nie v `store`: balík zostáva import-free voči
// store/config/telemetry (§4.5, AK-502-8) — všetky I/O operácie idú
// cez seam rozhrania nižšie, reálne adaptéry montuje cmd/gnothective.
//
// Rozhodovacia logika je ČISTÁ: žiadny `time.Now()` (čas je vstup volajúceho —
// vzor TierInput.Now / Deps.Now), žiadne I/O okrem volaní seam-ov, žiadny
// goroutine ani ticker (periódu vlastní cmd worker; „job nesmie
// rozbiť trace" — `ctx` sa predáva ďalej, nie oddeľuje).

// TierPriority* — poradie čerpania fronty (D2, impl-plan:9). Tier je dimenzia
// z tier.go (Tier1/Tier2/TierDigest); tu je jej PREKLAD na poradové číslo.
//
// INTERPRETATÍVNE ROZHODNUTIE (flagované v impl-plan D2): recovery re-send je
// „P1-prvé" — P1 sa mapuje na Tier 1 (F-502:195: Tier 1 = okamžitá
// notifikácia kritickej kopy). Nová hodnota tieru bez mapovania tu NESMIE
// ticho vzniknúť: `OutboxPriority` pre neznámy tier vracia `OutboxPriorityLast`
// (na koniec fronty), takže neznámy tier nikdy nepredbehne P1.
const (
	// OutboxPriorityTier1 — tier1 (P1): čerpá sa PRVÝ (D2).
	OutboxPriorityTier1 = 0
	// OutboxPriorityTier2 — tier2: za tier1, pred digestom (D2).
	OutboxPriorityTier2 = 1
	// OutboxPriorityDigest — digest: posledný (denný súhrn nie je urgentný).
	OutboxPriorityDigest = 2
	// OutboxPriorityLast — neznámy tier: na koniec fronty (nikdy nepredbehne
	// P1; fail-safe voči novej hodnote tieru, nie pád).
	OutboxPriorityLast = 3
)

// OutboxPriority — tier → poradie čerpania fronty (D2). Neznámy tier (vrátane
// prázdneho reťazca) → OutboxPriorityLast: nová hodnota tieru sa nesmie ticho
// vložiť PRED P1 správu (recovery re-send musí ostať P1-prvé).
func OutboxPriority(tier string) int32 {
	switch tier {
	case Tier1:
		return OutboxPriorityTier1
	case Tier2:
		return OutboxPriorityTier2
	case TierDigest:
		return OutboxPriorityDigest
	}
	return OutboxPriorityLast
}

// OutboxBackoff — oneskorenie ĎALŠIEHO pokusu podľa počtu už vykonaných
// pokusov (D4, impl-plan:11; „retry s backoffom 30 s → 1 h → 6 h"
// F-503:200).
//
// Index = `attempts` (počet pokusov, ktoré PRÁVE zlyhali):
//   - attempts=1 → +30 s,
//   - attempts=2 → +1 h,
//   - attempts=3 → +6 h,
//   - attempts≥3 → +6 h (posledný prvok tabuľky — tabuľka sama strop nemá,
//     ale pokusov je strop: po OutboxMaxAttempts pokusoch (D1
//     review finding) riadok prejde do TERMINÁLNEHO dead-letteru, takže „nekonečné
//     pending" (review finding nález: 7/7 riadkov pending s attempts=2) sa už nemôže
//     stať. Do stropu platí DEP-01 „žiadna strata": každý pokus je
//     naplánovaný a zapísaný).
//
// ŽIADNY JITTER (R7: záväzný zdroj neexistuje — jitter ±20 % v platí
// pre investigation retry, NIE pre outbox). Deterministické oneskorenie je
// testovateľné na presné hodnoty `next_attempt_at` a nevyžaduje zdroj
// náhodnosti v core (ďalší externý vstup by porušil pure-funkcia princíp).
var OutboxBackoff = [3]time.Duration{30 * time.Second, time.Hour, 6 * time.Hour}

// NextAttemptDelay — oneskorenie ďalšieho pokusu po zlyhaní (D4). ČISTÁ
// funkcia (žiadny čas, žiadne I/O); `attempts` < 1 sa normalizuje na 1 (prvý
// pokus — volajúci nemá ako vyrobiť nulté oneskorenie omylom).
//
// attempts=0 (obrana proti chybe volajúceho, nie očakávaný vstup) → 30 s,
// aby ani chybný vstup nevyrobil okamžitý nekonečný retry.
func NextAttemptDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > len(OutboxBackoff) {
		return OutboxBackoff[len(OutboxBackoff)-1]
	}
	return OutboxBackoff[attempts-1]
}

// OutboxHeldAlertThreshold — vek, od ktorého je držaný riadok fronty
// predmetom admin alertu (requirement, DEP-01 „admin alert po
// 6 h"). 6 h je zároveň najdlhší krok retry politiky (OutboxBackoff): správa,
// ktorá neodišla v tomto okne, už nemá šancu dostať sa von vlastným rytmom —
// presne to je stav, ktorý má operátora upozorniť.
//
// Je to PRAH SIGNÁLU, nie riadiaca logika automatu: doručovanie a retry na
// ňom NEZÁVISIA. Alert samotný je repo-externý (Loki, F-503); core
// dodáva len merateľnú hodnotu (vek najstaršieho pending riadku + hĺbka
// fronty), aby pravidlo žilo na jednom mieste s ostatnými alertmi (D5).
const OutboxHeldAlertThreshold = 6 * time.Hour

// OutboxMaxAttemptsDefault — strop pokusov o doručenie, po ktorom riadok
// s DOČASNOU chybou prejde do terminálneho dead-letteru (D1
// review finding). Issue zadáva „napr. 5"; hodnota 5 je zároveň prvý pokus, ktorý
// presiahne trojkrokovú backoff tabuľku (30 s → 1 h → 6 h) — do dead-letteru
// sa teda dostane až správa, ktorá prešla CELÝ plán, nie blip.
//
// Prečo termínálny stav a nie ďalší retry: review finding nález — SMTP bol nedostupný
// celý beh, fronta sa donekonečna pokúšala a NIKTO sa o tom nedozvedel
// (žiadny dead-letter, žiadna metrika, žiadny banner). Dead-letter je
// OPERÁTORSKÝ signál, nie strata: riadok ostáva v tabuľke so stavom
// `dead_letter` + dead_lettered_at a je dohľadateľný (admin outbox karta).
const OutboxMaxAttemptsDefault int32 = 5

// ErrOutboxNoTransport — Delivery seam nie je namontovaný (SMTP nie je
// zapojený). JE TO ZLYHANÝ POKUS, nie no-op (D1, review finding): ticho
// pending fronta bez transportu je presne defect, ktorý issue reportuje.
// Chyba je dočasná (nie *SmtpPermanentError), takže sa počíta do pokusov a po
// strope končí v dead-letteri — nikdy sa nestratí bez stopy.
var ErrOutboxNoTransport = errors.New("notify: outbox transport nie je namontovaný")

// OutboxMessage — obsah jednej správy na doručenie: príjemcovia + predmet +
// telo. Nenesie ID ani čas — identitu a čas vlastní riadok fronty, nie obsah.
//
// Tvar zrkadlí store.OutboxRecord (repo_notification_outbox.go:63-71) MINUS
// polia, ktoré core nepotrebuje na doručenie (Tier/Priority/CreatedAt/
// NextAttemptAt): transport (M4b) dostane presne to, čo má odoslať.
type OutboxMessage struct {
	// Recipients — adresy (z authority matrix, notify.FinalRecipients);
	// prázdny zoznam = správa bez príjemcu (stav, nie chyba — transport
	// rozhodne, či je prázdny obálka dôvod na zlyhanie pokusu).
	Recipients []string
	// Subject — predmet (notify.Content.Subject).
	Subject string
	// Body — telo (deterministicky poskladané z notify.Content; nikdy raw
	// LLM text — AK-502-6).
	Body string
	// ClusterID — E-03 problem_cluster.ID; neprázdny = správa patrí do
	// e-mailového vlákna (requirement). Prázdny = standalone (digest) ⇒
	// žiadne threading hlavičky (In-Reply-To/References/X-Gnothective-Members).
	ClusterID string
	// Members — fingerprinty členov kopy (16-hex); v hlavičke X-Gnothective-
	// Members ako "fp-..." (sorted ascending). Hodnoty prichádzajú z riadku
	// fronty ⇒ byte-identické pri retry (frozen-spec 6, retry determinizmus).
	Members []string
}

// OutboxAttemptUpdate — NOVÉ hodnoty stavových polí po ZLYHANOM pokuse
// (pitfall note: stav sa stampuje z AKTUÁLNEHO vstupu, nikdy sa nerobí
// stale read-modify-write). Nenesie `state`: pokus nemení stav riadku —
// riadok ostáva `pending` (guard v store UPDATE to vynucuje).
type OutboxAttemptUpdate struct {
	// Attempts — celkový počet pokusov po tomto zlyhaní (attempts + 1).
	Attempts int32
	// NextAttemptAt — naplánovaný čas ďalšieho pokusu (now + NextAttemptDelay).
	NextAttemptAt time.Time
	// LastAttemptAt — čas tohto pokusu (= `now` volajúceho).
	LastAttemptAt time.Time
	// LastError — text chyby pre diagnostiku operátora (voľný text; nie je
	// label metriky — bounded labels zostávajú gnothective_outbox_depth).
	LastError string
}

// OutboxRow — jeden riadok fronty doručenia, ako ho vidí core. UUID je TEXT
// (nie pgtype.UUID): core nesmie importovať pgx/store (§4.5) —
// prevod obstaráva cmd adaptér na hranici, rovnako ako pri
// domain.NotificationRuleView.
type OutboxRow struct {
	// ID — UUID riadku ako text (store ho serializuje, adaptér parsuje).
	ID string
	// Tier — tier1|tier2|digest (bounded; tier.go konštanty).
	Tier string
	// Priority — poradie čerpania (store ho garantuje v ORDER BY; core ho
	// nesie len na diagnostiku/adaptérom — DrainOnce poradie NEPRESORTUJE).
	Priority int32
	// Attempts — počet už vykonaných (zlyhaných) pokusov.
	Attempts int32
	// Subject aj Body — obsah na doručenie.
	Subject string
	Body    string
	// Recipients — adresy správy.
	Recipients []string
	// ClusterID + Members — threading metadáta (requirement); z riadku
	// doručené do buildMessage cez Message() (smtp_transport.go).
	ClusterID string
	Members   []string
}

// Message — obsah riadku na doručenie (transport dostane len toto; žiadne
// ID/attempts — transport sa nemá rozhodovať podľa stavu fronty).
func (r OutboxRow) Message() OutboxMessage {
	return OutboxMessage{
		Recipients: r.Recipients,
		Subject:    r.Subject,
		Body:       r.Body,
		ClusterID:  r.ClusterID,
		Members:    r.Members,
	}
}

// OutboxInserter — hranica ZARADENIA správy do fronty doručenia (requirement S3
// insert path, D1): outbox riadok vzniká v okamihu rozhodnutia/emitu, NIE po
// odoslaní. Zrkadlí store.OutboxRepository.InsertOutbox; store ostáva mimo
// core. Nil inserter = zápis sa preskočí (dokumentovaná medzera montáže —
// rozhodnutie je dôležitejšie než jeho zaradenie; worker/persistencia je
// vec cmd).
//
// Oddelené od OutboxSink zámerne: zaradenie (producent rozhodnutia) a
// čerpanie (drain worker) sú dva životné cykly — držať ich v jednom rozhraní
// by nútilo každého producenta implementovať aj drain metódy.
type OutboxInserter interface {
	// InsertOutbox — zaradí správu do fronty; vracia chybu, ak zápis zlyhal
	// (volajúci ju loguje — nikdy tichý skip).
	InsertOutbox(ctx context.Context, rec OutboxInsert) error
}

// OutboxInsert — vstup pre zaradenie jednej správy (requirement S3, D1). Zrkadlí
// store.OutboxRecord (§4.5: core nesmie importovať store) — CreatedAt aj
// NextAttemptAt plní VOLAJÚCI (retry politika je vec cmd/core, nie store).
//
// Prvý pokus je OKAMŽITÝ: NextAttemptAt = CreatedAt (impl-plan S3 insert
// path). Poradie čerpania nesie Priority = OutboxPriority(tier) (D2).
type OutboxInsert struct {
	CreatedAt     time.Time
	Tier          string
	Priority      int32
	NextAttemptAt time.Time
	Subject       string
	Body          string
	Recipients    []string
	// ClusterID + Members — threading kontext (requirement); z tohto vstupu
	// ide do store.OutboxRecord pri InsertOutbox (persistencia do riadku).
	ClusterID string
	Members   []string
}

// OutboxSink — perzistenčná hranica fronty doručenia (zrkadlí
// store.OutboxRepository, repo_notification_outbox.go:33-58; store ostáva mimo
// core). Nil sink = DrainOnce je no-op (worker guard žije v cmd; core
// ostáva totálna funkcia bez paniky na chýbajúcej montáži).
//
// Mapovanie UUID: core posiela `id string`, adaptér ho parsuje na pgtype.UUID
// (a neplatný text hlási ako chybu — nie ako tichý no-op).
type OutboxSink interface {
	// Due — claim due riadkov: produkčný cmd adaptér deleguje na
	// store.ClaimOutbox, takže vrátené riadky sú UŽ rezervované pre tohto
	// workera (visibilidad push: next_attempt_at = now+lease ich robí ne-due
	// pre ostatných workerov). Poradie priority ASC, created_at ASC garantuje
	// store; core ho NEtriedi znova (D2).
	Due(ctx context.Context, now time.Time, limit int32) ([]OutboxRow, error)
	// RecordAttempt — zápis ZLYHANÉHO pokusu: attempts/next_attempt_at/
	// last_attempt_at/last_error v JEDNOM update (pitfall note).
	RecordAttempt(ctx context.Context, id string, update OutboxAttemptUpdate) error
	// MarkDelivered — úspech: state = delivered + sent_at (jeden update).
	MarkDelivered(ctx context.Context, id string, sentAt time.Time) error
	// MarkFailed — TRVALÉ zlyhanie (5xx / externý príjemca pred dialom):
	// state = failed, BEZ retry (D4, F-503:200). Jeden update, guard
	// `state = 'pending'` — doručený/failed riadok sa už nepokúša znovu.
	// `at` = čas pokusu (volajúci), `reason` = text chyby pre operátora
	// (voľný text; nie je label metriky). Klasifikáciu trvalosti robí výlučne
	// volajúci cez IsPermanent (smtp_transport.go:308) — nie parsovanie reťazca.
	MarkFailed(ctx context.Context, id string, at time.Time, reason string) error
	// MarkDeadLetter — TERMINÁLNY dead-letter po vyčerpaní stropu pokusov
	// (D1, review finding): state = dead_letter + dead_lettered_at =
	// last_attempt_at = `at` + last_error = `reason`, `attempts` = počet
	// pokusov, ktorý strop dosiahol — JEDEN update so VŠETKÝMI stavovými
	// poľami z aktuálneho vstupu (pitfall note). Guard
	// `state = 'pending'`: terminálny stav sa nikdy neprepíše druhý raz.
	//
	// Dead-letter je iný stav než `failed`: failed = trvalá chyba (5xx /
	// neplatný príjemca), dead_letter = dočasná chyba neprestala (SMTP down),
	// takže operátor musí zasiahnuť — presne to AK-1 vyžaduje („po N
	// neúspechoch je záznam v dead-letteri, nie donekonečna pending").
	MarkDeadLetter(ctx context.Context, id string, attempts int32, at time.Time, reason string) error
}

// DeliverySeam — transport na doručenie jednej správy. M4a: NIL (S3 montáž —
// reálny SMTP je M4b #67). Od D1 (review finding) NIL NIE JE no-op: pokus
// sa počíta ako ZLYHANÝ (ErrOutboxNoTransport), takže fronta bez transportu
// po strope pokusov skončí v dead-letteri namiesto tichého pending —
// implementácia (cmd adaptér) MUSÍ byť trace-safe: žiadny vlastný goroutine,
// rešpektuje ctx.
type DeliverySeam interface {
	// Deliver — pokus o doručenie; nil error = doručené (volajúci označí
	// MarkDelivered), iný error = zlyhanie pokusu (naplánuje sa ďalší,
	// alebo po strope pokusov dead-letter).
	Deliver(ctx context.Context, msg OutboxMessage) error
}

// OutboxDeps — závislosti jedného čerpania (nil = dokumentované správanie).
type OutboxDeps struct {
	// Sink — perzistenčná hranica; nil = no-op.
	Sink OutboxSink
	// Delivery — transport; nil = POKUS ZLYHÁ (ErrOutboxNoTransport, D1) a
	// počíta sa do stropu pokusov — fronta bez transportu končí v dead-letteri.
	Delivery DeliverySeam
	// Now — injektovaný čas (zero = neznámy čas → no-op: bez kotvy času sa
	// nesmie naplánovať ďalší pokus ani označiť doručenie).
	Now time.Time
	// Limit — strop čerpaných riadkov za jedno čerpanie (<= 0 → default 50,
	// rovnaký default ako RulesLimit v dispatcheri).
	Limit int32
	// MaxAttempts — strop pokusov o doručenie pre DOČASNÚ chybu (D1, issue
	// review finding); po dosiahnutí stropu riadok prejde do dead-letteru.
	// <= 0 → OutboxMaxAttemptsDefault (5); hodnota je operátorské rozhodnutie
	// (GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS), nie ladenie v kóde.
	MaxAttempts int32
}

// maxAttempts — strop pokusov s obranou pre ručne zostavený vstup (<= 0).
func (d OutboxDeps) maxAttempts() int32 {
	if d.MaxAttempts <= 0 {
		return OutboxMaxAttemptsDefault
	}
	return d.MaxAttempts
}

// OutboxDrainDefaultLimit — strop jedného čerpania, keď volajúci neurčí
// (`Limit <= 0`). Fronta je „catch-up" cesta — jedno čerpanie nesmie blokovať
// worker na neobmedzene dlho; ďalšie čerpanie príde v ďalšej perióde.
const OutboxDrainDefaultLimit = 50

// OutboxDrainResult — súhrn jedného čerpania (diagnostika a testy; žiadne
// logovanie v core — log je vec adaptéra).
type OutboxDrainResult struct {
	// Taken — počet riadkov načítaných zo sink-u.
	Taken int
	// Delivered — počet úspešne doručených (MarkDelivered prešel).
	Delivered int
	// Failed — počet zlyhaných pokusov (RecordAttempt prešel).
	Failed int
	// DeadLettered — počet riadkov, ktoré v tomto čerpaní prešli do
	// terminálneho dead-letteru (MarkDeadLetter prešel; D1, review finding).
	// Čítá sa ako prírastok metriky gnothective_notification_dead_letter_total
	// (cmd adaptér) — jeden prechod = prírastok 1.
	DeadLettered int
	// Skipped — riadky, ktoré sa v tomto čerpaní NEDOTKLI: prišli v poradí
	// za riadkom, ktorého zápis zlyhal (fronta musí ostať v poradí — preskočiť
	// dopredu by porušilo D2 P1-prvé).
	Skipped int
}

// DrainOnce — jedno čerpanie fronty doručenia (S2;, D3/D4).
//
// Priebeh:
//  1. `Sink.Due(ctx, Now, Limit)` — riadky v poradí priority ASC, created_at
//     ASC (poradie garantuje sink; core ho nepretrieďuje — jediný zdroj
//     pravdy o poradí je ORDER BY v store, repo_notification_outbox.go:113);
//  2. pre každý riadok: pokus `Delivery.Deliver(ctx, row.Message())`;
//  3. úspech → `Sink.MarkDelivered(ctx, id, Now)`;
//  4. zlyhanie → klasifikácia TYPOM chyby (nie reťazcom): trvalá
//     (IsPermanent — 5xx / externý príjemca) → `Sink.MarkFailed(ctx, id, Now,
//     err)` (state = failed, bez retry, D4); dočasná (4xx / connection) →
//     pokiaľ attempts+1 < MaxAttempts: `Sink.RecordAttempt(ctx, id,
//     {attempts+1, Now+NextAttemptDelay(attempts+1), Now, err})` — VŠETKY
//     stavové polia z aktuálneho vstupu (pitfall note); po dosiahnutí
//     stropu → `Sink.MarkDeadLetter(ctx, id, attempts, Now, err)` (D1,
//     review finding) — terminálny stav, nikdy „donekonečna pending".
//
// NO-OP (vráti prázdny výsledok, nil error): nil `Sink` alebo zero `Now`.
// Nil `Delivery` NO-OP NIE JE (D1): pokus sa počíta ako zlyhaný
// (ErrOutboxNoTransport) — fronta bez transportu musí po strope pokusov
// skončiť v dead-letteri, inak by notifikácia ticho mizla (presne review finding
// defect).
//
// Sekvenčné zámerne: žiadny goroutine, žiadny parallel fan-out. Doručenie je
// „catch-up" job (rule 3 — SMTP nikdy nie je kritická cesta)
// a sekvenčné spracovanie drží poradie P1-prvé aj koreláciu v jednom trace.
//
// ZLYHANIE ZÁPISU (sink vráti error): čerpanie sa ZASTAVÍ a chyba sa vráti
// volajúcemu (fail-loud). Pokračovať ďalšími riadkami by pri poruchovom
// zápise znamenalo tichú stratu plánu retry-u pre nedoručený riadok (DEP-01
// „žiadna strata"); `Skipped` nesie počet riadkov, ktoré sa preto nedotkli.
func DrainOnce(ctx context.Context, deps OutboxDeps) (OutboxDrainResult, error) {
	res := OutboxDrainResult{}
	if deps.Sink == nil || deps.Now.IsZero() {
		return res, nil
	}
	limit := deps.Limit
	if limit <= 0 {
		limit = OutboxDrainDefaultLimit
	}
	rows, err := deps.Sink.Due(ctx, deps.Now, limit)
	if err != nil {
		return res, err
	}
	res.Taken = len(rows)
	for i, row := range rows {
		outcome, err := drainRow(ctx, deps, row)
		if err != nil {
			// `i` je index NEspracovaného riadku (zapisoval sa práve on);
			// nedotknuté sú len riadky ZA ním — samotné `i` sa nepočíta
			// (jeho výsledok nie je známy, chyba prišla zo zápisu).
			res.Skipped = len(rows) - i - 1
			return res, err
		}
		switch outcome {
		case outboxDelivered:
			res.Delivered++
		case outboxDeadLettered:
			res.DeadLettered++
		case outboxFailed:
			res.Failed++
		}
	}
	return res, nil
}

// outboxOutcome — výsledok jedného riadku (vnútorný enum; neexportuje sa —
// volajúci potrebuje len súčty v OutboxDrainResult).
type outboxOutcome int

const (
	outboxDelivered outboxOutcome = iota
	outboxFailed
	// outboxDeadLettered — dočasná chyba dosiahla strop pokusov; riadok
	// opustil frontu do terminálneho dead-letteru (D1, review finding).
	outboxDeadLettered
)

// drainRow — pokus o jeden riadok: úspech → MarkDelivered; zlyhanie →
// klasifikácia a buď MarkFailed (trvalé), MarkDeadLetter (strop pokusov
// dosiahnutý), alebo RecordAttempt (dočasné, ešte pod stropom).
// Vráti výsledok alebo chybu zápisu (chyba zápisu NIE JE zlyhanie doručenia —
// patrí volajúcemu, viď DrainOnce).
//
// Klasifikácia je VÝHRADNE typová: `IsPermanent` (smtp_transport.go) robí
// errors.As na *SmtpPermanentError, NIE parsovanie `err.Error()` (binding
// Error-API contract, impl-plan:51) — inak by zmena formátu hlášky ticho
// prepísala retry politiku. `nil` chyba = úspech (MarkDelivered), takže
// doručený riadok nikdy nevetví do zlyhania.
func drainRow(ctx context.Context, deps OutboxDeps, row OutboxRow) (outboxOutcome, error) {
	err := deliverOnce(ctx, deps, row)
	if err == nil {
		return outboxDelivered, deps.Sink.MarkDelivered(ctx, row.ID, deps.Now)
	}
	// Trvalá chyba (5xx / externý príjemca pred dialom): riadok opúšťa frontu
	// natrvalo, state = failed, BEZ retry (D4). Guard `state = 'pending'` v
	// store metóde bráni dvojitému stampovaniu.
	if IsPermanent(err) {
		if ferr := deps.Sink.MarkFailed(ctx, row.ID, deps.Now, err.Error()); ferr != nil {
			return outboxFailed, ferr
		}
		return outboxFailed, nil
	}
	// Dočasná chyba (4xx / connection / timeout / chýbajúci transport):
	// pokus sa počíta. Po dosiahnutí stropu riadok prejde do terminálneho
	// dead-letteru (D1, review finding) — „po N neúspechoch záznam
	// v dead-letteri, nie donekonečna pending".
	attempts := row.Attempts + 1
	if attempts >= deps.maxAttempts() {
		if derr := deps.Sink.MarkDeadLetter(ctx, row.ID, attempts, deps.Now, err.Error()); derr != nil {
			return outboxFailed, derr
		}
		return outboxDeadLettered, nil
	}
	// Ešte pod stropom: plán ďalšieho pokusu s backoffom — VŠETKY stavové
	// polia z aktuálneho vstupu (pitfall note).
	update := OutboxAttemptUpdate{
		Attempts:      attempts,
		NextAttemptAt: deps.Now.Add(NextAttemptDelay(int(attempts))),
		LastAttemptAt: deps.Now,
		LastError:     err.Error(),
	}
	if uerr := deps.Sink.RecordAttempt(ctx, row.ID, update); uerr != nil {
		return outboxFailed, uerr
	}
	return outboxFailed, nil
}

// deliverOnce — jeden pokus o doručenie. Nil transport (SMTP nie je zapojený)
// je ZLYHANÝ pokus s vlastnou typovou chybou (ErrOutboxNoTransport), nie
// no-op (D1, review finding): fronta bez transportu sa musí po strope
// pokusov dostať do dead-letteru, inak notifikácia ticho mizne.
func deliverOnce(ctx context.Context, deps OutboxDeps, row OutboxRow) error {
	if deps.Delivery == nil {
		return ErrOutboxNoTransport
	}
	return deps.Delivery.Deliver(ctx, row.Message())
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: OutboxSink.Due doc komentár — clarifikácia, že produkčný adaptér doručuje CLAIMED riadky (lease via next_attempt_at))

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S3: OutboxSink.MarkFailed + drainRow trvalá/dočasná vetva cez IsPermanent; D4 5xx→failed bez retry)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #41: e-mail threading — ClusterID/Members pridané do OutboxMessage/OutboxRow/OutboxInsert + Message mapping)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D1: OutboxMaxAttemptsDefault + ErrOutboxNoTransport + OutboxSink.MarkDeadLetter + OutboxDeps.MaxAttempts + drainRow dead-letter vetva; nil Delivery = zlyhaný pokus)
