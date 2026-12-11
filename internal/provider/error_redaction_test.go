package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestProvider401EchoedCredentialsNeverEscape(t *testing.T) {
	const secret = "sk-secret-test-401"
	const bodySecret = "Bearer sk-secret-test-401 Authorization: Bearer sk-secret-test-401"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, bodySecret)
	}))
	defer upstream.Close()

	chatFromCfg, _, err := NewFromConfig(domain.ProviderConfig{
		Name:     "openai-compatible",
		Protocol: string(ProtocolChatCompletions),
		BaseURL:  upstream.URL + "/v1",
		Model:    "test-model",
		APIKey:   secret,
	})
	if err != nil {
		t.Fatalf("create Chat Completions provider: %v", err)
	}
	responses, _, err := NewFromConfig(domain.ProviderConfig{
		Name:     "openai",
		Protocol: string(ProtocolResponses),
		BaseURL:  upstream.URL + "/v1",
		Model:    "test-model",
		APIKey:   secret,
	})
	if err != nil {
		t.Fatalf("create Responses provider: %v", err)
	}

	tests := []struct {
		name     string
		provider Provider
	}{
		{name: "chat_completions_direct", provider: NewOpenAICompatible(upstream.URL+"/v1", secret)},
		{name: "chat_completions_config", provider: chatFromCfg},
		{name: "responses_api", provider: responses},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.provider.Complete(context.Background(), CompletionRequest{
				Model:    "test-model",
				Messages: []ChatMessage{{Role: "user", Content: "hello"}},
			}, nil)
			if err == nil {
				t.Fatal("expected upstream 401")
			}
			for _, forbidden := range []string{secret, "Authorization", "Bearer", bodySecret} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("provider error exposed %q: %s", forbidden, err.Error())
				}
			}
			var pe *ProviderError
			if !errors.As(err, &pe) {
				t.Fatalf("expected ProviderError, got %T", err)
			}
			for _, forbidden := range []string{secret, "Authorization", "Bearer", bodySecret} {
				if strings.Contains(pe.Message, forbidden) {
					t.Fatalf("ProviderError.Message exposed %q: %s", forbidden, pe.Message)
				}
			}
		})
	}

	t.Run("responses_compact_401_echo", func(t *testing.T) {
		compactor, ok := responses.(Compactor)
		if !ok {
			t.Fatalf("expected OpenAIResponses to implement Compactor")
		}
		_, err := compactor.Compact(context.Background(), "test-model", "sys", []json.RawMessage{ResponsesUserMessageItem("hi")})
		if err == nil {
			t.Fatal("expected upstream 401 on compact")
		}
		for _, forbidden := range []string{secret, "Authorization", "Bearer", bodySecret} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("compact error exposed %q: %s", forbidden, err.Error())
			}
		}
	})

	t.Run("expired_previous_response_classifies_without_echoing_body", func(t *testing.T) {
		expiredSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"previous_response_id not found; echoed %s"}}`, bodySecret)
		}))
		defer expiredSrv.Close()

		respProv, _, err := NewFromConfig(domain.ProviderConfig{
			Name:     "openai",
			Protocol: string(ProtocolResponses),
			BaseURL:  expiredSrv.URL + "/v1",
			Model:    "gpt-6-luna",
			APIKey:   secret,
		})
		if err != nil {
			t.Fatalf("NewFromConfig: %v", err)
		}
		_, err = respProv.Complete(context.Background(), CompletionRequest{
			Model:    "gpt-6-luna",
			Messages: []ChatMessage{{Role: "user", Content: "hi"}},
		}, nil)
		var pe *ProviderError
		if !errors.As(err, &pe) {
			t.Fatalf("expected ProviderError, got %v", err)
		}
		if !pe.PreviousResponseInvalid {
			t.Fatalf("expected PreviousResponseInvalid=true for expired previous_response_id")
		}
		for _, forbidden := range []string{secret, "Authorization", "Bearer", bodySecret} {
			if strings.Contains(pe.Error(), forbidden) || strings.Contains(pe.Message, forbidden) {
				t.Fatalf("expired previous_response_id error leaked %q: %v", forbidden, pe)
			}
		}
	})
}
