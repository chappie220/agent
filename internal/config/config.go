package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ModelPrice is expressed in USD per million input or output tokens.
type ModelPrice struct {
	InputUSD  *float64 `json:"input_usd_per_million"`
	OutputUSD *float64 `json:"output_usd_per_million"`
}

func loadModelPricing(raw string) (map[string]ModelPrice, error) {
	if raw == "" {
		return nil, nil
	}
	var prices map[string]ModelPrice
	if err := json.Unmarshal([]byte(raw), &prices); err != nil || prices == nil {
		return nil, fmt.Errorf("NEW_AGENT_MODEL_PRICING must be a JSON object keyed by model")
	}
	for name, price := range prices {
		if strings.TrimSpace(name) == "" || price.InputUSD == nil || price.OutputUSD == nil ||
			*price.InputUSD < 0 || *price.OutputUSD < 0 {
			return nil, fmt.Errorf("NEW_AGENT_MODEL_PRICING requires nonnegative input_usd_per_million and output_usd_per_million for every model")
		}
	}
	return prices, nil
}

type Config struct {
	ModelPricing              map[string]ModelPrice
	ModelPricingError         error
	AppName                   string
	ListenAddr                string
	DataDir                   string
	WorkspaceDir              string
	DBPath                    string
	ArtifactsDir              string
	SkillsDir                 string
	MaxAgentTurns             int
	MaxHeavyTools             int
	MaxMCPServers             int
	ChromePath                string
	PairingCode               string
	AuthSecret                string
	DefaultBaseURL            string
	DefaultModel              string
	DefaultAPIKey             string
	DefaultProvider           string
	DefaultProtocol           string
	DefaultReasoningEffort    string
	EnvProviderSet            bool
	EnvBaseURLSet             bool
	EnvModelSet               bool
	EnvAPIKeySet              bool
	EnvProtocolSet            bool
	EnvReasoningEffortSet     bool
	AllowSharedGlobalMemory   bool
	ResponsesStateless        bool
	ResponsesCompactThreshold int
	ToolReviewMode            string
	ReviewAPIKey              string
	ReviewModel               string
	TelegramBotToken          string
	TelegramAllowedChatIDsRaw string
	TelegramAllowedChatIDs    []int64
	TelegramEnabled           bool
	TelegramConfigError       string
}

// ParseTelegramAllowedChatIDs strictly parses a comma-separated allowlist of
// exact positive Telegram private chat IDs. Empty segments, non-digits, zero,
// or negative (group/channel) IDs are rejected so callers fail closed.
func ParseTelegramAllowedChatIDs(raw string) ([]int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS must not be empty")
	}
	parts := strings.Split(trimmed, ",")
	seen := make(map[int64]struct{}, len(parts))
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		item := strings.TrimSpace(p)
		if item == "" {
			return nil, fmt.Errorf("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS contains an empty entry")
		}
		for i := 0; i < len(item); i++ {
			if item[i] < '0' || item[i] > '9' {
				return nil, fmt.Errorf("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS contains invalid private chat ID %q (must be a positive integer)", item)
			}
		}
		id, err := strconv.ParseInt(item, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS contains invalid private chat ID %q (must be a positive integer)", item)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS must contain at least one private chat ID")
	}
	return out, nil
}

func Load() Config {
	dataDir := envOr("NEW_AGENT_DATA_DIR", "./data")
	wsDir := envOr("NEW_AGENT_WORKSPACE_DIR", "./workspace")
	absData, _ := filepath.Abs(dataDir)
	absWs, _ := filepath.Abs(wsDir)
	reviewAPIKey := os.Getenv("NEW_AGENT_REVIEW_API_KEY")
	if reviewAPIKey == "" {
		reviewAPIKey = os.Getenv("OPENAI_API_KEY")
	}

	tgToken := strings.TrimSpace(os.Getenv("NEW_AGENT_TELEGRAM_BOT_TOKEN"))
	tgAllowedRaw := strings.TrimSpace(os.Getenv("NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS"))
	var (
		tgAllowedIDs []int64
		tgEnabled    bool
		tgConfigErr  string
	)
	switch {
	case tgToken == "" && tgAllowedRaw == "":
		// Telegram ingress is disabled by default when unconfigured.
	case tgToken != "" && tgAllowedRaw == "":
		tgConfigErr = "NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS is required when NEW_AGENT_TELEGRAM_BOT_TOKEN is set"
	case tgToken == "" && tgAllowedRaw != "":
		tgConfigErr = "NEW_AGENT_TELEGRAM_BOT_TOKEN is required when NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS is set"
	case strings.ContainsAny(tgToken, " \t\r\n/\\?#"):
		tgConfigErr = "NEW_AGENT_TELEGRAM_BOT_TOKEN has invalid format"
	default:
		ids, err := ParseTelegramAllowedChatIDs(tgAllowedRaw)
		if err != nil {
			tgConfigErr = err.Error()
		} else {
			tgAllowedIDs = ids
			tgEnabled = true
		}
	}

	prices, priceErr := loadModelPricing(strings.TrimSpace(os.Getenv("NEW_AGENT_MODEL_PRICING")))
	return Config{
		ModelPricing:              prices,
		ModelPricingError:         priceErr,
		AppName:                   envOr("NEW_AGENT_NAME", "new-agent"),
		ListenAddr:                envOr("NEW_AGENT_ADDR", "127.0.0.1:8080"),
		DataDir:                   absData,
		WorkspaceDir:              absWs,
		DBPath:                    envOr("NEW_AGENT_DB_PATH", filepath.Join(absData, "agent.db")),
		ArtifactsDir:              envOr("NEW_AGENT_ARTIFACTS_DIR", filepath.Join(absData, "artifacts")),
		SkillsDir:                 envOr("NEW_AGENT_SKILLS_DIR", filepath.Join(absData, "skills")),
		MaxAgentTurns:             envInt("NEW_AGENT_MAX_TURNS", 2),
		MaxHeavyTools:             envInt("NEW_AGENT_MAX_HEAVY_TOOLS", 1),
		MaxMCPServers:             envInt("NEW_AGENT_MAX_MCP_SERVERS", 4),
		ChromePath:                envOr("NEW_AGENT_CHROME_PATH", ""),
		PairingCode:               envOr("NEW_AGENT_PAIRING_CODE", ""),
		AuthSecret:                envOr("NEW_AGENT_AUTH_SECRET", ""),
		DefaultProvider:           envOr("NEW_AGENT_PROVIDER", "openai-compatible"),
		DefaultBaseURL:            envOr("NEW_AGENT_BASE_URL", "https://api.openai.com/v1"),
		DefaultModel:              envOr("NEW_AGENT_MODEL", "gpt-6-luna"),
		DefaultAPIKey:             os.Getenv("NEW_AGENT_API_KEY"),
		DefaultProtocol:           strings.TrimSpace(os.Getenv("NEW_AGENT_PROVIDER_PROTOCOL")),
		DefaultReasoningEffort:    strings.TrimSpace(os.Getenv("NEW_AGENT_REASONING_EFFORT")),
		EnvProviderSet:            strings.TrimSpace(os.Getenv("NEW_AGENT_PROVIDER")) != "",
		EnvBaseURLSet:             strings.TrimSpace(os.Getenv("NEW_AGENT_BASE_URL")) != "",
		EnvModelSet:               strings.TrimSpace(os.Getenv("NEW_AGENT_MODEL")) != "",
		EnvAPIKeySet:              strings.TrimSpace(os.Getenv("NEW_AGENT_API_KEY")) != "",
		EnvProtocolSet:            strings.TrimSpace(os.Getenv("NEW_AGENT_PROVIDER_PROTOCOL")) != "",
		EnvReasoningEffortSet:     strings.TrimSpace(os.Getenv("NEW_AGENT_REASONING_EFFORT")) != "",
		AllowSharedGlobalMemory:   envBool("NEW_AGENT_ALLOW_SHARED_GLOBAL_MEMORY", false),
		ResponsesStateless:        envBool("NEW_AGENT_RESPONSES_STATELESS", false),
		ResponsesCompactThreshold: envInt("NEW_AGENT_RESPONSES_COMPACT_THRESHOLD", 0),
		ToolReviewMode:            envOr("NEW_AGENT_TOOL_REVIEW_MODE", "review"),
		ReviewAPIKey:              reviewAPIKey,
		ReviewModel:               envOr("NEW_AGENT_REVIEW_MODEL", "gpt-6-luna"),
		TelegramBotToken:          tgToken,
		TelegramAllowedChatIDsRaw: tgAllowedRaw,
		TelegramAllowedChatIDs:    tgAllowedIDs,
		TelegramEnabled:           tgEnabled,
		TelegramConfigError:       tgConfigErr,
	}
}

func envOr(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}

func envInt(k string, fallback int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

func envBool(k string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(k)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
