package provider

import (
	"fmt"
	"strings"

	"github.com/local/new-agent/internal/domain"
)

type Protocol string

const (
	ProtocolAuto            Protocol = "auto"
	ProtocolResponses       Protocol = "responses"
	ProtocolChatCompletions Protocol = "chat_completions"
)

type ResolvedCapabilities struct {
	ProviderName             string
	Protocol                 Protocol
	IsOpenAI                 bool
	IsGPT6Luna               bool
	ReasoningEffort          string
	SendResponsesReasoning   bool
	SendChatToolNoneEffort   bool
	AllowTemperatureOnActive bool
}

// NormalizeProtocol validates and normalizes a configured provider wire protocol.
// Empty string defaults to ProtocolAuto.
func NormalizeProtocol(raw string) (Protocol, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ProtocolAuto, nil
	case "responses", "openai-responses":
		return ProtocolResponses, nil
	case "chat_completions", "chat-completions", "chat", "openai-chat":
		return ProtocolChatCompletions, nil
	default:
		return "", fmt.Errorf("invalid provider protocol %q (must be auto, responses, or chat_completions)", raw)
	}
}

// NormalizeReasoningEffort validates and normalizes an optional reasoning effort setting.
// Empty string means "use capability default".
func NormalizeReasoningEffort(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "none", "low", "medium", "high", "xhigh", "max":
		return v, nil
	default:
		return "", fmt.Errorf("invalid reasoning_effort %q (must be one of none, low, medium, high, xhigh, max)", raw)
	}
}

// IsGPT6LunaModel reports whether model identifies OpenAI's GPT-6 Luna family.
func IsGPT6LunaModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return m == "gpt-6-luna" || strings.HasPrefix(m, "gpt-6-luna-")
}

func isOpenAIReasoningModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return IsGPT6LunaModel(m) ||
		strings.HasPrefix(m, "gpt-6-") ||
		strings.HasPrefix(m, "gpt-5") ||
		strings.HasPrefix(m, "o1") ||
		strings.HasPrefix(m, "o3") ||
		strings.HasPrefix(m, "o4")
}

// ResolveCapabilities selects wire protocol and OpenAI reasoning parameters
// based on provider identity, explicit protocol override, base URL, model, and reasoning_effort.
//
// Rules:
//   - OpenAI GPT-6 Luna defaults to native Responses API with reasoning.effort="medium" (configurable).
//   - Explicitly selecting Chat Completions for OpenAI GPT-6 Luna with tools sends reasoning_effort="none"
//     ONLY in that Chat Completions + tools case (per official OpenAI GPT-6 Luna docs).
//   - Non-OpenAI compatible providers NEVER receive OpenAI-only reasoning or reasoning_effort parameters.
func ResolveCapabilities(providerName, rawProtocol, baseURL, model, rawEffort string) (ResolvedCapabilities, error) {
	proto, err := NormalizeProtocol(rawProtocol)
	if err != nil {
		return ResolvedCapabilities{}, err
	}
	effort, err := NormalizeReasoningEffort(rawEffort)
	if err != nil {
		return ResolvedCapabilities{}, err
	}

	name := strings.ToLower(strings.TrimSpace(providerName))
	if name == "" {
		name = "openai-compatible"
	}
	isOpenAI := IsOpenAIEndpoint(name, baseURL)
	isLuna := IsGPT6LunaModel(model)

	// Allow provider name shortcuts when protocol is auto.
	if proto == ProtocolAuto {
		switch name {
		case "openai-responses":
			proto = ProtocolResponses
		case "openai-chat":
			proto = ProtocolChatCompletions
		default:
			if isOpenAI && isLuna {
				proto = ProtocolResponses
			} else {
				proto = ProtocolChatCompletions
			}
		}
	}

	caps := ResolvedCapabilities{
		ProviderName:             name,
		Protocol:                 proto,
		IsOpenAI:                 isOpenAI,
		IsGPT6Luna:               isLuna,
		AllowTemperatureOnActive: true,
	}

	if isOpenAI {
		switch proto {
		case ProtocolResponses:
			if isOpenAIReasoningModel(model) {
				if effort == "" {
					// Default appropriate for agent tool-use on GPT-6 Luna / OpenAI reasoning models.
					effort = "medium"
				}
				caps.ReasoningEffort = effort
				caps.SendResponsesReasoning = true
				if effort != "none" {
					caps.AllowTemperatureOnActive = false
				}
			}
		case ProtocolChatCompletions:
			if isLuna {
				// Official OpenAI GPT-6 Luna constraint: Chat Completions with function tools
				// requires reasoning_effort="none". Never send to non-OpenAI compatible providers.
				caps.SendChatToolNoneEffort = true
				if effort != "" {
					caps.ReasoningEffort = effort
				}
			}
		}
	}

	return caps, nil
}

// NewFromConfig constructs the appropriate Provider implementation for a validated ProviderConfig.
func NewFromConfig(pc domain.ProviderConfig) (Provider, ResolvedCapabilities, error) {
	baseURL := strings.TrimSpace(pc.BaseURL)
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	canonicalBase, _, err := NormalizeOrigin(baseURL)
	if err != nil {
		return nil, ResolvedCapabilities{}, err
	}
	caps, err := ResolveCapabilities(pc.Name, pc.Protocol, canonicalBase, pc.Model, pc.ReasoningEffort)
	if err != nil {
		return nil, ResolvedCapabilities{}, err
	}
	switch caps.Protocol {
	case ProtocolResponses:
		return NewOpenAIResponses(canonicalBase, pc.APIKey, caps), caps, nil
	default:
		p := NewOpenAICompatible(canonicalBase, pc.APIKey)
		p.ProviderName = caps.ProviderName
		p.Protocol = string(caps.Protocol)
		p.ReasoningEffort = pc.ReasoningEffort
		return p, caps, nil
	}
}
