package chat

import "testing"

func TestStripProviderCitationTokens(t *testing.T) {
	in := "Istanbul is 11°C.\uE200cite\uE202turn0search2\uE202turn0search3\uE201 Cloudy."
	want := "Istanbul is 11°C. Cloudy."
	if got := StripProviderCitationTokens(in); got != want {
		t.Fatalf("got %q, want %q", got, want)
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
}
