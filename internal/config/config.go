package config

import (
	"os"
	"path/filepath"
	"strconv"
)

type Config struct {
	AppName         string
	ListenAddr      string
	DataDir         string
	WorkspaceDir    string
	DBPath          string
	ArtifactsDir    string
	SkillsDir       string
	MaxAgentTurns   int
	MaxHeavyTools   int
	MaxMCPServers   int
	ChromePath      string
	PairingCode     string
	AuthSecret      string
	DefaultBaseURL  string
	DefaultModel    string
	DefaultAPIKey   string
	DefaultProvider string
	ToolReviewMode  string
	ReviewAPIKey    string
	ReviewModel     string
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
	return Config{
		AppName:         envOr("NEW_AGENT_NAME", "new-agent"),
		ListenAddr:      envOr("NEW_AGENT_ADDR", "127.0.0.1:8080"),
		DataDir:         absData,
		WorkspaceDir:    absWs,
		DBPath:          envOr("NEW_AGENT_DB_PATH", filepath.Join(absData, "agent.db")),
		ArtifactsDir:    envOr("NEW_AGENT_ARTIFACTS_DIR", filepath.Join(absData, "artifacts")),
		SkillsDir:       envOr("NEW_AGENT_SKILLS_DIR", filepath.Join(absData, "skills")),
		MaxAgentTurns:   envInt("NEW_AGENT_MAX_TURNS", 2),
		MaxHeavyTools:   envInt("NEW_AGENT_MAX_HEAVY_TOOLS", 1),
		MaxMCPServers:   envInt("NEW_AGENT_MAX_MCP_SERVERS", 4),
		ChromePath:      envOr("NEW_AGENT_CHROME_PATH", ""),
		PairingCode:     envOr("NEW_AGENT_PAIRING_CODE", ""),
		AuthSecret:      envOr("NEW_AGENT_AUTH_SECRET", ""),
		DefaultProvider: envOr("NEW_AGENT_PROVIDER", "openai-compatible"),
		DefaultBaseURL:  envOr("NEW_AGENT_BASE_URL", "https://api.openai.com/v1"),
		DefaultModel:    envOr("NEW_AGENT_MODEL", "gpt-6-luna"),
		DefaultAPIKey:   os.Getenv("NEW_AGENT_API_KEY"),
		ToolReviewMode:  envOr("NEW_AGENT_TOOL_REVIEW_MODE", "review"),
		ReviewAPIKey:    reviewAPIKey,
		ReviewModel:     envOr("NEW_AGENT_REVIEW_MODEL", "gpt-6-luna"),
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
