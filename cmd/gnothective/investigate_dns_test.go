package main

// requirement S2: dns_resolve handler mcpToolsRunnera — dopredný lookup
// (A/AAAA cez LookupHost + CNAME cez LookupCNAME) a reverzný PTR (LookupAddr
// keď je vstup IP adresa), mock resolver (AK-2, žiadny HTTP klient), ctx
// timeout, honest error pri NXDOMAIN/timeout, bounded výstup, tool_call event.
// Offline — žiadny reálny DNS.

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

// fakeDNSResolver — mock dnsLookup (AK-2): mapované odpovede + chyby +
// zaznamenané volania (ctx deadline detekcia pre timeout seam).
type fakeDNSResolver struct {
	hosts    map[string][]string
	hostErr  map[string]error
	cnames   map[string]string
	cnameErr map[string]error
	addrs    map[string][]string
	addrErr  map[string]error

	hostCalls   int
	cnameCalls  int
	addrCalls   int
	hadDeadline bool
}

func (f *fakeDNSResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	f.hostCalls++
	f.hadDeadline = f.hadDeadline || ctxDeadlineSet(ctx)
	if err := f.hostErr[host]; err != nil {
		return nil, err
	}
	return f.hosts[host], nil
}

func (f *fakeDNSResolver) LookupCNAME(ctx context.Context, host string) (string, error) {
	f.cnameCalls++
	if err := f.cnameErr[host]; err != nil {
		return "", err
	}
	return f.cnames[host], nil
}

func (f *fakeDNSResolver) LookupAddr(ctx context.Context, addr string) ([]string, error) {
	f.addrCalls++
	if err := f.addrErr[addr]; err != nil {
		return nil, err
	}
	return f.addrs[addr], nil
}

// ctxDeadlineSet — má ctx nastavený deadline (dnsResolveTimeout wiring).
func ctxDeadlineSet(ctx context.Context) bool {
	_, ok := ctx.Deadline()
	return ok
}

// dnsRunner — runner s mock resolverom (bridge nil-safe).
func dnsRunner(resolver dnsLookup, inv string) *mcpToolsRunner {
	return &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: inv, dns: resolver}
}

// TestMCPToolsRunnerDNSResolveForward — hostname → A/AAAA (LookupHost) +
// CNAME (LookupCNAME, keď sa líši od vstupu) + tool_call event ok=true.
func TestMCPToolsRunnerDNSResolveForward(t *testing.T) {
	res := &fakeDNSResolver{
		hosts:  map[string][]string{"gitaly.example.com": {"10.1.2.3", "10.1.2.4"}},
		cnames: map[string]string{"gitaly.example.com": "gitaly-lb.example.com."},
	}
	cl := &captureLogger{}
	r := dnsRunner(res, "inv-dns")
	r.log = cl

	out, err := r.Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "gitaly.example.com"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	for _, want := range []string{"gitaly.example.com", "A/AAAA: 10.1.2.3, 10.1.2.4", "CNAME: gitaly-lb.example.com"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if !res.hadDeadline {
		t.Fatal("resolver nedostal ctx s deadline (CustomResolver s timeoutom — issue #174)")
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["tool"] != toolDnsResolve || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-dns" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-dns", e.kv, toolDnsResolve)
	}
}

// TestMCPToolsRunnerDNSResolveCNAMEEqualsHostSkipped — kanonický CNAME ==
// vstup (LookupCNAME vracia sám seba pre non-CNAME host) → žiadny CNAME riadok.
func TestMCPToolsRunnerDNSResolveCNAMEEqualsHostSkipped(t *testing.T) {
	res := &fakeDNSResolver{
		hosts:  map[string][]string{"plain.example.com": {"10.9.9.9"}},
		cnames: map[string]string{"plain.example.com": "plain.example.com."},
	}
	out, err := dnsRunner(res, "inv-cname").Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "plain.example.com"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if strings.Contains(out, "CNAME:") {
		t.Fatalf("CNAME == host nemá renderovať riadok:\n%s", out)
	}
	if !strings.Contains(out, "A/AAAA: 10.9.9.9") {
		t.Fatalf("A/AAAA riadok chýba:\n%s", out)
	}
}

// TestMCPToolsRunnerDNSResolveReversePTR — vstup je IP → reverzný PTR
// (LookupAddr; LookupHost sa nevolá), kompaktný PTR riadok.
func TestMCPToolsRunnerDNSResolveReversePTR(t *testing.T) {
	res := &fakeDNSResolver{
		addrs: map[string][]string{"10.1.2.3": {"gitaly.example.com."}},
	}
	out, err := dnsRunner(res, "inv-ptr").Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "10.1.2.3"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(out, "PTR: gitaly.example.com") {
		t.Fatalf("PTR riadok chýba:\n%s", out)
	}
	if res.hostCalls != 0 || res.cnameCalls != 0 {
		t.Fatalf("PTR mód nesmie volať LookupHost/LookupCNAME (host=%d cname=%d)", res.hostCalls, res.cnameCalls)
	}
	if res.addrCalls != 1 {
		t.Fatalf("addrCalls = %d, očakávam 1", res.addrCalls)
	}
}

// TestMCPToolsRunnerDNSResolveReverseEmpty — žiadny PTR záznam → prázdny
// výsledok (normálny stav), NIE chyba.
func TestMCPToolsRunnerDNSResolveReverseEmpty(t *testing.T) {
	res := &fakeDNSResolver{addrs: map[string][]string{}}
	out, err := dnsRunner(res, "inv-ptr0").Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "10.1.2.99"})
	if err != nil {
		t.Fatalf("prázdny PTR → nil err, dostal %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// TestMCPToolsRunnerDNSResolveErrors — NXDOMAIN (net.DNSError) a timeout
// (ctx deadline exceeded) → honest error + tool_call ok=false.
func TestMCPToolsRunnerDNSResolveErrors(t *testing.T) {
	nx := &net.DNSError{Err: "no such host", Name: "missing.example.com", IsNotFound: true}
	res := &fakeDNSResolver{
		hostErr: map[string]error{"missing.example.com": nx},
		addrErr: map[string]error{"10.0.0.1": context.DeadlineExceeded},
	}
	cl := &captureLogger{}
	r := dnsRunner(res, "inv-err")
	r.log = cl

	_, err := r.Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "missing.example.com"})
	if err == nil || !strings.Contains(err.Error(), "no such host") {
		t.Fatalf("NXDOMAIN → honest error, dostal %v", err)
	}
	_, err = r.Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "10.0.0.1"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout → error s DeadlineExceeded, dostal %v", err)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["ok"] != false {
		t.Fatalf("tool_call kv = %v, očakávam ok=false", e.kv)
	}
}

// TestMCPToolsRunnerDNSResolveArgErrors — hostname required non-empty.
func TestMCPToolsRunnerDNSResolveArgErrors(t *testing.T) {
	r := dnsRunner(&fakeDNSResolver{}, "inv-a")
	for _, args := range []map[string]any{{}, {"hostname": "   "}} {
		if _, err := r.Run(context.Background(), toolDnsResolve, args); err == nil {
			t.Fatal("očakávam chybu (hostname required)")
		} else if !strings.Contains(err.Error(), "hostname") {
			t.Fatalf("err = %q, očakávam spomenutý key hostname", err.Error())
		}
	}
}

// TestMCPToolsRunnerDNSResolveFullRecords — D2: dôkaz pri zbere je
// PLNÝ — 30 záznamov (nad bývalý strop 20) sa všetkých uloží, žiadny "…(+N)"
// marker sa už nevygeneruje.
func TestMCPToolsRunnerDNSResolveFullRecords(t *testing.T) {
	ips := make([]string, 0, 30)
	for i := 0; i < 30; i++ {
		ips = append(ips, net.IPv4(10, 0, 0, byte(i+1)).String())
	}
	res := &fakeDNSResolver{hosts: map[string][]string{"many.example.com": ips}}
	out, err := dnsRunner(res, "inv-b").Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "many.example.com"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	for _, ip := range ips {
		if !strings.Contains(out, ip) {
			t.Fatalf("uložený dôkaz stratil záznam %q:\n%s", ip, out)
		}
	}
	for _, forbidden := range []string{"…(+", "…[skrátené]"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("dôkaz obsahuje marker orezania %q (dôkaz musí byť plný):\n%s", forbidden, out)
		}
	}
}

// TestMCPToolsRunnerDNSResolveEmptyForward — LookupHost prázdny a CNAME chýba
// → prázdny výstup, nil chyba (normálny prázdny stav).
func TestMCPToolsRunnerDNSResolveEmptyForward(t *testing.T) {
	res := &fakeDNSResolver{cnameErr: map[string]error{"empty.example.com": &net.DNSError{Err: "no cname", IsNotFound: true}}}
	out, err := dnsRunner(res, "inv-e").Run(context.Background(), toolDnsResolve, map[string]any{"hostname": "empty.example.com"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
