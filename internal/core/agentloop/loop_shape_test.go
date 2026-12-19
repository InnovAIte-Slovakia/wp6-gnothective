// GOLDEN shapeHint + shapeHintFromRaw contract test (CT-4, D3). Pins
// how the loop normalizes a malformed model payload into a shape class
// ("a JSON object", "an array", "a value of the wrong shape") so a regression in
// the classifier hint is a test failure, never a silent prompt change.
package agentloop

import "testing"

// TestShapeHintFromRaw classifies the first top-level JSON value in raw to a
// shape class. Leading and trailing whitespace trims, empty input stays empty,
// and prose plus non-object scalars (number, bool, null) are "a value of the
// wrong shape". Truncated JSON keeps its class by the opening delimiter.
func TestShapeHintFromRaw(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"object brace", "{", "a JSON object"},
		{"object trimmed", "  {  ", "a JSON object"},
		{"object truncated", `{"k":`, "a JSON object"},
		{"array bracket", "[", "a JSON array"},
		{"array trimmed", "\t[\n", "a JSON array"},
		{"array truncated", `[1,2`, "a JSON array"},
		{"string quote", `"`, "a JSON string"},
		{"string content", `"hello`, "a JSON string"},
		{"empty", "", ""},
		{"whitespace only", "   ", ""},
		{"prose", "not json at all", "a value of the wrong shape"},
		{"number", "42", "a value of the wrong shape"},
		{"bool true", "true", "a value of the wrong shape"},
		{"null", "null", "a value of the wrong shape"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shapeHintFromRaw(tc.raw); got != tc.want {
				t.Errorf("shapeHintFromRaw(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestShapeHint maps the json.UnmarshalTypeError.Value token to "a X" or
// "an array"; an unknown value passes through to shapeHintFromRaw so the raw
// payload still drives the classification.
func TestShapeHint(t *testing.T) {
	cases := []struct {
		name  string
		value string
		raw   string
		want  string
	}{
		{"object", "object", "", "a object"},
		{"string", "string", "", "a string"},
		{"number", "number", "", "a number"},
		{"boolean", "boolean", "", "a boolean"},
		{"array", "array", "", "an array"},
		{"array cased trimmed", " ARRAY ", "", "an array"},
		{"passthrough object", "unknown", "{", "a JSON object"},
		{"passthrough empty", "weird", "", ""},
		{"passthrough prose", "???", "some prose", "a value of the wrong shape"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shapeHint(tc.value, tc.raw); got != tc.want {
				t.Errorf("shapeHint(%q, %q) = %q, want %q", tc.value, tc.raw, got, tc.want)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
