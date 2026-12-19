package agentloop

// llm_timeout_env_test.go — unit test env prepisu GNOT_LLM_TIMEOUT (10-03,
// owner decision: „timeout-y musia byt dostatocne zvacsene"). Seam llmTimeoutEnvLookup
// (os.LookupEnv v produkcii) umožňuje deterministický test bez env_pollution.
//

import (
	"testing"
	"time"
)

// TestLLMTimeoutEnvOverride — env GNOT_LLM_TIMEOUT prepíše per-call timeout
// konštruktora (najvyššia priorita, nad WithTimeout voľbou).
func TestLLMTimeoutEnvOverride(t *testing.T) {
	orig := llmTimeoutEnvLookup
	defer func() { llmTimeoutEnvLookup = orig }()

	cases := []struct {
		name    string
		envVal  string
		envSet  bool
		opt     time.Duration // WithTimeout vstup (0 = bez voľby)
		want    time.Duration
		wantNot time.Duration // sanity: nesmie byť túto hodnotu
	}{
		{"unset → default 8m", "", false, 0, 8 * time.Minute, 0},
		{"env 10m → 10m", "10m", true, 0, 10 * time.Minute, 0},
		{"env nad voľbou vyhráva", "12m", true, 2 * time.Minute, 12 * time.Minute, 2 * time.Minute},
		{"env nevalidná → default", "abc", true, 0, 8 * time.Minute, 0},
		{"env prázdna → default", "", true, 0, 8 * time.Minute, 0},
		{"env záporná → default", "-5m", true, 0, 8 * time.Minute, 0},
		{"env 90s", "90s", true, 0, 90 * time.Second, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			llmTimeoutEnvLookup = func(name string) (string, bool) {
				if name != EnvLLMTimeout {
					t.Fatalf("lookup neočakávaného env %q", name)
				}
				return tc.envVal, tc.envSet
			}
			var opts []LLMClientOption
			if tc.opt > 0 {
				opts = append(opts, WithTimeout(tc.opt))
			}
			c := NewLiteLLMClient("http://x", "m", "k", opts...)
			if c.timeout != tc.want {
				t.Fatalf("timeout = %v, chceme %v", c.timeout, tc.want)
			}
			if tc.wantNot > 0 && c.timeout == tc.wantNot {
				t.Fatalf("timeout nesmie byť %v", tc.wantNot)
			}
		})
	}
}

// TestLLMTimeoutDefaultRaised — default je 8 min (10-03 forenza: 4 min rezoval
// reálne glm-5.3 eskalačné sekvencie). Guard proti neúmyselnému vráteniu.
func TestLLMTimeoutDefaultRaised(t *testing.T) {
	llmTimeoutEnvLookup = func(string) (string, bool) { return "", false }
	c := NewLiteLLMClient("http://x", "m", "k")
	if c.timeout != 8*time.Minute {
		t.Fatalf("defaultLLMTimeout = %v, chceme 8m (10-03 fix)", c.timeout)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
