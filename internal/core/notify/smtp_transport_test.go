package notify

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- Lokálny SMTP listener harness (R-C4 precedent: net.Listen 127.0.0.1:0 +
// accept goroutine + t.Cleanup). Server hrá minimálny dialóg podľa skriptu
// subtestu; všetky prijaté príkazy loguje pre asercie („DATA nikdy neposlany",
// „žiaden MAIL po handshaku"). -race friendly: spojenia zatvorené v Cleanup,
// accept goroutine ukončená cez acceptDone. ---

type fakeSMTP struct {
	ln         net.Listener
	addr       string
	acceptDone chan struct{}

	mu       sync.Mutex
	accepts  int
	conns    []net.Conn
	commands []string

	// skript (nastavený v newFakeSMTP pred spustením acceptLoop — žiadny race)
	advertiseSTARTTLS bool
	codeMAIL          int
	rcptCodes         []int
	codeDataEnd       int
	codeQUIT          int
	tlsCert           *tls.Certificate
}

func newFakeSMTP(t *testing.T, configure func(*fakeSMTP)) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeSMTP{
		ln:          ln,
		addr:        ln.Addr().String(),
		acceptDone:  make(chan struct{}),
		codeMAIL:    250,
		codeDataEnd: 250,
		codeQUIT:    221,
	}
	if configure != nil {
		configure(f)
	}
	go f.acceptLoop()
	t.Cleanup(f.close)
	return f
}

func (f *fakeSMTP) acceptLoop() {
	defer close(f.acceptDone)
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return // listener closed (Cleanup)
		}
		f.mu.Lock()
		f.accepts++
		f.conns = append(f.conns, conn)
		f.mu.Unlock()
		go f.serve(conn)
	}
}

func (f *fakeSMTP) close() {
	_ = f.ln.Close()
	<-f.acceptDone
	f.mu.Lock()
	conns := f.conns
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close() // vynúti exit serve goroutine (žiadny leak)
	}
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	_, _ = io.WriteString(conn, "220 smtp.example.com ESMTP gnothective\r\n")
	rcptIdx := 0
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		f.record(line)
		upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			f.writeEHLO(conn)
		case strings.HasPrefix(upper, "STARTTLS"):
			_, _ = io.WriteString(conn, "220 Go ahead\r\n")
			if f.tlsCert != nil {
				tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{*f.tlsCert}})
				if err := tlsConn.Handshake(); err != nil {
					return // handshake zlyhal (broken TLS test)
				}
				br = bufio.NewReader(tlsConn)
				conn = tlsConn
			}
		case strings.HasPrefix(upper, "MAIL"):
			_, _ = io.WriteString(conn, fmt.Sprintf("%d Sender ok\r\n", f.codeMAIL))
		case strings.HasPrefix(upper, "RCPT"):
			code := f.rcptCode(rcptIdx)
			rcptIdx++
			_, _ = io.WriteString(conn, fmt.Sprintf("%d Recipient ok\r\n", code))
		case strings.HasPrefix(upper, "DATA"):
			_, _ = io.WriteString(conn, "354 End data with <CR><LF>.<CR><LF>\r\n")
			f.readData(br, conn)
		case strings.HasPrefix(upper, "QUIT"):
			_, _ = io.WriteString(conn, fmt.Sprintf("%d Bye\r\n", f.codeQUIT))
			return
		default:
			_, _ = io.WriteString(conn, "500 unrecognized\r\n")
		}
	}
}

func (f *fakeSMTP) writeEHLO(conn net.Conn) {
	if f.advertiseSTARTTLS {
		_, _ = io.WriteString(conn, "250-smtp.example.com\r\n250-SIZE 1048576\r\n250-STARTTLS\r\n250 OK\r\n")
		return
	}
	_, _ = io.WriteString(conn, "250-smtp.example.com\r\n250-SIZE 1048576\r\n250 OK\r\n")
}

func (f *fakeSMTP) readData(br *bufio.Reader, conn net.Conn) {
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		f.record("DATA " + line)
		if strings.TrimRight(line, "\r\n") == "." {
			_, _ = io.WriteString(conn, fmt.Sprintf("%d Message accepted\r\n", f.codeDataEnd))
			return
		}
	}
}

func (f *fakeSMTP) rcptCode(i int) int {
	if i < len(f.rcptCodes) {
		return f.rcptCodes[i]
	}
	if len(f.rcptCodes) > 0 {
		return f.rcptCodes[len(f.rcptCodes)-1]
	}
	return 250
}

func (f *fakeSMTP) record(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, strings.TrimRight(line, "\r\n"))
}

func (f *fakeSMTP) hasCommand(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	up := strings.ToUpper(prefix)
	for _, c := range f.commands {
		if strings.HasPrefix(strings.ToUpper(c), up) {
			return true
		}
	}
	return false
}

func (f *fakeSMTP) acceptsCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accepts
}

// --- pomocníky ---

func testCfg(addr string) SmtpConfig {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		panic(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		panic(err)
	}
	return SmtpConfig{
		Host: "127.0.0.1", Port: n, From: "maintainers@example.com", StartTLS: "auto",
		// Prázdny allowlist je fail-closed ⇒ testovací transport musí doménu
		// uviesť explicitne (example.com je RFC 2606 testovacia hodnota).
		AllowedDomains: []string{"example.com"},
	}
}

// newAllowlistTransport — transport s explicitným allowlistom pre white-box
// testy validácie príjemcov (D1). Sieť sa nedotýka: konštruktor
// nič nedialuje.
func newAllowlistTransport(t *testing.T, allowed []string) *SmtpTransport {
	t.Helper()
	tr, err := NewSmtpTransport(SmtpConfig{
		Host: "127.0.0.1", Port: 25, From: "maintainers@example.com", StartTLS: "auto",
		AllowedDomains: allowed,
	})
	if err != nil {
		t.Fatalf("NewSmtpTransport: %v", err)
	}
	return tr
}

func testMsg(recipients ...string) OutboxMessage {
	return OutboxMessage{
		Recipients: recipients,
		Subject:    "Test subject",
		Body:       "Test body line 1\r\nTest body line 2",
	}
}

// makeTLSKit — in-process CA + leaf cert (SAN IP 127.0.0.1) podpísaný CA.
func makeTLSKit(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          bigSerial(t),
		Subject:               pkix.Name{CommonName: "gnothective test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ca parse: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: bigSerial(t),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("leaf cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, pool
}

func bigSerial(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	return n
}

// refusedAddr — adresa, ktorá odmietne spojenie (listen + close).
func refusedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// --- testy: happy path ---

func TestSmtpTransportDeliverHappyPath(t *testing.T) {
	srv := newFakeSMTP(t, func(f *fakeSMTP) {
		f.advertiseSTARTTLS = false // plaintext relay
		f.rcptCodes = []int{250, 250}
	})
	tr, err := NewSmtpTransport(testCfg(srv.addr))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := tr.Deliver(context.Background(), testMsg("operator-a@example.com", "operator-b@example.com")); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if !srv.hasCommand("DATA") {
		t.Errorf("happy path: DATA must be sent")
	}
	if got := srv.acceptsCount(); got != 1 {
		t.Errorf("accepts = %d, want 1", got)
	}
}

// --- testy: validácia príjemcov (permanent, žiadny dial) ---

func TestSmtpTransportExternalRecipientPermanentNoContact(t *testing.T) {
	srv := newFakeSMTP(t, nil)
	tr, err := NewSmtpTransport(testCfg(srv.addr))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	// zmiešaný: interný + externý ⇒ trvalá chyba, NULOVÝ sieťový kontakt.
	err = tr.Deliver(context.Background(), testMsg("ok@example.com", "bad@example.invalid"))
	if err == nil {
		t.Fatal("expected permanent error for external recipient")
	}
	if !IsPermanent(err) {
		t.Errorf("external recipient must be permanent, got: %v", err)
	}
	if got := srv.acceptsCount(); got != 0 {
		t.Errorf("zero SMTP contact expected, got %d accepts", got)
	}
}

func TestSmtpTransportAllExternalPermanent(t *testing.T) {
	tr, err := NewSmtpTransport(testCfg(refusedAddr(t)))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	err = tr.Deliver(context.Background(), testMsg("x@example.com", "y@other.org"))
	if !IsPermanent(err) {
		t.Errorf("all-external must be permanent, got: %v", err)
	}
}

// --- testy: RCPT chyby (abort pred DATA) ---

func TestSmtpTransportRCPT550PermanentNoData(t *testing.T) {
	srv := newFakeSMTP(t, func(f *fakeSMTP) { f.rcptCodes = []int{250, 550} })
	tr, err := NewSmtpTransport(testCfg(srv.addr))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	err = tr.Deliver(context.Background(), testMsg("operator-a@example.com", "operator-b@example.com"))
	if err == nil {
		t.Fatal("expected permanent error on RCPT 550")
	}
	if !IsPermanent(err) {
		t.Errorf("RCPT 550 must be permanent, got: %v", err)
	}
	if srv.hasCommand("DATA") {
		t.Errorf("DATA must NEVER be sent when a RCPT fails 5xx (no partial send, D3)")
	}
	var pe *SmtpPermanentError
	if !errors.As(err, &pe) || pe.Recipient != "operator-b@example.com" {
		t.Errorf("permanent error must name offending recipient operator-b@example.com, got: %v", err)
	}
}

func TestSmtpTransportRCPT450TemporaryNoData(t *testing.T) {
	srv := newFakeSMTP(t, func(f *fakeSMTP) { f.rcptCodes = []int{250, 450} })
	tr, err := NewSmtpTransport(testCfg(srv.addr))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	err = tr.Deliver(context.Background(), testMsg("operator-a@example.com", "operator-b@example.com"))
	if err == nil {
		t.Fatal("expected temporary error on RCPT 450")
	}
	if IsPermanent(err) {
		t.Errorf("RCPT 450 must be temporary, got: %v", err)
	}
	if srv.hasCommand("DATA") {
		t.Errorf("DATA must not be sent when a RCPT fails 4xx")
	}
}

// --- testy: DATA finálna odpoveď ---

func TestSmtpTransportDataFinalClassification(t *testing.T) {
	t.Run("550-permanent", func(t *testing.T) {
		srv := newFakeSMTP(t, func(f *fakeSMTP) { f.codeDataEnd = 550 })
		tr, err := NewSmtpTransport(testCfg(srv.addr))
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		err = tr.Deliver(context.Background(), testMsg("operator-a@example.com"))
		if !IsPermanent(err) {
			t.Errorf("DATA final 550 must be permanent, got: %v", err)
		}
	})
	t.Run("450-temporary", func(t *testing.T) {
		srv := newFakeSMTP(t, func(f *fakeSMTP) { f.codeDataEnd = 450 })
		tr, err := NewSmtpTransport(testCfg(srv.addr))
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		err = tr.Deliver(context.Background(), testMsg("operator-a@example.com"))
		if IsPermanent(err) {
			t.Errorf("DATA final 450 must be temporary, got: %v", err)
		}
	})
}

// --- testy: dial zlyhanie (temporary) ---

func TestSmtpTransportDialRefusedTemporary(t *testing.T) {
	tr, err := NewSmtpTransport(testCfg(refusedAddr(t)))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	err = tr.Deliver(context.Background(), testMsg("operator-a@example.com"))
	if err == nil {
		t.Fatal("expected error on dial refused")
	}
	if IsPermanent(err) {
		t.Errorf("dial refused must be temporary, got: %v", err)
	}
}

// --- testy: STARTTLS ===

func TestSmtpTransportStartTLSBrokenTemporaryNoDowngrade(t *testing.T) {
	serverCert, _ := makeTLSKit(t)
	srv := newFakeSMTP(t, func(f *fakeSMTP) {
		f.advertiseSTARTTLS = true
		f.tlsCert = &serverCert
		f.rcptCodes = []int{250}
	})
	// klient BEZ injectnutej CA (systémové korene) ⇒ handshake zlyhá.
	tr, err := NewSmtpTransport(testCfg(srv.addr))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	err = tr.Deliver(context.Background(), testMsg("operator-a@example.com"))
	if err == nil {
		t.Fatal("expected temporary error on broken TLS")
	}
	if IsPermanent(err) {
		t.Errorf("broken TLS must be temporary (retry), got: %v", err)
	}
	if srv.hasCommand("MAIL") {
		t.Errorf("transport MUST NOT proceed to MAIL after TLS handshake failure (no plaintext downgrade)")
	}
}

func TestSmtpTransportStartTLSHappyWithInjectedCA(t *testing.T) {
	serverCert, rootCAs := makeTLSKit(t)
	srv := newFakeSMTP(t, func(f *fakeSMTP) {
		f.advertiseSTARTTLS = true
		f.tlsCert = &serverCert
		f.rcptCodes = []int{250}
	})
	tr, err := NewSmtpTransport(testCfg(srv.addr), WithRootCAs(rootCAs))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := tr.Deliver(context.Background(), testMsg("operator-a@example.com")); err != nil {
		t.Fatalf("deliver over TLS: %v", err)
	}
	if !srv.hasCommand("DATA") {
		t.Errorf("TLS happy path: DATA must be sent")
	}
}

// --- testy: Check probe ---

func TestSmtpTransportCheck(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		srv := newFakeSMTP(t, nil)
		tr, err := NewSmtpTransport(testCfg(srv.addr))
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		if err := tr.Check(context.Background()); err != nil {
			t.Errorf("check ok: %v", err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		tr, err := NewSmtpTransport(testCfg(refusedAddr(t)))
		if err != nil {
			t.Fatalf("new: %v", err)
		}
		if err := tr.Check(context.Background()); err == nil {
			t.Errorf("check refused: expected error")
		}
	})
}

// --- testy: ctx honor ---

func TestSmtpTransportCancelledCtxNoDial(t *testing.T) {
	srv := newFakeSMTP(t, nil)
	tr, err := NewSmtpTransport(testCfg(srv.addr))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // už zrušený PRED dialom
	err = tr.Deliver(ctx, testMsg("operator-a@example.com"))
	if err == nil {
		t.Fatal("expected error on cancelled ctx")
	}
	if IsPermanent(err) {
		t.Errorf("cancelled ctx must be temporary, got: %v", err)
	}
	if got := srv.acceptsCount(); got != 0 {
		t.Errorf("cancelled ctx must not dial, got %d accepts", got)
	}
}

// --- testy: konštruktor (fast-fail) ---

func TestNewSmtpTransportValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  SmtpConfig
	}{
		{"port-too-low", SmtpConfig{Host: "h", Port: 0, From: "alerts@example.com", StartTLS: "auto"}},
		{"port-too-high", SmtpConfig{Host: "h", Port: 70000, From: "alerts@example.com", StartTLS: "auto"}},
		{"empty-from", SmtpConfig{Host: "h", Port: 25, StartTLS: "auto"}},
		{"empty-host", SmtpConfig{Port: 25, From: "alerts@example.com", StartTLS: "auto"}},
		{"bad-starttls", SmtpConfig{Host: "h", Port: 25, From: "alerts@example.com", StartTLS: "off"}},
	}
	for _, c := range cases {
		if _, err := NewSmtpTransport(c.cfg); err == nil {
			t.Errorf("%s: expected fast-fail error", c.name)
		}
	}
	if _, err := NewSmtpTransport(SmtpConfig{Host: "smtp.example.com", Port: 25, From: "alerts@example.com", StartTLS: "auto"}); err != nil {
		t.Errorf("valid cfg rejected: %v", err)
	}
}

// --- testy: unexported helpers (white-box) ---

func TestValidateRecipients(t *testing.T) {
	tr := newAllowlistTransport(t, []string{"example.com", "Example.ORG"})
	// nakonfigurované domény prechádzajú (case-insensitive)
	if err := tr.validateRecipients([]string{"operator-a@example.com", "b@EXAMPLE.COM"}); err != nil {
		t.Errorf("valid recipient list (case-insensitive) rejected: %v", err)
	}
	if err := tr.validateRecipients([]string{"c@example.org"}); err != nil {
		t.Errorf("druhá nakonfigurovaná doména zamietnutá: %v", err)
	}
	err := tr.validateRecipients([]string{"operator-a@example.com", "bad@evil.com"})
	if !IsPermanent(err) {
		t.Errorf("external must yield permanent error, got: %v", err)
	}
	// suffix attack (notexample.com) nesmie prejsť cez allowlist
	if err := tr.validateRecipients([]string{"x@notexample.com"}); !IsPermanent(err) {
		t.Errorf("cudzia doména so suffixom musí byť trvalo zamietnutá, got: %v", err)
	}
	if err := tr.validateRecipients(nil); err != nil {
		t.Errorf("empty recipients should not error (core treats as state): %v", err)
	}
}

// TestValidateRecipientsEmptyAllowlistFailClosed — prázdny allowlist zamietne
// KAŽDÉHO príjemcu (trvalá klasifikácia) a správa to pomenuje; prázdny zoznam
// príjemcov ostáva stav (nie chyba), lebo sa nič neposiela.
func TestValidateRecipientsEmptyAllowlistFailClosed(t *testing.T) {
	tr := newAllowlistTransport(t, nil)
	err := tr.validateRecipients([]string{"operator-a@example.com"})
	if !IsPermanent(err) {
		t.Fatalf("prázdny allowlist musí zamietnuť príjemcu trvalo, got: %v", err)
	}
	if !strings.Contains(err.Error(), "fail-closed") {
		t.Errorf("správa musí uviesť fail-closed stav allowlistu, got: %q", err.Error())
	}
	if err := tr.validateRecipients(nil); err != nil {
		t.Errorf("prázdni príjemcovia nesmú byť chyba ani pri prázdnom allowliste: %v", err)
	}
}

// TestValidateRecipientsErrorListsDomains — error message lists configured
// allowed domains (Slovak style), so operator sees what IS allowed; runtime
// message nesmie tvrdiť zapečenú doménu, ktorá v konfigurácii nie je.
func TestValidateRecipientsErrorListsDomains(t *testing.T) {
	tr := newAllowlistTransport(t, []string{"corp.example", "ops.example"})
	err := tr.validateRecipients([]string{"bad@evil.com"})
	if err == nil {
		t.Fatal("cudzia doména musí vrátiť chybu")
	}
	msg := err.Error()
	for _, want := range []string{"corp.example", "ops.example"} {
		if !strings.Contains(msg, want) {
			t.Errorf("správa musí vypísať nakonfigurovanú doménu %q, got: %q", want, msg)
		}
	}
	if strings.Contains(msg, "@example.com") {
		t.Errorf("správa nesmie tvrdiť @example.com (zapečený literal): %q", msg)
	}
}

func TestHasAllowedRecipientDomain(t *testing.T) {
	allowed := []string{"example.com"}
	cases := map[string]bool{
		"user@example.com":    true,
		"user@EXAMPLE.com":    true,
		"user@example.com.gr": false,
		"user@notexample.com": false,
		"example.com":         false,
		"no-at-sign":          false,
		"@example.com":        true,
	}
	for addr, want := range cases {
		if got := hasAllowedRecipientDomain(addr, allowed); got != want {
			t.Errorf("hasAllowedRecipientDomain(%q) = %v, want %v", addr, got, want)
		}
	}
	// prázdny allowlist = fail-closed: žiadna adresa neprejde (nikdy allow-all)
	if hasAllowedRecipientDomain("user@example.com", nil) {
		t.Error("prázdny allowlist nesmie povoliť žiadnu adresu (fail-closed)")
	}
	// položka allowlistu sa porovnáva case-insensitive
	if !hasAllowedRecipientDomain("user@example.com", []string{"EXAMPLE.COM"}) {
		t.Error("položka allowlistu musí platiť case-insensitive")
	}
}

func TestClassifyReply(t *testing.T) {
	cases := []struct {
		name          string
		err           error
		wantPermanent bool
	}{
		{"550", &textproto.Error{Code: 550, Msg: "no such user"}, true},
		{"553", &textproto.Error{Code: 553, Msg: "bad"}, true},
		// 503 (bad sequence of commands) NIE JE trvalé odmietnutie správy:
		// server len odmieta poradie príkazov ⇒ dočasná, retry (D3).
		{"503", &textproto.Error{Code: 503, Msg: "bad sequence of commands"}, false},
		{"450", &textproto.Error{Code: 450, Msg: "try later"}, false},
		{"421", &textproto.Error{Code: 421, Msg: "service not available"}, false},
		{"conn-refused", errors.New("dial tcp 127.0.0.1:25: connect: connection refused"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := classifyReply(c.err, "r@example.com")
			if got == nil {
				if c.err != nil {
					t.Fatalf("classifyReply returned nil for non-nil err")
				}
				return
			}
			if IsPermanent(got) != c.wantPermanent {
				t.Errorf("classifyReply(%v) permanent=%v, want %v (err=%v)",
					c.err, IsPermanent(got), c.wantPermanent, got)
			}
		})
	}
}

func TestSmtpErrorTypesWrapping(t *testing.T) {
	// %w zachovanie pre errors.As (contract: DrainOnce klasifikuje typed).
	base := &SmtpPermanentError{Code: 550, Recipient: "operator-a@example.com", Reason: "rejected"}
	wrapped := fmt.Errorf("doručenie zlyhalo: %w", base)
	if !IsPermanent(wrapped) {
		t.Errorf("wrapped permanent error must still classify permanent")
	}
	var pe *SmtpPermanentError
	if !errors.As(wrapped, &pe) {
		t.Fatal("errors.As must unwrap *SmtpPermanentError through %w")
	}
	if pe.Code != 550 || pe.Recipient != "operator-a@example.com" {
		t.Errorf("unwrapped fields wrong: %+v", pe)
	}
	// dočasná cez errors.As
	tmp := &SmtpTemporaryError{Code: 450, Reason: "try later"}
	var te *SmtpTemporaryError
	if !errors.As(error(tmp), &te) {
		t.Fatal("errors.As must unwrap *SmtpTemporaryError")
	}
}

func TestBuildMessage(t *testing.T) {
	from := "maintainers@example.com"
	msg := testMsg("operator-a@example.com", "operator-b@example.com")
	out := buildMessage(from, msg, time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	s := string(out)
	for _, want := range []string{
		"From: maintainers@example.com\r\n",
		"To: operator-a@example.com, operator-b@example.com\r\n",
		"Subject: Test subject\r\n",
		"Date: ",
		"Message-ID: <",
		"\r\n\r\n", // header/body separator
		"Test body line 1",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("buildMessage missing %q\n---\n%s", want, s)
		}
	}
	// Message-ID deterministický z obsahu (rovnaký obsah = rovnaké ID).
	if !bytes.Equal(buildMessage(from, msg, time.Now()), buildMessage(from, msg, time.Now())) {
		t.Errorf("Message-ID must be deterministic for identical content")
	}
	// iný obsah = iné Message-ID
	other := msg
	other.Subject = "different"
	if bytes.Equal(buildMessage(from, msg, time.Now()), buildMessage(from, other, time.Now())) {
		t.Errorf("different content must yield different Message-ID")
	}
}

func TestEncodeSubject(t *testing.T) {
	// čistý ASCII ide priamo (nie Q-encoding s podtržítkami)
	if got := encodeSubject("Hello World"); got != "Hello World" {
		t.Errorf("ASCII subject altered: %q", got)
	}
	// ne-ASCII (Slovak diacritics) ⇒ Q-encoding RFC 2047 tvar
	got := encodeSubject("Akcia potrebná")
	if !strings.HasPrefix(got, "=?utf-8?q?") || !strings.HasSuffix(got, "?=") {
		t.Errorf("non-ASCII subject must be mime Q-encoded, got: %q", got)
	}
	if encodeSubject("") != "" {
		t.Errorf("empty subject must stay empty")
	}
}

// --- testy: D1/D2/D3 ---

// TestDeliverAllowlistConfiguredDomain — D1: príjemca v NAKONFIGUROVANEJ doméne
// prejde validáciou pred dialom a pokus skončí až na sieti (dočasná chyba), nie
// trvalým zamietnutím. Pred opravou kód pozná len zapečené "example.com", takže
// nakonfigurovaná doména je trvalo zamietnutá — toto je RED svedok defektu.
func TestDeliverAllowlistConfiguredDomain(t *testing.T) {
	cfg := testCfg(refusedAddr(t))
	cfg.AllowedDomains = []string{"corp.example"}
	tr, err := NewSmtpTransport(cfg)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	err = tr.Deliver(context.Background(), testMsg("ops@corp.example"))
	if err == nil {
		t.Fatal("refused relay must yield an error (dial fail) — nil by znamenal, že sa nedialo nič")
	}
	if IsPermanent(err) {
		t.Errorf("príjemca z nakonfigurovanej domény nesmie byť trvalo zamietnutý pred dialom, got: %v", err)
	}
}

// TestDeliverEmptyAllowlistFailClosed — D1: PRÁZDNY allowlist = fail-closed
// (zamietnuť každého príjemcu), nikdy nie allow-all. Pred opravou prázdny
// allowlist znamená „povoľ example.com" — teda allow-all pre zapečenú doménu.
func TestDeliverEmptyAllowlistFailClosed(t *testing.T) {
	cfg := testCfg(refusedAddr(t))
	cfg.AllowedDomains = nil // prázdny allowlist = fail-closed
	tr, err := NewSmtpTransport(cfg)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	err = tr.Deliver(context.Background(), testMsg("operator-a@example.com"))
	if !IsPermanent(err) {
		t.Errorf("prázdny allowlist musí zamietnuť každého príjemcu (fail-closed), got: %v", err)
	}
}

// TestTLSConfigServerNameOverride — D2: neprázdne TLSServerName mení LEN
// ServerName; Host, Port a RootCAs ostávajú nedotknuté a InsecureSkipVerify
// ostáva false. Prázdne TLSServerName = pôvodné správanie (overenie voči Hostu).
func TestTLSConfigServerNameOverride(t *testing.T) {
	pool := x509.NewCertPool()
	tr, err := NewSmtpTransport(SmtpConfig{
		Host: "relay.internal", Port: 25, From: "alerts@example.com", StartTLS: "auto",
		TLSServerName: "mx.example.com",
	}, WithRootCAs(pool))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	got := tr.tlsConfig()
	if got.ServerName != "mx.example.com" {
		t.Errorf("ServerName = %q, chcem override mx.example.com", got.ServerName)
	}
	if got.InsecureSkipVerify {
		t.Error("InsecureSkipVerify musí ostať false (overenie sa nikdy nevypína)")
	}
	if got.RootCAs != pool {
		t.Error("RootCAs musí ostať injectnutý pool (override mení len ServerName)")
	}
	if tr.host != "relay.internal" || tr.port != 25 {
		t.Errorf("override nesmie meniť host/port, got host=%q port=%d", tr.host, tr.port)
	}

	// prázdny override ⇒ overenie voči Hostu (pôvodné správanie)
	tr2, err := NewSmtpTransport(SmtpConfig{
		Host: "relay.internal", Port: 25, From: "alerts@example.com", StartTLS: "auto",
	})
	if err != nil {
		t.Fatalf("new (fallback): %v", err)
	}
	if got := tr2.tlsConfig(); got.ServerName != "relay.internal" {
		t.Errorf("prázdny TLSServerName musí padnúť na Host, got ServerName=%q", got.ServerName)
	}
	if got := tr2.tlsConfig(); got.InsecureSkipVerify {
		t.Error("InsecureSkipVerify musí ostať false aj bez override")
	}
}

// TestClassifyReplyIncludesServerText — D3: reason nesie text servera VERBATIM
// (formát drží kód a dopĺňa msg), aby operátor v logu videl skutočný dôvod
// odmietnutia. 503 (bad sequence) je DOČASNÁ — server len odmieta poradie
// príkazov, správa nie je trvalo neprijateľná.
func TestClassifyReplyIncludesServerText(t *testing.T) {
	err := classifyReply(&textproto.Error{Code: 503, Msg: "5.5.1 RCPT first"}, "ops@example.com")
	if err == nil {
		t.Fatal("classifyReply(503) nesmie vrátiť nil")
	}
	if IsPermanent(err) {
		t.Errorf("503 musí byť dočasná (retry), got permanent: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "503") {
		t.Errorf("reason musí držať kód odpovede, got: %q", msg)
	}
	if !strings.Contains(msg, "5.5.1 RCPT first") {
		t.Errorf("reason musí obsahovať text servera verbatim, got: %q", msg)
	}

	// trvalé 5xx nesie text servera tiež (operátor vidí dôvod rejectu)
	perm := classifyReply(&textproto.Error{Code: 550, Msg: "5.1.1 no such user"}, "ops@example.com")
	if !IsPermanent(perm) {
		t.Errorf("550 musí ostať trvalá, got: %v", perm)
	}
	if !strings.Contains(perm.Error(), "5.1.1 no such user") {
		t.Errorf("550 reason musí obsahovať text servera, got: %q", perm.Error())
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
