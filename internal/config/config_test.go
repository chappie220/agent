package config

import "testing"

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
