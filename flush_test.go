package analytics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type flusher interface {
	Flush(context.Context) error
}

func newFlushClient(t *testing.T, config Config) (Client, flusher) {
	t.Helper()
	if config.DataPlaneUrl == "" && config.Endpoint == "" {
		config.DataPlaneUrl = DATA_PLANE_URL
	}
	if config.Interval == 0 {
		// Keep the ticker out of the way so only Flush can send a partial batch.
		config.Interval = time.Hour
	}
	if config.Transport == nil {
		config.Transport = testTransportOK
	}
	if config.Logger == nil {
		config.Logger = testLogger{t.Logf, t.Logf}
	}
	c, err := NewWithConfig(WRITE_KEY, config)
	if err != nil {
		t.Fatal(err)
	}
	f, ok := c.(flusher)
	if !ok {
		t.Fatalf("%T does not implement Flush(context.Context) error", c)
	}
	return c, f
}

func flushCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestFlushSendsPartialBatch(t *testing.T) {
	var sent atomic.Int64
	client, f := newFlushClient(t, Config{
		BatchSize: 100,
		Callback:  testCallback{func(Message) { sent.Add(1) }, nil},
	})
	defer client.Close()

	for i := 0; i < 3; i++ {
		if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
			t.Fatal(err)
		}
	}

	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if n := sent.Load(); n != 3 {
		t.Fatalf("sent %d messages before Flush returned, want 3", n)
	}
}

func TestFlushSendsMessagesBufferedInChannel(t *testing.T) {
	// The loop goroutine logs every pushed message when Verbose is set, so a
	// blocking logger parks it while later messages pile up in the channel.
	for i := 0; i < 20; i++ {
		var sent atomic.Int64
		var once sync.Once
		parked := make(chan struct{})
		release := make(chan struct{})
		client, f := newFlushClient(t, Config{
			BatchSize: 100,
			Verbose:   true,
			Callback:  testCallback{func(Message) { sent.Add(1) }, nil},
			Logger: testLogger{
				logf: func(string, ...interface{}) {
					once.Do(func() {
						close(parked)
						<-release
					})
				},
			},
		})

		const n = 50
		for j := 0; j < n; j++ {
			if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
				t.Fatal(err)
			}
			if j == 0 {
				<-parked
			}
		}

		errc := make(chan error, 1)
		go func() { errc <- f.Flush(flushCtx(t)) }()
		close(release)

		if err := <-errc; err != nil {
			t.Fatalf("Flush: %v", err)
		}
		if got := sent.Load(); got != n {
			t.Fatalf("sent %d messages before Flush returned, want %d", got, n)
		}
		client.Close()
	}
}

func TestFlushWaitsForFinalFailure(t *testing.T) {
	var failed atomic.Int64
	client, f := newFlushClient(t, Config{
		Transport:  testTransportError,
		RetryAfter: func(int) time.Duration { return time.Millisecond },
		Callback:   testCallback{nil, func(Message, error) { failed.Add(1) }},
	})
	defer client.Close()

	if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if n := failed.Load(); n != 1 {
		t.Fatalf("got %d failure callbacks before Flush returned, want 1", n)
	}
}

func TestFlushReturnsContextError(t *testing.T) {
	release := make(chan struct{})
	client, f := newFlushClient(t, Config{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			<-release
			return testTransportOK.RoundTrip(r)
		}),
	})
	defer client.Close()
	defer close(release)

	if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := f.Flush(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Flush: got %v, want %v", err, context.DeadlineExceeded)
	}

	canceled, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if err := f.Flush(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Flush: got %v, want %v", err, context.Canceled)
	}
}

func TestFlushConcurrentWithEnqueue(t *testing.T) {
	var mu sync.Mutex
	sent := map[string]int{}
	client, f := newFlushClient(t, Config{
		// Small batches so full batches are also sent from push, not only by Flush.
		BatchSize: 7,
		Callback: testCallback{func(m Message) {
			mu.Lock()
			sent[m.(Track).Event]++
			mu.Unlock()
		}, nil},
	})
	defer client.Close()

	const workers, perWorker, rounds = 8, 25, 5
	var wg sync.WaitGroup
	errc := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				event := fmt.Sprintf("w%d-r%d", w, r)
				for i := 0; i < perWorker; i++ {
					if err := client.Enqueue(Track{UserId: "A", Event: event}); err != nil {
						errc <- err
						return
					}
				}
				if err := f.Flush(flushCtx(t)); err != nil {
					errc <- err
					return
				}
				mu.Lock()
				got := sent[event]
				mu.Unlock()
				if got != perWorker {
					errc <- fmt.Errorf("%s: sent %d before Flush returned, want %d", event, got, perWorker)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}
}

func TestFlushDoesNotCloseClient(t *testing.T) {
	var sent atomic.Int64
	client, f := newFlushClient(t, Config{
		Callback: testCallback{func(Message) { sent.Add(1) }, nil},
	})

	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatalf("Flush on empty client: %v", err)
	}
	if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
		t.Fatalf("Enqueue after Flush: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close after Flush: %v", err)
	}
	if n := sent.Load(); n != 1 {
		t.Fatalf("sent %d messages, want 1", n)
	}
}

func TestFlushAfterClose(t *testing.T) {
	client, f := newFlushClient(t, Config{})
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Flush(flushCtx(t)); !errors.Is(err, ErrClosed) {
		t.Fatalf("Flush after Close: got %v, want %v", err, ErrClosed)
	}
}

// gate returns a channel and an idempotent func that closes it, so a deferred
// call unblocks the transport or logger even when the test fails early.
func gate() (chan struct{}, func()) {
	ch := make(chan struct{})
	var once sync.Once
	return ch, func() { once.Do(func() { close(ch) }) }
}

func TestFlushAfterTooManyRequests(t *testing.T) {
	var sent atomic.Int64
	rejected := make(chan error, 1)
	release, open := gate()
	client, f := newFlushClient(t, Config{
		BatchSize:             1,
		maxConcurrentRequests: 1,
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			<-release
			return testTransportOK.RoundTrip(r)
		}),
		Callback: testCallback{
			func(Message) { sent.Add(1) },
			func(_ Message, err error) { rejected <- err },
		},
	})
	defer client.Close()
	defer open()

	// The first send holds the only slot, so the second batch is rejected.
	for i := 0; i < 2; i++ {
		if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-rejected; !errors.Is(err, ErrTooManyRequests) {
		t.Fatalf("failure callback: got %v, want %v", err, ErrTooManyRequests)
	}

	errc := make(chan error, 1)
	go func() { errc <- f.Flush(flushCtx(t)) }()
	open()

	// A rejected send must not count as in flight, or Flush never returns.
	if err := <-errc; err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if n := sent.Load(); n != 1 {
		t.Fatalf("sent %d messages before Flush returned, want 1", n)
	}
}

func TestFlushWaitsForSendsOfTimedOutFlush(t *testing.T) {
	var sent atomic.Int64
	release, open := gate()
	client, f := newFlushClient(t, Config{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			<-release
			return testTransportOK.RoundTrip(r)
		}),
		Callback: testCallback{func(Message) { sent.Add(1) }, nil},
	})
	defer client.Close()
	defer open()

	if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := f.Flush(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Flush: got %v, want %v", err, context.DeadlineExceeded)
	}

	// Nothing new is queued, but the first Flush's send is still running.
	errc := make(chan error, 1)
	go func() { errc <- f.Flush(flushCtx(t)) }()
	select {
	case err := <-errc:
		t.Fatalf("second Flush returned %v while the earlier send was still running", err)
	case <-time.After(100 * time.Millisecond):
	}

	open()
	if err := <-errc; err != nil {
		t.Fatalf("second Flush: %v", err)
	}
	if n := sent.Load(); n != 1 {
		t.Fatalf("sent %d messages before Flush returned, want 1", n)
	}
}

func TestFlushReturnsErrClosedWhenClosedWhileWaiting(t *testing.T) {
	var sent atomic.Int64
	var once sync.Once
	parked := make(chan struct{})
	release, open := gate()
	// As in TestFlushSendsMessagesBufferedInChannel, a blocking logger parks
	// the loop goroutine so it cannot take the flush request.
	client, f := newFlushClient(t, Config{
		Verbose:  true,
		Callback: testCallback{func(Message) { sent.Add(1) }, nil},
		Logger: testLogger{
			logf: func(string, ...interface{}) {
				once.Do(func() {
					close(parked)
					<-release
				})
			},
		},
	})
	defer client.Close()
	defer open()

	if err := client.Enqueue(Track{UserId: "A", Event: "B"}); err != nil {
		t.Fatal(err)
	}
	<-parked

	errc := make(chan error, 1)
	go func() { errc <- f.Flush(flushCtx(t)) }()
	time.Sleep(50 * time.Millisecond) // let Flush block on handing over its request

	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()

	// The loop is still parked, so only Close can have released Flush.
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Fatalf("Flush: got %v, want %v", err, ErrClosed)
	}

	open()
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := sent.Load(); n != 1 {
		t.Fatalf("sent %d messages after Close, want 1", n)
	}
}

func TestFlushRespectsBoundedRetryBudgetOnSlowServer(t *testing.T) {
	failed := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()

	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     server.URL,
		Interval:         time.Hour,
		maxRetryDuration: 150 * time.Millisecond,
		Logger:           testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) { failed <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.Enqueue(Track{UserId: "A", Event: "Slow"}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("Flush exceeded retry budget: took %v", elapsed)
	}

	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("expected non-nil failure error")
		}
	case <-time.After(time.Second):
		t.Fatal("expected failure callback after retry budget expired")
	}
}

func TestFlushEarlyReturnContinuesBackgroundDelivery(t *testing.T) {
	var attempts atomic.Int64
	delivered := make(chan Message, 1)
	releaseSecond := make(chan struct{})
	firstDone := make(chan struct{})

	client, f := newFlushClient(t, Config{
		RetryAfter: func(int) time.Duration { return 20 * time.Millisecond },
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			n := attempts.Add(1)
			if n == 1 {
				close(firstDone)
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Status:     "503 Service Unavailable",
					Body:       io.NopCloser(strings.NewReader(`{"error":"temporary"}`)),
					Request:    r,
				}, nil
			}
			<-releaseSecond
			return testTransportOK.RoundTrip(r)
		}),
		Callback: testCallback{
			func(m Message) { delivered <- m },
			func(_ Message, err error) { t.Errorf("unexpected failure: %v", err) },
		},
	})
	defer client.Close()

	if err := client.Enqueue(Track{UserId: "A", Event: "Recover"}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := f.Flush(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Flush: got %v, want DeadlineExceeded", err)
	}

	<-firstDone
	close(releaseSecond)

	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("background retry did not deliver event after Flush returned early")
	}
}

func TestFlushRetainsRetryableBatchForBackgroundRecovery(t *testing.T) {
	var attempts atomic.Int64
	failed := make(chan error, 1)
	delivered := make(chan Message, 1)

	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     DATA_PLANE_URL,
		Interval:         time.Hour,
		maxRetryDuration: 25 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return 40 * time.Millisecond },
		Logger:           testLogger{t.Logf, t.Logf},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Status:     "503 Service Unavailable",
					Body:       io.NopCloser(strings.NewReader(`{"error":"temporary outage"}`)),
					Request:    r,
				}, nil
			}
			return testTransportOK.RoundTrip(r)
		}),
		Callback: testCallback{
			func(m Message) { delivered <- m },
			func(_ Message, e error) { failed <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.Enqueue(Track{UserId: "A", Event: "RecoverAfterBudget"}); err != nil {
		t.Fatal(err)
	}

	if err := client.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	select {
	case err := <-failed:
		var apiErr APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 APIError on foreground cycle failure, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("expected foreground cycle failure callback")
	}

	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("background retry did not deliver batch after foreground SDK deadline expired")
	}
	if n := attempts.Load(); n != 2 {
		t.Fatalf("expected 2 total attempts (foreground + background recovery), got %d", n)
	}
}
