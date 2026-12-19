package docs_test

// Helm wiring gate for notification GUI links: e-mails carry direct links into
// the GUI only when GNOT_UI_BASE_URL reaches the pod. The chart passes
// non-secret knobs through configMap.data (deployment consumes it via
// envFrom.configMapRef), so the key must exist in the generic values and in the
// staging overlay, and must survive `helm template` rendering in both
// configurations. An EMPTY generic value is a deliverable state (fallback text
// in the body, one startup warning, zero link metric series); the overlay
// carries the staging GUI host, so staging never silently loses the links.
//
// The scan is a deliberately small YAML reader: the values files and the
// rendered ConfigMap are 2-space indented, so a structural chart change fails
// this gate loudly instead of silently skipping the key. The helm render
// subtest runs only when the helm binary is on PATH (CI keeps a dedicated
// helm-lint job); the values-file assertions always run.
//
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const notifyUIBaseURLKey = "GNOT_UI_BASE_URL"

// yamlDataValue returns the scalar declared for key inside any `data:` mapping
// of text and whether it was found. Every `data:` block is considered because
// the chart can render more than one ConfigMap (the CA bundle carries its own
// data block); the key lives in exactly one of them.
func yamlDataValue(text, key string) (string, bool) {
	lines := strings.Split(text, "\n")
	for i, raw := range lines {
		if strings.TrimSpace(raw) != "data:" {
			continue
		}
		dataIndent := yamlIndent(raw)
		for _, inner := range lines[i+1:] {
			trimmed := strings.TrimSpace(inner)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if yamlIndent(inner) <= dataIndent {
				break
			}
			if strings.HasPrefix(trimmed, key+":") {
				value := strings.TrimSpace(strings.TrimPrefix(trimmed, key+":"))
				return strings.Trim(value, `"'`), true
			}
		}
	}
	return "", false
}

// yamlIndent counts leading spaces (the chart uses spaces, never tabs).
func yamlIndent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: staging GUI host derived at test runtime from the escrow-exempt dev overlay instead of a tracked Go literal — internal-reference gate).

// stagingNotifyUIBaseURL returns the GNOT_UI_BASE_URL declared by the staging
// overlay. The host lives only in that dev-only values file (the escrow gate
// exempts it as a non-exported overlay); the render assertion compares against
// this value instead of repeating the literal in tracked Go source.
func stagingNotifyUIBaseURL(t *testing.T, devValues string) string {
	t.Helper()
	value, ok := yamlDataValue(mustReadFile(t, devValues), notifyUIBaseURLKey)
	if !ok || value == "" {
		t.Fatalf("%s: configMap.data nemá %s — e-maily by prišli o priame odkazy do GUI",
			devValues, notifyUIBaseURLKey)
	}
	return value
}

// TestHelmNotifyUIBaseURLWiring — the key is wired through configMap.data in
// both values files (generic empty, overlay with the staging host) and renders
// into the ConfigMap in both helm template invocations.
func TestHelmNotifyUIBaseURLWiring(t *testing.T) {
	root := repoRoot(t)
	chart := filepath.Join(root, "helm", "gnothective")
	values := filepath.Join(chart, "values.yaml")
	devValues := filepath.Join(chart, "values-dev.yaml")

	t.Run("values files declare the key under configMap.data", func(t *testing.T) {
		for _, tc := range []struct {
			path      string
			wantEmpty bool
		}{
			{values, true},
			{devValues, false},
		} {
			text := mustReadFile(t, tc.path)
			if !strings.Contains(text, "configMap:\n  data:\n") {
				t.Fatalf("%s: chýba configMap.data blok — chart štruktúra sa zmenila, gate treba upraviť", tc.path)
			}
			got, ok := yamlDataValue(text, notifyUIBaseURLKey)
			if !ok {
				t.Fatalf("%s: configMap.data nemá %s — e-maily by prišli o priame odkazy do GUI",
					tc.path, notifyUIBaseURLKey)
			}
			if tc.wantEmpty && got != "" {
				t.Errorf("%s: %s = %q, generic hodnota má byť prázdna (fallback text v tele)",
					tc.path, notifyUIBaseURLKey, got)
			}
			if !tc.wantEmpty && got == "" {
				t.Errorf("%s: %s je prázdne, overlay má niesť staging GUI host",
					tc.path, notifyUIBaseURLKey)
			}
		}
	})

	t.Run("helm template renders the key in both configurations", func(t *testing.T) {
		helmBin, err := exec.LookPath("helm")
		if err != nil {
			t.Skip("helm nie je na PATH — render sa preskakuje (CI má helm-lint job)")
		}
		stagingHost := stagingNotifyUIBaseURL(t, devValues)
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{
				name: "generic values",
				args: []string{"template", "gnothective", chart},
				want: "",
			},
			{
				name: "staging overlay",
				args: []string{"template", "gnothective", chart, "-f", devValues},
				want: stagingHost,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := exec.Command(helmBin, tc.args...).CombinedOutput()
				if err != nil {
					t.Fatalf("helm %s zlyhal: %v\n%s", strings.Join(tc.args, " "), err, out)
				}
				got, ok := yamlDataValue(string(out), notifyUIBaseURLKey)
				if !ok {
					t.Fatalf("renderovaný ConfigMap nemá %s (envFrom.configMapRef by ho nedodal)\n%s",
						notifyUIBaseURLKey, out)
				}
				if got != tc.want {
					t.Errorf("renderovaná hodnota %s = %q, chcem %q", notifyUIBaseURLKey, got, tc.want)
				}
			})
		}
	})
}
