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
