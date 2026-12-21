package voice

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"duckduckgo-chat-cli/internal/config"

	"github.com/chromedp/chromedp"
)

type uploadAudioOpener struct {
	ChromiumOpener
	file string
}

func (opener uploadAudioOpener) Open(ctx context.Context, address string) (BrowserSession, error) {
	session, err := opener.ChromiumOpener.Open(ctx, address)
	if err != nil {
		return nil, err
	}
	browser := session.(*chromiumSession)
	err = chromedp.Do(browser.ctx,
		chromedp.WaitEnabled("#upload-audio-button"),
		chromedp.SetUploadFiles("#audio-file-input", []string{opener.file}),
	)
	if err != nil {
		session.Close()
		return nil, err
	}
	return session, nil
}

func TestSavedVoiceAudioLive(t *testing.T) {
	file := os.Getenv("DUCKAI_VOICE_AUDIO_TEST_FILE")
	if file == "" {
		t.Skip("set DUCKAI_VOICE_AUDIO_TEST_FILE for a live saved-audio voice check")
	}
	expected := os.Getenv("DUCKAI_VOICE_AUDIO_EXPECTED")
	if expected == "" {
		expected = "blue lantern"
	}
	for _, upload := range []bool{false, true} {
		name := "command"
		if upload {
			name = "window-upload"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			audio, cleanup, err := PrepareWAV(ctx, file)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			settings := config.DefaultSpeakConfig()
			settings.Volume = 0
			settings.ReadinessSound = false
			settings.AutoStart = !upload
			var opener BrowserOpener = ChromiumOpener{Settings: settings, AudioFile: audio}
			if upload {
				opener = uploadAudioOpener{ChromiumOpener: ChromiumOpener{Settings: settings}, file: audio}
			}
			transcripts := make(chan ConversationMessage, 16)
			done := make(chan error, 1)
			go func() {
				done <- Run(ctx, Dependencies{Proof: CurrentProofProvider{}, Signaling: &DuckAIClient{HTTPClient: http.DefaultClient, BaseURL: defaultDuckAIBaseURL}, Speak: settings, OnTranscript: func(m ConversationMessage) {
					select {
					case transcripts <- m:
					default:
					}
				}}, opener)
			}()
			defer func() {
				cancel()
				StopActive()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
			}()
			matched := false
			for {
				select {
				case m := <-transcripts:
					t.Log(m.Role, m.Content)
					if m.Role == "user" && strings.Contains(strings.ToLower(m.Content), strings.ToLower(expected)) {
						matched = true
					}
					if matched && m.Role == "assistant" && strings.TrimSpace(m.Content) != "" {
						return
					}
				case err := <-done:
					t.Fatalf("voice ended before transcript and reply: %v", err)
				case <-ctx.Done():
					t.Fatal("no matching live voice transcript and reply")
				}
			}
		})
	}
}
