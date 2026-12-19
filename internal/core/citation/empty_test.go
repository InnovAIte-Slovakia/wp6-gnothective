package citation

// empty_test.go — requirement (Frozen Spec v2 S2): tabuľkové testy
// IsEmptyEvidence — každý syntakticky prázdny tvar je prázdny, každý
// neprázdny (malformed log riadok, text s obsahom, viackľúčový JSON) NIE.
// Fail-loud: žiadny -update flag, deterministické vstupy.

import "testing"

func TestIsEmptyEvidence(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want bool
	}{
		// --- syntakticky prázdne tvary (Frozen Spec v2, bod 1) ---
		{"empty bytes", []byte(""), true},
		{"whitespace only", []byte(" \n\t  "), true},
		{"json null", []byte("null"), true},
		{"empty array", []byte("[]"), true},
		{"empty object", []byte("{}"), true},
		{"text shell empty", []byte(`{"text":""}`), true},
		{"text shell blank", []byte(`{"text":"  "}`), true},
		{"text shell empty flag", []byte(`{"text":"","empty":true}`), true},
		{"canonical stamp", []byte(EmptyEvidenceStamp), true},
		{"json empty string", []byte(`""`), true},
		{"json whitespace string", []byte(`" \n "`), true},
		{"flag wins over text", []byte(`{"text":"abc","empty":true}`), true},
		// --- neprázdne negatívy ---
		{"plain text", []byte("connection refused to 10.0.0.7"), false},
		{"malformed json-ish log line", []byte(`{level=error msg="disk full"}`), false},
		{"text shell with content", []byte(`{"text":"abc"}`), false},
		{"text shell non-string", []byte(`{"text":42}`), false},
		{"other key only", []byte(`{"other":1}`), false},
		{"multi-key json", []byte(`{"text":"","other":1}`), false},
		{"multi-key json with flag", []byte(`{"text":"","empty":true,"other":1}`), false},
		{"empty key without text", []byte(`{"empty":true}`), false},
		{"number", []byte(`12345`), false},
		{"boolean", []byte(`true`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsEmptyEvidence(tc.raw); got != tc.want {
				t.Fatalf("IsEmptyEvidence(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestIsCitableEmpty — requirement: citovateľný tvar = prázdna textová
// obálka s príznakom empty=true a textom s ≥1 normalizovaným tokenom (absence
// report). Plain kanonický stamp (bez tokenov), obálka ohne flagu empty=true
// aj content obálka s empty=false citovateľné NIE sú. Invariant: citovateľná
// obálka zostáva pre IsEmptyEvidence prázdny tvar (flag má prednosť).
func TestIsCitableEmpty(t *testing.T) {
	absence := []byte(`{"text":"0 entries for {service_name=\"x\"} from 1h","empty":true}`)
	cases := []struct {
		name string
		raw  []byte
		want bool
	}{
		{"absence report citable", absence, true},
		{"canonical stamp", []byte(EmptyEvidenceStamp), false},
		{"blank text with flag", []byte(`{"text":"  ","empty":true}`), false},
		{"punctuation-only text with flag", []byte(`{"text":"---","empty":true}`), false},
		{"shell content empty flag false", []byte(`{"text":"some content","empty":false}`), false},
		{"shell content without flag", []byte(`{"text":"some content"}`), false},
		{"empty object", []byte(`{}`), false},
		{"multi-key shell", []byte(`{"text":"x","empty":true,"other":1}`), false},
		{"non-string text with flag", []byte(`{"text":42,"empty":true}`), false},
		{"raw log line", []byte("connection refused to 10.0.0.7"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCitableEmpty(tc.raw); got != tc.want {
				t.Fatalf("IsCitableEmpty(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
	if !IsEmptyEvidence(absence) {
		t.Fatal("invariant: citovateľná obálka musí ostať pre IsEmptyEvidence prázdnym tvarom (T-937)")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
