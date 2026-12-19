// Test dedup kľúča (requirement F-102, plan D1). Dve vrstvy
// (a) golden vektory viažu KANONICKÚ FORMU (jej zmena = nová migrácia),
// (b) deterministické vlastnosti, na ktorých stojí replay-odolnosť ingestu.
package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

// mustTS — RFC3339/RFC3339Nano vstup testu (t.Fatalf = chyba testu, nie behu).
func mustTS(t *testing.T, s string) time.Time {
	t.Helper()
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts
		}
	}
	t.Fatalf("testový timestamp %q nie je RFC3339", s)
	return time.Time{}
}

// TestDedupHashGolden — viazanie kanonickej formy: hex sha256(RFC3339Nano(ts)
// + "\n" + raw_line). Očakávané hex hodnoty počítala NEZÁVISLÁ implementácia
// (python hashlib), nie tá istá funkcia — inak by test len opakoval vlastnú
// chybu. Zmena formy = zmena týchto hodnôt = nová migrácia dedup_hash
// (odblokovala by všetky existujúce riadky a replay by prepísal retenciu).
func TestDedupHashGolden(t *testing.T) {
	cases := []struct {
		name string
		ts   string
		raw  string
		want string
	}{
		{
			name: "ns peciatka (Loki tvar)",
			ts:   "2026-09-02T16:01:18.045813112Z",
			raw:  `{"a":1}`,
			want: "9835795c5769e3725beb982d91143db744a1ac92d38c4b3aa768db01c851c0bb",
		},
		{
			name: "cela sekunda bez desatín",
			ts:   "2026-09-02T16:01:18Z",
			raw:  `{"a":1}`,
			want: "d2a95cc7d62bffc6cda1cc7226d4f7a85a7a356c29c9e082a3c4cd93e9431fa0",
		},
		{
			name: "desatiny sa kratia (RFC3339Nano, nie .500000000)",
			ts:   "2026-09-02T16:01:18.500000000Z",
			raw:  "x",
			want: "1af3b7dd66b3fa6f6368b61f8dde750266b74ad6889c7ad1b7a13a42d6e843c6",
		},
		{
			name: "prazdny raw_line (hashuje sa aj separator)",
			ts:   "2026-09-02T16:01:18Z",
			raw:  "",
			want: "51bba7b83a3e017424bf15c51c288ea97c4014cd3652e1b4b9b15c45bdd0d72e",
		},
		{
			name: "ne-ASCII raw_line (hash ide po bajtoch, nie po runes)",
			ts:   "2026-09-02T16:01:18Z",
			raw:  "caf\u00e9", // UTF-8 "café" = 6 bajtov
			want: "5a2ba641c9715ae008cff3bcaf0db7f95353e62e3ea3c9a94d4bb7a1ad365f23",
		},
	}
	for _, c := range cases {
		got := DedupHash(mustTS(t, c.ts), []byte(c.raw))
		if got != c.want {
			t.Errorf("%s: DedupHash = %s, chcelo sa %s (kanonická forma sa zmenila)", c.name, got, c.want)
		}
	}
}

// TestDedupHashIdenticalVsDifferent — AC requirement (dedup hash test): identický
// (ts, raw_line) = identický kľúč (replay sa musí zraziť na ON CONFLICT),
// iný raw_line alebo iný ts = iný kľúč (dva riadky v rovnakej sekunde
// nesmú splynúť, inak by ingest ticho zahodil druhý z nich).
func TestDedupHashIdenticalVsDifferent(t *testing.T) {
	ts := mustTS(t, "2026-09-02T16:01:18.045813112Z")
	lineA := []byte(`{"context":{"status":"anomalies_found"}}`)
	lineB := []byte(`{"context":{"status":"clean"}}`)

	base := DedupHash(ts, lineA)

	if got := DedupHash(ts, lineA); got != base {
		t.Errorf("rovnaký vstup dal iný kľúč: %s vs %s", got, base)
	}
	if got := DedupHash(ts, lineB); got == base {
		t.Errorf("iný raw_line v tom istom čase dal TO ISTÝ kľúč — replay by zahodil druhý riadok")
	}
	if got := DedupHash(ts.Add(time.Nanosecond), lineA); got == base {
		t.Errorf("o ns neskorší čas dal TO ISTÝ kľúč — ns presnosť sa stratila (RFC3339?)")
	}

	// separator je súčasťou hashovaného vstupu: kľúč nesmie byť totžný s
	// naívnym zlepením ts+raw (bez neho by sa vstupy posúvali o znaky —
	// (ts="1", raw="23") a (ts="12", raw="3") = "123").
	naive := sha256.Sum256([]byte(ts.UTC().Format(time.RFC3339Nano) + string(lineA)))
	if hex.EncodeToString(naive[:]) == base {
		t.Error("kľúč sa počíta zo zlepenca ts+raw bez separatora — forma nezodpovedá dedup.go")
	}
}

// TestDedupCanonicalShape — tvar kanonickej formy: RFC3339Nano(ts) + "\n" +
// raw_line. Kontroluje sa prefix a suffix (raw_line môže obsahovať newline
// ľubovoľne, preto nie je podstatný počet výskytov separatora).
func TestDedupCanonicalShape(t *testing.T) {
	ts := mustTS(t, "2026-09-02T16:01:18.045813112Z")
	raw := "druhy riadok\nobsahuje newline"

	got := DedupCanonical(ts, []byte(raw))
	if !strings.HasPrefix(got, "2026-09-02T16:01:18.045813112Z\n") {
		t.Errorf("canonical nezačína RFC3339Nano(ts) + separator: %q", got)
	}
	if !strings.HasSuffix(got, "\n"+raw) {
		t.Errorf("canonical nekončí separator + raw_line verbatim: %q", got)
	}
}

// TestDedupHashLocationInvariant — ten istý okamih v inom časovom pásme musí
// dať ten istý kľúč: DB a logger vracajú časy v rôznych lokalitách a bez
// UTC normalizácie by identické eventy nedostali identický dedup kľúč.
func TestDedupHashLocationInvariant(t *testing.T) {
	raw := []byte(`{"a":1}`)
	utc := mustTS(t, "2026-09-02T16:01:18.045813112Z")
	other := utc.In(time.FixedZone("CEST", 2*60*60))

	if DedupHash(other, raw) != DedupHash(utc, raw) {
		t.Errorf("kľúč závisí od časového pásma: %s != %s",
			DedupCanonical(other, raw), DedupCanonical(utc, raw))
	}
}

// TestDedupHashCharset — dedup_hash je stĺpec text s očakávaním 64 malých hex
// znakov; iný tvar by v SQL (migrácia 000021) a v porovnaní indexu nesedel.
func TestDedupHashCharset(t *testing.T) {
	got := DedupHash(mustTS(t, "2026-09-02T16:01:18Z"), []byte("x"))
	if len(got) != 64 {
		t.Fatalf("dĺžka kľúča = %d, očakávaných 64 hex znakov: %q", len(got), got)
	}
	if _, err := hex.DecodeString(got); err != nil {
		t.Errorf("kľúč nie je hex: %v", err)
	}
	if got != strings.ToLower(got) {
		t.Errorf("kľúč obsahuje veľké hex znaky (SQL porovnateľnosť): %q", got)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
