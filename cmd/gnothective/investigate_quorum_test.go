package main

// investigate_quorum_test.go — requirement AK coverage: startup deterministic quorum
// collision warning (§2.3b:344). Overujeme že buildInvestigateExecutor
// loguje admin warning pri SKUTOČNEJ all-members kolízii (KAŽDÝ člen verify
// reťaze == lead primár; #204 note 8341 item 3) a NEloguje ho na §2.3b
// defaultoch. Čisto in-memory (store.Repos{}), žiadny live LLM.

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestBuildInvestigateExecutor_QuorumCollisionWarning — reálna garantovaná
// kolízia (verify primár aj fallback == lead primár; #204 note 8341 item 3
// all-members semantika) → startup admin warning. Force-ujeme ju verify envom
// (default reťaz kolíziu už negarantuje — viď test nižšie).
func TestBuildInvestigateExecutor_QuorumCollisionWarning(t *testing.T) {
	for _, k := range []string{
		"GNOT_AGENT_MODEL", "GNOT_AGENT_FALLBACK",
		"GNOT_SEARCH_MODEL", "GNOT_SEARCH_FALLBACK",
		"GNOT_ANALYZE_MODEL", "GNOT_ANALYZE_FALLBACK",
		"GNOT_VERIFY_MODEL", "GNOT_VERIFY_FALLBACK",
	} {
		t.Setenv(k, "") // empty → modelconfig Load padá na §2.3b default
	}
	t.Setenv("GNOT_AGENT_MODEL", "glm-5.3")
	t.Setenv("GNOT_VERIFY_MODEL", "glm-5.3")
	t.Setenv("GNOT_VERIFY_FALLBACK", "glm-5.3")
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	// ne-inertný config (inac by vrátil nil pred quorum checkom).
	cfg := config.Config{LiteLLMKey: "k", LiteLLMBaseURL: "http://litellm", AgentModel: "glm-5.3"}
	buildInvestigateExecutor(cfg, store.Repos{}, nil, log, nil, nil, nil)
	if !strings.Contains(buf.String(), "quorum") {
		t.Fatalf("startup log neobsahuje 'quorum' kolízny warning: %s", buf.String())
	}
}

// TestBuildInvestigateExecutor_NoQuorumWarningOnDefaultChains — §2.3b default
// verify reťaz (mimo-2.6-flash → glm-5.3-flash) NEOBSAHUJE lead primár →
// kolízia nie je garantovaná, warning sa NEloguje (#204 note 8341 item 3;
// predtým default warning naopak vždy hučal).
func TestBuildInvestigateExecutor_NoQuorumWarningOnDefaultChains(t *testing.T) {
	for _, k := range []string{
		"GNOT_AGENT_MODEL", "GNOT_AGENT_FALLBACK",
		"GNOT_SEARCH_MODEL", "GNOT_SEARCH_FALLBACK",
		"GNOT_ANALYZE_MODEL", "GNOT_ANALYZE_FALLBACK",
		"GNOT_VERIFY_MODEL", "GNOT_VERIFY_FALLBACK",
	} {
		t.Setenv(k, "")
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := config.Config{LiteLLMKey: "k", LiteLLMBaseURL: "http://litellm", AgentModel: "glm-5.3"}
	buildInvestigateExecutor(cfg, store.Repos{}, nil, log, nil, nil, nil)
	if strings.Contains(buf.String(), "quorum") {
		t.Fatalf("neočakávaný quorum warning pre default reťaze: %s", buf.String())
	}
}

// TestBuildInvestigateExecutor_NoQuorumWarningOnNonCollidingConfig — ak verify
// reťaz NEmá lead primár ako fallback (prispôsobený config), warning sa NEloguje.
func TestBuildInvestigateExecutor_NoQuorumWarningOnNonCollidingConfig(t *testing.T) {
	t.Setenv("GNOT_AGENT_MODEL", "lead-model")          // lead primár
	t.Setenv("GNOT_SEARCH_MODEL", "verify-primary")     // verify primár (dedí search)
	t.Setenv("GNOT_SEARCH_FALLBACK", "verify-fallback") // verify fallback (!= lead-model)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := config.Config{LiteLLMKey: "k", LiteLLMBaseURL: "http://litellm", AgentModel: "lead-model"}
	buildInvestigateExecutor(cfg, store.Repos{}, nil, log, nil, nil, nil)
	if strings.Contains(buf.String(), "quorum") {
		t.Fatalf("neočakávaný quorum warning pre ne-kolízny config: %s", buf.String())
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (S2: buildInvestigateExecutor call sites — nový reportPool parameter (nil))

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: warning test na all-members kolíziu + default reťaze bez warningu)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
