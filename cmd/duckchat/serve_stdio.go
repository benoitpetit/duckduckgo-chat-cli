package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/config"
	"duckduckgo-chat-cli/internal/models"
	"duckduckgo-chat-cli/internal/ui"

	"github.com/fatih/color"
)

type stdioRequest struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Prompt    string `json:"prompt"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning"`
	Reset     bool   `json:"reset"`
	WebSearch *bool  `json:"web_search,omitempty"`
}

type stdioEvent struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type"`
	Version  string `json:"version,omitempty"`
	Model    string `json:"model,omitempty"`
	Text     string `json:"text,omitempty"`
	Response string `json:"response,omitempty"`
	Error    string `json:"error,omitempty"`
	Ms       int64  `json:"ms,omitempty"`
}

type stdioSessionRunner struct {
	session      *chat.Chat
	activeMu     sync.Mutex
	activeID     string
	activeCancel context.CancelFunc
	runMu        sync.Mutex
	busy         int
	busyMu       sync.Mutex
}

func newStdioSessionRunner(session *chat.Chat) *stdioSessionRunner {
	return &stdioSessionRunner{session: session}
}

func (r *stdioSessionRunner) cancelActive() {
	r.activeMu.Lock()
	cancel := r.activeCancel
	r.activeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *stdioSessionRunner) isBusy() bool {
	r.busyMu.Lock()
	defer r.busyMu.Unlock()
	return r.busy > 0
}

func (r *stdioSessionRunner) handleRequest(req stdioRequest, emit func(stdioEvent)) {
	switch strings.ToLower(strings.TrimSpace(req.Type)) {
	case "ping":
		emit(stdioEvent{ID: req.ID, Type: "pong", Model: string(r.session.Model)})
	case "cancel":
		r.activeMu.Lock()
		if r.activeCancel != nil && (req.ID == "" || req.ID == r.activeID) {
			r.activeCancel()
		}
		r.activeMu.Unlock()
	case "reset":
		r.runMu.Lock()
		r.session.ResetConversation()
		r.runMu.Unlock()
		emit(stdioEvent{ID: req.ID, Type: "reset"})
	default:
		prompt := strings.TrimSpace(req.Prompt)
		if prompt == "" {
			emit(stdioEvent{ID: req.ID, Type: "error", Error: "prompt is empty"})
			return
		}
		r.busyMu.Lock()
		r.busy++
		r.busyMu.Unlock()
		defer func() {
			r.busyMu.Lock()
			r.busy--
			r.busyMu.Unlock()
		}()

		r.runMu.Lock()
		defer r.runMu.Unlock()

		if req.Reset {
			r.session.ResetConversation()
		}
		if req.Model != "" {
			resolved, ok := models.ResolveModel(req.Model)
			if !ok {
				emit(stdioEvent{ID: req.ID, Type: "error", Error: fmt.Sprintf("unknown model %q", req.Model)})
				return
			}
			r.session.Model = resolved
		}
		r.session.SetReasoningEffort(req.Reasoning)
		if req.WebSearch != nil {
			r.session.SetNativeTools(*req.WebSearch, *req.WebSearch, false)
		} else {
			r.session.SetNativeTools(cfg.Tools.Enabled, cfg.Tools.WebSearch, cfg.Tools.ImageGeneration)
		}

		reqCtx, cancel := context.WithCancel(context.Background())
		r.activeMu.Lock()
		r.activeID = req.ID
		r.activeCancel = cancel
		r.activeMu.Unlock()
		defer func() {
			r.activeMu.Lock()
			if r.activeID == req.ID {
				r.activeID = ""
				r.activeCancel = nil
			}
			r.activeMu.Unlock()
			cancel()
		}()

		started := time.Now()
		var streamBuf strings.Builder
		response, err := chat.ProcessInputContextStream(reqCtx, r.session, prompt, cfg, func(delta string) error {
			if reqCtx.Err() != nil {
				return reqCtx.Err()
			}
			clean := chat.StripProviderCitationTokens(delta)
			if clean != "" {
				if streamBuf.Len() > 0 || strings.ContainsRune(clean, '\uE200') {
					streamBuf.WriteString(clean)
					s := chat.StripProviderCitationTokens(streamBuf.String())
					if idx := strings.IndexRune(s, '\uE200'); idx >= 0 {
						if idx > 0 {
							emit(stdioEvent{ID: req.ID, Type: "delta", Text: s[:idx]})
						}
						streamBuf.Reset()
						streamBuf.WriteString(s[idx:])
					} else {
						streamBuf.Reset()
						if s != "" {
							emit(stdioEvent{ID: req.ID, Type: "delta", Text: s})
						}
					}
					return nil
				}
				emit(stdioEvent{ID: req.ID, Type: "delta", Text: clean})
			}
			return nil
		})
		if streamBuf.Len() > 0 && err == nil {
			if rem := chat.StripProviderCitationTokens(streamBuf.String()); rem != "" {
				emit(stdioEvent{ID: req.ID, Type: "delta", Text: rem})
			}
		}
		if err != nil {
			emit(stdioEvent{ID: req.ID, Type: "error", Error: err.Error(), Ms: time.Since(started).Milliseconds()})
			return
		}
		cleanFinal := chat.StripProviderCitationTokens(response)
		emit(stdioEvent{
			ID:       req.ID,
			Type:     "done",
			Model:    string(r.session.Model),
			Response: cleanFinal,
			Ms:       time.Since(started).Milliseconds(),
		})
	}
}

func runServeStdio() int {
	color.Output = io.Discard
	color.NoColor = true
	ui.SetSpinnerDisabled(true)

	cfg = config.Initialize()
	if !cfg.TOSAccepted {
		_ = json.NewEncoder(os.Stdout).Encode(stdioEvent{
			Type:  "error",
			Error: "terms of service must be accepted before using --serve-stdio",
		})
		return 1
	}

	defaultModel := models.GetModel(cfg.DefaultModel)
	if defaultModel == "" {
		defaultModel = models.Default()
	}
	session := chat.NewChat("", "", "", "", defaultModel, cfg)
	runner := newStdioSessionRunner(session)

	var outMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	emit := func(ev stdioEvent) {
		outMu.Lock()
		_ = enc.Encode(ev)
		outMu.Unlock()
	}

	defer func() {
		runner.cancelActive()
		_ = chat.ShutdownBrowser()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		runner.cancelActive()
		_ = chat.ShutdownBrowser()
		os.Exit(0)
	}()

	emit(stdioEvent{Type: "ready", Version: Version, Model: string(defaultModel)})
	chat.PrewarmBrowserAsync()

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req stdioRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			emit(stdioEvent{Type: "error", Error: "invalid json request"})
			continue
		}
		action := strings.ToLower(strings.TrimSpace(req.Type))
		if action == "exit" || action == "quit" {
			return 0
		}
		switch action {
		case "ping", "cancel", "reset":
			runner.handleRequest(req, emit)
		default:
			go runner.handleRequest(req, emit)
		}
	}
	return 0
}
