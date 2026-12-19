package citation

import (
	"reflect"
	"testing"
)

// TestNormalizeTokens — typové tokeny (uuid/hex/timestamp/číslo) + lowercase +
// whitespace collapse; identifikátory s číslami sa znormalizujú ekvivalentne.
func TestNormalizeTokens(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"prázdny", "", nil},
		{"lowercase+whitespace", "  ERROR:   Disk FULL ", []string{"error", "disk", "full"}},
		{"uuid", "req 123e4567-e89b-12d3-a456-426614174000 done",
			[]string{"req", "[uuid]", "done"}},
		{"hex-16", "trace=1a2b3c4d5e6f7a8b end", []string{"trace", "[hex:16]", "end"}},
		{"hex-32-hash", "sha 1234567890abcdef1234567890abcdef tail",
			[]string{"sha", "[hex:32]", "tail"}},
		{"timestamp-iso", "at 2026-09-11T10:00:00Z now", []string{"at", "[ts]", "now"}},
		{"timestamp-offset", "2026-09-11T10:00:00+02:00", []string{"[ts]"}},
		{"date-only", "on 2026-09-11", []string{"on", "[ts]"}},
		{"clock-only", "time 10:00:00 x", []string{"time", "[ts]", "x"}},
		{"number-int", "max=100 units", []string{"max", "[num]", "units"}},
		{"number-decimal-pct", "cpu 12.5% spike", []string{"cpu", "[num]", "spike"}},
		{"identifier-with-number", "handler42 failed", []string{"handler", "[num]", "failed"}},
		{"short-hex-not-reduced", "deadbeef word", []string{"deadbeef", "word"}}, // 8 < 12
		{"ip-and-port", "10.0.0.42:8080 host",
			// desatinný numerický lexém pohltí „10.0" a „0.42" (deterministické);
			// pre ratio je kľúčové, že obe strany IP adries sa znormalizujú rovnako.
			[]string{"[num]", "[num]", "[num]", "host"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeTokens(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("normalizeTokens(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestNormalizeEquivalence — excerpty rôniace sa IBA v identifikátoroch/číslach/
// kaze/whitespace/typoch → IDENTICKÁ normalizovaná token sekvencia.
func TestNormalizeEquivalence(t *testing.T) {
	a := "ERROR: disk full on /dev/sda1 at 2026-09-11T10:00:00Z (trace=1A2B3C4D5E6F7A8B)"
	b := "error:   Disk FULL on /dev/sda2 AT 2026-09-12t11:00:00z (trace=9f8e7d6c5b4a3210)"
	if got, want := normalizeTokens(a), normalizeTokens(b); !reflect.DeepEqual(got, want) {
		t.Fatalf("ekvivalencia zlyhala: %q normalizované na %v, chceme %v", a, got, want)
	}
}

// TestTokenRatio — token-level Levenshtein ratio: identické=1.0, prázdne hrany,
// boundary tesne nad/pod 0.85.
func TestTokenRatio(t *testing.T) {
	base := make([]string, 20)
	for i := range base {
		base[i] = string(rune('a'+i%26)) + string(rune('A'+i/26)) // t0.. nezmenené tokeny
	}
	sub := func(src []string, idxs ...int) []string {
		out := append([]string(nil), src...)
		for _, i := range idxs {
			out[i] = "Z" // nová hodnota ≠ pôvodná
		}
		return out
	}

	cases := []struct {
		name    string
		a, b    []string
		wantMin float64 // očakávaná hodnota (alebo hranica)
		wantMax float64
		wantEq  bool // true = očakávam presne 1.0
	}{
		{"identické", base, base, 0, 0, true},
		{"obe prázdne", nil, nil, 0, 0, true},
		{"jedna prázdna", base, nil, 0, 0, false},
		{"3 substitúcie z 20 = 0.85 (hranica pass)", base, sub(base, 5, 10, 15), 0.85, 0.85, false},
		{"4 substitúcie z 20 = 0.80 (pod)", base, sub(base, 5, 10, 15, 16), 0.80, 0.80, false},
		{"1 delécia z 20 = 0.95", base, base[:19], 0.95, 0.95, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tokenRatio(tc.a, tc.b)
			if tc.wantEq {
				if got != 1.0 {
					t.Fatalf("tokenRatio = %v, want 1.0", got)
				}
				return
			}
			if got < tc.wantMin-1e-9 || got > tc.wantMax+1e-9 {
				t.Fatalf("tokenRatio = %v, want v [%v,%v]", got, tc.wantMin, tc.wantMax)
			}
		})
	}
}

// TestTokenRatioBoundaryThreshold — priamo overí, že tokenRatio rešpektuje prah
// 0.85 tesne nad aj pod (boundary AC).
func TestTokenRatioBoundaryThreshold(t *testing.T) {
	base := make([]string, 40)
	for i := range base {
		base[i] = "tok" + itoa(i)
	}
	sub := func(idxs ...int) []string {
		out := append([]string(nil), base...)
		for _, i := range idxs {
			out[i] = "XXX"
		}
		return out
	}
	// 40 tokenov: 6 subs → 1-6/40=0.85 (pass), 7 subs → 1-7/40=0.825 (fail).
	if r := tokenRatio(base, sub(1, 2, 3, 4, 5, 6)); r < 0.85 {
		t.Fatalf("6/40 subs: ratio %v, očakávam >= 0.85 (PASS hranica)", r)
	}
	if r := tokenRatio(base, sub(1, 2, 3, 4, 5, 6, 7)); r >= 0.85 {
		t.Fatalf("7/40 subs: ratio %v, očakávam < 0.85 (FAIL hranica)", r)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// --- tokenWindowRatio (S2, CR-10(c): agent-view geometria) -----

// mkTokens — deterministická sekvencia prefix0..prefix(n-1) tokenov.
func mkTokens(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = prefix + itoa(i)
	}
	return out
}

// TestTokenWindowRatioVerbatimInLongView — RC-C scénár: ~30-token verbatim
// claim vnorený v ~1130-token view. Celoreťazcové tokenRatio by dalo ≤0.02
// (falošný FAIL); oknová metrika musí dať 1.0 (≥ prahu 0.85).
func TestTokenWindowRatioVerbatimInLongView(t *testing.T) {
	claim := mkTokens("c", 30)
	view := make([]string, 0, 1130)
	view = append(view, mkTokens("f", 500)...)
	view = append(view, claim...)
	view = append(view, mkTokens("g", 600)...)
	r := tokenWindowRatio(claim, view)
	if r != 1.0 {
		t.Fatalf("verbatim v dlhom view: ratio = %v, chceme 1.0 (d*=0)", r)
	}
	if r < 0.85 {
		t.Fatalf("verbatim ratio %v < prah 0.85 — RC-C bug pretrváva", r)
	}
}

// TestTokenWindowRatioScattered — claim tokeny každá prítomná v view, ale
// nikdy nesúvislo (10 fillerov medzi susedmi) → žiadne okno nedrží claim bez
// platby → nízke ratio (< 0.3). OKná metrika neklame "každé slovo inde".
func TestTokenWindowRatioScattered(t *testing.T) {
	claim := mkTokens("c", 30)
	view := make([]string, 0, 330)
	for i, tok := range claim {
		view = append(view, "f"+itoa(i)+"a", "f"+itoa(i)+"b", "f"+itoa(i)+"c",
			"f"+itoa(i)+"d", "f"+itoa(i)+"e", "f"+itoa(i)+"f",
			"f"+itoa(i)+"g", "f"+itoa(i)+"h", "f"+itoa(i)+"i", "f"+itoa(i)+"j")
		view = append(view, tok)
	}
	r := tokenWindowRatio(claim, view)
	if r >= 0.3 {
		t.Fatalf("scattered claim: ratio = %v, chceme < 0.3", r)
	}
}

// TestTokenWindowRatioUnrelated — disjunktné abecedy → d* = la (všetko
// zmazať) → ratio 0.
func TestTokenWindowRatioUnrelated(t *testing.T) {
	claim := mkTokens("c", 30)
	view := mkTokens("z", 1100)
	r := tokenWindowRatio(claim, view)
	if r > 0.05 {
		t.Fatalf("unrelated: ratio = %v, chceme ~0", r)
	}
}

// TestTokenWindowRatioParityShortView — lb ≤ la → exactná parita s
// tokenRatio (degenerovaná geometria; existujúce fixtures nesmú zmeniť
// hodnoty). Tabuľka zahŕňa aj prázdne hrany.
func TestTokenWindowRatioParityShortView(t *testing.T) {
	base := mkTokens("t", 20)
	sub := func(src []string, idxs ...int) []string {
		out := append([]string(nil), src...)
		for _, i := range idxs {
			out[i] = "Z"
		}
		return out
	}
	cases := []struct {
		name string
		a, b []string
	}{
		{"obe prázdne", nil, nil},
		{"a prázdne", nil, mkTokens("x", 5)},
		{"b prázdne", base, nil},
		{"identické", base, base},
		{"3 substitúcie", base, sub(base, 5, 10, 15)},
		{"b kratšie (delécia)", base, base[:19]},
		{"b kratšie (polovica)", base, base[:10]},
		{"rovnaká dĺžka disjoint", mkTokens("p", 20), mkTokens("q", 20)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := tokenRatio(tc.a, tc.b)
			if got := tokenWindowRatio(tc.a, tc.b); got != want {
				t.Fatalf("parity zlyhaná: windowRatio=%v tokenRatio=%v", got, want)
			}
		})
	}
}

// TestTokenWindowRatioIdenticalAndNear — identické sekvencie → 1.0;
// near-verbatim (2 substitúcie z 30) vnorená v dlhom view → ≥ 0.9.
func TestTokenWindowRatioIdenticalAndNear(t *testing.T) {
	claim := mkTokens("c", 30)
	view := make([]string, 0, 430)
	view = append(view, mkTokens("f", 200)...)
	view = append(view, claim...)
	view = append(view, mkTokens("g", 200)...)
	if r := tokenWindowRatio(claim, view); r != 1.0 {
		t.Fatalf("identické (lb>la): ratio = %v, chceme 1.0", r)
	}

	near := append([]string(nil), claim...)
	near[3], near[17] = "X", "Y"
	view2 := make([]string, 0, 430)
	view2 = append(view2, mkTokens("f", 200)...)
	view2 = append(view2, near...)
	view2 = append(view2, mkTokens("g", 200)...)
	r := tokenWindowRatio(near, view2)
	if r < 0.9 {
		t.Fatalf("2 substitúcie z 30 vo view: ratio = %v, chceme >= 0.9", r)
	}
}

// TestTokenWindowRatioD60FullScaleView — d60 scale pin (S5): plná
// veľkosť pohľadu z run d60bff9f — view ~5K tokenov, 30-token
// verbatim claim vnorený v strede view. S2 testy mierili ~1130 tokenov; táto
// kópia fixuje, že oknová metrika drží aj pri plnej veľkosti raw (a zároveň
// dokumentuje, prečo nestačila celo-reťazcová metrika — tá by tento claim
// zahodila pri prahu 0.85).
func TestTokenWindowRatioD60FullScaleView(t *testing.T) {
	claim := mkTokens("c", 30)
	view := make([]string, 0, 5030)
	view = append(view, mkTokens("f", 2500)...)
	view = append(view, claim...)
	view = append(view, mkTokens("g", 2500)...)

	if r := tokenWindowRatio(claim, view); r < DefaultThreshold {
		t.Fatalf("verbatim claim v 5K-token view: ratio = %.4f, want ≥ %.2f (d60 scale)", r, DefaultThreshold)
	}
	// kontrast: pôvodná celo-reťazcová geometria by ten istý verbatim claim
	// zahodila (ratio ≤ 0.01 pri 5K-token b) — dôvod, prečo gate prešiel na
	// oknovú metricu (S2/S3), nie na zvyšovanie prahu.
	if whole := tokenRatio(claim, view); whole >= DefaultThreshold {
		t.Fatalf("celo-reťazcové ratio = %.4f, want < %.2f (inak by oknová metrika bola zbytočná)", whole, DefaultThreshold)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
