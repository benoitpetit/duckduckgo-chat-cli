package chat

import (
	"testing"

	"duckduckgo-chat-cli/internal/models"
)

func TestStripProviderCitationTokens(t *testing.T) {
	in := "Istanbul is 11°C.\uE200cite\uE202turn0search2\uE202turn0search3\uE201 Cloudy."
	want := "Istanbul is 11°C. Cloudy."
	if got := StripProviderCitationTokens(in); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestProviderCitationTokenFilterHandlesSplitTokens(t *testing.T) {
	filter := providerCitationTokenFilter{}
	parts := []string{
		filter.strip("Answer before \uE200cite\uE202turn0search"),
		filter.strip("2\uE201 and after."),
	}
	if got, want := parts[0]+parts[1], "Answer before  and after."; got != want {
		t.Fatalf("filtered chunks = %q, want %q", got, want)
	}
}

func TestReasoningEffortParity(t *testing.T) {
	c := &Chat{Model: "gpt-6-luna"}
	if got := c.effectiveReasoningEffort(); got != "none" {
		t.Fatalf("default gpt-6-luna = %q, want none", got)
	}
	c.SetReasoningEffort("reasoning")
	if got := c.effectiveReasoningEffort(); got != "low" {
		t.Fatalf("reasoning gpt-6-luna = %q, want low", got)
	}
	c.SetReasoningEffort("fast")
	if got := c.effectiveReasoningEffort(); got != "none" {
		t.Fatalf("fast gpt-6-luna = %q, want none", got)
	}
	m := &Chat{Model: "mistral-small-2603"}
	m.SetReasoningEffort("reasoning")
	if got := m.effectiveReasoningEffort(); got != "none" {
		t.Fatalf("mistral-small-2603 with reasoning = %q, want none", got)
	}
	g := &Chat{Model: "tinfoil/gpt-oss-120b"}
	if got := g.effectiveReasoningEffort(); got != "low" {
		t.Fatalf("gpt-oss-120b default = %q, want low", got)
	}
	gemma := &Chat{Model: models.Gemma431B}
	if got := gemma.effectiveReasoningEffort(); got != "low" {
		t.Fatalf("gemma default = %q, want low", got)
	}
	gemma.SetReasoningEffort("fast")
	if got := gemma.effectiveReasoningEffort(); got != "none" {
		t.Fatalf("gemma fast = %q, want none", got)
	}
}

func TestSearchQueryAndReasoningEventParsing(t *testing.T) {
	if got := ExtractSearchQuery(`"{\"query\":\"Tokyo weather today\",\"allowedDomains\":[\"open-web\"]}"`); got != "Tokyo weather today" {
		t.Fatalf("double-encoded query = %q", got)
	}
	if got := ExtractSearchQuery(`{"query":"latest python"}`); got != "latest python" {
		t.Fatalf("plain query = %q", got)
	}
	ev, ok := parseSSEEventLine(`data: {"role":"reasoning","state":"text-delta","partIndex":0,"text":"Counting r letters"}`)
	if !ok || ev.Type != "reasoning" || ev.State != "text-delta" || ev.Message != "Counting r letters" {
		t.Fatalf("unexpected reasoning event: ok=%v ev=%+v", ok, ev)
	}
	update, ok := progressUpdateForEvent(StreamEvent{
		Type:     "tool",
		ToolName: "WebSearch",
		State:    "call",
		ToolArgs: `{"query":"Tokyo weather today"}`,
	})
	if !ok || update.Label != "Searching the web: Tokyo weather today" {
		t.Fatalf("unexpected search progress update: ok=%v update=%+v", ok, update)
	}
	rUpdate, ok := progressUpdateForEvent(ev)
	if !ok || rUpdate.Label != "Thinking" {
		t.Fatalf("unexpected reasoning progress update: ok=%v update=%+v", ok, rUpdate)
	}
}

func TestConversationViewRecordMuted(t *testing.T) {
	v := NewConversationView("header", "help", false)
	v.RecordMuted("")
	v.RecordMuted("[Searching the web] test query")
	v.RecordMuted("[Thinking]\nstep one")
	if len(v.entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(v.entries))
	}
	if !v.entries[0].muted || v.entries[0].markdown != "[Searching the web] test query" {
		t.Fatalf("unexpected first muted entry: %+v", v.entries[0])
	}
	if !v.entries[1].muted || v.entries[1].markdown != "[Thinking]\nstep one" {
		t.Fatalf("unexpected second muted entry: %+v", v.entries[1])
	}
}
