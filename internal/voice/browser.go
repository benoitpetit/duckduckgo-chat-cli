package voice

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"time"

	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/config"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

type ChromiumOpener struct {
	Settings  config.SpeakConfig
	AudioFile string
}

const chromiumAppStartURL = "data:text/html,%3C!doctype%20html%3E%3Ctitle%3EDuck.ai%20Speak%3C%2Ftitle%3E"

type chromiumSession struct {
	ctx             context.Context
	windowWidth     int
	windowHeight    int
	cancelBrowser   context.CancelFunc
	cancelAllocator context.CancelFunc
	browserLost     <-chan struct{}
	done            <-chan struct{}
	closeOnce       sync.Once
	closeErr        error
}

func (opener ChromiumOpener) Open(ctx context.Context, address string) (BrowserSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	origin, err := loopbackVoiceOrigin(address)
	if err != nil {
		return nil, err
	}
	executable, err := chat.BrowserExecutable()
	if err != nil {
		return nil, err
	}
	width, height := opener.Settings.WindowWidth, opener.Settings.WindowHeight
	if width < 320 || width > 1400 {
		width = 480
	}
	if height < 360 || height > 1400 {
		height = 500
	}
	options := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	options = append(options,
		chromedp.ExecPath(executable),
		chromedp.Flag("headless", false),
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("disable-dev-shm-usage", true),
		// Disable Chromium's translate offer in this dedicated voice window.
		// Keep the existing allocator defaults while also disabling TranslateUI,
		// which controls the browser's translation prompt.
		chromedp.Flag("disable-features", "Translate,TranslateUI,BlinkGenPropertyTrees"),
		chromedp.Flag("mute-audio", false),
		chromedp.Flag("autoplay-policy", "no-user-gesture-required"),
		// about:blank is an internal URL and recent Chromium versions fall back
		// to a regular tabbed window for it. Use a harmless data page with the
		// stable title so app mode and the desktop's title-based popup rule apply
		// on first map. The short-lived bearer token stays out of process args.
		chromedp.Flag("app", chromiumAppStartURL),
		chromedp.WindowSize(width, height),
		chromedp.ModifyCmdFunc(func(cmd *exec.Cmd) {
			prepareChromiumCmd(cmd)
			// chromedp appends a positional about:blank after all flags. Remove it
			// so it cannot request a second regular browser window.
			if len(cmd.Args) > 1 && cmd.Args[len(cmd.Args)-1] == "about:blank" {
				cmd.Args = cmd.Args[:len(cmd.Args)-1]
			}
		}),
	)
	allocatorCtx, cancelAllocator := chromedp.NewExecAllocator(ctx, options...)
	browserCtx, cancelBrowser := chromedp.NewContext(allocatorCtx)
	session := &chromiumSession{
		ctx:             browserCtx,
		windowWidth:     width,
		windowHeight:    height,
		cancelBrowser:   cancelBrowser,
		cancelAllocator: cancelAllocator,
	}
	// Keep the chromedp context values: CallBrowser rejects contexts that did
	// not come from chromedp.NewContext with ErrInvalidContext.
	startupCtx, cancelStartup := context.WithTimeout(browserCtx, 30*time.Second)
	stopOnStartupCancel := context.AfterFunc(startupCtx, cancelBrowser)
	err = chromedp.Do(browserCtx)
	if err == nil {
		chromedpContext := chromedp.FromContext(browserCtx)
		if chromedpContext == nil || chromedpContext.Browser == nil {
			err = fmt.Errorf("Chromium did not start a browser connection")
		} else {
			// Size the mapped popup before loading its interface. Chromium's
			// startup size is sufficient outside Hyprland; Hyprland needs its own
			// dispatcher so the floating-window rule keeps the configured size.
			if handled, sizeErr := resizeHyprlandVoiceWindow(startupCtx, width, height); handled {
				err = sizeErr
			}
			if err == nil {
				// Grant microphone access only to the ephemeral loopback origin used
				// by this Speak window, before loading its auto-starting page.
				_, err = chromedp.CallBrowser(startupCtx, cdpbrowser.SetPermission, cdpbrowser.SetPermissionParams{
					Permission: &cdpbrowser.PermissionDescriptor{Name: "microphone"},
					Setting:    cdpbrowser.PermissionSettingGranted,
					Origin:     origin,
				})
			}
		}
	}
	if err == nil && opener.AudioFile != "" {
		wav, readErr := os.ReadFile(opener.AudioFile)
		if readErr != nil {
			err = readErr
		} else {
			script := `(() => {
				navigator.mediaDevices.getUserMedia = async () => {
					const context = new AudioContext();
					const bytes = Uint8Array.from(atob("` + base64.StdEncoding.EncodeToString(wav) + `"), c => c.charCodeAt(0));
					const audio = await context.decodeAudioData(bytes.buffer);
					const source = context.createBufferSource();
					const output = context.createMediaStreamDestination();
					source.buffer = audio;
					source.connect(output);
					const pill = document.getElementById('connection-pill');
					const start = () => {
						if (pill.dataset.state !== 'connected') return;
						observer.disconnect();
						void context.resume().then(() => source.start(context.currentTime + 0.5));
					};
					const observer = new MutationObserver(start);
					observer.observe(pill, { attributes: true, attributeFilter: ['data-state'] });
					start();
					return output.stream;
				};
			})();`
			_, err = chromedp.Call(browserCtx, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: script})
		}
	}
	if err == nil {
		err = chromedp.Do(browserCtx, chromedp.Navigate(address))
	}
	startupActive := stopOnStartupCancel()
	startupErr := startupCtx.Err()
	cancelStartup()
	if err != nil || !startupActive || startupErr != nil {
		if err == nil {
			err = startupErr
		}
		if err == nil {
			err = fmt.Errorf("browser startup ended unexpectedly")
		}
		_ = session.Close()
		return nil, fmt.Errorf("could not open the Duck.ai voice window in Chrome/Chromium: %w", err)
	}
	chromedpContext := chromedp.FromContext(browserCtx)
	browser := chromedpContext.Browser
	if browser == nil {
		_ = session.Close()
		return nil, fmt.Errorf("Chromium did not start a browser connection")
	}
	session.browserLost = browser.LostConnection
	session.done = monitorChromiumDone(browserCtx, session.browserLost)
	return session, nil
}

func loopbackVoiceOrigin(address string) (string, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" || parsed.Port() == "" {
		return "", fmt.Errorf("voice microphone permission requires an HTTP address on 127.0.0.1")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func applyChromiumWindowSize(ctx context.Context, browserContext *chromedp.Context, width, height int) error {
	if handled, err := resizeHyprlandVoiceWindow(ctx, width, height); handled || err != nil {
		return err
	}
	return setChromiumWindowSize(ctx, browserContext, width, height)
}

func setChromiumWindowSize(ctx context.Context, browserContext *chromedp.Context, width, height int) error {
	if browserContext.Target == nil {
		return fmt.Errorf("Chromium did not create a voice window target")
	}
	res, err := chromedp.CallBrowser(ctx, cdpbrowser.GetWindowForTarget, cdpbrowser.GetWindowForTargetParams{TargetID: browserContext.Target.TargetID})
	if err != nil {
		return err
	}
	if res.Bounds == nil || res.Bounds.WindowState != cdpbrowser.WindowStateNormal {
		// Restore only when Chromium reports a non-normal state, so Hyprland's
		// floating popup rules remain in control for an already-normal window.
		if _, err := chromedp.CallBrowser(ctx, cdpbrowser.SetWindowBounds, cdpbrowser.SetWindowBoundsParams{
			WindowID: res.WindowID,
			Bounds:   &cdpbrowser.Bounds{WindowState: cdpbrowser.WindowStateNormal},
		}); err != nil {
			return err
		}
	}
	_, err = chromedp.CallBrowser(ctx, cdpbrowser.SetWindowBounds, cdpbrowser.SetWindowBoundsParams{
		WindowID: res.WindowID,
		Bounds: &cdpbrowser.Bounds{
			Width:  int64(width),
			Height: int64(height),
		},
	})
	return err
}

func (s *chromiumSession) MinimizeWindow() error {
	return s.setWindowState(cdpbrowser.WindowStateMinimized)
}

func (s *chromiumSession) RestoreWindow() error {
	return s.setWindowState(cdpbrowser.WindowStateNormal)
}

func (s *chromiumSession) ResizeWindow(width, height int) error {
	if width < 320 || width > 1400 || height < 360 || height > 1400 {
		return fmt.Errorf("voice window size is out of range")
	}
	if s.ctx.Err() != nil {
		return fmt.Errorf("voice browser is no longer running")
	}
	chromedpContext := chromedp.FromContext(s.ctx)
	if chromedpContext == nil || chromedpContext.Browser == nil || chromedpContext.Target == nil {
		return fmt.Errorf("voice browser window is not available")
	}
	requestCtx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	window, err := chromedp.CallBrowser(requestCtx, cdpbrowser.GetWindowForTarget, cdpbrowser.GetWindowForTargetParams{TargetID: chromedpContext.Target.TargetID})
	if err != nil {
		return err
	}
	if window.Bounds != nil && window.Bounds.WindowState == cdpbrowser.WindowStateMinimized {
		// Keep the current visibility state. RestoreWindow applies these saved
		// dimensions when the user brings the window back.
		s.windowWidth = width
		s.windowHeight = height
		return nil
	}
	if err := applyChromiumWindowSize(requestCtx, chromedpContext, width, height); err != nil {
		return err
	}
	s.windowWidth = width
	s.windowHeight = height
	return nil
}

func (s *chromiumSession) setWindowState(state cdpbrowser.WindowState) error {
	if s.ctx.Err() != nil {
		return fmt.Errorf("voice browser is no longer running")
	}
	chromedpContext := chromedp.FromContext(s.ctx)
	if chromedpContext == nil || chromedpContext.Browser == nil || chromedpContext.Target == nil {
		return fmt.Errorf("voice browser window is not available")
	}
	requestCtx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	if state == cdpbrowser.WindowStateNormal {
		return applyChromiumWindowSize(requestCtx, chromedpContext, s.windowWidth, s.windowHeight)
	}
	res, err := chromedp.CallBrowser(requestCtx, cdpbrowser.GetWindowForTarget, cdpbrowser.GetWindowForTargetParams{TargetID: chromedpContext.Target.TargetID})
	if err != nil {
		return err
	}
	windowID := res.WindowID
	bounds := &cdpbrowser.Bounds{WindowState: state}
	_, err = chromedp.CallBrowser(requestCtx, cdpbrowser.SetWindowBounds, cdpbrowser.SetWindowBoundsParams{
		WindowID: windowID,
		Bounds:   bounds,
	})
	return err
}

func (s *chromiumSession) Close() error {
	s.closeOnce.Do(func() {
		if s.ctx.Err() == nil {
			select {
			case <-s.browserLost:
				// The user already closed the dedicated Chromium window.
			default:
				closeCtx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
				s.closeErr = chromedp.Cancel(closeCtx)
				cancel()
			}
		}
		s.cancelBrowser()
		s.cancelAllocator()
	})
	return s.closeErr
}

func (s *chromiumSession) Done() <-chan struct{} {
	return s.done
}

func monitorChromiumDone(ctx context.Context, browserLost <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-browserLost:
		}
		close(done)
	}()
	return done
}
