package main

import (
	"testing"

	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/models"
)

func TestParseCLIOptionsNoWarm(t *testing.T) {
	opts, err := parseCLIOptions([]string{"--prompt", "hello", "--no-warm"})
	if err != nil {
		t.Fatalf("parseCLIOptions failed: %v", err)
	}
	if !opts.noWarm {
		t.Fatalf("expected noWarm=true")
	}
}

func TestStdioSessionRunnerResetAndPing(t *testing.T) {
	session := &chat.Chat{
		Model:    models.GPT6Luna,
		Messages: []chat.Message{{Role: "user", Content: "hi"}},
		Notes:    []string{"note"},
	}
	session.SetReasoningEffort("reasoning")
	runner := newStdioSessionRunner(session)

	var events []stdioEvent
	emit := func(ev stdioEvent) { events = append(events, ev) }

	runner.handleRequest(stdioRequest{ID: "p1", Type: "ping"}, emit)
	runner.handleRequest(stdioRequest{ID: "r1", Type: "reset"}, emit)

	if len(events) != 2 || events[0].Type != "pong" || events[1].Type != "reset" {
		t.Fatalf("unexpected events: %+v", events)
	}
	if len(session.Messages) != 0 || session.Notes != nil {
		t.Fatalf("expected messages and notes cleared, got %d / %v", len(session.Messages), session.Notes)
	}
	if session.Model != models.GPT6Luna || session.ReasoningEffort != "low" {
		t.Fatalf("expected model and reasoning preserved, got %q / %q", session.Model, session.ReasoningEffort)
	}
}
