package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/models"
	"duckduckgo-chat-cli/internal/ui"
	"duckduckgo-chat-cli/internal/version"

	"github.com/gin-gonic/gin"
)

var startTime = time.Now()

// ChatHandler handles chat requests
// @Summary      Send a chat message
// @Description  Send a message to the AI and receive a response
// @Tags         Chat
// @Accept       json
// @Produce      json
// @Param        request body ChatRequest true "Chat message request"
// @Success      200 {object} APIResponse{data=ChatResponse} "Successful chat response"
// @Failure      400 {object} APIResponse{error=APIError} "Invalid request"
// @Failure      500 {object} APIResponse{error=APIError} "Internal server error"
// @Router       /api/v1/chat [post]
func ChatHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.Lock()
		defer session.mu.Unlock()
		chatSession, cfg := session.chat, session.cfg
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
		var req ChatRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			response := NewErrorResponse(ErrorCodeValidation, "Invalid request payload", err.Error())
			c.JSON(http.StatusBadRequest, response)
			return
		}

		if req.Message == "" {
			response := NewErrorResponse(ErrorCodeValidation, "Message cannot be empty", "Field 'message' is required and cannot be empty")
			c.JSON(http.StatusBadRequest, response)
			return
		}
		if len(req.Message) > 10000 {
			c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeValidation, "Message is too long", "Field 'message' must be at most 10000 characters"))
			return
		}

		// Change model if specified
		if req.Model != "" {
			newModel, ok := models.ResolveModel(req.Model)
			if !ok {
				c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeModelNotFound, "Model not found", fmt.Sprintf("Model '%s' is not available", req.Model)))
				return
			}
			if newModel != chatSession.Model {
				chatSession.ChangeModel(newModel)
			}
		}

		// Log the request if enabled
		if cfg.API.LogRequests {
			ui.APILog("Received chat request from %s (%d characters)", c.ClientIP(), len(req.Message))
		}

		// Process the chat message
		startTime := time.Now()
		response, err := chat.ProcessInputContext(c.Request.Context(), chatSession, req.Message, cfg)
		processingTime := time.Since(startTime)

		// Track API call in analytics
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(processingTime, err == nil, "")
		}

		if err != nil {
			errorResponse := NewErrorResponse(ErrorCodeChatError, "Error processing chat message", err.Error())
			c.JSON(http.StatusInternalServerError, errorResponse)
			return
		}

		// Create response with metadata
		chatResponse := ChatResponse{
			Response:  response,
			Model:     string(chatSession.Model),
			MessageID: generateMessageID(len(chatSession.Messages)),
			Metadata: ChatMetadata{
				ProcessingTime:    processingTime.Milliseconds(),
				TokensEstimate:    estimateTokens(response),
				ConversationCount: len(chatSession.Messages),
			},
		}

		// Log the response if enabled
		if cfg.API.LogRequests {
			responseSnippet := response
			if len(responseSnippet) > 100 {
				responseSnippet = responseSnippet[:100] + "..."
			}
			ui.APILog("Sending response snippet to %s: '%s'", c.ClientIP(), responseSnippet)
		}

		successResponse := NewSuccessResponse(chatResponse, "Chat message processed successfully")
		c.JSON(http.StatusOK, successResponse)
	}
}

// StreamingChatHandler sends chat response chunks as server-sent events.
// @Summary      Stream a chat response
// @Description  Send a chat message and receive start, delta, and terminal SSE events
// @Tags         Chat
// @Accept       json
// @Produce      text/event-stream
// @Param        request body ChatRequest true "Chat message request"
// @Success      200 {string} string "Server-sent events: start, delta, done, or error"
// @Failure      400 {object} APIResponse{error=APIError} "Invalid request"
// @Failure      401 {object} APIResponse{error=APIError} "Unauthorized"
// @Router       /api/v1/chat/stream [post]
func StreamingChatHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.Lock()
		defer session.mu.Unlock()
		chatSession, cfg := session.chat, session.cfg
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
		var req ChatRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeValidation, "Invalid request payload", err.Error()))
			return
		}
		if req.Message == "" {
			c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeValidation, "Message cannot be empty", "Field 'message' is required and cannot be empty"))
			return
		}
		if len(req.Message) > 10000 {
			c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeValidation, "Message is too long", "Field 'message' must be at most 10000 characters"))
			return
		}
		if req.Model != "" {
			newModel, ok := models.ResolveModel(req.Model)
			if !ok {
				c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeModelNotFound, "Model not found", fmt.Sprintf("Model '%s' is not available", req.Model)))
				return
			}
			if newModel != chatSession.Model {
				chatSession.ChangeModel(newModel)
			}
		}
		if cfg.API.LogRequests {
			ui.APILog("Received streaming chat request from %s (%d characters)", c.ClientIP(), len(req.Message))
		}

		c.Header("Content-Type", "text/event-stream; charset=utf-8")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
		c.Status(http.StatusOK)
		if err := writeSSEEvent(c, "start", gin.H{"model": string(chatSession.Model)}); err != nil {
			return
		}

		processor := session.streamProcessor
		if processor == nil {
			processor = chat.ProcessInputContextStream
		}
		writeFailed := false
		onDelta := func(delta string) error {
			if delta == "" {
				return nil
			}
			if err := writeSSEEvent(c, "delta", gin.H{"delta": delta}); err != nil {
				writeFailed = true
				return err
			}
			return nil
		}
		startedAt := time.Now()
		response, err := processor(c.Request.Context(), chatSession, req.Message, cfg, onDelta)
		processingTime := time.Since(startedAt)
		if writeFailed || c.Request.Context().Err() != nil {
			if chatSession.Analytics != nil {
				chatSession.Analytics.RecordAPICall(processingTime, false, "cancelled")
			}
			return
		}
		if err != nil {
			apiError := streamAPIError(err)
			if chatSession.Analytics != nil {
				chatSession.Analytics.RecordAPICall(processingTime, false, apiError.Code)
			}
			_ = writeSSEEvent(c, "error", apiError)
			return
		}
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(processingTime, true, "")
		}
		payload := struct {
			Model     string       `json:"model"`
			MessageID string       `json:"message_id"`
			Metadata  ChatMetadata `json:"metadata"`
		}{
			Model:     string(chatSession.Model),
			MessageID: generateMessageID(len(chatSession.Messages)),
			Metadata: ChatMetadata{
				ProcessingTime:    processingTime.Milliseconds(),
				TokensEstimate:    estimateTokens(response),
				ConversationCount: len(chatSession.Messages),
			},
		}
		if cfg.API.LogRequests {
			responseSnippet := response
			if len(responseSnippet) > 100 {
				responseSnippet = responseSnippet[:100] + "..."
			}
			ui.APILog("Completed streaming chat request for %s (%d characters)", c.ClientIP(), len(responseSnippet))
		}
		_ = writeSSEEvent(c, "done", payload)
	}
}

func writeSSEEvent(c *gin.Context, event string, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event, encoded); err != nil {
		return err
	}
	c.Writer.Flush()
	return nil
}

func streamAPIError(err error) *APIError {
	if errors.Is(err, chat.ErrRateLimited) {
		return &APIError{Code: ErrorCodeRateLimit, Message: "Request was rate limited", Details: err.Error()}
	}
	return &APIError{Code: ErrorCodeChatError, Message: "Error processing chat message", Details: err.Error()}
}

// HistoryHandler handles chat history requests
// @Summary      Get chat history
// @Description  Retrieve the complete chat session history
// @Tags         Chat
// @Produce      json
// @Param        limit query int false "Maximum number of messages to return" default(50)
// @Param        offset query int false "Number of messages to skip" default(0)
// @Success      200 {object} APIResponse{data=HistoryResponse} "Chat history retrieved successfully"
// @Failure      400 {object} APIResponse{error=APIError} "Invalid query parameters"
// @Router       /api/v1/history [get]
func HistoryHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.RLock()
		defer session.mu.RUnlock()
		chatSession := session.chat
		startTime := time.Now()

		// Parse query parameters
		limit := 50 // default
		offset := 0 // default

		if limitParam := c.Query("limit"); limitParam != "" {
			parsedLimit, err := strconv.Atoi(limitParam)
			if err != nil || parsedLimit < 0 {
				c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeValidation, "Invalid limit parameter", "Query parameter 'limit' must be a non-negative integer"))
				return
			}
			// Zero keeps the historical meaning of "no explicit limit" so
			// existing clients that send limit=0 do not start receiving 400.
			if parsedLimit > 0 {
				if parsedLimit > 1000 {
					limit = 1000
				} else {
					limit = parsedLimit
				}
			}
		}

		if offsetParam := c.Query("offset"); offsetParam != "" {
			parsedOffset, err := strconv.Atoi(offsetParam)
			if err != nil || parsedOffset < 0 {
				c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeValidation, "Invalid offset parameter", "Query parameter 'offset' must be a non-negative integer"))
				return
			}
			offset = parsedOffset
		}

		// Apply pagination
		messages := chatSession.Messages
		totalMessages := len(messages)

		if offset >= totalMessages {
			messages = []chat.Message{}
		} else {
			remaining := totalMessages - offset
			if limit >= remaining {
				messages = messages[offset:]
			} else {
				messages = messages[offset : offset+limit]
			}
		}

		// Convert to response format
		historyResponse := ConvertChatMessagesToResponse(messages, chatSession.SessionID, chatSession.Model)
		historyResponse.TotalMessages = totalMessages // Set the actual total

		// Track API call in analytics
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(time.Since(startTime), true, "")
		}

		successResponse := NewSuccessResponse(historyResponse, "Chat history retrieved successfully")
		c.JSON(http.StatusOK, successResponse)
	}
}

// ModelsHandler handles available models requests
// @Summary      Get available models
// @Description  Retrieve list of all available AI models
// @Tags         Models
// @Produce      json
// @Success      200 {object} APIResponse{data=ModelsResponse} "Available models retrieved successfully"
// @Router       /api/v1/models [get]
func ModelsHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.RLock()
		defer session.mu.RUnlock()
		chatSession := session.chat
		startTime := time.Now()

		availableModels := GetAvailableModels()

		modelsResponse := ModelsResponse{
			Models:       availableModels,
			CurrentModel: string(chatSession.Model),
			TotalModels:  len(availableModels),
		}

		// Track API call in analytics
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(time.Since(startTime), true, "")
		}

		successResponse := NewSuccessResponse(modelsResponse, "Available models retrieved successfully")
		c.JSON(http.StatusOK, successResponse)
	}
}

// ModelChangeHandler handles model change requests
// @Summary      Change AI model
// @Description  Change the current AI model for the chat session
// @Tags         Models
// @Accept       json
// @Produce      json
// @Param        request body ModelChangeRequest true "Model change request"
// @Success      200 {object} APIResponse{data=ModelInfo} "Model changed successfully"
// @Failure      400 {object} APIResponse{error=APIError} "Invalid request or model not found"
// @Router       /api/v1/models [post]
func ModelChangeHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.Lock()
		defer session.mu.Unlock()
		chatSession := session.chat
		startTime := time.Now()

		var req ModelChangeRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			// Track failed API call
			if chatSession.Analytics != nil {
				chatSession.Analytics.RecordAPICall(time.Since(startTime), false, "validation")
			}
			response := NewErrorResponse(ErrorCodeValidation, "Invalid request payload", err.Error())
			c.JSON(http.StatusBadRequest, response)
			return
		}

		// Validate model exists
		newModel, ok := models.ResolveModel(req.Model)
		if !ok {
			if chatSession.Analytics != nil {
				chatSession.Analytics.RecordAPICall(time.Since(startTime), false, "model_not_found")
			}
			c.JSON(http.StatusBadRequest, NewErrorResponse(ErrorCodeModelNotFound, "Model not found", fmt.Sprintf("Model '%s' is not available", req.Model)))
			return
		}
		availableModels := GetAvailableModels()

		var modelInfo *ModelInfo
		for _, model := range availableModels {
			if model.ID == string(newModel) {
				modelInfo = &model
				break
			}
		}

		if modelInfo == nil {
			// Track failed API call
			if chatSession.Analytics != nil {
				chatSession.Analytics.RecordAPICall(time.Since(startTime), false, "model_not_found")
			}
			response := NewErrorResponse(ErrorCodeModelNotFound, "Model not found", fmt.Sprintf("Model '%s' is not available", req.Model))
			c.JSON(http.StatusBadRequest, response)
			return
		}

		// Change the model
		chatSession.ChangeModel(newModel)

		// Track successful API call
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(time.Since(startTime), true, "")
		}

		successResponse := NewSuccessResponse(*modelInfo, fmt.Sprintf("Model changed to %s successfully", modelInfo.Name))
		c.JSON(http.StatusOK, successResponse)
	}
}

// HealthHandler handles health check requests
// @Summary      Health check
// @Description  Check the health status of the API server
// @Tags         Health
// @Produce      json
// @Success      200 {object} APIResponse{data=HealthResponse} "Service is healthy"
// @Router       /api/v1/health [get]
func HealthHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		uptime := time.Since(startTime)
		status := "healthy"
		chatStatus := "ready"
		if !chat.BrowserAvailable() {
			status = "degraded"
			chatStatus = "browser_unavailable"
		}

		services := map[string]string{
			"api":    "healthy",
			"chat":   chatStatus,
			"models": "configured",
		}

		healthResponse := HealthResponse{
			Status:    status,
			Version:   version.Current,
			Uptime:    int64(uptime.Seconds()),
			Services:  services,
			Timestamp: time.Now(),
		}

		message := "Service is healthy"
		if status != "healthy" {
			message = "Service is degraded"
		}
		successResponse := NewSuccessResponse(healthResponse, message)
		c.JSON(http.StatusOK, successResponse)
	}
}

// ClearHistoryHandler handles clearing chat history
// @Summary      Clear chat history
// @Description  Clear the current chat session history
// @Tags         Chat
// @Produce      json
// @Success      200 {object} APIResponse "Chat history cleared successfully"
// @Failure      500 {object} APIResponse{error=APIError} "Unable to archive the current conversation"
// @Router       /api/v1/history [delete]
func ClearHistoryHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.Lock()
		defer session.mu.Unlock()
		chatSession, cfg := session.chat, session.cfg
		requestStartTime := time.Now()
		if err := chatSession.Clear(cfg); err != nil {
			if chatSession.Analytics != nil {
				chatSession.Analytics.RecordAPICall(time.Since(requestStartTime), false, "history_save")
			}
			c.JSON(http.StatusInternalServerError, NewErrorResponse(ErrorCodeInternal, "Failed to clear chat history", err.Error()))
			return
		}

		// Track API call in analytics
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(time.Since(requestStartTime), true, "")
		}

		successResponse := NewSuccessResponse(nil, "Chat history cleared successfully")
		c.JSON(http.StatusOK, successResponse)
	}
}

// SessionInfoHandler handles session information requests
// @Summary      Get session information
// @Description  Get information about the current chat session
// @Tags         Session
// @Produce      json
// @Success      200 {object} APIResponse "Session information retrieved successfully"
// @Router       /api/v1/session [get]
func SessionInfoHandler(session *Session) gin.HandlerFunc {
	return func(c *gin.Context) {
		session.mu.RLock()
		defer session.mu.RUnlock()
		chatSession := session.chat
		requestStartTime := time.Now()
		sessionInfo := map[string]interface{}{
			"session_id":    chatSession.SessionID,
			"current_model": string(chatSession.Model),
			"message_count": len(chatSession.Messages),
			"last_vqd":      chatSession.NewVqd,
			"retry_count":   chatSession.RetryCount,
		}

		// Track API call in analytics
		if chatSession.Analytics != nil {
			chatSession.Analytics.RecordAPICall(time.Since(requestStartTime), true, "")
		}

		successResponse := NewSuccessResponse(sessionInfo, "Session information retrieved successfully")
		c.JSON(http.StatusOK, successResponse)
	}
}

// Helper functions

// estimateTokens provides a rough token count estimate
func estimateTokens(text string) int {
	// Rough estimation: ~4 characters per token
	return len(text) / 4
}
