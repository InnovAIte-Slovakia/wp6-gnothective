package notify

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// --- testy: threading hlavičky (requirement) — lokálne, bez siete. ---

// wantThreadRoot — nezávisle vypočíta očakávaný koreň vlákna pre cluster
// (rovnaký vzorec ako threadRootID, ale priamo tu, aby test overil skutočný
// sha256 výstup, nie len zhodu s implementáciou).
func wantThreadRoot(clusterID string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "gnothective-thread:v1:"+clusterID)
	return fmt.Sprintf("<%x@example.com>", h.Sum(nil))
}

// headerBlockExceptDate — hlavičkový blok správy bez riadku Date (Date je
// jediná časovo sa meniaca zložka; na porovnanie threading hlavičiek medzi
// doručením a retry ho vynecháme, aby sme nepridávali testovaciu seamu do
// exportovaného povrchu buildMessage).
func headerBlockExceptDate(msgBytes []byte) string {
	lines := strings.Split(string(msgBytes), "\r\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		if strings.HasPrefix(ln, "Date:") {
			continue
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\r\n")
}

// (a) cluster správa → presné bajty In-Reply-To/References/X-Gnothective-Members
// vrátane sorted "fp-" hodnôt + poradie za Message-ID.
func TestBuildMessageClusterThreadingHeaders(t *testing.T) {
	from := "maintainers@example.com"
	msg := testMsg("operator-a@example.com", "operator-b@example.com")
	msg.ClusterID = "cluster-xyz"
	msg.Members = []string{"def456", "abc123"} // zámerne neusporiadané
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	s := string(buildMessage(from, msg, now))

	root := wantThreadRoot("cluster-xyz")
	for _, want := range []string{
		"In-Reply-To: " + root + "\r\n",
		"References: " + root + "\r\n",
		"X-Gnothective-Members: fp-abc123, fp-def456\r\n", // sorted ascending
	} {
		if !strings.Contains(s, want) {
			t.Errorf("threading header missing %q\n---\n%s", want, s)
		}
	}
	// poradie: thread hlavičky až ZA Message-ID (From, To, Subject, Date,
	// Message-ID, potom In-Reply-To/References/X-Gnothective-Members).
	midIdx := strings.Index(s, "Message-ID:")
	irtIdx := strings.Index(s, "In-Reply-To:")
	refIdx := strings.Index(s, "References:")
	memIdx := strings.Index(s, "X-Gnothective-Members:")
	if midIdx >= irtIdx || midIdx >= refIdx || midIdx >= memIdx {
		t.Errorf("thread hlavičky musia ísť až za Message-ID: mid=%d irt=%d ref=%d mem=%d",
			midIdx, irtIdx, refIdx, memIdx)
	}
}

// (b) digest/prázdny cluster → žiadna z troch hlavičiek.
func TestBuildMessageNoThreadingHeadersWhenEmptyCluster(t *testing.T) {
	from := "maintainers@example.com"
	msg := testMsg("operator-a@example.com")
	msg.ClusterID = "" // digest/standalone
	msg.Members = []string{"abc123"}
	s := string(buildMessage(from, msg, time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)))
	for _, unwanted := range []string{"In-Reply-To:", "References:", "X-Gnothective-Members:"} {
		if strings.Contains(s, unwanted) {
			t.Errorf("prázdny cluster nesmie vyprodukovať %q\n---\n%s", unwanted, s)
		}
	}
}

// (c) determinizmus: dve volania s rovnakými dátami riadku → identický blok.
// Dedup členov rieši až kolekcia (S3, sortedKeys mapa) — nie membersHeader,
// ktorá podľa špecifikácie členov len triedi (impl-plan 3).
func TestBuildMessageThreadingDeterministic(t *testing.T) {
	from := "maintainers@example.com"
	mk := func() OutboxMessage {
		m := testMsg("operator-a@example.com")
		m.ClusterID = "cluster-xyz"
		m.Members = []string{"def456", "abc123"}
		return m
	}
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	// dve volania s rovnakými dátami riadku → identický blok (Date fixné)
	first := buildMessage(from, mk(), now)
	second := buildMessage(from, mk(), now)
	if !bytes.Equal(first, second) {
		t.Errorf("threading hlavičky musia byť deterministické pre rovnaké dáta riadku\nfirst=%q\nsecond=%q", first, second)
	}
}

// (d) retry: riadok prečítaný znovu (iný Date) → threading hlavičky identické.
func TestBuildMessageRetryPreservesThreadingHeaders(t *testing.T) {
	from := "maintainers@example.com"
	mk := func() OutboxMessage {
		m := testMsg("operator-a@example.com")
		m.ClusterID = "cluster-xyz"
		m.Members = []string{"abc123", "def456"}
		return m
	}
	// retry cestou writeData volá buildMessage(from, msg, time.Now()) — Date sa
	// mení, ale threading hlavičky (z dát riadku) ostávajú byte-identické.
	first := headerBlockExceptDate(buildMessage(from, mk(), time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)))
	second := headerBlockExceptDate(buildMessage(from, mk(), time.Date(2027, 1, 1, 8, 30, 0, 0, time.UTC)))
	if first != second {
		t.Errorf("retry: threading hlavičky sa musia rovnať pri prečítaní toho istého riadku\nfirst=%q\nsecond=%q", first, second)
	}
}

// (e) members: sorted ascending + "fp-" encoding + nemutujúci vstup.
func TestMembersHeaderSortedAndFpEncoded(t *testing.T) {
	got := membersHeader([]string{"def456", "abc123", "fff000"})
	want := "fp-abc123, fp-def456, fp-fff000"
	if got != want {
		t.Errorf("membersHeader = %q, want %q", got, want)
	}
	if membersHeader(nil) != "" {
		t.Errorf("nil členovia musia dať prázdnu hlavičku")
	}
	// vstup sa nesmie zmeniť (triedime lokálnu kópiu — dôležité pre determinizmus)
	in := []string{"bbb", "aaa"}
	_ = membersHeader(in)
	if in[0] != "bbb" || in[1] != "aaa" {
		t.Errorf("membersHeader nesmie mutovať vstup: %v", in)
	}
}

// (f) Message-ID golden guard: rovnaký content → rovnaké Message-ID ako pred
// zmenou; cluster do neho NEzasahuje (frozen-spec 3: nikdy content-coupled).
func TestBuildMessageMessageIDGoldenUnchanged(t *testing.T) {
	from := "maintainers@example.com"
	msg := testMsg("operator-a@example.com", "operator-b@example.com")
	msg.ClusterID = "cluster-xyz" // aj s kontextom musí Message-ID ostať content-hash
	msg.Members = []string{"abc123"}
	s := string(buildMessage(from, msg, time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)))

	// očakávaný Message-ID = sha256(from \x00 recipients \x00 subject \x00 body)
	h := sha256.New()
	_, _ = io.WriteString(h, from)
	_, _ = io.WriteString(h, "\x00")
	for _, r := range msg.Recipients {
		_, _ = io.WriteString(h, r)
		_, _ = io.WriteString(h, "\x00")
	}
	_, _ = io.WriteString(h, msg.Subject)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, msg.Body)
	wantID := fmt.Sprintf("<%x@example.com>", h.Sum(nil))

	if !strings.Contains(s, "Message-ID: "+wantID+"\r\n") {
		t.Errorf("Message-ID sa musí rovnať content-hash %q (cluster ho nesmie ovplyvniť)\n%s", wantID, s)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
