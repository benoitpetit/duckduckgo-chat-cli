package api

// OpenAI-compatible endpoints. These routes translate between the OpenAI
// chat completions protocol and the Duck.ai chat pipeline, so any
// OpenAI-compatible client can be pointed at this server with
// base_url = http://127.0.0.1:8080/v1.
//
// Adaptation notes:
//   - OpenAI clients are stateless and resend the full conversation, while
//     the Duck.ai backend session keeps its own history. Only the newest
//     user message is submitted; earlier turns are ignored to avoid
//     duplicating context the backend already holds.
//   - Duck.ai has no system role, so system/developer instructions are
//     prepended to the user message.
//   - Token usage is estimated (roughly 4 characters per token) because the
//     backend does not report real token counts.
//   - Unsupported sampling parameters (temperature, top_p, ...) are accepted
//     and ignored.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/config"
	"duckduckgo-chat-cli/internal/models"
	"duckduckgo-chat-cli/internal/ui"

	"github.com/gin-gonic/gin"
)

// OpenAIChatCompletionRequest mirrors the OpenAI chat completion payload.
// Unknown fields such as temperature are accepted and ignored.
type OpenAIChatCompletionRequest struct {
	Model    string              `json:"model,omitempty"`
	Messages []OpenAIChatMessage `json:"messages" binding:"required"`
	Stream   bool                `json:"stream,omitempty"`
}

// OpenAIChatMessage is one message of an OpenAI conversation.
type OpenAIChatMessage struct {
	Role    string        `json:"role" binding:"required"`
	Content openAIContent `json:"content"`
}

// openAIContent accepts either the plain-string content form or the
// array-of-parts form that newer OpenAI clients use. Only text parts carry
// content; non-text parts are skipped.
type openAIContent string

func (content *openAIContent) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*content = openAIContent(text)
		return nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &parts); err != nil {
		return errors.New("message content must be a string or a list of content parts")
	}
	var texts []string
	for _, part := range parts {
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	*content = openAIContent(strings.Join(texts, "\n"))
	return nil
}

// openAIModelList is the GET /v1/models response envelope.
type openAIModelList struct {
	Object string        `json:"object"`
	Data   []openAIModel `json:"data"`
}

// openAIModel describes one model in the OpenAI list format.
type openAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// openAIChatCompletion is the non-streaming chat completion response.
type openAIChatCompletion struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []openAIChoice `json:"choices"`
	Usage   openAIUsage    `json:"usage"`
}

// openAIChoice is one completion choice with a full assistant message.
type openAIChoice struct {
	Index        int           `json:"index"`
	Message      openAIMessage `json:"message"`
	FinishReason string        `json:"finish_reason"`
}

// openAIMessage is a role/content message pair.
type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// openAIUsage reports estimated token counts.
type openAIUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// openAIStreamChunk is one streaming chat.completion.chunk payload.
type openAIStreamChunk struct {
	ID      string               `json:"id"`
	Object  string               `json:"object"`
	Created int64                `json:"created"`
	Model   string               `json:"model"`
	Choices []openAIStreamChoice `json:"choices"`
}

// openAIStreamChoice is one streaming choice; FinishReason is null until the
// terminating chunk.
type openAIStreamChoice struct {
	Index        int              `json:"index"`
	Delta        openAIChunkDelta `json:"delta"`
	FinishReason *string          `json:"finish_reason"`
}

// openAIChunkDelta carries the incremental assistant output.
type openAIChunkDelta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

// openAIErrorEnvelope is the OpenAI-shaped error body.
type openAIErrorEnvelope struct {
	Error openAIErrorBody `json:"error"`
}

// openAIErrorBody describes an OpenAI-compatible error.
type openAIErrorBody struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

// OpenAIModelsHandler serves GET /v1/models in the OpenAI list format so
// OpenAI-compatible clients can discover Duck.ai models.
// @Summary      List models (OpenAI-compatible)
// @Description  Retrieve available models in the OpenAI model list format
// @Tags         OpenAI
// @Produce      json
// @Success      200 {object} openAIModelList "OpenAI model list"
// @Router       /v1/models [get]
func OpenAIModelsHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.RLock()
		defer session.mu.RUnlock()
		definitions := models.Available()
		data := make([]openAIModel, 0, len(definitions))
		for _, definition := range definitions {
			data = append(data, openAIModel{
				ID:      string(definition.ID),
				Object:  "model",
				Created: startTime.Unix(),
				OwnedBy: "duck.ai",
			})
		}
		c.JSON(http.StatusOK, openAIModelList{Object: "list", Data: data})
	}
}

// OpenAIChatCompletionsHandler serves POST /v1/chat/completions for both
// streaming and non-streaming requests.
// @Summary      Create chat completion (OpenAI-compatible)
// @Description  Send an OpenAI-style conversation and receive a Duck.ai response
// @Tags         OpenAI
// @Accept       json
// @Produce      json
// @Param        request body OpenAIChatCompletionRequest true "Chat completion request"
// @Success      200 {object} openAIChatCompletion "Chat completion"
// @Failure      400 {object} openAIErrorEnvelope "Invalid request"
// @Failure      404 {object} openAIErrorEnvelope "Model not found"
// @Router       /v1/chat/completions [post]
func OpenAIChatCompletionsHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.Lock()
		defer session.mu.Unlock()
		chatSession, cfg := session.chat, session.cfg
		// OpenAI clients resend their full conversation, so allow bodies much
		// larger than the native API's 1 MB cap.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<20)
		var req OpenAIChatCompletionRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request_error", ErrorCodeValidation, err.Error())
			return
		}
		input, ok := openAIInputFromMessages(req.Messages)
		if !ok {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request_error", ErrorCodeValidation,
				"At least one message with the 'user' role and non-empty content is required")
			return
		}
		if req.Model != "" {
			newModel, found := models.ResolveModel(req.Model)
			if !found {
				writeOpenAIError(c, http.StatusNotFound, "invalid_request_error", ErrorCodeModelNotFound,
					fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", req.Model))
				return
			}
			if newModel != chatSession.Model {
				chatSession.ChangeModel(newModel)
			}
		}
		if cfg.API.LogRequests {
			ui.APILog("Received OpenAI chat completion request from %s (%d characters)", c.ClientIP(), len(input))
		}

		processor := session.streamProcessor
		if processor == nil {
			processor = chat.ProcessInputContextStream
		}
		completionID := openAICompletionID()
		created := time.Now().Unix()
		modelName := string(chatSession.Model)

		if req.Stream {
			streamOpenAIChatCompletion(c, chatSession, cfg, processor, input, completionID, created, modelName)
			return
		}

		startedAt := time.Now()
		response, err := processor(c.Request.Context(), chatSession, input, cfg, func(string) error { return nil })
		processingTime := time.Since(startedAt)
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(processingTime, err == nil, "")
		}
		if err != nil {
			status, errType, code := openAIChatErrorMapping(err)
			writeOpenAIError(c, status, errType, code, err.Error())
			return
		}
		promptTokens := estimateTokens(input)
		completionTokens := estimateTokens(response)
		if cfg.API.LogRequests {
			ui.APILog("Completed OpenAI chat completion for %s (%d characters)", c.ClientIP(), len(response))
		}
		c.JSON(http.StatusOK, openAIChatCompletion{
			ID:      completionID,
			Object:  "chat.completion",
			Created: created,
			Model:   modelName,
			Choices: []openAIChoice{{
				Index:        0,
				Message:      openAIMessage{Role: "assistant", Content: response},
				FinishReason: "stop",
			}},
			Usage: openAIUsage{
				PromptTokens:     promptTokens,
				CompletionTokens: completionTokens,
				TotalTokens:      promptTokens + completionTokens,
			},
		})
	}
}

// streamOpenAIChatCompletion writes the response as OpenAI SSE chunks:
// one chat.completion.chunk per delta, a terminating finish_reason chunk,
// then the literal "data: [DONE]" sentinel.
func streamOpenAIChatCompletion(c *gin.Context, chatSession *chat.Chat, cfg *config.Config,
	processor streamProcessor, input, completionID string, created int64, modelName string) {
	c.Header("Content-Type", "text/event-stream; charset=utf-8")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	writeChunk := func(delta openAIChunkDelta, finishReason *string) error {
		encoded, err := json.Marshal(openAIStreamChunk{
			ID:      completionID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   modelName,
			Choices: []openAIStreamChoice{{Index: 0, Delta: delta, FinishReason: finishReason}},
		})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", encoded); err != nil {
			return err
		}
		c.Writer.Flush()
		return nil
	}

	writeFailed := false
	onDelta := func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := writeChunk(openAIChunkDelta{Role: "assistant", Content: delta}, nil); err != nil {
			writeFailed = true
			return err
		}
		return nil
	}

	startedAt := time.Now()
	_, err := processor(c.Request.Context(), chatSession, input, cfg, onDelta)
	processingTime := time.Since(startedAt)
	if writeFailed || c.Request.Context().Err() != nil {
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(processingTime, false, "cancelled")
		}
		return
	}
	if err != nil {
		_, errType, code := openAIChatErrorMapping(err)
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(processingTime, false, code)
		}
		// The SSE stream is already open, so report the failure as a data
		// payload. Clients treat the missing [DONE] sentinel as termination.
		encoded, marshalErr := json.Marshal(openAIErrorEnvelope{Error: openAIErrorBody{
			Message: err.Error(),
			Type:    errType,
			Code:    code,
		}})
		if marshalErr == nil {
			_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", encoded)
			c.Writer.Flush()
		}
		return
	}
	if chatSession.Analytics != nil {
		chatSession.Analytics.RecordAPICall(processingTime, true, "")
	}
	stop := "stop"
	_ = writeChunk(openAIChunkDelta{}, &stop)
	_, _ = fmt.Fprint(c.Writer, "data: [DONE]\n\n")
	c.Writer.Flush()
}

// openAIInputFromMessages converts an OpenAI message list into the single
// prompt the Duck.ai backend accepts. The backend session keeps its own
// history, so only the newest non-empty user message is submitted and system
// or developer instructions are prepended to it.
func openAIInputFromMessages(messages []OpenAIChatMessage) (string, bool) {
	var instructions []string
	input := ""
	found := false
	for _, message := range messages {
		switch message.Role {
		case "system", "developer":
			if text := strings.TrimSpace(string(message.Content)); text != "" {
				instructions = append(instructions, text)
			}
		case "user":
			if text := strings.TrimSpace(string(message.Content)); text != "" {
				input = text
				found = true
			}
		}
	}
	if !found {
		return "", false
	}
	if len(instructions) > 0 {
		input = strings.Join(instructions, "\n\n") + "\n\n" + input
	}
	return input, true
}

// openAIChatErrorMapping maps chat pipeline errors onto OpenAI error types.
func openAIChatErrorMapping(err error) (int, string, string) {
	if errors.Is(err, chat.ErrRateLimited) {
		return http.StatusTooManyRequests, "rate_limit_error", ErrorCodeRateLimit
	}
	return http.StatusInternalServerError, "api_error", ErrorCodeChatError
}

func writeOpenAIError(c *gin.Context, status int, errType, code, message string) {
	c.JSON(status, openAIErrorEnvelope{Error: openAIErrorBody{
		Message: message,
		Type:    errType,
		Code:    code,
	}})
}

// openAICompletionID builds an OpenAI-style completion identifier.
func openAICompletionID() string {
	return fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
}
