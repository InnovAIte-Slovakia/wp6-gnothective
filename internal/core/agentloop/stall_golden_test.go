// GOLDEN stall-taxonomy contract test (CT-4, D2). Pins the Error
// strings and StallReason() mappings of every agentloop sentinel as an
// immutable contract for DefaultStallClassifier (requirement), DLQ logging and
// stall_reason column parsing. A string change fails the test, never a silent
// edit. The golden file is the byte contract; the table assertions are the
// independent diff diagnosis, so a production drift fails both.
package agentloop

import (
	"errors"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// stallGoldenFile is the canonical golden path under testdata.
const stallGoldenFile = "testdata/stall_taxonomy.golden"

// stallCase is one taxonomy row: a stable name, the error value under test and
// its expected contract (exact Error string + expected StallReason).
type stallCase struct {
	name       string
	err        error
	wantError  string
	wantReason investigate.StallReason
}

// stallTaxonomyCases enumerates the whole contract. It is the single source of
// truth shared by the golden renderer and the table assertions, so a drift in
// any Error() or StallReason() breaks both independently.
func stallTaxonomyCases() []stallCase {
	subForbidden := errSubAgentToolForbidden{Type: "call_agent", Tool: "search"}
	return []stallCase{
		{"ErrProtocolError", ErrProtocolError,
			"agentloop: protocol error: model returned invalid JSON after one repair",
			investigate.StallReasonProtocolError},
		{"ErrLLMUnavailable", ErrLLMUnavailable,
			"agentloop: LLM unavailable",
			investigate.StallReasonLLMUnavailable},
		{"ErrDatasourceUnavailable", ErrDatasourceUnavailable,
			"agentloop: datasource unavailable",
			investigate.StallReasonDatasourceUnavailable},
		{"ErrToolUnknown", ErrToolUnknown,
			"agentloop: unknown tool",
			investigate.StallReasonDatasourceUnavailable},
		{"ErrToolFailed", ErrToolFailed,
			"agentloop: tool failed",
			investigate.StallReasonDatasourceUnavailable},
		{"ErrRefetchUnavailable", ErrRefetchUnavailable,
			"agentloop: refetch unavailable: no EvidenceFetcher",
			investigate.StallReasonDatasourceUnavailable},
		{"ErrLoopTurnCap", ErrLoopTurnCap,
			"agentloop: loop turn cap reached without final_report",
			investigate.StallReasonProtocolError},
		{"ErrSubAgentToolForbidden", subForbidden,
			"agentloop: sub-agent call_agent attempted forbidden tool search",
			investigate.StallReasonProtocolError},
		{"ErrInvalidEnvelope", &ErrInvalidEnvelope{Field: "action"},
			`agentloop: invalid envelope field "action"`,
			investigate.StallReasonProtocolError},
		{"ErrInvalidEnvelope+Detail", &ErrInvalidEnvelope{Field: "action", Detail: "y"},
			`agentloop: invalid envelope field "action": y`,
			investigate.StallReasonProtocolError},
	}
}

// stallReasonViaSeam resolves the StallReason through the StallReasoner seam
// (errors.As), exactly how DefaultStallClassifier recognises the reason without
// importing agentloop.
func stallReasonViaSeam(err error) investigate.StallReason {
	var sr investigate.StallReasoner
	if errors.As(err, &sr) {
		return sr.StallReason()
	}
	return ""
}

// renderStallTaxonomy renders the canonical golden body: one row per case as
// "name\tError()\tStallReason()", rows sorted, trailing newline. Derived purely
// from production code so any drift in Error() or StallReason() breaks the
// golden contract.
func renderStallTaxonomy(cases []stallCase) string {
	rows := make([]string, 0, len(cases))
	for _, c := range cases {
		rows = append(rows, c.name+"\t"+c.err.Error()+"\t"+string(stallReasonViaSeam(c.err)))
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n") + "\n"
}

// TestStallTaxonomyGolden is the byte contract: the rendered taxonomy must
// equal the committed golden file exactly. A missing file is fatal (the
// contract vanished); drift is reported with got/want. No -update flag: the
// golden file is authoritative.
func TestStallTaxonomyGolden(t *testing.T) {
	data, err := os.ReadFile(stallGoldenFile)
	if err != nil {
		t.Fatalf("golden file %s missing: %v", stallGoldenFile, err)
	}
	want := string(data)
	got := renderStallTaxonomy(stallTaxonomyCases())
	if got != want {
		t.Errorf("stall taxonomy drift from golden %s\n--- got ---\n%s\n--- want ---\n%s", stallGoldenFile, got, want)
	}
}

// TestStallTaxonomyContract asserts the same contract with explicit
// expectations, independent of the golden file: exact Error() string and
// expected investigate.StallReason per sentinel. A golden string change must
// fail this test too.
func TestStallTaxonomyContract(t *testing.T) {
	for _, c := range stallTaxonomyCases() {
		t.Run(c.name, func(t *testing.T) {
			if got := c.err.Error(); got != c.wantError {
				t.Errorf("Error() = %q, want %q", got, c.wantError)
			}
			if got := stallReasonViaSeam(c.err); got != c.wantReason {
				t.Errorf("StallReason() = %q, want %q", got, c.wantReason)
			}
		})
	}
}

// TestStallReasonerResolution verifies each sentinel resolves to its
// StallReasoner through errors.As, the seam DefaultStallClassifier relies on
// for requirement classification.
func TestStallReasonerResolution(t *testing.T) {
	for _, c := range stallTaxonomyCases() {
		t.Run(c.name, func(t *testing.T) {
			var sr investigate.StallReasoner
			if !errors.As(c.err, &sr) {
				t.Fatalf("%s is not a StallReasoner (errors.As failed)", c.name)
			}
			if got := sr.StallReason(); got != c.wantReason {
				t.Errorf("%s StallReason() = %q, want %q", c.name, got, c.wantReason)
			}
		})
	}
}

// TestWrapLLM verifies wrapLLM(nil) is nil and wrapLLM(err) is errors.Is
// ErrLLMUnavailable while retaining the cause: the sentinel is reachable through
// Unwrap and the cause text survives in the message.
func TestWrapLLM(t *testing.T) {
	if got := wrapLLM(nil); got != nil {
		t.Errorf("wrapLLM(nil) = %v, want nil", got)
	}
	cause := errors.New("dial tcp: connection refused")
	wrapped := wrapLLM(cause)
	if wrapped == nil {
		t.Fatal("wrapLLM(err) = nil, want non-nil wrapper")
	}
	if !errors.Is(wrapped, ErrLLMUnavailable) {
		t.Errorf("wrapLLM(err): errors.Is ErrLLMUnavailable = false, want true")
	}
	if got := errors.Unwrap(wrapped); !errors.Is(got, ErrLLMUnavailable) {
		t.Errorf("wrapLLM(err): Unwrap = %v, want ErrLLMUnavailable", got)
	}
	if !strings.Contains(wrapped.Error(), cause.Error()) {
		t.Errorf("wrapLLM(err): cause text not retained in message: %q", wrapped.Error())
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
