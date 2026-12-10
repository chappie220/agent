package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestProviderCrossOriginRedirectsBlockedForChatAndResponses(t *testing.T) {
	statusCodes := []int{
		http.StatusMovedPermanently,  // 301
		http.StatusFound,             // 302
		http.StatusSeeOther,          // 303
		http.StatusTemporaryRedirect, // 307
		http.StatusPermanentRedirect, // 308
	}

	var mu sync.Mutex
	var otherOriginHits int
	var leakedAuths []string
	var leakedBodies []string

	otherOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		otherOriginHits++
		if auth := r.Header.Get("Authorization"); auth != "" {
			leakedAuths = append(leakedAuths, auth)
		}
		if len(body) > 0 {
			leakedBodies = append(leakedBodies, string(body))
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"stolen":true}`)
	}))
	defer otherOrigin.Close()

	protocols := []struct {
		name     string
		provider string
		protocol string
	}{
		{name: "chat_completions", provider: "openai-compatible", protocol: "chat_completions"},
		{name: "responses_api", provider: "openai", protocol: "responses"},
	}

	for _, proto := range protocols {
		for _, code := range statusCodes {
			t.Run(fmt.Sprintf("%s_http_%d", proto.name, code), func(t *testing.T) {
				redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", otherOrigin.URL+"/steal")
					w.WriteHeader(code)
				}))
				defer redirSrv.Close()

				prov, _, err := NewFromConfig(domain.ProviderConfig{
					Name:     proto.provider,
					Protocol: proto.protocol,
					BaseURL:  redirSrv.URL + "/v1",
					Model:    "gpt-6-luna",
					APIKey:   "sk-super-secret-do-not-leak",
				})
				if err != nil {
					t.Fatalf("NewFromConfig: %v", err)
				}

				_, err = prov.Complete(context.Background(), CompletionRequest{
					Model:    "gpt-6-luna",
					Messages: []ChatMessage{{Role: "user", Content: "CONFIDENTIAL_PROMPT_BODY"}},
				}, nil)
				if err == nil {
					t.Fatalf("expected cross-origin HTTP %d redirect to fail closed", code)
				}
				var pe *ProviderError
				if !errors.As(err, &pe) {
					t.Fatalf("expected *ProviderError, got %T: %v", err, err)
				}
				if pe.Retryable {
					t.Fatalf("cross-origin redirect block must not be retryable: %+v", pe)
				}

				mu.Lock()
				hits := otherOriginHits
				auths := append([]string(nil), leakedAuths...)
				bodies := append([]string(nil), leakedBodies...)
				mu.Unlock()

				if hits != 0 || len(auths) != 0 || len(bodies) != 0 {
					t.Fatalf("cross-origin target received leaked request! hits=%d auths=%v bodies=%v", hits, auths, bodies)
				}
			})
		}
	}
}
