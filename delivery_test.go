package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func requireOutcome(t *testing.T, err error, kind DeliveryKind, attempts int) DeliveryError {
	t.Helper()
	var outcome DeliveryError
	if !errors.As(err, &outcome) || outcome.Kind != kind || outcome.Final != (kind != DeliveryRetrying) || outcome.Attempts != attempts {
		t.Fatalf("want %s after %d attempts, got %#v", kind, attempts, err)
	}
	return outcome
}

func deliveryResponse(r *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestRetryAfterDelaySeconds(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"": 0, "0": 0, " 02 ": 2 * time.Second, "-1": 0, "+2": 0, "1.5": 0,
		"Sun, 06 Nov 1994 08:49:37 GMT": 0, "999999999999999999999x": 0,
	} {
		if got := parseRetryAfter(header); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestRetryAfterAllowsRecoveryAfterServerDelay(t *testing.T) {
	var attempts atomic.Int32
	var first time.Time
	client, f := newFlushClient(t, Config{
		NoProxySupport: true,
		RetryAfter:     func(int) time.Duration { return 0 },
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				first = time.Now()
				res, err := deliveryResponse(r, 408, "")
				res.Header = http.Header{"Retry-After": {"1"}}
				return res, err
			}
			if delay := time.Since(first); delay < time.Second {
				t.Errorf("retried after %v, before the one-second floor", delay)
			}
			return deliveryResponse(r, 200, "")
		}),
	})
	defer client.Close()
	if err := client.Enqueue(Track{UserId: "a", Event: "retry-floor"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("got %d requests, want two", attempts.Load())
	}
}

// A delay beyond the elapsed budget must exhaust the batch after one request.
func TestRetryAfterFloorSurvivesErrorBodyFailure(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		backoff      time.Duration
	}{
		{"server delay", "60", 0},
		{"client backoff", "1", time.Minute},
		{"large server delay", "999999999999999999999999", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failures := make(chan error, 2)
			var requests atomic.Int32
			client, f := newFlushClient(t, Config{
				maxElapsedTime: 3 * time.Second,
				NoProxySupport: true,
				RetryAfter:     func(int) time.Duration { return tc.backoff },
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if requests.Add(1) > 1 {
						return deliveryResponse(r, 200, "")
					}
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Retry-After": {tc.header}},
						Body:       io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
					}, nil
				}),
				Callback: testCallback{nil, func(_ Message, err error) { failures <- err }},
			})
			defer client.Close()
			if err := client.Enqueue(Track{UserId: "a", Event: "retry-floor"}); err != nil {
				t.Fatal(err)
			}
			if err := f.Flush(flushCtx(t)); err != nil {
				t.Fatal(err)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("sent %d requests, want one", got)
			}
			select {
			case err := <-failures:
				outcome := requireOutcome(t, err, DeliveryRetryExhausted, 1)
				if outcome.RetryReason != "server-503" || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("lost response details: %#v", outcome)
				}
			default:
				t.Fatal("missing final failure")
			}
		})
	}
}

func TestDeliveryKeepsAttemptBudgetAcrossFlushAndResize(t *testing.T) {
	var requests, lookups atomic.Int32
	failures := make(chan error, 12)
	client, f := newFlushClient(t, Config{
		maxRetryDuration: 100 * time.Millisecond,
		DisableGzip:      true,
		RetryAfter: func(i int) time.Duration {
			if i == 0 {
				return 300 * time.Millisecond
			}
			return 0
		},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/cluster-info" {
				lookups.Add(1)
				return deliveryResponse(r, 200, `{"nodeCount":2}`)
			}
			var payload struct{ Batch []Track }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Batch) != 1 || payload.Batch[0].MessageId != "same-id" {
				t.Errorf("wrong payload on retry: %+v, %v", payload, err)
			}
			switch requests.Add(1) {
			case 1:
				return deliveryResponse(r, 408, "timeout")
			case 2:
				return deliveryResponse(r, 451, "resize")
			case 10:
				return nil, context.DeadlineExceeded
			default:
				return deliveryResponse(r, 503, "unavailable")
			}
		}),
		Callback: testCallback{nil, func(_ Message, err error) { failures <- err }},
	})
	defer client.Close()
	if err := client.Enqueue(Track{UserId: "a", Event: "b", MessageId: "same-id"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-failures:
		o := requireOutcome(t, err, DeliveryRetrying, 1)
		var api APIError
		if !errors.As(o, &api) || api.StatusCode != 408 || o.RetryReason != "server-408" {
			t.Fatalf("missing 408 details: %#v", o)
		}
	case <-time.After(time.Second):
		t.Fatal("missing retained report")
	}
	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-failures:
		o := requireOutcome(t, err, DeliveryRetryExhausted, 10)
		var stale APIError
		if o.Elapsed < 300*time.Millisecond || !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &stale) || o.RetryReason != "client-timeout" {
			t.Fatalf("wrong final timeout: %#v", o)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("final failure missing")
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 10 || lookups.Load() != 1 || len(failures) != 0 {
		t.Fatalf("requests=%d lookups=%d extra failures=%d", requests.Load(), lookups.Load(), len(failures))
	}
}

func TestElapsedDeadlineSurvivesFlushAndResize(t *testing.T) {
	const budget = 800 * time.Millisecond
	failures := make(chan error, 4)
	var requests atomic.Int32
	var deadline time.Time
	client, f := newFlushClient(t, Config{
		maxRetryDuration: 100 * time.Millisecond, maxElapsedTime: budget,
		RetryAfter: func(int) time.Duration { return 250 * time.Millisecond },
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			d, ok := r.Context().Deadline()
			if !ok {
				t.Error("missing deadline")
			}
			if r.URL.Path == "/cluster-info" {
				if !d.Equal(deadline) {
					t.Error("discovery reset the budget")
				}
				return deliveryResponse(r, 200, `{"nodeCount":2}`)
			}
			switch requests.Add(1) {
			case 1:
				return deliveryResponse(r, 408, "timeout")
			case 2:
				deadline = d
				if time.Until(d) > budget-200*time.Millisecond {
					t.Error("background retry reset elapsed budget")
				}
				return deliveryResponse(r, 451, "resize")
			default:
				if !d.Equal(deadline) {
					t.Error("resized batch reset the budget")
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
		}),
		Callback: testCallback{nil, func(_ Message, err error) { failures <- err }},
	})
	defer client.Close()
	if err := client.Enqueue(Track{UserId: "a", Event: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, <-failures, DeliveryRetrying, 1)
	select {
	case err := <-failures:
		o := requireOutcome(t, err, DeliveryRetryExhausted, 3)
		if !errors.Is(o, context.DeadlineExceeded) || o.Elapsed < budget {
			t.Fatalf("wrong exhaustion %#v", o)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("elapsed budget failed to stop delivery")
	}
}

func TestDiagnosticResponseBodyLimit(t *testing.T) {
	const limit = 64 * 1024
	raw := strings.Repeat("x", limit)
	for _, suffix := range []string{"", "private-tail"} {
		body := strings.NewReader(raw + suffix)
		var logLine string
		c := client{Config: Config{Logger: testLogger{logf: func(format string, args ...interface{}) { logLine = fmt.Sprintf(format, args...) }}}}
		err := c.report(&http.Response{StatusCode: 403, Body: io.NopCloser(body)})
		var api APIError
		if !errors.As(err, &api) || api.Reason != raw || body.Len() != len(suffix) || strings.Contains(logLine, "private-tail") {
			t.Fatalf("reason bytes=%d unread=%d logged tail=%t", len(api.Reason), body.Len(), strings.Contains(logLine, "private-tail"))
		}
	}
}

func TestFlushWaitsForActiveSiblingAndReportsNewRetry(t *testing.T) {
	active, releaseActive := gate()
	retry, releaseRetry := gate()
	firstActive := make(chan struct{})
	secondAttempt := make(chan struct{})
	failures := make(chan error, 4)
	var attempts atomic.Int32
	client, f := newFlushClient(t, Config{
		BatchSize: 1, DisableGzip: true,
		ParallelDelivery: true,
		maxRetryDuration: 400 * time.Millisecond,
		RetryAfter: func(i int) time.Duration {
			if i == 0 {
				return 800 * time.Millisecond
			}
			return 5 * time.Second
		},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			var batch struct{ Batch []Track }
			if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
				return nil, err
			}
			if batch.Batch[0].Event == "active" {
				close(firstActive)
				<-active
				return testTransportOK.RoundTrip(r)
			}
			if attempts.Add(1) == 1 {
				return deliveryResponse(r, 408, "timeout")
			}
			close(secondAttempt)
			<-retry
			return deliveryResponse(r, 503, "new failure")
		}),
		Callback: testCallback{nil, func(_ Message, err error) { failures <- err }},
	})
	defer client.Close()
	defer releaseActive()
	defer releaseRetry()
	for _, event := range []string{"deferred", "active"} {
		if err := client.Enqueue(Track{UserId: "a", Event: event}); err != nil {
			t.Fatal(err)
		}
	}
	assertWaits := func(release func()) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- f.Flush(context.Background()) }()
		select {
		case err := <-done:
			t.Fatalf("Flush returned with an active request: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("Flush did not finish")
		}
	}
	<-firstActive
	assertWaits(releaseActive)
	requireOutcome(t, <-failures, DeliveryRetrying, 1)
	<-secondAttempt
	assertWaits(releaseRetry)
	outcome := requireOutcome(t, <-failures, DeliveryRetrying, 2)
	if outcome.RetryReason != "server-503" {
		t.Fatalf("second Flush reported stale failure: %#v", outcome)
	}
}

func TestRetainedCallbackCannotBlockFlushPastDeadline(t *testing.T) {
	entered := make(chan struct{})
	block, release := gate()
	client, f := newFlushClient(t, Config{
		maxRetryDuration: 100 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return time.Minute },
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return deliveryResponse(r, 408, "timeout")
		}),
		Callback: testCallback{nil, func(_ Message, err error) {
			var outcome DeliveryError
			if errors.As(err, &outcome) && !outcome.Final {
				close(entered)
				<-block
			}
		}},
	})
	defer client.Close()
	defer release()
	if err := client.Enqueue(Track{UserId: "a", Event: "b"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.Flush(context.Background()) }()
	<-entered
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked callback held Flush beyond its deadline")
	}
}

func TestFlushOrdersRetainedReportsAcrossDeliveries(t *testing.T) {
	blocked, release := gate()
	entered := make(chan struct{})
	returned := make(chan struct{})
	type report struct {
		event string
		kind  DeliveryKind
	}
	reports := make(chan report, 8)
	cli, f := newFlushClient(t, Config{
		ParallelDelivery: true,
		maxRetryDuration: 100 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return time.Minute },
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return deliveryResponse(r, 503, "busy")
		}),
		Callback: testCallback{nil, func(msg Message, err error) {
			event := msg.(Track).Event
			var outcome DeliveryError
			if !errors.As(err, &outcome) {
				t.Errorf("unexpected failure: %v", err)
				return
			}
			if event == "A" && !outcome.Final {
				close(entered)
				<-blocked
				close(returned)
			} else {
				select {
				case <-returned:
				default:
					t.Errorf("%s %s overtook the blocked A callback", event, outcome.Kind)
				}
			}
			reports <- report{event, outcome.Kind}
		}},
	})
	defer cli.Close()
	defer release()
	flushEvent := func(event string) {
		t.Helper()
		if err := cli.Enqueue(Track{UserId: "u", Event: event}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := f.Flush(ctx); err != nil {
			t.Fatalf("Flush(%s) did not finish within its SDK budget: %v", event, err)
		}
	}

	flushEvent("A")
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("A did not enter the callback")
	}
	flushEvent("B")
	deliveries := cli.(*client).pendingDeliveries()
	if len(deliveries) != 2 {
		t.Fatalf("want two retained deliveries, got %d", len(deliveries))
	}
	// Close stops the scheduled retries, so both batches have a final failure.
	// No further Flush can enqueue a missing retained report for B.
	closed := make(chan error, 1)
	go func() { closed <- cli.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, d := range deliveries {
		// The deadline is beyond the scheduled retry, so wait observes completion.
		d.wait(ctx, time.Now().Add(time.Hour))
		if ctx.Err() != nil {
			release()
			<-closed
			t.Fatal("blocked callback held a delivery worker during shutdown")
		}
	}
	release()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	close(reports)
	var got []report
	for r := range reports {
		got = append(got, r)
	}
	if len(got) != 4 || got[0] != (report{"A", DeliveryRetrying}) || got[1] != (report{"B", DeliveryRetrying}) ||
		got[2].kind != DeliveryTerminal || got[3].kind != DeliveryTerminal || got[2].event == got[3].event {
		t.Fatalf("unexpected callback sequence: %+v", got)
	}
}
