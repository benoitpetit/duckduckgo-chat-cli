package chat

import (
	"context"
	"sync"
	"testing"
	"time"
)

type prewarmableFakeBrowser struct {
	mu           sync.Mutex
	captures     int
	prepares     int
	clears       int
	closed       int
	prepareReady chan struct{}
	prepareBlock <-chan struct{}
	prepareErrCh chan<- error
	captureReady chan struct{}
	captureBlock <-chan struct{}
}

func (b *prewarmableFakeBrowser) Capture(ctx context.Context) (*DynamicHeaders, error) {
	b.mu.Lock()
	b.captures++
	ready := b.captureReady
	block := b.captureBlock
	b.mu.Unlock()
	if ready != nil {
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &DynamicHeaders{VqdHash1: "proof"}, nil
}

func (b *prewarmableFakeBrowser) Prepare(ctx context.Context) error {
	b.mu.Lock()
	b.prepares++
	ready := b.prepareReady
	block := b.prepareBlock
	errCh := b.prepareErrCh
	b.mu.Unlock()
	if ready != nil {
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			if errCh != nil {
				errCh <- ctx.Err()
			}
			return ctx.Err()
		}
	}
	return nil
}

func (b *prewarmableFakeBrowser) ClearSiteData(context.Context) error {
	b.mu.Lock()
	b.clears++
	b.mu.Unlock()
	return nil
}

func (b *prewarmableFakeBrowser) Close() error {
	b.mu.Lock()
	b.closed++
	b.mu.Unlock()
	return nil
}

func TestBrowserManagerPrewarmLifecycle(t *testing.T) {
	ready := make(chan struct{}, 4)
	fake := &prewarmableFakeBrowser{prepareReady: ready}
	manager := newBrowserManager(func(context.Context) (proofBrowser, error) { return fake, nil })

	manager.PrewarmAsync()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("boot prewarm did not invoke Prepare")
	}

	if _, err := manager.Capture(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("post-capture prewarm did not invoke Prepare")
	}

	if err := manager.ClearSiteData(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.captures != 1 || fake.prepares < 2 || fake.clears != 1 || fake.closed != 1 {
		t.Fatalf("unexpected counts: captures=%d prepares=%d clears=%d closed=%d",
			fake.captures, fake.prepares, fake.clears, fake.closed)
	}
}

func TestBrowserManagerCaptureDoesNotPrewarmWithoutOptIn(t *testing.T) {
	fake := &prewarmableFakeBrowser{prepareReady: make(chan struct{}, 1)}
	manager := newBrowserManager(func(context.Context) (proofBrowser, error) { return fake, nil })

	if _, err := manager.Capture(context.Background()); err != nil {
		t.Fatalf("Capture() failed: %v", err)
	}
	fake.mu.Lock()
	prepares := fake.prepares
	fake.mu.Unlock()
	if prepares != 0 {
		t.Fatalf("Capture() started %d prewarms without opt-in, want 0", prepares)
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}
}

func TestBrowserManagerCloseCancelsInFlightPrewarm(t *testing.T) {
	started := make(chan struct{}, 1)
	block := make(chan struct{})
	errCh := make(chan error, 1)
	fake := &prewarmableFakeBrowser{prepareReady: started, prepareBlock: block, prepareErrCh: errCh}
	manager := newBrowserManager(func(context.Context) (proofBrowser, error) { return fake, nil })

	manager.PrewarmAsync()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("prewarm never started")
	}

	closeStart := time.Now()
	if err := manager.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}
	if elapsed := time.Since(closeStart); elapsed > time.Second {
		t.Fatalf("Close() waited %v instead of canceling prewarm", elapsed)
	}
	select {
	case err := <-errCh:
		if err != context.Canceled {
			t.Fatalf("prewarm err=%v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight prewarm was not canceled")
	}
}

func TestBrowserManagerCloseInvalidatesPendingPostCapturePrewarm(t *testing.T) {
	captureReady := make(chan struct{}, 1)
	captureBlock := make(chan struct{})
	fake := &prewarmableFakeBrowser{
		captureReady: captureReady,
		captureBlock: captureBlock,
		prepareReady: make(chan struct{}, 1),
	}
	manager := newBrowserManager(func(context.Context) (proofBrowser, error) { return fake, nil })
	manager.PrewarmAsync()
	select {
	case <-fake.prepareReady:
	case <-time.After(2 * time.Second):
		t.Fatal("initial prewarm never completed its prepare call")
	}

	captureDone := make(chan error, 1)
	go func() {
		_, err := manager.Capture(context.Background())
		captureDone <- err
	}()
	select {
	case <-captureReady:
	case <-time.After(2 * time.Second):
		t.Fatal("capture never started")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- manager.Close() }()
	deadline := time.After(2 * time.Second)
	for manager.currentPrewarmEpoch() == 0 {
		select {
		case <-deadline:
			t.Fatal("Close did not invalidate the pending prewarm")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(captureBlock)

	if err := <-captureDone; err != nil {
		t.Fatalf("Capture() failed: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close() failed: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.prepares != 1 || fake.closed != 1 {
		t.Fatalf("unexpected counts after close race: prepares=%d closed=%d", fake.prepares, fake.closed)
	}
}
