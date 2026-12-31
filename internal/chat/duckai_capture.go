package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"duckduckgo-chat-cli/internal/browserrelay"
	"duckduckgo-chat-cli/internal/models"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"

	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

const (
	// duckAIProofCaptureTimeout bounds one capture end to end: queue wait,
	// Chrome startup, page load, and proof acquisition.
	duckAIProofCaptureTimeout = 60 * time.Second
	// browserCloseWait bounds shutdown so a wedged browser cannot stall exit.
	browserCloseWait = 5 * time.Second
	// duckAIUsageLimitReachedSelector matches the banner Duck.ai renders only
	// when an anonymous usage window is fully exhausted. Warning banners use
	// role="status" instead, so they are not mistaken for a hard block.
	duckAIUsageLimitReachedSelector = `[data-testid="UsageLimitBanner"][role="alert"]`
)

type DynamicHeaders struct {
	FeSignals      string
	FeVersion      string
	VqdHash1       string
	UserAgent      string
	AcceptLanguage string
	JourneyID      string
	BrowserHeaders map[string]string
	BrowserCookies []*http.Cookie
}

type proofBrowser interface {
	Capture(context.Context) (*DynamicHeaders, error)
	Close() error
}

// siteDataCleaner keeps the browser process alive while removing the same
// Duck.ai origin data that Chrome's "Clear site data" action removes.
type siteDataCleaner interface {
	ClearSiteData(context.Context) error
}

type pagePreparer interface {
	Prepare(context.Context) error
}

type browserPageRequester interface {
	Request(context.Context, browserrelay.Request) (*http.Response, error)
}

var errBrowserPageRequestUnavailable = fmt.Errorf("Duck.ai proof browser page request is unavailable")

type proofBrowserFactory func(context.Context) (proofBrowser, error)

// browserManager owns one proof browser and serializes captures so concurrent
// callers cannot observe one another's browser events or proof headers.
type browserManager struct {
	captureGate    chan struct{}
	factory        proofBrowserFactory
	browser        proofBrowser
	prewarmMu      sync.Mutex
	prewarmCancel  context.CancelFunc
	prewarmEpoch   uint64
	prewarmEnabled bool
}

func newBrowserManager(factory proofBrowserFactory) *browserManager {
	return &browserManager{captureGate: make(chan struct{}, 1), factory: factory}
}

func (m *browserManager) invalidatePrewarm() {
	m.prewarmMu.Lock()
	cancel := m.prewarmCancel
	m.prewarmEpoch++
	m.prewarmMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *browserManager) currentPrewarmEpoch() uint64 {
	m.prewarmMu.Lock()
	defer m.prewarmMu.Unlock()
	return m.prewarmEpoch
}

func (m *browserManager) prewarm(allowFactory bool, epoch uint64) {
	select {
	case m.captureGate <- struct{}{}:
	default:
		return
	}
	m.prewarmMu.Lock()
	if epoch != m.prewarmEpoch || m.prewarmCancel != nil || (m.browser == nil && !allowFactory) {
		m.prewarmMu.Unlock()
		<-m.captureGate
		return
	}
	const prewarmTimeout = 25 * time.Second
	prepCtx, cancel := context.WithTimeout(context.Background(), prewarmTimeout)
	m.prewarmCancel = cancel
	m.prewarmMu.Unlock()

	go func() {
		defer func() {
			cancel()
			m.prewarmMu.Lock()
			m.prewarmCancel = nil
			m.prewarmMu.Unlock()
			<-m.captureGate
		}()
		if m.browser == nil {
			if !allowFactory || prepCtx.Err() != nil {
				return
			}
			browser, err := m.factory(prepCtx)
			if err != nil || browser == nil {
				return
			}
			m.browser = browser
		}
		if preparer, ok := m.browser.(pagePreparer); ok && prepCtx.Err() == nil {
			_ = preparer.Prepare(prepCtx)
		}
	}()
}

// PrewarmAsync starts Chrome and prepares a fresh Duck.ai tab in the background
// so the next Capture only has to submit and read the fresh proof header.
func (m *browserManager) PrewarmAsync() {
	m.prewarmMu.Lock()
	m.prewarmEnabled = true
	epoch := m.prewarmEpoch
	m.prewarmMu.Unlock()
	m.prewarm(true, epoch)
}

func (m *browserManager) Capture(ctx context.Context) (*DynamicHeaders, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	captureCtx, cancelCapture := context.WithTimeout(ctx, duckAIProofCaptureTimeout)
	defer cancelCapture()
	var shouldPrewarm bool
	var prewarmEpoch uint64
	select {
	case m.captureGate <- struct{}{}:
		defer func() {
			<-m.captureGate
			if shouldPrewarm {
				m.prewarm(false, prewarmEpoch)
			}
		}()
	case <-captureCtx.Done():
		return nil, captureCtx.Err()
	}

	if err := captureCtx.Err(); err != nil {
		return nil, err
	}
	prewarmEpoch = m.currentPrewarmEpoch()
	if m.browser == nil {
		browser, err := m.factory(captureCtx)
		if err != nil {
			return nil, err
		}
		if browser == nil {
			return nil, fmt.Errorf("Duck.ai proof browser factory returned nil")
		}
		m.browser = browser
	}

	headers, err := m.browser.Capture(captureCtx)
	if err != nil && ctx.Err() == nil && !errors.Is(err, ErrRateLimited) {
		closeErr := m.browser.Close()
		m.browser = nil
		if closeErr != nil {
			return nil, fmt.Errorf("Duck.ai proof capture failed: %w; closing browser failed: %v", err, closeErr)
		}
	} else if err == nil {
		m.prewarmMu.Lock()
		prewarmEnabled := m.prewarmEnabled
		m.prewarmMu.Unlock()
		_, supportsPrewarm := m.browser.(pagePreparer)
		shouldPrewarm = prewarmEnabled && supportsPrewarm
	}
	return headers, err
}

// ClearSiteData resets the active browser in place. A fake or older browser
// without this capability is discarded so the next capture still starts clean.
func (m *browserManager) ClearSiteData(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.invalidatePrewarm()
	select {
	case m.captureGate <- struct{}{}:
		defer func() { <-m.captureGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.browser == nil {
		return nil
	}
	if cleaner, ok := m.browser.(siteDataCleaner); ok {
		if err := cleaner.ClearSiteData(ctx); err == nil {
			return nil
		} else {
			// A failed CDP clear cannot leave a possibly stale browser active.
			closeErr := m.browser.Close()
			m.browser = nil
			if closeErr != nil {
				return fmt.Errorf("clear Duck.ai site data: %w; close browser: %v", err, closeErr)
			}
			return fmt.Errorf("clear Duck.ai site data: %w", err)
		}
	}
	browser := m.browser
	m.browser = nil
	return browser.Close()
}

func (m *browserManager) Close() error {
	m.invalidatePrewarm()
	// Bound the wait so a hung in-flight capture cannot stall process shutdown
	// for the full capture budget.
	select {
	case m.captureGate <- struct{}{}:
	case <-time.After(browserCloseWait):
		return fmt.Errorf("timed out waiting %s for the in-flight Duck.ai proof capture to finish", browserCloseWait)
	}
	defer func() { <-m.captureGate }()
	if m.browser == nil {
		return nil
	}
	browser := m.browser
	m.browser = nil
	return browser.Close()
}

// PageRequest sends a request from the same temporary Chrome profile that
// generated its proof. This keeps browser cookies and network identity aligned.
func (m *browserManager) PageRequest(ctx context.Context, request browserrelay.Request) (*http.Response, error) {
	select {
	case m.captureGate <- struct{}{}:
		defer func() { <-m.captureGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	requester, ok := m.browser.(browserPageRequester)
	if !ok {
		return nil, errBrowserPageRequestUnavailable
	}
	response, err := requester.Request(ctx, request)
	if err != nil && ctx.Err() == nil {
		_ = m.browser.Close()
		m.browser = nil
	}
	return response, err
}

type chromedpProofBrowser struct {
	browserCtx      context.Context
	cancelBrowser   context.CancelFunc
	cancelAllocator context.CancelFunc
	targetCtx       context.Context
	cancelTarget    context.CancelFunc
	pageInitialized bool
	pageLoaded      bool
	pagePrepared    bool
}

const (
	duckAISetPromptJS = `(function() {
  const ta = document.querySelector('textarea[name="user-prompt"]');
  if (!ta) return 'missing textarea';
  const setter = Object.getOwnPropertyDescriptor(
    window.HTMLTextAreaElement.prototype, 'value').set;
  setter.call(ta, 'duckduckgo-chat-cli-' + Date.now());
  ta.dispatchEvent(new Event('input', { bubbles: true }));
  return 'ok';
})()`
	duckAIClickPromptJS = `(function() {
  const button = document.querySelector('button[type="submit"]');
  if (!button || button.disabled) return 'submit unavailable';
  button.click();
  return 'clicked';
})()`
	duckAIPageReadyJS = `(function() {
  if (document.querySelector('` + duckAIUsageLimitReachedSelector + `')) return 'usage-limited';
  const body = (document.body?.innerText || '').toLowerCase();
  if (body.includes('too many requests') || body.includes('trop de requêtes') || body.includes('trop de requetes') || body.includes('err_rate_limit')) return 'rate-limited';
  const textarea = document.querySelector('textarea[name="user-prompt"]');
  return textarea && textarea.getClientRects().length ? 'ready' : '';
})()`
	duckAISubmitStateJS = `(function() {
  if (document.querySelector('` + duckAIUsageLimitReachedSelector + `')) return 'usage-limited';
  const body = (document.body?.innerText || '').toLowerCase();
  if (body.includes('too many requests') || body.includes('trop de requêtes') || body.includes('trop de requetes') || body.includes('err_rate_limit')) return 'rate-limited';
  const ta = document.querySelector('textarea[name="user-prompt"]');
  if (ta && !ta.value) {
    const setter = Object.getOwnPropertyDescriptor(
      window.HTMLTextAreaElement.prototype, 'value').set;
    setter.call(ta, 'duckduckgo-chat-cli-' + Date.now());
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  }
  const button = document.querySelector('button[type="submit"]');
  return button && !button.disabled ? 'ready' : '';
})()`
	duckAIClickNewChatJS = `(function() {
  const nodes = Array.from(document.querySelectorAll('a, button'));
  const target = nodes.find(el => {
    const label = ((el.getAttribute('aria-label') || '') + ' ' + (el.textContent || '')).trim().toLowerCase();
    return label === 'new chat' || label.startsWith('new chat ');
  });
  if (target) { target.click(); return 'clicked'; }
  return 'missing';
})()`
)

func (b *chromedpProofBrowser) initPage(ctx context.Context, t *chromedp.Target) error {
	if b.pageInitialized {
		return nil
	}
	if _, err := cdp.Call(ctx, t, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{
		Source: `Object.defineProperty(navigator, 'webdriver', { get: () => undefined });`,
	}); err != nil {
		return err
	}
	res, err := cdp.Call(ctx, t, cdpbrowser.GetVersion, cdp.Empty{})
	if err != nil {
		return err
	}
	// Duck.ai rejects the HeadlessChrome token even when its own page
	// generated the proof. Keep the installed browser version intact.
	if _, err := cdp.Call(ctx, t, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{
		UserAgent: normalBrowserUserAgent(res.UserAgent),
	}); err != nil {
		return err
	}
	if _, err := cdp.Call(ctx, t, network.Enable, network.EnableParams{}); err != nil {
		return err
	}
	// Skip heavy static images/fonts/video that aren't needed for proof generation.
	_, _ = cdp.Call(ctx, t, network.SetBlockedURLs, network.SetBlockedURLsParams{
		URLPatterns: []*network.BlockPattern{
			{URLPattern: "*://*/*.png", Block: true},
			{URLPattern: "*://*/*.jpg", Block: true},
			{URLPattern: "*://*/*.jpeg", Block: true},
			{URLPattern: "*://*/*.webp", Block: true},
			{URLPattern: "*://*/*.gif", Block: true},
			{URLPattern: "*://*/*.woff", Block: true},
			{URLPattern: "*://*/*.woff2", Block: true},
			{URLPattern: "*://*/*.ttf", Block: true},
			{URLPattern: "*://*/*.mp4", Block: true},
			{URLPattern: "*://*/*.webm", Block: true},
		},
	})
	if _, err := cdp.Call(ctx, t, fetch.Enable, fetch.EnableParams{
		Patterns: []*fetch.RequestPattern{{
			URLPattern:   "*duckchat/v1/chat*",
			RequestStage: fetch.RequestStageRequest,
		}},
	}); err != nil {
		return err
	}
	b.pageInitialized = true
	return nil
}

func (b *chromedpProofBrowser) hydrateFreshPage(ctx context.Context, tryNewChat bool, logPhase func(string)) (bool, error) {
	if tryNewChat && b.pageLoaded {
		clicked, _ := chromedp.Evaluate[string](duckAIClickNewChatJS)(ctx, chromedp.FromContext(ctx).Target)
		if clicked == "clicked" {
			// Give React a beat to commit the New Chat transition before polling so
			// we do not fill the outgoing textarea and watch it unmount.
			select {
			case <-time.After(80 * time.Millisecond):
			case <-ctx.Done():
				return false, ctx.Err()
			}
			t := chromedp.FromContext(ctx).Target
			quickCtx, quickCancel := context.WithTimeout(ctx, 1000*time.Millisecond)
			v, qErr := chromedp.Poll[string](duckAIPageReadyJS, chromedp.WithPollingInterval(40*time.Millisecond))(quickCtx, t)
			quickCancel()
			if qErr == nil && v == "ready" {
				_, _ = chromedp.Evaluate[string](duckAISetPromptJS)(ctx, t)
				subCtx, subCancel := context.WithTimeout(ctx, 1200*time.Millisecond)
				sv, sErr := chromedp.Poll[string](duckAISubmitStateJS, chromedp.WithPollingInterval(40*time.Millisecond))(subCtx, t)
				subCancel()
				if sErr == nil && sv == "ready" {
					logPhase("reuse_ready")
					return true, nil
				}
			}
		}
		b.pageLoaded = false
		b.pagePrepared = false
	}

	err := chromedp.Do(ctx,
		chromedp.Navigate("https://duck.ai/"),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			logPhase("navigate")
			v, err := chromedp.Poll[string](duckAIPageReadyJS, chromedp.WithPollingInterval(50*time.Millisecond))(ctx, t)
			if err != nil {
				return err
			}
			switch v {
			case "usage-limited":
				return &RateLimitError{Code: "ERR_USER_LIMIT"}
			case "rate-limited":
				return &RateLimitError{Code: "ERR_RATE_LIMIT"}
			}
			b.pageLoaded = true
			logPhase("page_ready")
			return nil
		}),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			_, err := chromedp.Evaluate[string](duckAISetPromptJS)(ctx, t)
			return err
		}),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			subCtx, subCancel := context.WithTimeout(ctx, 10*time.Second)
			v, err := chromedp.Poll[string](duckAISubmitStateJS, chromedp.WithPollingInterval(40*time.Millisecond))(subCtx, t)
			subCancel()
			if err != nil {
				return err
			}
			switch v {
			case "usage-limited":
				return &RateLimitError{Code: "ERR_USER_LIMIT"}
			case "rate-limited":
				return &RateLimitError{Code: "ERR_RATE_LIMIT"}
			}
			logPhase("submit_ready")
			return nil
		}),
	)
	if err != nil {
		b.pageLoaded = false
		b.pagePrepared = false
		return false, err
	}
	return false, nil
}

// Prepare loads (or cleanly resets) the Duck.ai tab in the background so the
// next Capture skips navigation and React hydration on the critical path.
func (b *chromedpProofBrowser) Prepare(parent context.Context) error {
	if b.browserCtx == nil {
		return fmt.Errorf("Duck.ai browser is closed")
	}
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return err
	}
	if err := b.ensureTarget(parent); err != nil {
		return err
	}
	ctx, cleanup := proofCaptureContext(b.targetCtx, parent)
	defer cleanup()
	profile := os.Getenv("DUCKCHAT_PROFILE") == "1"
	tStart := time.Now()
	logPhase := func(name string) {
		if profile {
			fmt.Fprintf(os.Stderr, "[duckchat-profile] prewarm_%s=%dms\n", name, time.Since(tStart).Milliseconds())
		}
	}
	if err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		wasInit := b.pageInitialized
		if err := b.initPage(ctx, t); err != nil {
			return err
		}
		if !wasInit {
			logPhase("cdp_init")
		}
		return nil
	})); err != nil {
		return err
	}
	if b.pagePrepared {
		ok := false
		_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			checkCtx, checkCancel := context.WithTimeout(ctx, 400*time.Millisecond)
			defer checkCancel()
			v, err := chromedp.Poll[string](duckAISubmitStateJS, chromedp.WithPollingInterval(40*time.Millisecond))(checkCtx, t)
			if err == nil && v == "ready" {
				ok = true
			}
			return nil
		}))
		if ok {
			return nil
		}
		b.pagePrepared = false
	}
	if err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := b.hydrateFreshPage(ctx, true, logPhase)
		return err
	})); err != nil {
		return err
	}
	b.pagePrepared = true
	logPhase("done")
	return nil
}

// chromedp starts the target event loop with the context used by its first
// Run. Create it with targetCtx, which lives across requests, before deriving
// a per-request context for navigation and proof capture.
func (b *chromedpProofBrowser) ensureTarget(parent context.Context) error {
	if b.targetCtx != nil && b.targetCtx.Err() == nil {
		return nil
	}
	if b.cancelTarget != nil {
		b.cancelTarget()
	}
	b.targetCtx, b.cancelTarget = chromedp.NewContext(b.browserCtx)
	cancelTarget := b.cancelTarget
	stopOnCancel := context.AfterFunc(parent, cancelTarget)
	err := chromedp.Do(b.targetCtx)
	stillActive := stopOnCancel()
	if err == nil && parent.Err() == nil && stillActive {
		return nil
	}
	if err == nil {
		err = parent.Err()
		if err == nil {
			err = context.Canceled
		}
	}
	cancelTarget()
	b.targetCtx, b.cancelTarget = nil, nil
	return fmt.Errorf("start Duck.ai browser tab: %w", err)
}

func (b *chromedpProofBrowser) ClearSiteData(parent context.Context) error {
	if b.browserCtx == nil {
		return fmt.Errorf("Duck.ai browser is closed")
	}
	resetParent, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	ctx, cleanup := proofCaptureContext(b.browserCtx, resetParent)
	defer cleanup()
	// Leave the Duck.ai page before deleting its storage, just as a browser
	// reload after "Clear site data" starts without the old page state.
	b.pageLoaded = false
	b.pagePrepared = false
	if b.targetCtx != nil {
		targetCtx, targetCleanup := proofCaptureContext(b.targetCtx, resetParent)
		if err := chromedp.Do(targetCtx, chromedp.Navigate("about:blank")); err != nil {
			targetCleanup()
			return err
		}
		targetCleanup()
	}
	return chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		if _, err := cdp.Call(ctx, t, storage.ClearDataForOrigin, storage.ClearDataForOriginParams{
			Origin: "https://duck.ai", StorageTypes: "all",
		}); err != nil {
			return err
		}
		if _, err := cdp.Call(ctx, t, network.ClearBrowserCookies, cdp.Empty{}); err != nil {
			return err
		}
		_, err := cdp.Call(ctx, t, network.ClearBrowserCache, cdp.Empty{})
		return err
	}))
}

func (b *chromedpProofBrowser) Close() error {
	if b.browserCtx == nil {
		return nil
	}
	browserCtx := b.browserCtx
	cancelBrowser, cancelAllocator := b.cancelBrowser, b.cancelAllocator
	if b.cancelTarget != nil {
		b.cancelTarget()
	}
	b.targetCtx, b.cancelTarget = nil, nil
	b.pageInitialized = false
	b.pageLoaded = false
	b.pagePrepared = false
	b.browserCtx = nil
	b.cancelBrowser, b.cancelAllocator = nil, nil

	// A browser whose context is already done was stopped by startup or caller
	// cancellation; chromedp.Cancel would only report that cancellation back.
	var err error
	if browserCtx.Err() == nil {
		// Keep the chromedp context values while bounding the graceful close.
		closeCtx, cancel := context.WithTimeout(browserCtx, browserCloseWait)
		err = chromedp.Cancel(closeCtx)
		cancel()
	}
	cancelBrowser()
	cancelAllocator()
	return err
}

func proofCaptureContext(targetCtx, parent context.Context) (context.Context, func()) {
	captureCtx, cancel := context.WithCancelCause(targetCtx)
	stop := context.AfterFunc(parent, func() {
		cancel(context.Cause(parent))
	})
	return captureCtx, func() {
		stop()
		cancel(context.Canceled)
	}
}

func newChromedpProofBrowser(startupCtx context.Context) (proofBrowser, error) {
	return newChromedpProofBrowserMode(startupCtx, true)
}

func newVisibleChromedpProofBrowser(startupCtx context.Context) (proofBrowser, error) {
	return newChromedpProofBrowserMode(startupCtx, false)
}

func newChromedpProofBrowserMode(startupCtx context.Context, headless bool) (proofBrowser, error) {
	execPath, err := nextBrowserExecutable()
	if err != nil {
		// Fall back to the standard lookup.
		execPath, err = findBrowserExecutable()
		if err != nil {
			return nil, err
		}
	}

	allocatorOptions := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	allocatorOptions = append(allocatorOptions,
		chromedp.ExecPath(execPath),
		chromedp.Flag("headless", headless),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.Flag("disable-features", "AutomationControlled"),
		// Do not pin a --user-agent here. Browser.getVersion reflects that flag,
		// and Capture/Request reuse it through SetUserAgentOverride. A stale
		// version (for example Chrome/130) makes Duck.ai serve its anonymous
		// daily-limit page even when the network has quota left.
		chromedp.WindowSize(1280, 900),
	)
	if headless {
		allocatorOptions = append(allocatorOptions, chromedp.Flag("headless", "new"))
	}

	allocatorCtx, cancelAllocator := chromedp.NewExecAllocator(context.Background(), allocatorOptions...)
	browserCtx, cancelBrowser := chromedp.NewContext(allocatorCtx)
	browser := &chromedpProofBrowser{
		browserCtx:      browserCtx,
		cancelBrowser:   cancelBrowser,
		cancelAllocator: cancelAllocator,
	}
	stopOnStartupCancel := context.AfterFunc(startupCtx, cancelBrowser)
	err = chromedp.Do(browserCtx)
	startupActive := stopOnStartupCancel()
	if err != nil || !startupActive || startupCtx.Err() != nil {
		if err == nil {
			err = startupCtx.Err()
		}
		cancelBrowser()
		cancelAllocator()
		return nil, fmt.Errorf("Duck.ai Chrome startup failed: %w", err)
	}
	return browser, nil
}

func (b *chromedpProofBrowser) Capture(parent context.Context) (*DynamicHeaders, error) {
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}

	// Keep one tab for the lifetime of the headless browser. A new target for
	// every message gives Duck.ai a different tab/session each time, unlike a
	// normal conversation in Chrome. Navigation below resets the page state.
	if err := b.ensureTarget(parent); err != nil {
		return nil, err
	}
	ctx, cleanupCapture := proofCaptureContext(b.targetCtx, parent)
	defer cleanupCapture()

	type captureResult struct {
		headers *DynamicHeaders
		err     error
	}
	captured := make(chan captureResult, 1)
	requestPausedEvents := chromedp.Events(ctx, fetch.RequestPaused)
	go func() {
		for ev, err := range requestPausedEvents {
			if err != nil {
				return
			}
			paused := ev
			target := chromedp.FromContext(ctx).Target
			if target == nil {
				continue
			}
			if strings.Contains(paused.Request.URL, "/duckchat/v1/chat") {
				headers := headersFromCDP(paused.Request.Headers)
				// CDP commands issued directly on the event loop can deadlock
				// the tab, so run them in a goroutine.
				// Fulfill locally with an empty SSE [DONE] so Duck.ai's UI
				// settles cleanly without consuming quota or breaking state.
				go func() {
					_, err := cdp.Call(ctx, target, fetch.FulfillRequest, fetch.FulfillRequestParams{
						RequestID:    paused.RequestID,
						ResponseCode: 200,
						ResponseHeaders: []*fetch.HeaderEntry{
							{Name: "Content-Type", Value: "text/event-stream; charset=utf-8"},
							{Name: "Cache-Control", Value: "no-store"},
						},
						Body: []byte("data: [DONE]\n\n"),
					})
					select {
					case captured <- captureResult{headers: headers, err: err}:
					case <-ctx.Done():
					}
				}()
				continue
			}
			go func() {
				_, _ = cdp.Call(ctx, target, fetch.ContinueRequest, fetch.ContinueRequestParams{
					RequestID: paused.RequestID,
				})
			}()
		}
	}()

	profile := os.Getenv("DUCKCHAT_PROFILE") == "1"
	tStart := time.Now()
	logPhase := func(name string) {
		if profile {
			fmt.Fprintf(os.Stderr, "[duckchat-profile] %s=%dms\n", name, time.Since(tStart).Milliseconds())
		}
	}
	usedPrepared := false
	err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		wasInit := b.pageInitialized
		if err := b.initPage(ctx, t); err != nil {
			return err
		}
		if !wasInit {
			logPhase("cdp_init")
		}
		tryNewChat := true
		if b.pagePrepared {
			b.pagePrepared = false
			if setRes, err := chromedp.Evaluate[string](duckAISetPromptJS)(ctx, t); err == nil && setRes == "ok" {
				subCtx, subCancel := context.WithTimeout(ctx, 700*time.Millisecond)
				sv, sErr := chromedp.Poll[string](duckAISubmitStateJS, chromedp.WithPollingInterval(30*time.Millisecond))(subCtx, t)
				subCancel()
				if sErr == nil {
					switch sv {
					case "usage-limited":
						return &RateLimitError{Code: "ERR_USER_LIMIT"}
					case "rate-limited":
						return &RateLimitError{Code: "ERR_RATE_LIMIT"}
					case "ready":
						if clickRes, cErr := chromedp.Evaluate[string](duckAIClickPromptJS)(ctx, t); cErr == nil && clickRes == "clicked" {
							usedPrepared = true
							logPhase("prepared_clicked")
							return nil
						}
					}
				}
			}
			tryNewChat = false
			b.pageLoaded = false
			logPhase("prepared_fallback")
		}
		if _, err := b.hydrateFreshPage(ctx, tryNewChat, logPhase); err != nil {
			return err
		}
		clickRes, err := chromedp.Evaluate[string](duckAIClickPromptJS)(ctx, t)
		if err != nil {
			return err
		}
		if clickRes != "clicked" {
			return fmt.Errorf("submit button unavailable after page ready")
		}
		logPhase("clicked")
		return nil
	}))
	if err != nil && usedPrepared {
		b.pageLoaded = false
		b.pagePrepared = false
		logPhase("prepared_fallback_reload")
		err = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			if _, err := b.hydrateFreshPage(ctx, false, logPhase); err != nil {
				return err
			}
			clickRes, err := chromedp.Evaluate[string](duckAIClickPromptJS)(ctx, t)
			if err != nil {
				return err
			}
			if clickRes != "clicked" {
				return fmt.Errorf("submit button unavailable after reload")
			}
			logPhase("clicked")
			return nil
		}))
	}
	if err != nil {
		b.pageLoaded = false
		b.pagePrepared = false
		return nil, fmt.Errorf("Duck.ai browser bootstrap failed: %w", err)
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case result := <-captured:
			if result.err != nil {
				return nil, fmt.Errorf("abort Duck.ai proof calibration request: %w", result.err)
			}
			headers := result.headers
			logPhase("proof_captured")
			if headers.VqdHash1 == "" {
				return nil, fmt.Errorf("Duck.ai browser request had no X-Vqd-Hash-1 proof")
			}
			// The proof and the page's cookies belong to the same temporary Chrome
			// profile. Carry both to the Go request without persisting profile data.
			var cookies []*network.Cookie
			err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
				res, err := cdp.Call(ctx, t, network.GetCookies, network.GetCookiesParams{
					URLs: []string{"https://duck.ai/duckchat/v1/chat"},
				})
				if err != nil {
					return err
				}
				cookies = res.Cookies
				return nil
			}))
			if err != nil {
				return nil, fmt.Errorf("read Duck.ai proof browser cookies: %w", err)
			}
			for _, cookie := range cookies {
				if cookie == nil {
					continue
				}
				browserCookie := &http.Cookie{
					Name: cookie.Name, Value: cookie.Value, Domain: cookie.Domain,
					Path: cookie.Path, Secure: cookie.Secure, HttpOnly: cookie.HTTPOnly,
				}
				if !cookie.Session && cookie.Expires > 0 {
					browserCookie.Expires = time.Unix(int64(cookie.Expires), 0)
				}
				headers.BrowserCookies = append(headers.BrowserCookies, browserCookie)
			}
			return headers, nil
		case <-ticker.C:
			var pageState struct {
				UsageLimited bool   `json:"usageLimited"`
				Text         string `json:"text"`
			}
			state, err := chromedp.Run(ctx, chromedp.Evaluate[struct {
				UsageLimited bool   `json:"usageLimited"`
				Text         string `json:"text"`
			}](`(function() {
  return {
    usageLimited: document.querySelector('`+duckAIUsageLimitReachedSelector+`') !== null,
    text: document.body?.innerText || ''
  };
})()`))
			if err != nil {
				continue
			}
			pageState = state
			if pageState.UsageLimited {
				return nil, &RateLimitError{Code: "ERR_USER_LIMIT"}
			}
			if duckAIPageRateLimited(pageState.Text) {
				return nil, &RateLimitError{Code: "ERR_RATE_LIMIT"}
			}
		case <-ctx.Done():
			cause := context.Cause(ctx)
			if cause == nil {
				cause = ctx.Err()
			}
			if cause == context.DeadlineExceeded {
				return nil, fmt.Errorf("timed out waiting for Duck.ai chat headers: %w", cause)
			}
			return nil, fmt.Errorf("waiting for Duck.ai chat headers was canceled: %w", cause)
		}
	}
}

func (b *chromedpProofBrowser) Request(parent context.Context, request browserrelay.Request) (*http.Response, error) {
	if request.URL != models.ChatURL || request.Method != http.MethodPost {
		return nil, fmt.Errorf("invalid Duck.ai browser retry target")
	}
	const browserRequestTimeout = 90 * time.Second
	requestParent, cancelTimeout := context.WithTimeout(parent, browserRequestTimeout)
	defer cancelTimeout()
	targetCtx, cancelTarget := chromedp.NewContext(b.browserCtx)
	ctx, cleanup := proofCaptureContext(targetCtx, requestParent)
	defer cleanup()
	defer cancelTarget()

	job, err := json.Marshal(struct {
		URL     string              `json:"url"`
		Headers map[string][]string `json:"headers"`
		Body    string              `json:"body"`
	}{request.URL, browserrelay.FilterRequestHeaders(request.Header), string(request.Body)})
	if err != nil {
		return nil, fmt.Errorf("encode Duck.ai browser retry: %w", err)
	}
	script := `(async () => {
  const job = ` + string(job) + `;
  const headers = new Headers(job.headers);
  const response = await fetch(job.url, {
    method: 'POST', headers, body: job.body, credentials: 'include',
    cache: 'no-store', redirect: 'error'
  });
  const reader = response.body?.getReader();
  const decoder = new TextDecoder();
  let size = 0;
  const chunks = [];
  if (reader) {
    while (true) {
      const part = await reader.read();
      if (part.done) break;
      size += part.value.byteLength;
      if (size > 32 * 1024 * 1024) {
        await reader.cancel();
        throw new Error('Duck.ai browser retry response is too large');
      }
      chunks.push(decoder.decode(part.value, {stream: true}));
    }
    chunks.push(decoder.decode());
  }
  const responseHeaders = {};
  for (const name of ['content-type', 'retry-after', 'x-vqd-4', 'cache-control']) {
    const value = response.headers.get(name);
    if (value !== null) responseHeaders[name] = value;
  }
  return {status: response.status, headers: responseHeaders, body: chunks.join('')};
})()`
	var result struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	err = chromedp.Do(ctx,
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			_, err := cdp.Call(ctx, t, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{
				Source: `Object.defineProperty(navigator, 'webdriver', { get: () => undefined });`,
			})
			return err
		}),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			res, err := cdp.Call(ctx, t, cdpbrowser.GetVersion, cdp.Empty{})
			if err != nil {
				return err
			}
			_, err = cdp.Call(ctx, t, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{
				UserAgent: normalBrowserUserAgent(res.UserAgent),
			})
			return err
		}),
		chromedp.Navigate("https://duck.ai/"),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			v, err := chromedp.Evaluate[struct {
				Status  int               `json:"status"`
				Headers map[string]string `json:"headers"`
				Body    string            `json:"body"`
			}](script, chromedp.EvalAwaitPromise)(ctx, t)
			if err != nil {
				return err
			}
			result.Status = v.Status
			result.Headers = v.Headers
			result.Body = v.Body
			return nil
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("Duck.ai in-page retry failed: %w", err)
	}
	if result.Status < 100 || result.Status > 599 {
		return nil, fmt.Errorf("Duck.ai in-page retry returned invalid status %d", result.Status)
	}
	header := make(http.Header)
	for name, value := range result.Headers {
		header.Set(name, value)
	}
	return &http.Response{
		StatusCode: result.Status,
		Status:     fmt.Sprintf("%d %s", result.Status, http.StatusText(result.Status)),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(result.Body)),
	}, nil
}

func duckAIPageRateLimited(pageText string) bool {
	text := strings.ToLower(pageText)
	return strings.Contains(text, "too many requests") ||
		strings.Contains(text, "trop de requêtes") ||
		strings.Contains(text, "trop de requetes") ||
		strings.Contains(text, "err_rate_limit") ||
		strings.Contains(text, "daily limit reached") ||
		strings.Contains(text, "6-hour usage limit reached") ||
		strings.Contains(text, "weekly usage limit reached") ||
		strings.Contains(text, "monthly limit reached")
}

var sharedDuckAIBrowser = newBrowserManager(newChromedpProofBrowser)

func normalBrowserUserAgent(userAgent string) string {
	return strings.Replace(userAgent, "HeadlessChrome/", "Chrome/", 1)
}

func ShutdownBrowser() error {
	return sharedDuckAIBrowser.Close()
}

// PrewarmBrowserAsync boots the shared headless browser and prepares a fresh
// Duck.ai tab in the background so even the first prompt skips page hydration.
func PrewarmBrowserAsync() {
	sharedDuckAIBrowser.PrewarmAsync()
}

func headersFromCDP(raw network.Headers) *DynamicHeaders {
	headers := &DynamicHeaders{}
	for name, value := range raw {
		switch strings.ToLower(name) {
		case "x-vqd-hash-1":
			headers.VqdHash1 = fmt.Sprint(value)
		case "x-fe-signals":
			headers.FeSignals = fmt.Sprint(value)
		case "x-fe-version":
			headers.FeVersion = fmt.Sprint(value)
		case "x-ddg-journey-id":
			headers.JourneyID = fmt.Sprint(value)
		case "user-agent":
			headers.UserAgent = fmt.Sprint(value)
		case "accept-language":
			headers.AcceptLanguage = fmt.Sprint(value)
		case "sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform",
			"sec-fetch-dest", "sec-fetch-mode", "sec-fetch-site", "sec-gpc", "dnt", "priority",
			"x-duckai-continuation", "x-duckai-response-id", "x-duckai-tool-approval":
			if headers.BrowserHeaders == nil {
				headers.BrowserHeaders = make(map[string]string)
			}
			headers.BrowserHeaders[name] = fmt.Sprint(value)
		}
	}
	return headers
}

func getCurrentDuckAIHeaders(ctx context.Context) (*DynamicHeaders, error) {
	return sharedDuckAIBrowser.Capture(ctx)
}

// CaptureDynamicHeaders returns fresh Duck.ai request headers captured by the
// shared browser manager. Callers must keep these values in memory only.
func CaptureDynamicHeaders(ctx context.Context) (*DynamicHeaders, error) {
	return getCurrentDuckAIHeaders(ctx)
}

// BrowserAvailable reports whether the local browser dependency needed for
// Duck.ai proof generation is installed.
func BrowserAvailable() bool {
	_, err := findBrowserExecutable()
	return err == nil
}

func findBrowserExecutable() (string, error) {
	var names []string
	switch runtime.GOOS {
	case "darwin":
		names = []string{"google-chrome", "chromium", "Google Chrome", "Chromium"}
	case "windows":
		names = []string{"chrome.exe", "chromium.exe", "chrome", "chromium"}
	default:
		names = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "brave", "brave-browser", "microsoft-edge", "microsoft-edge-stable"}
	}

	var candidates []string
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			candidates = append(candidates, path)
		}
	}
	for _, path := range browserInstallPaths(runtime.GOOS) {
		if executable, err := exec.LookPath(path); err == nil {
			candidates = append(candidates, executable)
		}
	}

	if len(candidates) == 0 {
		return "", fmt.Errorf("Google Chrome or Chromium is required for Duck.ai browser access; install one and make sure its executable is available")
	}

	// Duck.ai recently started enforcing an anonymous daily usage limit for
	// recent Chrome builds (156+). Prefer an older Chromium when one is
	// available so the CLI keeps working without hitting that limit.
	var (
		preferred  string
		preferredV int
		fallback   string
		fallbackV  int
	)
	for _, candidate := range candidates {
		version := browserMajorVersion(candidate)
		if version > 0 && version < 156 {
			if version > preferredV {
				preferredV = version
				preferred = candidate
			}
			continue
		}
		if version > fallbackV {
			fallbackV = version
			fallback = candidate
		}
	}
	if preferred != "" {
		return preferred, nil
	}
	if fallback != "" {
		return fallback, nil
	}
	return candidates[0], nil
}

// browserCandidates returns all available Chromium-based browser executables,
// ordered with older (<156) builds first to avoid the anonymous usage limit.
func browserCandidates() []string {
	var names []string
	switch runtime.GOOS {
	case "darwin":
		names = []string{"google-chrome", "chromium", "Google Chrome", "Chromium", "brave", "Microsoft Edge"}
	case "windows":
		names = []string{"chrome.exe", "chromium.exe", "chrome", "chromium", "brave.exe", "msedge.exe"}
	default:
		names = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "brave", "brave-browser", "microsoft-edge", "microsoft-edge-stable"}
	}
	seen := map[string]bool{}
	var candidates []string
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil && !seen[path] {
			seen[path] = true
			candidates = append(candidates, path)
		}
	}
	for _, path := range browserInstallPaths(runtime.GOOS) {
		if executable, err := exec.LookPath(path); err == nil && !seen[executable] {
			seen[executable] = true
			candidates = append(candidates, executable)
		}
	}
	// Prefer older builds first.
	var preferred, fallback []string
	for _, c := range candidates {
		if v := browserMajorVersion(c); v > 0 && v < 156 {
			preferred = append(preferred, c)
		} else {
			fallback = append(fallback, c)
		}
	}
	return append(preferred, fallback...)
}

var browserRotationIndex uint64

// nextBrowserExecutable picks the next available browser in round-robin order,
// so successive browser creations can use a different browser/fingerprint.
func nextBrowserExecutable() (string, error) {
	cands := browserCandidates()
	if len(cands) == 0 {
		return "", fmt.Errorf("no Chromium-based browser found")
	}
	idx := atomic.AddUint64(&browserRotationIndex, 1) - 1
	return cands[idx%uint64(len(cands))], nil
}

func browserMajorVersion(execPath string) int {
	out, err := exec.Command(execPath, "--version").Output()
	if err != nil {
		return 0
	}
	for _, field := range strings.Fields(string(out)) {
		if strings.Count(field, ".") >= 2 {
			if major, err := strconv.Atoi(strings.SplitN(field, ".", 2)[0]); err == nil {
				return major
			}
		}
	}
	return 0
}

func browserInstallPaths(goos string) []string {
	var paths []string
	switch goos {
	case "darwin":
		paths = append(paths,
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		)
		if userHome, err := os.UserHomeDir(); err == nil {
			paths = append(paths,
				filepath.Join(userHome, "Applications/Google Chrome.app/Contents/MacOS/Google Chrome"),
				filepath.Join(userHome, "Applications/Chromium.app/Contents/MacOS/Chromium"),
			)
		}
	case "windows":
		for _, programFiles := range []string{os.Getenv("PROGRAMFILES"), os.Getenv("PROGRAMFILES(X86)"), os.Getenv("LOCALAPPDATA")} {
			if programFiles == "" {
				continue
			}
			paths = append(paths,
				filepath.Join(programFiles, "Google/Chrome/Application/chrome.exe"),
				filepath.Join(programFiles, "Chromium/Application/chrome.exe"),
			)
		}
	}
	return paths
}

// BrowserExecutable returns the supported local Chrome/Chromium executable.
func BrowserExecutable() (string, error) {
	return findBrowserExecutable()
}
