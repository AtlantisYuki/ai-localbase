package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-localbase/internal/model"
)

func TestChatDegradedResponseUsesUpstreamErrorMessageOnEmptyChoices(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"created": 123,
			"model":   "test-model",
			"choices": []any{},
			"error": map[string]any{
				"message": "upstream returned detailed error",
			},
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	llm := &LLMService{client: server.Client(), streamClient: server.Client()}
	resp, err := llm.Chat(model.ChatCompletionRequest{
		Config: model.ChatModelConfig{
			Provider: "openai-compatible",
			BaseURL:  server.URL,
			Model:    "test-model",
		},
		Messages: []model.ChatMessage{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("chat request: %v", err)
	}

	if got := metadataString(resp.Metadata, "upstreamError"); got != "upstream returned detailed error" {
		t.Fatalf("expected upstream error message to be preserved, got %q", got)
	}
}

func TestChatDegradedResponseUsesUpstreamErrorMessageOnHTTPFailure(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		if err := json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"message": "invalid upstream api key",
			},
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	llm := &LLMService{client: server.Client(), streamClient: server.Client()}
	resp, err := llm.Chat(model.ChatCompletionRequest{
		Config: model.ChatModelConfig{
			Provider: "openai-compatible",
			BaseURL:  server.URL,
			Model:    "test-model",
		},
		Messages: []model.ChatMessage{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("chat request: %v", err)
	}

	if got := metadataString(resp.Metadata, "upstreamError"); got != "invalid upstream api key" {
		t.Fatalf("expected upstream error message to be preserved, got %q", got)
	}
}

func metadataString(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return value
}

func TestChatStrictReturnsUpstreamErrorInsteadOfDegradedProse(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"message": "strict upstream api key error",
			},
		})
	}))
	t.Cleanup(server.Close)

	llm := &LLMService{client: server.Client(), streamClient: server.Client()}
	resp, err := llm.ChatStrict(context.Background(), model.ChatCompletionRequest{
		Config: model.ChatModelConfig{
			Provider: "openai-compatible",
			BaseURL:  server.URL,
			Model:    "test-model",
		},
		Messages: []model.ChatMessage{{Role: "user", Content: "你好"}},
	})
	if err == nil {
		t.Fatalf("expected ChatStrict to return upstream error, got response %+v", resp)
	}
	if !strings.Contains(err.Error(), "strict upstream api key error") {
		t.Fatalf("expected upstream error message in error, got %v", err)
	}
	if len(resp.Choices) != 0 {
		t.Fatalf("expected no degraded choices on error, got %+v", resp.Choices)
	}
}

func TestChatStrictRespectsContextCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	llm := &LLMService{client: server.Client(), streamClient: server.Client()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := llm.ChatStrict(ctx, model.ChatCompletionRequest{
			Config: model.ChatModelConfig{
				Provider: "openai-compatible",
				BaseURL:  server.URL,
				Model:    "test-model",
			},
			Messages: []model.ChatMessage{{Role: "user", Content: "你好"}},
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ChatStrict request")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ChatStrict did not return promptly after context cancellation")
	}
}
