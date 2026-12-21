package voice

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"duckduckgo-chat-cli/internal/chat"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"github.com/chromedp/chromedp/remote"
)

const dictationURL = "https://duck.ai/"
const dictationComposer = `main textarea, main [role="textbox"], main [contenteditable="true"]`

// Dictate records an utterance in the terminal or takes a saved audio file, then
// uses the Duck.ai composer to transcribe it without sending a chat message.
func Dictate(ctx context.Context, wav string, autoConsent bool) (string, error) {
	if wav == "" {
		recording, cleanup, err := recordDictation(ctx)
		if err != nil {
			return "", err
		}
		defer cleanup()
		wav = recording
	}
	wav, cleanup, err := prepareDictationWAV(ctx, wav)
	if err != nil {
		return "", err
	}
	defer cleanup()
	info, err := os.Stat(wav)
	if err != nil {
		return "", err
	}
	// Both inputs are 48 kHz mono PCM16 WAV. Allow a short tail so the
	// last samples reach the recorder before we click Transcribe.
	playback := time.Duration(info.Size()) * time.Second / 96000

	browser, err := chat.BrowserExecutable()
	if err != nil {
		return "", err
	}
	profile, err := dictationProfile()
	if err != nil {
		return "", err
	}
	// Use regular Chrome with a loopback DevTools connection. On Linux, render
	// offscreen so dictation does not create a window on the user's desktop.
	port, err := dictationDebugPort()
	if err != nil {
		return "", fmt.Errorf("allocate a local Chrome connection: %w", err)
	}
	options := []chromedp.ExecAllocatorOption{
		chromedp.UserDataDir(profile),
		chromedp.ExecPath(browser),
		chromedp.Flag("profile-directory", "Default"),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.Flag("remote-debugging-address", "127.0.0.1"),
		chromedp.Flag("remote-debugging-port", strconv.Itoa(port)),
		remote.WebSocket,
		chromedp.Flag("use-fake-device-for-media-stream", true),
		chromedp.Flag("use-file-for-fake-audio-capture", wav+"%noloop"),
		chromedp.Flag("use-fake-ui-for-media-stream", true),
		chromedp.ModifyCmdFunc(prepareChromiumCmd),
	}
	if runtime.GOOS == "linux" {
		options = append(options, chromedp.Flag("ozone-platform", "headless"))
	}
	allocator, closeAllocator := chromedp.NewExecAllocator(ctx, options...)
	defer closeAllocator()
	window, closeWindow := chromedp.NewContext(allocator)
	defer closeWindow()
	// Close Chromium normally so its dedicated profile can flush Duck.ai's
	// consent and site settings before the allocator terminates the process.
	defer func() {
		closeCtx, cancel := context.WithTimeout(window, 3*time.Second)
		defer cancel()
		_ = chromedp.Cancel(closeCtx)
	}()
	if err := chromedp.Do(window, chromedp.Navigate(dictationURL)); err != nil {
		return "", err
	}
	start, cancelStart := context.WithTimeout(window, 20*time.Second)
	defer cancelStart()
	previousDraft, err := chromedp.Run(start, chromedp.Evaluate[string](`(() => {
		const composer = [...document.querySelectorAll(`+strconv.Quote(dictationComposer)+`)]
			.find(el => el.getClientRects().length > 0);
		return composer?.value ?? composer?.innerText ?? '';
	})()`))
	if err != nil {
		return "", fmt.Errorf("read Duck.ai's current draft: %w", err)
	}
	if err := startDuckAIDictation(start, autoConsent); err != nil {
		return "", err
	}

	fmt.Fprintln(os.Stderr, "Transcribing with Duck.ai…")
	timer := time.NewTimer(playback + time.Second)
	defer timer.Stop()
	select {
	case <-window.Done():
		return "", window.Err()
	case <-timer.C:
	}
	finish, cancelFinish := context.WithTimeout(window, 45*time.Second)
	defer cancelFinish()
	if err := activateDictationButton(finish, `button[aria-label="Transcribe"]`); err != nil {
		return "", fmt.Errorf("stop Duck.ai recording: %w", err)
	}
	return waitForDictationDraft(finish, "https://duck.ai", true, previousDraft)
}

const dictationControlState = `(() => {
	if (location.origin !== "https://duck.ai") return false;
	const visible = el => el.getClientRects().length > 0;
	const buttons = [...document.querySelectorAll('button')].filter(b => visible(b) && !b.disabled);
	const dialogs = [...document.querySelectorAll('[role="dialog"], dialog')].filter(visible);
	for (const dialog of dialogs) {
		const text = dialog.innerText;
		const action = text.includes("Say hello to Duck.ai") && text.includes("Terms of Service")
			? "Agree and Continue"
			: text.includes("Dictation in Duck.ai") ? "Enable Dictation" : "";
		const button = buttons.find(b => dialog.contains(b) && b.innerText.trim() === action);
		if (action && button) {
			if (autoConsent && !accepted.has(action)) {
				button.click();
				return "accepted:" + action;
			}
			return autoConsent ? false : "consent";
		}
	}
	if (dialogs.length) return false;
	if (buttons.some(b => b.getAttribute('aria-label') === 'Transcribe')) return "recording";
	const alert = [...document.querySelectorAll('[role="alert"]')].find(el => visible(el) && el.innerText.trim());
	if (alert) return "error:" + alert.innerText;
	if (canStart && buttons.some(b => b.getAttribute('aria-label') === 'Dictate')) return "ready";
	return false;
})()`

func startDuckAIDictation(ctx context.Context, autoConsent bool) error {
	acceptedTerms, acceptedDictation, canStart := false, false, true
	for {
		expression := fmt.Sprintf(`(() => {
			const autoConsent = %t, canStart = %t;
			const accepted = new Set(%t ? ["Agree and Continue"] : []);
			if (%t) accepted.add("Enable Dictation");
			return %s;
		})()`, autoConsent, canStart, acceptedTerms, acceptedDictation, dictationControlState)
		state, err := chromedp.Run(ctx, chromedp.Poll[string](expression))
		if err != nil {
			return fmt.Errorf("wait for Duck.ai dictation: %w", err)
		}
		switch state {
		case "recording":
			return nil
		case "consent":
			return errors.New("Duck.ai requires first-use consent. Run /dictate setup, then retry")
		case "accepted:Agree and Continue":
			acceptedTerms, canStart = true, true
		case "accepted:Enable Dictation":
			acceptedDictation = true
		case "ready":
			if err := activateDictationButton(ctx, `button[aria-label="Dictate"]`); err != nil {
				return fmt.Errorf("start Duck.ai recording: %w", err)
			}
			canStart = false
		default:
			return fmt.Errorf("Duck.ai could not start recording: %s", terminalDraft(strings.TrimPrefix(state, "error:")))
		}
	}
}

func activateDictationButton(ctx context.Context, selector string) error {
	// Keyboard activation does not require the offscreen window to receive
	// pointer events.
	return chromedp.Do(ctx, chromedp.Focus(selector), chromedp.KeyEvent(kb.Enter))
}

func dictationDebugPort() (int, error) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return 0, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return port, listener.Close()
}

type dictationState struct {
	Recording           bool
	Draft               string
	Error               string
	TranscriptionStatus int
}

func waitForDictationDraft(ctx context.Context, origin string, recordingSeen bool, previousDraft string) (string, error) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	previousDraft = terminalDraft(previousDraft)
	// The separate profile can retain settings between runs. Wait for a new
	// recording before considering any composer text a dictation result.
	for {
		state, err := chromedp.Run(ctx, chromedp.Evaluate[dictationState](`(() => {
			if (location.origin !== `+fmt.Sprintf("%q", origin)+`) return {};
			const visible = el => el.getClientRects().length > 0;
			const composer = [...document.querySelectorAll(`+strconv.Quote(dictationComposer)+`)].find(visible);
			const recording = [...document.querySelectorAll('button')]
				.some(el => el.getAttribute('aria-label') === 'Cancel dictation' && visible(el));
			const alert = [...document.querySelectorAll('[role="alert"]')].find(visible);
			const request = performance.getEntriesByName(location.origin + '/duckchat/v1/dictation').at(-1);
			return {
				Recording: recording,
				Draft: composer ? (composer.value ?? composer.innerText ?? '') : '',
				Error: alert?.innerText ?? '',
				TranscriptionStatus: request?.responseStatus ?? 0
			};
		})()`))
		if err != nil {
			return "", fmt.Errorf("dictation window closed or unavailable: %w", err)
		}
		recordingSeen = recordingSeen || state.Recording
		status := state.TranscriptionStatus
		// In an offscreen browser, Duck.ai can leave the recording controls
		// visible after returning a successful transcript to the composer.
		if text := terminalDraft(state.Draft); recordingSeen && text != "" && text != previousDraft &&
			(!state.Recording || (status >= 200 && status < 300)) {
			return text, nil
		}
		if recordingSeen && !state.Recording {
			if errText := terminalDraft(state.Error); errText != "" {
				if state.TranscriptionStatus == 418 {
					return "", fmt.Errorf("Duck.ai rejected the dictation request (HTTP 418): %s", errText)
				}
				if strings.Contains(strings.ToLower(errText), "no speech detected") {
					return "", errors.New("Duck.ai found no speech in the recording. Try an audio file with a clear spoken phrase, or check your microphone input and record again")
				}
				return "", fmt.Errorf("Duck.ai dictation: %s", errText)
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func terminalDraft(text string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)), " ")
}

func recordDictation(ctx context.Context) (string, func(), error) {
	dir, err := os.MkdirTemp("", "duckchat-record-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	wav := filepath.Join(dir, "recording.wav")
	cmd := exec.CommandContext(ctx, "pw-record", "--rate", "48000", "--channels", "1", "--format", "s16", wav)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("start microphone recording with PipeWire: %w", err)
	}
	fmt.Println("Recording. Press Enter to stop and transcribe.")
	_, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
	stopErr := cmd.Process.Signal(os.Interrupt)
	waitErr := cmd.Wait()
	if readErr != nil {
		cleanup()
		return "", nil, readErr
	}
	if ctx.Err() != nil {
		cleanup()
		return "", nil, ctx.Err()
	}
	// PipeWire can return 1 on SIGINT even after finalizing the WAV.
	var exitErr *exec.ExitError
	stoppedByUser := stopErr == nil && errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1
	if waitErr != nil && !stoppedByUser {
		cleanup()
		return "", nil, fmt.Errorf("record microphone audio: %w", waitErr)
	}
	if err := validateRecordedWAV(wav); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("record microphone audio: %w", err)
	}
	return wav, cleanup, nil
}

func dictationProfile() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	profile := filepath.Join(configDir, "duckduckgo-chat-cli", "dictation-browser")
	if err := os.MkdirAll(profile, 0700); err != nil {
		return "", err
	}
	return profile, nil
}

// OpenDictationSetup opens Duck.ai for manual first-use setup.
func OpenDictationSetup() error {
	browser, err := chat.BrowserExecutable()
	if err != nil {
		return err
	}
	profile, err := dictationProfile()
	if err != nil {
		return err
	}
	cmd := exec.Command(browser, "--user-data-dir="+profile, "--profile-directory=Default",
		"--no-first-run", "--no-default-browser-check", dictationURL)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
