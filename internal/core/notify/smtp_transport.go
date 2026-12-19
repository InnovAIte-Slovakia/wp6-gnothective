package notify

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SMTP transport (requirement, M4b delivery) — jediná konkrétna
// implementácia DeliverySeam (outbox.go:223-227). Reálne odoslanie správy cez
// relay (CR-3: smtp.example.com:25, no AUTH) pomocou stdlib net/smtp a
// explicitného dialógu. Príjemcovia musia byť z domén v allowliste
// GNOT_SMTP_ALLOWED_DOMAINS (D1; prázdny zoznam = fail-closed).
//
// Prečo je to v `notify` a nie v cmd: balík ostáva implementáciou seamu, ktorý
// core definuje (DeliverySeam), nie wiringom — cmd ho len zmontuje. Vlastná
// malá štruktúra SmtpConfig (nie config.Config) je nevyhnutná, lebo core nesmie
// importovať config (§4.5, rovnaké pravidlo ako AuthorityConfig).
//
// Žiadny vlastný goroutine, žiadny ticker („job nesmie rozbiť
// trace", pitfall note): `ctx` sa predáva ďalej a dial rešpektuje jeho
// deadline. STARTTLS je výhradne „auto" (opportunistic strict-verify): overenie
// sa NIKDY nevypína (frozen-spec MUST NOT, D5).

const (
	// smtpDialTimeout — horná hranica času na nadviazanie TCP spojenia s
	// relayom. Nie je to ladenie: normuje „10 s trieda" ako
	// worst-case per-delivery timeout (circuit breaker na SMTP/Loki call);
	// rovnaký rád drží DefaultNotifyOutboxLease=90 s (9× rezerva). Platí len
	// keď `ctx` nemá vlastný deadline — inak víťazí skorší z oboch (net.Dialer).
	smtpDialTimeout = 10 * time.Second
	// smtpClientHost — fallback lokálneho mena pre EHLO/HELO, ak os.Hostname()
	// zlyhá alebo vráti prázdne meno (smtp Hello vyžaduje neprázdny argument).
	smtpClientHost = "gnothective"
	// smtpMessageIDDomain — doména v Message-ID. Stabilná, odvodená od domény
	// odosielateľa; Message-ID je deterministický hash obsahu (outbox.go:110-120
	// nemá ID pole — impl-plan 2f), takže rovnaký obsah = rovnaké Message-ID.
	smtpMessageIDDomain = "example.com"
	// smtpStartTLSAuto — jediná povolená hodnota GNOT_SMTP_STARTTLS (D5).
	smtpStartTLSAuto = "auto"
)

// SmtpConfig — vstup pre NewSmtpTransport. notify nesmie importovať config
// (core §4.5), preto vlastná štruktúra; cmd wiring ju plní z config.Config
// (SmtpHost/SmtpPort/SmtpFrom/SmtpStartTLS).
type SmtpConfig struct {
	// Host — hostname relaye (nie URL: dialí sa priamo EHLO/MAIL/RCPT/DATA).
	Host string
	// Port — port relaye (1..65535).
	Port int
	// From — adresa odosielateľa (bare SMTP address, nie "Name <addr>").
	From string
	// StartTLS — STARTTLS mód. Jediná povolená hodnota je "auto".
	StartTLS string
	// AllowedDomains — allowlist domén príjemcov (D1): prázdny
	// zoznam = fail-closed (zamietnuť všetko), nikdy nie allow-all.
	AllowedDomains []string
	// TLSServerName — meno pre overenie STARTTLS certifikátu (D2)
	// prázdne ⇒ Host. InsecureSkipVerify ostáva false.
	TLSServerName string
}

// SmtpTransportOption — voliteľná konfigurácia primárne pre testy (injekcia
// dôveryhodného root CA poolu bez zmeny produkčného správania).
type SmtpTransportOption func(*SmtpTransport)

// WithRootCAs — injekcia poolu koreňových certifikátov. nil = systémové korene
// (produkcia, strict verify). Testy tak overia TLS cestu s vlastnou CA.
func WithRootCAs(pool *x509.CertPool) SmtpTransportOption {
	return func(t *SmtpTransport) { t.rootCAs = pool }
}

// SmtpTransport — doručenie jednej správy cez SMTP relay. Implementuje
// DeliverySeam (compile-time assertion nižšie). Nepremenná po zostrojení okrem
// ctx-respektujúceho dialu; žiadny vnútorný stav pokusu (all-or-nothing per
// správa, D3).
type SmtpTransport struct {
	host        string
	port        int
	from        string
	starttls    string
	dialTimeout time.Duration
	rootCAs     *x509.CertPool // nil → systémové korene (strict verify)
	clientHost  string         // lokálne meno pre EHLO/HELO (os.Hostname() + fallback)
	// allowedDomains — allowlist domén príjemcov z konfigurácie (D1).
	// Prázdny zoznam = fail-closed (zamietnuť všetko), nikdy nie allow-all.
	allowedDomains []string
	// tlsServerName — meno pre overenie STARTTLS certifikátu (D2)
	// prázdne ⇒ Host (pôvodné správanie), InsecureSkipVerify ostáva false.
	tlsServerName string
}

// compile-time: SmtpTransport MUSÍ byť DeliverySeam (outbox.go:223-227).
var _ DeliverySeam = (*SmtpTransport)(nil)

// NewSmtpTransport — konštrukcia s fast-fail validáciou vstupov (D1/D5):
// port mimo 1..65535, prázdny from/host alebo starttls != "auto" vráti chybu
// hneď (žiadny polovičný transport). dialTimeout je fixná konštanta (smtpDialTimeout).
func NewSmtpTransport(cfg SmtpConfig, opts ...SmtpTransportOption) (*SmtpTransport, error) {
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("smtp: port out of range 1..65535, got %d", cfg.Port)
	}
	if strings.TrimSpace(cfg.From) == "" {
		return nil, errors.New("smtp: from is empty (a sender must be set)")
	}
	if cfg.StartTLS != smtpStartTLSAuto {
		return nil, fmt.Errorf("smtp: starttls must be %q, got %q", smtpStartTLSAuto, cfg.StartTLS)
	}
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		return nil, errors.New("smtp: host is empty (a relay must be set)")
	}
	ch, err := os.Hostname()
	if err != nil || strings.TrimSpace(ch) == "" {
		ch = smtpClientHost
	}
	t := &SmtpTransport{
		host:        host,
		port:        cfg.Port,
		from:        cfg.From,
		starttls:    cfg.StartTLS,
		dialTimeout: smtpDialTimeout,
		clientHost:  ch,
		// Vlastná kópia allowlistu: transport nesmie zdieľať pole s volajúcim
		// (mutácia config.Config po montáži by ticho zmenila allowlist).
		allowedDomains: append([]string(nil), cfg.AllowedDomains...),
		tlsServerName:  strings.TrimSpace(cfg.TLSServerName),
	}
	for _, opt := range opts {
		opt(t)
	}
	return t, nil
}

// Deliver — pokus o doručenie jednej správy (DeliverySeam.Deliver).
//
// All-or-nothing per správa (D3): validuje VŠETKÝCH príjemcov proti allowlistu
// domén z konfigurácie (case-insensitive, D1) EŠTE pred dialom →
// príjemca mimo allowlistu = trvalá chyba bez akéhokoľvek sieťového I/O.
// Prázdny allowlist = fail-closed (zamietnutý každý). V transakcii: akýkoľvek
// RCPT 5xx = prerušenie pred DATA (žiadny partial send), 4xx/connection chyba =
// dočasná chyba. Úspešné DATA (250) = doručené; QUIT je best-effort (jeho
// zlyhanie po 250 už odoslanie nezvráti — inak by retry vyrobil duplicitu).
func (t *SmtpTransport) Deliver(ctx context.Context, msg OutboxMessage) error {
	// 2a: validácia príjemcov BEZ dialu (mimo allowlistu = trvalá chyba, D1).
	if err := t.validateRecipients(msg.Recipients); err != nil {
		return err
	}
	// ctx už zrušený ⇒ okamžitá dočasná chyba, žiadny dial.
	if err := ctx.Err(); err != nil {
		return newSmtpTemporary(0, "", fmt.Sprintf("context cancelled before dial: %v", err))
	}

	// 2b: dial s rešpektovaním ctx deadline (whichever je skôr).
	conn, err := t.dialSMTP(ctx)
	if err != nil {
		// connection-level chyba (refused/timeout) ⇒ dočasná (D2).
		return err
	}
	defer func() { _ = conn.Close() }()

	client, err := smtp.NewClient(conn, t.host)
	if err != nil {
		return newSmtpTemporary(0, "", fmt.Sprintf("new client: %v", err))
	}
	// Close po Quit je no-op (textproto.Close len uzavrie spojenie); safety pre
	// cestu chyby (abort pred Quit).
	defer func() { _ = client.Close() }()

	if err := client.Hello(t.clientHost); err != nil {
		return newSmtpTemporary(0, "", fmt.Sprintf("EHLO %q: %v", t.clientHost, err))
	}

	// 2c: STARTTLS=auto — vyjedná sa IBA ak je inzerovaný, strict-verify VŽDY.
	if t.starttls == smtpStartTLSAuto {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(t.tlsConfig()); err != nil {
				// handshake fail ⇒ dočasná (retry); transport NIKDY nepokračuje
				// polovičný-TLS a NIKDY nevypína overenie.
				return newSmtpTemporary(0, "", fmt.Sprintf("STARTTLS handshake: %v", err))
			}
		}
	}

	// 2d: MAIL FROM — chyba sa klasifikuje podľa číselného kódu (D2).
	if err := client.Mail(t.from); err != nil {
		return classifyReply(err, "")
	}

	// 2e: RCPT pre každého príjemcu; prvá chyba preruší pred DATA (verifyRecipients).
	if err := t.verifyRecipients(client, msg.Recipients); err != nil {
		return err
	}

	// 2f: DATA — zápis RFC 5322 správy s terminálnym DOT (klasifikácia v writeData).
	if err := t.writeData(client, t.from, msg); err != nil {
		return err
	}

	// 2g: QUIT best-effort. DATA už potvrdilo 250 ⇒ správa je odoslaná; zlyhanie
	// QUITu (napr. timeout po úspešnom DATA) už odoslanie nezvráti — vrátime nil,
	// inak by retry vyrobil duplicitné doručenie.
	_ = client.Quit()
	return nil
}

// writeData — 2f: zápis RFC 5322 správy cez SMTP DATA s terminálnym DOT. Volané
// až po úspešných MAIL+RCPT (žiadny partial send, D3). Chyba zápisu je dočasná,
// finálna odpoveď z Close sa klasifikuje podľa číselného kódu (D2).
func (t *SmtpTransport) writeData(client *smtp.Client, from string, msg OutboxMessage) error {
	w, err := client.Data()
	if err != nil {
		return classifyReply(err, "")
	}
	if _, err := w.Write(buildMessage(from, msg, time.Now())); err != nil {
		_ = w.Close()
		return newSmtpTemporary(0, "", fmt.Sprintf("write DATA: %v", err))
	}
	if err := w.Close(); err != nil {
		// Close číta finálne 250; ne-2xx klasifikuje podľa kódu.
		return classifyReply(err, "")
	}
	return nil
}

// verifyRecipients — 2e: pošle RCPT TO pre každého príjemcu; prvá 5xx/4xx/
// connection chyba preruší ešte pred DATA (žiadny partial send, D3). Chyba sa
// klasifikuje podľa číselného kódu (classifyReply). Na rozdiel od validateRecipients
// (statická kontrola allowlistu domén pred dialom) ide o reálny RCPT v transakcii.
func (t *SmtpTransport) verifyRecipients(client *smtp.Client, recipients []string) error {
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt); err != nil {
			return classifyReply(err, rcpt)
		}
	}
	return nil
}

// dialSMTP — 2b: nadviaže TCP spojenie s relayom s rešpektovaním ctx deadline
// (whichever je skôr: ctx deadline alebo smtpDialTimeout). Connection-level
// chyba (refused/timeout) je dočasná, nie *textproto.Error (D2).
func (t *SmtpTransport) dialSMTP(ctx context.Context) (net.Conn, error) {
	addr := net.JoinHostPort(t.host, strconv.Itoa(t.port))
	dialer := net.Dialer{}
	if dl, ok := ctx.Deadline(); ok {
		dialer.Deadline = dl
	} else {
		dialer.Deadline = time.Now().Add(t.dialTimeout)
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, newSmtpTemporary(0, "", fmt.Sprintf("dial %s: %v", addr, err))
	}
	return conn, nil
}

// Check — ľahká sonda zdravia relayu: dial + EHLO + QUIT s krátkym deadline.
// Používa ju smtpPinger (S5, deps.go D7). nil = relay odpovedá; chyba =
// transport nedostupný (dial/EHLO zlyhal). STARTTLS v sonde nevyjednávame
// (impl-plan D7: „dial + EHLO + Quit") — stačí overiť, že relay žije.
func (t *SmtpTransport) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("smtp check: context: %w", err)
	}
	addr := net.JoinHostPort(t.host, strconv.Itoa(t.port))
	dialer := net.Dialer{}
	if dl, ok := ctx.Deadline(); ok {
		dialer.Deadline = dl
	} else {
		dialer.Deadline = time.Now().Add(t.dialTimeout)
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp check: dial %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	client, err := smtp.NewClient(conn, t.host)
	if err != nil {
		return fmt.Errorf("smtp check: new client: %w", err)
	}
	defer func() { _ = client.Close() }()
	if err := client.Hello(t.clientHost); err != nil {
		return fmt.Errorf("smtp check: EHLO: %w", err)
	}
	return client.Quit()
}

// tlsConfig — TLS konfigurácia pre STARTTLS. ServerName = TLSServerName ak je
// neprázdne, inak Host (D2: relay adresovaný IP/menom mimo SAN
// potrebuje overiť certifikát proti menu, ktoré naozaj predstavuje). Ostatné
// polia sa override-om nemenia: InsecureSkipVerify = false (overenie sa NIKDY
// nevypína), RootCAs = injectnutý pool alebo nil (systémové korene).
func (t *SmtpTransport) tlsConfig() *tls.Config {
	serverName := t.host
	if t.tlsServerName != "" {
		serverName = t.tlsServerName
	}
	return &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: false, // #nosec G402 -- overenie sa nikdy nevypína (frozen-spec MUST NOT)
		RootCAs:            t.rootCAs,
	}
}

// validateRecipients — každý príjemca MUSÍ byť z domény v allowliste
// (case-insensitive, D1). Akákoľvek odchýlka ⇒ trvalá chyba
// (príjemca mimo allowlistu = zamietnutie BEZ kontaktu relayu). PRÁZDNY
// allowlist je fail-closed: zamietne každého príjemcu — nikdy nie allow-all.
// Prázdny zoznam príjemcov nie je chyba (core to považuje za stav, nie chybu).
func (t *SmtpTransport) validateRecipients(recipients []string) error {
	var bad []string
	for _, r := range recipients {
		if !hasAllowedRecipientDomain(r, t.allowedDomains) {
			bad = append(bad, r)
		}
	}
	if len(bad) > 0 {
		var reason string
		if len(t.allowedDomains) == 0 {
			reason = "recipient domain allowlist is empty (fail-closed: every recipient is rejected)"
		} else {
			reason = fmt.Sprintf("recipient is not from an allowed domain (allowed domains: %s)",
				strings.Join(t.allowedDomains, ", "))
		}
		return newSmtpPermanent(0, strings.Join(bad, ", "), reason)
	}
	return nil
}

// hasAllowedRecipientDomain — true, ak doména adresy (časť za posledným „@")
// je v allowliste, porovnanie case-insensitive (D1). Allowlist nesie
// konfigurácia (GNOT_SMTP_ALLOWED_DOMAINS), kód nemá žiadnu doménu zapečenú.
// Prázdny allowlist ⇒ false pre každú adresu (fail-closed, nikdy allow-all).
// Adresa bez „@" ⇒ false.
func hasAllowedRecipientDomain(addr string, allowed []string) bool {
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return false
	}
	domain := addr[at+1:]
	for _, a := range allowed {
		if strings.EqualFold(domain, strings.TrimSpace(a)) {
			return true
		}
	}
	return false
}

// classifyReply — klasifikácia SMTP chyby podľa číselného kódu (D2). Chyby
// protokolu nesie *textproto.Error s pôvodným kódom: trvalá chyba je IBA
// code >= 500 s výnimkou 503 (D3) — 503 „bad sequence of commands"
// znamená, že server odmietol poradie príkazov, nie správu, takže retry je
// správna reakcia. Všetko ostatné (4xx vrátane 421/450, 503, connection-level
// chyby, dial, EOF, timeout) ⇒ dočasná, retry. Reason nesie text servera
// VERBATIM (te.Msg) za kódom, aby operátor v logu videl skutočný dôvod.
// Žiadne parsovanie reťazca — DrainOnce (S3) klasifikuje cez IsPermanent
// (typed check).
func classifyReply(err error, recipient string) error {
	if err == nil {
		return nil
	}
	var te *textproto.Error
	if errors.As(err, &te) {
		reason := fmt.Sprintf("smtp reply code %d", te.Code)
		if msg := strings.TrimSpace(te.Msg); msg != "" {
			reason = fmt.Sprintf("%s: %s", reason, msg)
		}
		if te.Code >= 500 && te.Code != 503 {
			return newSmtpPermanent(te.Code, recipient, reason)
		}
		return newSmtpTemporary(te.Code, recipient, reason)
	}
	// Nie je to *textproto.Error (connection/inštrument) ⇒ dočasná.
	return newSmtpTemporary(0, recipient, err.Error())
}

// IsPermanent — classifikátor pre DrainOnce (S3): errors.As na SmtpPermanentError,
// NIE parsovanie Error(). Trvalá chyba = SmtpPermanentError (vrátane rejectu
// externého príjemcu pred dialom, kde Code=0).
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	var pe *SmtpPermanentError
	return errors.As(err, &pe)
}

// SmtpPermanentError — trvalá chyba doručenia: SMTP kód >= 500 alebo reject
// externého príjemca pred dialom (Code=0). Stav riadku → failed (D4), bez retry.
type SmtpPermanentError struct {
	// Code — SMTP reply kód (>= 500); 0 pre validáciu pred dialom (nie SMTP reply).
	Code int
	// Recipient — príjemca, ktorého sa chyba týka (prázdne, ak nie je viazaný
	// na jedného príjemcu, napr. externý zoznam pred dialom).
	Recipient string
	// Reason — ľudský popis (voľný text pre operátora; nie je label metriky).
	Reason string
}

func (e *SmtpPermanentError) Error() string {
	if e.Recipient != "" {
		return fmt.Sprintf("smtp permanent [%d] <%s>: %s", e.Code, e.Recipient, e.Reason)
	}
	return fmt.Sprintf("smtp permanent [%d]: %s", e.Code, e.Reason)
}

// SmtpTemporaryError — dočasná chyba: SMTP 4xx, connection-level chyba, timeout
// alebo handshake fail. Stav riadku ostáva pending, pokus sa opakuje s backoffom
// (OutboxBackoff 30 s → 1 h → 6 h, DEP-01 „žiadna strata").
type SmtpTemporaryError struct {
	// Code — SMTP reply kód (4xx); 0 pre connection/inštrumentálne chyby.
	Code int
	// Recipient — príjemca, ktorého sa chyba týka (prázdne, ak nie je viazaný).
	Recipient string
	// Reason — ľudský popis (voľný text pre operátora).
	Reason string
}

func (e *SmtpTemporaryError) Error() string {
	if e.Recipient != "" {
		return fmt.Sprintf("smtp temporary [%d] <%s>: %s", e.Code, e.Recipient, e.Reason)
	}
	return fmt.Sprintf("smtp temporary [%d]: %s", e.Code, e.Reason)
}

// newSmtpPermanent — helper konštruktor trvalej chyby (Code môže byť 0 pre
// validáciu pred dialom).
func newSmtpPermanent(code int, recipient, reason string) error {
	return &SmtpPermanentError{Code: code, Recipient: recipient, Reason: reason}
}

// newSmtpTemporary — helper konštruktor dočasnej chyby (Code môže byť 0 pre
// connection-level chyby).
func newSmtpTemporary(code int, recipient, reason string) error {
	return &SmtpTemporaryError{Code: code, Recipient: recipient, Reason: reason}
}

// buildMessage — RFC 5322 správa: hlavičky From/To/Subject/Date/Message-ID,
// prázdny riadok, telo. To = čiarkami zoznam príjemcov; Subject = UTF-8
// (mime Q-encoding pre ne-ASCII, inak priamy ASCII-safe zápis); Date = aktuálny
// čas (skutočná pečiatka odoslania); Message-ID = deterministický hash obsahu
// (OutboxMessage nemá ID pole — outbox.go:110-120, impl-plan 2f), takže rovnaký
// obsah = rovnaké Message-ID (idempotencia pri retry).
func buildMessage(from string, msg OutboxMessage, now time.Time) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(msg.Recipients, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", encodeSubject(msg.Subject))
	fmt.Fprintf(&b, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: %s\r\n", messageID(from, msg))
	// Threading hlavičky (requirement #41, impl-plan 3): In-Reply-To/References/
	// X-Gnothective-Members iba keď správa patrí do clusteru (clusterID != "");
	// inak threadHeaderBlock vráti prázdne ⇒ digest/standalone správa bez vlákna.
	b.WriteString(threadHeaderBlock(msg))
	b.WriteString("\r\n")
	b.WriteString(msg.Body)
	return []byte(b.String())
}

// threadRootID — deterministický koreň vlákna pre cluster (requirement #41, impl-plan
// 2, research U1): "<" + hex(sha256("gnothective-thread:v1:"+cluster_id)) +
// "@example.com>". Čistá funkcia (žiadny čas ani random) ⇒ rovnaký cluster =
// rovnaký koreň, teda byte-identické In-Reply-To/References pri retry. Reuse
// smtpMessageIDDomain (smtp_transport.go:49); salt "gnothective-thread:v1:"
// oddeľuje namespace od content-hash Message-ID (messageID), takže sa hodnoty
// nikdy nekolidli (dva rôzne clustre ani content nikdy nedajú ten istý koreň).
func threadRootID(clusterID string) string {
	h := sha256.New()
	// Write do sha256 hashu zlyhať nemôže (hash.Hash.Write vždy vráti (n, nil));
	// _, _ = explicitne zahadzuje OBE hodnoty (jedno _ = by bol compile error,
	// pitfall note).
	_, _ = io.WriteString(h, "gnothective-thread:v1:"+clusterID)
	return fmt.Sprintf("<%x@%s>", h.Sum(nil), smtpMessageIDDomain)
}

// threadHeaderBlock — doplnkové hlavičky vlákna (requirement #41, impl-plan 3)
// In-Reply-To + References = koreň vlákna (jeden element, parentless parent
// RFC 5322 §3.6.4.1) + X-Gnothective-Members = fingerprinty členov. Vrátia sa
// PRÁZDNE, ak clusterID == "" (digest/standalone správa — žiadne vlákno, U4).
// Vložené za Message-ID (poradie: From, To, Subject, Date, Message-ID, thread).
func threadHeaderBlock(msg OutboxMessage) string {
	if msg.ClusterID == "" {
		return ""
	}
	root := threadRootID(msg.ClusterID)
	var b strings.Builder
	fmt.Fprintf(&b, "In-Reply-To: %s\r\n", root)
	fmt.Fprintf(&b, "References: %s\r\n", root)
	fmt.Fprintf(&b, "X-Gnothective-Members: %s\r\n", membersHeader(msg.Members))
	return b.String()
}

// membersHeader — hodnoty "fp-<16hex>" (impl-plan 6), sorted
// ascending, oddelené ", " (impl-plan 3). Kópia vstupu sa triedi lokálne ⇒
// poradie členov v riadku neovplyvní bajty hlavičky (determinizmus, retry
// identita — frozen-spec 6). Prázdni členovia = prázdna hlavička.
func membersHeader(members []string) string {
	if len(members) == 0 {
		return ""
	}
	fps := make([]string, len(members))
	copy(fps, members)
	sort.Strings(fps)
	for i := range fps {
		fps[i] = "fp-" + fps[i]
	}
	return strings.Join(fps, ", ")
}

// encodeSubject — Subject hlavička: čistý ASCII (0x20–0x7e) ide priamo (čitateľné
// „Hello World", nie Q-kódovanie s podtržítkami), ne-ASCII sa zakóduje mime
// Q-encoding do tvaru =?utf-8?q?...?= (RFC 2047, mail-friendly UTF-8).
func encodeSubject(subject string) string {
	if subject == "" {
		return ""
	}
	for i := 0; i < len(subject); i++ {
		if subject[i] < 0x20 || subject[i] > 0x7e {
			return mime.QEncoding.Encode("utf-8", subject)
		}
	}
	return subject
}

// messageID — deterministický Message-ID z obsahu (from + príjemcovia + predmet
// + telo, separátor NUL, aby hranice boli jednoznačné). Tvar <sha256hex@doména>
// podľa RFC 5322 (msg-id = \"<\" id-left \"@\" id-right \">\"\).
func messageID(from string, msg OutboxMessage) string {
	h := sha256.New()
	// Write do sha256 hashu zlyhať nemôže: hash.Hash.Write (a tým aj io.WriteString) vždy vráti (n, nil).
	_, _ = io.WriteString(h, from)
	_, _ = io.WriteString(h, "\x00")
	for _, r := range msg.Recipients {
		_, _ = io.WriteString(h, r)
		_, _ = io.WriteString(h, "\x00")
	}
	_, _ = io.WriteString(h, msg.Subject)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, msg.Body)
	return fmt.Sprintf("<%x@%s>", h.Sum(nil), smtpMessageIDDomain)
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
