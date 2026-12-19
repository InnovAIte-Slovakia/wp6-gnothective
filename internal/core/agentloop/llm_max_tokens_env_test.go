package agentloop

// llm_max_tokens_env_test.go — unit test env prepisu GNOT_MAX_LLM_TOKENS
// (10-03, owner decision: reasoning modely čerpajú reasoning_content z max_tokens →
// glm-5.3[-flash] s thinkingom potrebuje 32768). Seam maxLLMTokensEnvLookup
// (os.LookupEnv v produkcii). Symetria s llm_timeout_env_test.go.
//
// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3

import (
	"strings"
	"testing"
	"time"
)

func TestMaxLLMTokensEnvOverride(t *testing.T) {
	cases := []struct {
		name string
		env  string
		set  bool
		want int
	}{
		{"unset → default", "", false, defaultMaxTokens},
		{"32768 (glm-5.3-flash deployment)", "32768", true, 32768},
		{"16384", "16384", true, 16384},
		{"garbage → default (fail-safe)", "8192tokenov", true, defaultMaxTokens},
		{"prázdny → default", "", true, defaultMaxTokens},
		{"nula → default", "0", true, defaultMaxTokens},
		{"negatívny → default", "-4096", true, defaultMaxTokens},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := maxLLMTokensEnvLookup
			defer func() { maxLLMTokensEnvLookup = orig }()
			if tc.set {
				maxLLMTokensEnvLookup = func(k string) (string, bool) {
					if k == EnvMaxLLMTokens {
						return tc.env, true
					}
					return "", false
				}
			} else {
				maxLLMTokensEnvLookup = func(string) (string, bool) { return "", false }
			}
			l := NewAgentLoop(Config{}) // applyDefaults prebehne env lookupom
			if l.maxLLMTokens != tc.want {
				t.Fatalf("maxLLMTokens = %d, chcem %d", l.maxLLMTokens, tc.want)
			}
		})
	}
}

// TestMaxLLMTokensEnvOverrideCoexistWithTimeout — obe knoby naraz nech sa
// neprebijú (nezávislé seamy, oba fail-safe).
func TestMaxLLMTokensEnvOverrideCoexistWithTimeout(t *testing.T) {
	origMax, origTO := maxLLMTokensEnvLookup, llmTimeoutEnvLookup
	defer func() { maxLLMTokensEnvLookup, llmTimeoutEnvLookup = origMax, origTO }()
	maxLLMTokensEnvLookup = func(k string) (string, bool) {
		if k == EnvMaxLLMTokens {
			return "32768", true
		}
		return "", false
	}
	llmTimeoutEnvLookup = func(k string) (string, bool) {
		if k == EnvLLMTimeout {
			return "10m", true
		}
		return "", false
	}
	l := NewAgentLoop(Config{})
	if l.maxLLMTokens != 32768 {
		t.Fatalf("maxLLMTokens = %d, chcem 32768", l.maxLLMTokens)
	}
	c := NewLiteLLMClient("http://x", "lead", "k")
	if c.timeout != 10*time.Minute {
		t.Fatalf("timeout = %v, chcem 10m", c.timeout)
	}
	if strings.TrimSpace(EnvMaxLLMTokens) == "" || EnvMaxLLMTokens != "GNOT_MAX_LLM_TOKENS" {
		t.Fatalf("EnvMaxLLMTokens = %q", EnvMaxLLMTokens)
	}
}
