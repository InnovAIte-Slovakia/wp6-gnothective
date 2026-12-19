// requirement (#175) unit testy — per-model structured-output schopnosť
// (SupportsStructuredOutputs, AK-3a). Čisto in-memory tabuľkový test: známe
// true (glm-5.3 + G1-defenzívny "glm-5.3-flash" alias), známe false (deepseek
// fallbacky mimo SO), neznámy model a prázdny string → false (bezpečný
// default — knob GNOT_SO_ENVELOPE sa pre ne vypne).
package modelconfig

import "testing"

// TestSupportsStructuredOutputs (AK-3a): tabuľka model → očakávaná schopnosť.
// Wire správanie (response_format do wire bodu) pokrýva neskorší krok requirement
// tu sa testuje výhradne pure lookup vrstva.
func TestSupportsStructuredOutputs(t *testing.T) {
	cases := []struct {
		name  string
		model string
		want  bool
	}{
		{"glm-5.3 podporuje SO", "glm-5.3", true},
		{"glm-5.3-flash G1 alias podporuje SO", "glm-5.3-flash", true},
		{"mimo-2.6-flash nepodporuje SO", "mimo-2.6-flash", false},
		{"deepseek-v4.1-flash nepodporuje SO", "deepseek-v4.1-flash", false},
		{"neznámy model → false", "neznamy-model", false},
		{"prázdny model → false", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SupportsStructuredOutputs(tc.model); got != tc.want {
				t.Fatalf("SupportsStructuredOutputs(%q)=%v, čakám %v", tc.model, got, tc.want)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
