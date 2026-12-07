package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/config"
	"duckduckgo-chat-cli/internal/models"
	"duckduckgo-chat-cli/internal/persistence"

	"github.com/gin-gonic/gin"
)

func newOpenAIRouteTestServer(t *testing.T, processor streamProcessor) (*gin.Engine, *chat.Chat) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{API: config.APIConfig{ShowGinLogs: false, OpenAIEnabled: true}}
	conversation := &chat.Chat{
		Model:          models.Default(),
		SessionID:      "openai-session",
		HistoryManager: persistence.NewHistoryManager(t.TempDir()),
	}
	session := NewSession(conversation, cfg)
	session.streamProcessor = processor
	return setupRouter(session, cfg), conversation
}

func TestOpenAIModelsEndpointListsDuckAIModels(t *testing.T) {
	router, _ := newOpenAIRouteTestServer(t, nil)
	response := performJSONRequest(router, http.MethodGet, "/v1/models", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d, body=%s", response.Code, response.Body.String())
	}
	var list struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Object != "list" || len(list.Data) != len(models.Available()) {
		t.Fatalf("model list = object:%q count:%d, want %q with %d models", list.Object, len(list.Data), "list", len(models.Available()))
	}
	for _, model := range list.Data {
		if model.Object != "model" || model.OwnedBy != "duck.ai" || model.ID == "" {
			t.Fatalf("unexpected model entry %+v", model)
		}
	}
}

func TestOpenAIRoutesAbsentUnlessEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{API: config.APIConfig{}}
	router := setupRouter(NewSession(&chat.Chat{Model: models.Default()}, cfg), cfg)
	response := performJSONRequest(router, http.MethodGet, "/v1/models", nil)
	if response.Code != http.StatusNotFound {
		t.Fatalf("GET /v1/models with OpenAI API disabled status = %d, want %d; body=%s", response.Code, http.StatusNotFound, response.Body.String())
	}
}

func TestOpenAIChatCompletionReturnsOpenAIShape(t *testing.T) {
	var capturedInput string
	processor := func(_ context.Context, _ *chat.Chat, input string, _ *config.Config, _ func(string) error) (string, error) {
		capturedInput = input
		return "pong", nil
	}
	router, conversation := newOpenAIRouteTestServer(t, processor)
	payload := map[string]any{
		"model":    string(models.Default()),
		"messages": []map[string]string{{"role": "user", "content": "ping"}},
	}
	response := performJSONRequest(router, http.MethodPost, "/v1/chat/completions", payload)
	if response.Code != http.StatusOK {
		t.Fatalf("POST /v1/chat/completions status = %d, body=%s", response.Code, response.Body.String())
	}
	var completion struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &completion); err != nil {
		t.Fatal(err)
	}
	if completion.Object != "chat.completion" || !strings.HasPrefix(completion.ID, "chatcmpl-") {
		t.Fatalf("completion envelope = %+v", completion)
	}
	if completion.Model != string(models.Default()) || conversation.Model != models.Default() {
		t.Fatalf("completion model = %q, session model = %q", completion.Model, conversation.Model)
	}
	if len(completion.Choices) != 1 || completion.Choices[0].Message.Role != "assistant" ||
		completion.Choices[0].Message.Content != "pong" || completion.Choices[0].FinishReason != "stop" {
		t.Fatalf("completion choices = %+v", completion.Choices)
	}
	if completion.Usage.TotalTokens <= 0 {
		t.Fatalf("completion usage = %+v, want positive estimates", completion.Usage)
	}
	if capturedInput != "ping" {
		t.Fatalf("processor input = %q, want %q", capturedInput, "ping")
	}
}

func TestOpenAIChatCompletionPrependsSystemAndUsesLastUserMessage(t *testing.T) {
	var capturedInput string
	processor := func(_ context.Context, _ *chat.Chat, input string, _ *config.Config, _ func(string) error) (string, error) {
		capturedInput = input
		return "ok", nil
	}
	router, _ := newOpenAIRouteTestServer(t, processor)
	payload := map[string]any{
		"messages": []map[string]string{
			{"role": "system", "content": "Be terse."},
			{"role": "user", "content": "first question"},
			{"role": "assistant", "content": "first answer"},
			{"role": "user", "content": "second question"},
		},
	}
	response := performJSONRequest(router, http.MethodPost, "/v1/chat/completions", payload)
	if response.Code != http.StatusOK {
		t.Fatalf("POST /v1/chat/completions status = %d, body=%s", response.Code, response.Body.String())
	}
	if capturedInput != "Be terse.\n\nsecond question" {
		t.Fatalf("processor input = %q, want system instructions plus the newest user message", capturedInput)
	}
}

func TestOpenAIChatCompletionRejectsUnusableMessages(t *testing.T) {
	router, _ := newOpenAIRouteTestServer(t, nil)
	for name, payload := range map[string]map[string]any{
		"missing messages": {"model": string(models.Default())},
		"assistant only":   {"messages": []map[string]string{{"role": "assistant", "content": "hi"}}},
		"empty user text":  {"messages": []map[string]string{{"role": "user", "content": "  "}}},
	} {
		t.Run(name, func(t *testing.T) {
			response := performJSONRequest(router, http.MethodPost, "/v1/chat/completions", payload)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; body=%s", response.Code, http.StatusBadRequest, response.Body.String())
			}
			var envelope struct {
				Error struct {
					Type string `json:"type"`
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.Error.Type != "invalid_request_error" {
				t.Fatalf("error envelope = %+v", envelope)
			}
		})
	}
}

func TestOpenAIChatCompletionRejectsUnknownModel(t *testing.T) {
	router, conversation := newOpenAIRouteTestServer(t, nil)
	payload := map[string]any{
		"model":    "not-a-model",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	}
	response := performJSONRequest(router, http.MethodPost, "/v1/chat/completions", payload)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body=%s", response.Code, http.StatusNotFound, response.Body.String())
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Code != ErrorCodeModelNotFound {
		t.Fatalf("error envelope = %+v", envelope)
	}
	if conversation.Model != models.Default() {
		t.Fatalf("invalid request changed model to %q", conversation.Model)
	}
}

func TestOpenAIChatCompletionStreamEmitsChunksAndDone(t *testing.T) {
	processor := func(_ context.Context, _ *chat.Chat, _ string, _ *config.Config, onDelta func(string) error) (string, error) {
		for _, delta := range []string{"Hello", ", world"} {
			if err := onDelta(delta); err != nil {
				return "", err
			}
		}
		return "Hello, world", nil
	}
	router, _ := newOpenAIRouteTestServer(t, processor)
	payload := map[string]any{
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	}
	response := performJSONRequest(router, http.MethodPost, "/v1/chat/completions", payload)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream status=%d content-type=%q body=%s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
	body := response.Body.String()
	if !strings.Contains(body, `"object":"chat.completion.chunk"`) {
		t.Fatalf("stream body missing chunk object: %s", body)
	}
	if !strings.Contains(body, `"content":"Hello"`) || !strings.Contains(body, `"content":", world"`) {
		t.Fatalf("stream body missing delta content: %s", body)
	}
	deltaPosition := strings.Index(body, `"content":", world"`)
	stopPosition := strings.Index(body, `"finish_reason":"stop"`)
	donePosition := strings.Index(body, "data: [DONE]")
	if deltaPosition < 0 || stopPosition <= deltaPosition || donePosition <= stopPosition {
		t.Fatalf("stream frames out of order: deltas=%d stop=%d done=%d body=%s", deltaPosition, stopPosition, donePosition, body)
	}
	if !strings.HasSuffix(strings.TrimRight(body, "\n"), "data: [DONE]") {
		t.Fatalf("stream body does not end with the [DONE] sentinel: %q", body)
	}
}

func TestOpenAIChatCompletionStreamReportsErrorWithoutDone(t *testing.T) {
	processor := func(context.Context, *chat.Chat, string, *config.Config, func(string) error) (string, error) {
		return "", chat.ErrRateLimited
	}
	router, _ := newOpenAIRouteTestServer(t, processor)
	payload := map[string]any{
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	}
	response := performJSONRequest(router, http.MethodPost, "/v1/chat/completions", payload)
	if response.Code != http.StatusOK {
		t.Fatalf("stream status = %d, want %d; body=%s", response.Code, http.StatusOK, response.Body.String())
	}
	body := response.Body.String()
	if strings.Contains(body, "[DONE]") {
		t.Fatalf("failed stream announced [DONE]: %s", body)
	}
	if !strings.Contains(body, `"type":"rate_limit_error"`) {
		t.Fatalf("failed stream missing OpenAI error payload: %s", body)
	}
}

func TestOpenAIChatCompletionAcceptsContentParts(t *testing.T) {
	var capturedInput string
	processor := func(_ context.Context, _ *chat.Chat, input string, _ *config.Config, _ func(string) error) (string, error) {
		capturedInput = input
		return "ok", nil
	}
	router, _ := newOpenAIRouteTestServer(t, processor)
	payload := map[string]any{
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]string{
				{"type": "text", "text": "first part"},
				{"type": "text", "text": "second part"},
			},
		}},
	}
	response := performJSONRequest(router, http.MethodPost, "/v1/chat/completions", payload)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", response.Code, response.Body.String())
	}
	if capturedInput != "first part\nsecond part" {
		t.Fatalf("processor input = %q, want joined text parts", capturedInput)
	}
}
