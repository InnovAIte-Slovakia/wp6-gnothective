// UUIDv7 generátor a parse (§5 "UUIDv7 všade — časovo usporiadateľné
// ID"; generuje aplikácia, nie DB — decision record). Testy sú čisté (bez DB)
// lebo ID sa musí dať overiť aj mimo klastra.
package store_test

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestNewIDLayout — RFC 9562 layout: time_ms(48) | ver(4)=7 | rand_a(12) |
// var(2)=10 | rand_b(62). Porušenie bitov by znamená, že DB/ostatní
// konzumenti ID nepoznajú verziu a triedia to ako náhodné UUID.
func TestNewIDLayout(t *testing.T) {
	id := store.NewID()
	if !id.Valid {
		t.Fatal("NewID vrátil Valid=false")
	}
	if v := id.Bytes[6] >> 4; v != 7 {
		t.Fatalf("version nibble = %x, want 7 (UUIDv7)", v)
	}
	if v := id.Bytes[8] & 0xC0; v != 0x80 {
		t.Fatalf("variant bits = %b, want 10xxxxxx (RFC 4122/9562)", v)
	}
}

// TestNewIDTimePrefix — časový prefix musí sedieť s "teraz" (inak nie je
// UUID časovo usporiadateľné a range skeny po ňom nedávajú zmysel).
func TestNewIDTimePrefix(t *testing.T) {
	before := time.Now().UnixMilli()
	id := store.NewID()
	after := time.Now().UnixMilli()

	var ms uint64
	for _, b := range id.Bytes[:6] {
		ms = ms<<8 | uint64(b)
	}
	if ms < uint64(before) || ms > uint64(after) {
		t.Fatalf("time_ms prefix = %d, mimo intervalu [%d, %d]", ms, before, after)
	}
}

// TestNewIDsUnique — kolízia primárneho kľúča by bola fatálna (crypto/rand
// zlyhanie panic-ne, ale bitové prekrytie by nie), preto 10k ťahov bez opakovania.
func TestNewIDsUnique(t *testing.T) {
	const n = 10_000
	seen := make(map[[16]byte]struct{}, n)
	for range n {
		id := store.NewID()
		if _, dup := seen[id.Bytes]; dup {
			t.Fatalf("duplicitné UUID v %d ťahoch: %x", n, id.Bytes)
		}
		seen[id.Bytes] = struct{}{}
	}
}

// TestNewIDMonotonicPrefix — monotónnosť času v poradí (neskoršie ID má
// väčší alebo rovnaký time_ms prefix).
func TestNewIDMonotonicPrefix(t *testing.T) {
	prefix := func(id pgtype.UUID) uint64 {
		var ms uint64
		for _, b := range id.Bytes[:6] {
			ms = ms<<8 | uint64(b)
		}
		return ms
	}

	prev := prefix(store.NewID())
	for range 500 {
		cur := prefix(store.NewID())
		if cur < prev {
			t.Fatalf("time_ms prefix klesol: %d → %d", prev, cur)
		}
		prev = cur
	}
}

// TestParseUUIDForms — kanonický tvar s pomlčkami, bez pomlčiek aj VEĽKÉ
// písmená musia dať ten istý bajtový obraz (vstupy prichádzajú z API aj z DB).
func TestParseUUIDForms(t *testing.T) {
	want := store.NewID()
	canonical := want.String()

	forms := []string{
		canonical,
		strings.ReplaceAll(canonical, "-", ""),
		strings.ToUpper(canonical),
		strings.ToUpper(strings.ReplaceAll(canonical, "-", "")),
	}
	for _, form := range forms {
		got, err := store.ParseUUID(form)
		if err != nil {
			t.Fatalf("ParseUUID(%q): %v", form, err)
		}
		if got != want {
			t.Fatalf("ParseUUID(%q) = %x, want %x", form, got.Bytes, want.Bytes)
		}
		if !got.Valid {
			t.Fatalf("ParseUUID(%q) vrátil Valid=false", form)
		}
	}
}

// TestParseUUIDInvalid — odmietnuť všetko, čo UUID nie je; ak by sa táto
// klička niekomu vrátila ako platné ID, dostaneme tichú kolíziu kľúčov.
func TestParseUUIDInvalid(t *testing.T) {
	bad := []string{
		"",
		"not-a-uuid",
		"00000000-0000-0000-0000-00000000000",   // 31 hex
		"00000000-0000-0000-0000-0000000000000", // 33 hex
		"zzzzzzzz-0000-0000-0000-000000000000",  // nehex znaky
		"00000000 0000 0000 0000 000000000000",  // medzery namiesto pomlčiek
	}
	for _, in := range bad {
		if got, err := store.ParseUUID(in); err == nil {
			t.Errorf("ParseUUID(%q) akceptované ako %x", in, got.Bytes)
		} else if !strings.Contains(err.Error(), "nie je UUID") {
			t.Errorf("ParseUUID(%q) neočakávaná chyba: %v", in, err)
		}
	}
}

// TestMustParseUUIDPanics — MustParseUUID je len pre testy a konštanty,
// preto musí na zlom vstupe paniknúť (nie vrátiť tichý nulujuúci UUID).
func TestMustParseUUIDPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("MustParseUUID na neplatnom vstupe neponikal")
		}
	}()
	_ = store.MustParseUUID("definitivne-nie-uuid")
}

// TestMustParseUUIDOK — kladná cesta MustParseUUID (konštanty v testoch).
func TestMustParseUUIDOK(t *testing.T) {
	const fixed = "019421b8-7c3f-7a51-8f2e-3d9c0a1b2c3d"
	id := store.MustParseUUID(fixed)
	if !id.Valid {
		t.Fatal("MustParseUUID vrátil Valid=false")
	}
	if got := id.String(); got != fixed {
		t.Fatalf("String() = %q, want %q", got, fixed)
	}
	// hex reťazec bez pomlčiek musí sedieť s bajtovým obrazom
	want, err := hex.DecodeString(strings.ReplaceAll(fixed, "-", ""))
	if err != nil {
		t.Fatalf("hex decode fixného UUID: %v", err)
	}
	for i, b := range want {
		if id.Bytes[i] != b {
			t.Fatalf("bajt %d = %x, want %x", i, id.Bytes[i], b)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
