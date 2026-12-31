package voice

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"duckduckgo-chat-cli/internal/chat"

	"github.com/chromedp/chromedp"
)

func TestTerminalDraftSanitizesControlCharacters(t *testing.T) {
	if got := terminalDraft(" a\nword\t here\x00 "); got != "a word here" {
		t.Fatalf("draft = %q", got)
	}
}

// Exercise the browser-to-Go handoff with a local page that follows the
// recording, transcribing and editable-draft states of the live composer.
func TestDictationDraftHandoff(t *testing.T) {
	if os.Getenv("DUCKAI_VOICE_BROWSER_SMOKE") != "1" {
		t.Skip("set DUCKAI_VOICE_BROWSER_SMOKE=1 to test Chromium handoff")
	}
	browser, err := chat.BrowserExecutable()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<main><textarea>old draft</textarea></main><script>
			const main = document.querySelector('main');
			setTimeout(() => { main.innerHTML = '<button aria-label="Cancel dictation">Cancel</button>'; }, 500);
			setTimeout(() => { main.innerHTML = '<p>Transcribing</p>'; }, 900);
			setTimeout(() => { main.innerHTML = '<textarea>the new transcript</textarea>'; }, 1200);
		</script>`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	options := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	options = append(options, chromedp.ExecPath(browser))
	allocator, closeAllocator := chromedp.NewExecAllocator(ctx, options...)
	defer closeAllocator()
	window, closeWindow := chromedp.NewContext(allocator)
	defer closeWindow()
	if err := chromedp.Do(window, chromedp.Navigate(server.URL)); err != nil {
		t.Fatal(err)
	}
	text, err := waitForDictationDraft(window, server.URL, false, "old draft")
	if err != nil || text != "the new transcript" {
		t.Fatalf("draft = %q, error = %v", text, err)
	}
}
