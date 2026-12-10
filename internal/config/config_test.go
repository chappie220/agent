package config

import (
	"strings"
	"testing"
)

func TestLoadModelDefaultsAndOverrides(t *testing.T) {
	t.Run("defaults_to_gpt_6_luna", func(t *testing.T) {
		t.Setenv("NEW_AGENT_MODEL", "")
		t.Setenv("NEW_AGENT_REVIEW_MODEL", "")
		t.Setenv("NEW_AGENT_TOOL_REVIEW_MODE", "")
		t.Setenv("NEW_AGENT_API_KEY", "sk-provider-only-key")
		t.Setenv("NEW_AGENT_REVIEW_API_KEY", "")
		t.Setenv("OPENAI_API_KEY", "")

		cfg := Load()
		if cfg.DefaultModel != "gpt-6-luna" {
			t.Fatalf("expected DefaultModel default %q, got %q", "gpt-6-luna", cfg.DefaultModel)
		}
		if cfg.ReviewModel != "gpt-6-luna" {
			t.Fatalf("expected ReviewModel default %q, got %q", "gpt-6-luna", cfg.ReviewModel)
		}
		if cfg.ToolReviewMode != "review" {
			t.Fatalf("expected ToolReviewMode default %q, got %q", "review", cfg.ToolReviewMode)
		}
		if cfg.ReviewAPIKey != "" {
			t.Fatalf("expected ReviewAPIKey not to fall back to NEW_AGENT_API_KEY, got non-empty")
		}
	})

	t.Run("explicit_overrides_and_review_key_fallback", func(t *testing.T) {
		t.Setenv("NEW_AGENT_MODEL", "custom-task-model")
		t.Setenv("NEW_AGENT_REVIEW_MODEL", "gpt-6-luna")
		t.Setenv("NEW_AGENT_REVIEW_API_KEY", "")
		t.Setenv("OPENAI_API_KEY", "sk-openai-fallback")

		cfg := Load()
		if cfg.DefaultModel != "custom-task-model" {
			t.Fatalf("expected explicit NEW_AGENT_MODEL override %q, got %q", "custom-task-model", cfg.DefaultModel)
		}
		if cfg.ReviewModel != "gpt-6-luna" {
			t.Fatalf("expected explicit NEW_AGENT_REVIEW_MODEL %q, got %q", "gpt-6-luna", cfg.ReviewModel)
		}
		if cfg.ReviewAPIKey != "sk-openai-fallback" {
			t.Fatalf("expected OPENAI_API_KEY fallback for ReviewAPIKey, got %q", cfg.ReviewAPIKey)
		}

		t.Setenv("NEW_AGENT_REVIEW_API_KEY", "sk-review-primary")
		t.Setenv("NEW_AGENT_REVIEW_MODEL", "other-model")
		cfg2 := Load()
		if cfg2.ReviewAPIKey != "sk-review-primary" {
			t.Fatalf("expected NEW_AGENT_REVIEW_API_KEY to take precedence, got %q", cfg2.ReviewAPIKey)
		}
		if cfg2.ReviewModel != "other-model" {
			t.Fatalf("expected raw NEW_AGENT_REVIEW_MODEL override preserved for reviewer fail-closed check, got %q", cfg2.ReviewModel)
		}
	})
}

func TestLoadTelegramConfigAndAllowlistParsing(t *testing.T) {
	t.Run("disabled_when_unset", func(t *testing.T) {
		t.Setenv("NEW_AGENT_TELEGRAM_BOT_TOKEN", "")
		t.Setenv("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS", "")

		cfg := Load()
		if cfg.TelegramEnabled || cfg.TelegramConfigError != "" || len(cfg.TelegramAllowedChatIDs) != 0 {
			t.Fatalf("expected Telegram disabled cleanly when unset, got enabled=%v err=%q ids=%v",
				cfg.TelegramEnabled, cfg.TelegramConfigError, cfg.TelegramAllowedChatIDs)
		}
	})

	t.Run("disabled_when_only_token_set", func(t *testing.T) {
		const secretToken = "123456:SECRET_TELEGRAM_TOKEN_ONLY"
		t.Setenv("NEW_AGENT_TELEGRAM_BOT_TOKEN", secretToken)
		t.Setenv("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS", "")

		cfg := Load()
		if cfg.TelegramEnabled || cfg.TelegramConfigError == "" {
			t.Fatalf("expected Telegram disabled with config error when allowlist missing, got enabled=%v err=%q",
				cfg.TelegramEnabled, cfg.TelegramConfigError)
		}
		if strings.Contains(cfg.TelegramConfigError, secretToken) {
			t.Fatalf("TelegramConfigError must never expose bot token: %q", cfg.TelegramConfigError)
		}
	})

	t.Run("disabled_when_only_allowlist_set", func(t *testing.T) {
		t.Setenv("NEW_AGENT_TELEGRAM_BOT_TOKEN", "")
		t.Setenv("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS", "111222333")

		cfg := Load()
		if cfg.TelegramEnabled || cfg.TelegramConfigError == "" {
			t.Fatalf("expected Telegram disabled with config error when token missing, got enabled=%v err=%q",
				cfg.TelegramEnabled, cfg.TelegramConfigError)
		}
	})

	t.Run("enabled_with_valid_token_and_allowlist_dedup", func(t *testing.T) {
		t.Setenv("NEW_AGENT_TELEGRAM_BOT_TOKEN", "123456:VALID_TEST_TOKEN")
		t.Setenv("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS", " 10001, 20002 ,10001 ")

		cfg := Load()
		if !cfg.TelegramEnabled || cfg.TelegramConfigError != "" {
			t.Fatalf("expected Telegram enabled, got enabled=%v err=%q", cfg.TelegramEnabled, cfg.TelegramConfigError)
		}
		if len(cfg.TelegramAllowedChatIDs) != 2 || cfg.TelegramAllowedChatIDs[0] != 10001 || cfg.TelegramAllowedChatIDs[1] != 20002 {
			t.Fatalf("unexpected parsed allowlist: %v", cfg.TelegramAllowedChatIDs)
		}
	})

	t.Run("rejects_malformed_token_without_echoing_secret", func(t *testing.T) {
		const badToken = "123456:bad/token?leak=secret999"
		t.Setenv("NEW_AGENT_TELEGRAM_BOT_TOKEN", badToken)
		t.Setenv("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS", "10001")

		cfg := Load()
		if cfg.TelegramEnabled || cfg.TelegramConfigError == "" {
			t.Fatalf("expected malformed token rejected")
		}
		if strings.Contains(cfg.TelegramConfigError, "secret999") || strings.Contains(cfg.TelegramConfigError, badToken) {
			t.Fatalf("TelegramConfigError leaked token: %q", cfg.TelegramConfigError)
		}
	})

	badAllowlists := []string{
		"",
		"   ",
		"123,",
		",123",
		"123,,456",
		"0",
		"-1001234567890",
		"+12345",
		"abc",
		"123,group_chat",
		"123 456",
	}
	for _, raw := range badAllowlists {
		t.Run("invalid_allowlist_"+raw, func(t *testing.T) {
			if _, err := ParseTelegramAllowedChatIDs(raw); err == nil {
				t.Fatalf("expected ParseTelegramAllowedChatIDs(%q) to fail", raw)
			}
			t.Setenv("NEW_AGENT_TELEGRAM_BOT_TOKEN", "123456:VALID_TEST_TOKEN")
			t.Setenv("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS", raw)
			cfg := Load()
			if cfg.TelegramEnabled {
				t.Fatalf("expected Load() to fail closed for invalid allowlist %q", raw)
			}
		})
	}
}

func TestLoadConcurrencyProtocolAndEnvFlags(t *testing.T) {
	t.Setenv("NEW_AGENT_MAX_TURNS", "4")
	t.Setenv("NEW_AGENT_MAX_AGENT_TURNS", "99") // legacy typo env var must NOT override NEW_AGENT_MAX_TURNS
	t.Setenv("NEW_AGENT_MAX_HEAVY_TOOLS", "2")
	t.Setenv("NEW_AGENT_MAX_MCP_SERVERS", "6")
	t.Setenv("NEW_AGENT_PROVIDER_PROTOCOL", "responses")
	t.Setenv("NEW_AGENT_REASONING_EFFORT", "low")
	t.Setenv("NEW_AGENT_BASE_URL", "https://api.openai.com/v1")
	t.Setenv("NEW_AGENT_API_KEY", "sk-test-env")
	t.Setenv("NEW_AGENT_ALLOW_SHARED_GLOBAL_MEMORY", "true")

	cfg := Load()
	if cfg.MaxAgentTurns != 4 {
		t.Fatalf("expected NEW_AGENT_MAX_TURNS=4, got %d", cfg.MaxAgentTurns)
	}
	if cfg.MaxHeavyTools != 2 || cfg.MaxMCPServers != 6 {
		t.Fatalf("unexpected concurrency limits: heavy=%d mcp=%d", cfg.MaxHeavyTools, cfg.MaxMCPServers)
	}
	if cfg.DefaultProtocol != "responses" || cfg.DefaultReasoningEffort != "low" {
		t.Fatalf("unexpected protocol/effort: proto=%q effort=%q", cfg.DefaultProtocol, cfg.DefaultReasoningEffort)
	}
	if !cfg.EnvBaseURLSet || !cfg.EnvAPIKeySet || !cfg.EnvProtocolSet || !cfg.EnvReasoningEffortSet {
		t.Fatalf("expected env-set flags true, got base=%v key=%v proto=%v effort=%v",
			cfg.EnvBaseURLSet, cfg.EnvAPIKeySet, cfg.EnvProtocolSet, cfg.EnvReasoningEffortSet)
	}
	if !cfg.AllowSharedGlobalMemory {
		t.Fatalf("expected AllowSharedGlobalMemory=true when explicitly enabled")
	}

	// Default behavior when unset: NEW_AGENT_MAX_TURNS defaults to 2 and shared global memory is disabled.
	t.Setenv("NEW_AGENT_MAX_TURNS", "")
	t.Setenv("NEW_AGENT_ALLOW_SHARED_GLOBAL_MEMORY", "")
	t.Setenv("NEW_AGENT_BASE_URL", "")
	t.Setenv("NEW_AGENT_API_KEY", "")
	cfgDef := Load()
	if cfgDef.MaxAgentTurns != 2 {
		t.Fatalf("expected default MaxAgentTurns=2, got %d", cfgDef.MaxAgentTurns)
	}
	if cfgDef.AllowSharedGlobalMemory || cfgDef.EnvBaseURLSet || cfgDef.EnvAPIKeySet {
		t.Fatalf("expected default shared global memory false and env flags false, got %+v", cfgDef)
	}
}
