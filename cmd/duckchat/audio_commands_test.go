package main

import (
	"context"
	"testing"
)

func TestRunVoiceFileCommandBoundsPreparationButNotVoiceSession(t *testing.T) {
	prepared, ran, cleaned := false, false, false
	err := runVoiceFileCommand("input.wav",
		func(ctx context.Context, path string) (string, func(), error) {
			if path != "input.wav" {
				t.Fatalf("prepare path = %q, want input.wav", path)
			}
			_, hasDeadline := ctx.Deadline()
			if !hasDeadline {
				t.Fatal("audio preparation has no timeout")
			}
			prepared = true
			return "prepared.wav", func() { cleaned = true }, nil
		},
		func(ctx context.Context, path string) {
			if path != "prepared.wav" {
				t.Fatalf("voice path = %q, want prepared.wav", path)
			}
			if _, hasDeadline := ctx.Deadline(); hasDeadline || ctx.Done() != nil {
				t.Fatal("voice session context is unexpectedly time-limited")
			}
			ran = true
		},
	)
	if err != nil {
		t.Fatalf("runVoiceFileCommand() error = %v", err)
	}
	if !prepared || !ran || !cleaned {
		t.Fatalf("prepared=%t ran=%t cleaned=%t, want all true", prepared, ran, cleaned)
	}
}
