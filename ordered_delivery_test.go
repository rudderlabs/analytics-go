package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"hash/maphash"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func orderedTracks(t *testing.T, req *http.Request) []Track {
	t.Helper()
	var body struct{ Batch []Track }
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Batch) == 0 {
		t.Errorf("invalid request batch: %v", err)
		return []Track{{}}
	}
	return body.Batch
}

func orderedReceive[Value any](t *testing.T, ch <-chan Value) Value {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for delivery")
		var zero Value
		return zero
	}
}

func orderedEnqueue(t *testing.T, cli Client, event Track) {
	t.Helper()
	if err := cli.Enqueue(event); err != nil {
		t.Fatal(err)
	}
}

func orderedEvents(t *testing.T, got <-chan string, want ...string) {
	t.Helper()
	for _, event := range want {
		if actual := orderedReceive(t, got); actual != event {
			t.Fatalf("got event %q, want %q", actual, event)
		}
	}
	if len(got) != 0 {
		t.Fatalf("unexpected extra event %q", <-got)
	}
}

func TestOrderedDeliveryBatches(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		failures  int32
		finalKind DeliveryKind
	}{
		{name: "healthy"},
		{name: "retry", status: 503, failures: 3},
		{name: "terminal", status: 400, failures: 1, finalKind: DeliveryTerminal},
		{name: "exhausted", status: 503, failures: 10, finalKind: DeliveryRetryExhausted},
	} {
		t.Run(test.name, func(t *testing.T) {
			const count = 12
			arrivals := make(chan string, count+10)
			failures := make(chan error, count)
			var active, firstAttempts atomic.Int32
			seed := maphash.MakeSeed()
			delays := [...]time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 4 * time.Millisecond}
			cli, flush := newFlushClient(t, Config{
				BatchSize:   1,
				DisableGzip: true,
				RetryAfter:  func(int) time.Duration { return time.Millisecond },
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if active.Add(1) != 1 {
						t.Error("more than one batch in flight")
					}
					defer active.Add(-1)
					event := orderedTracks(t, req)[0].Event
					arrivals <- event
					time.Sleep(delays[maphash.String(seed, event)%uint64(len(delays))])
					if event == "0" && firstAttempts.Add(1) <= test.failures {
						return deliveryResponse(req, test.status, "failed")
					}
					return testTransportOK.RoundTrip(req)
				}),
				Callback: testCallback{nil, func(_ Message, err error) { failures <- err }},
			})
			defer cli.Close()
			var want []string
			for attempt := int32(0); attempt < test.failures; attempt++ {
				want = append(want, "0")
			}
			for index := 0; index < count; index++ {
				event := strconv.Itoa(index)
				orderedEnqueue(t, cli, Track{UserId: "user", Event: event})
				if index > 0 || test.finalKind == "" {
					want = append(want, event)
				}
			}
			if err := flush.Flush(flushCtx(t)); err != nil {
				t.Fatal(err)
			}
			orderedEvents(t, arrivals, want...)
			if test.finalKind != "" {
				requireOutcome(t, orderedReceive(t, failures), test.finalKind, int(test.failures))
			}
			if len(failures) != 0 {
				t.Fatalf("unexpected failure: %v", <-failures)
			}
		})
	}
}

func TestOrderedDeliveryResize(t *testing.T) {
	users := []string{"a", "b", "c", "d"}
	accepted := make(chan Track, 6*len(users))
	rejected := make(chan Track, len(users)*2)
	bothStarted, release := gate()
	var staleNodes atomic.Int32
	var ticks atomic.Int64
	cli, flush := newFlushClient(t, Config{
		BatchSize:   len(users),
		DisableGzip: true,
		now:         func() time.Time { return time.Unix(0, ticks.Add(1)).UTC() },
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return deliveryResponse(req, 200, `{"nodeCount":3}`)
			}
			tracks := orderedTracks(t, req)
			if req.Header.Get("RS-nodeCount") == "2" && tracks[0].Event == "1" {
				if staleNodes.Add(1) == 2 {
					release()
				}
				select {
				case <-bothStarted:
				case <-time.After(time.Second):
					t.Error("both nodes of the middle batch must send concurrently")
				}
				for _, track := range tracks {
					rejected <- track
				}
				return deliveryResponse(req, 451, "stale")
			}
			for _, track := range tracks {
				accepted <- track
			}
			return testTransportOK.RoundTrip(req)
		}),
	})
	defer cli.Close()
	cli.(*client).totalNodes.Store(2)
	for index := 0; index < 3; index++ {
		for _, user := range users {
			orderedEnqueue(t, cli, Track{UserId: user, Event: strconv.Itoa(index)})
		}
	}
	if err := flush.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	before := make(map[string]Track)
	for len(rejected) > 0 {
		track := <-rejected
		before[track.UserId] = track
	}
	if len(before) != len(users) || staleNodes.Load() != 2 || cli.(*client).totalNodes.Load() != 3 {
		t.Fatal("expected both nodes of the middle batch to get 451 and be rerouted")
	}
	next := make(map[string]int)
	if got := len(accepted); got != 3*len(users) {
		t.Fatalf("got %d accepted events, want %d", got, 3*len(users))
	}
	for len(accepted) > 0 {
		track := <-accepted
		if want := strconv.Itoa(next[track.UserId]); track.Event != want {
			t.Errorf("user %s: got %s, want %s", track.UserId, track.Event, want)
		}
		next[track.UserId]++
		if track.Event == "1" {
			orderedCheckRetry(t, before[track.UserId], track)
		}
	}
	for _, user := range users {
		if next[user] != 3 {
			t.Errorf("user %s received %d events, want 3", user, next[user])
		}
	}
}

func orderedCheckRetry(t *testing.T, first, retry Track) {
	t.Helper()
	if !retry.SentAt.After(first.SentAt) || retry.MessageId != first.MessageId ||
		!retry.OriginalTimestamp.Equal(first.OriginalTimestamp) {
		t.Errorf("retry timestamps or identity: first=%v/%v/%s retry=%v/%v/%s",
			first.SentAt, first.OriginalTimestamp, first.MessageId, retry.SentAt, retry.OriginalTimestamp, retry.MessageId)
	}
}

func TestOrderedDeliveryRetrySentAt(t *testing.T) {
	t.Run("ordered", func(t *testing.T) { testRetrySentAt(t, false) })
	t.Run("parallel", func(t *testing.T) { testRetrySentAt(t, true) })
}

func testRetrySentAt(t *testing.T, parallel bool) {
	t.Helper()
	var ticks atomic.Int64
	var attempts atomic.Int32
	arrivals := make(chan Track, 2)
	callbackSentAt := make(chan time.Time, 1)
	retryArrived, finishCallback := gate()
	cli, flush := newFlushClient(t, Config{
		BatchSize:        1,
		ParallelDelivery: parallel,
		DisableGzip:      true,
		maxRetryDuration: 50 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return 150 * time.Millisecond },
		now:              func() time.Time { return time.Unix(0, ticks.Add(1)).UTC() },
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			track := orderedTracks(t, req)[0]
			arrivals <- track
			if attempts.Add(1) == 1 {
				return deliveryResponse(req, 503, "busy")
			}
			finishCallback()
			return testTransportOK.RoundTrip(req)
		}),
		Callback: testCallback{nil, func(msg Message, err error) {
			var outcome DeliveryError
			if errors.As(err, &outcome) && !outcome.Final {
				track := msg.(Track)
				track.Properties["value"] = "changed by callback"
				callbackSentAt <- track.SentAt
				<-retryArrived
			}
		}},
	})
	defer cli.Close()
	defer finishCallback()
	orderedEnqueue(t, cli, Track{UserId: "user", Event: "event", Properties: Properties{"value": "original"}})
	if err := flush.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	retained := orderedReceive(t, callbackSentAt)
	first, retry := orderedReceive(t, arrivals), orderedReceive(t, arrivals)
	orderedCheckRetry(t, first, retry)
	if !retained.Equal(first.SentAt) {
		t.Errorf("retained callback got sentAt %v, want %v", retained, first.SentAt)
	}
	if retry.Properties["value"] != "original" {
		t.Errorf("retry remarshalled the application's properties: %v", retry.Properties)
	}
}

func TestOrderedDeliveryClose(t *testing.T) {
	all := func(int) bool { return true }
	for _, test := range []struct {
		name       string
		status     int
		fails      func(index int) bool
		retryAfter string
		wait       bool
		wantPosts  int
		kind       DeliveryKind
	}{
		{name: "healthy", fails: func(int) bool { return false }, wantPosts: 21},
		{name: "terminal", status: 400, fails: all, wantPosts: 21, kind: DeliveryTerminal},
		{name: "one failure", status: 503, fails: func(index int) bool { return index == 0 }, wantPosts: 21, kind: DeliveryTerminal},
		{name: "failures not in a row", status: 503, fails: func(index int) bool { return index%2 == 0 }, wantPosts: 21, kind: DeliveryTerminal},
		{name: "outage", status: 503, fails: all, wantPosts: 2, kind: DeliveryTerminal},
		{name: "outage before Close", status: 503, fails: all, wait: true, wantPosts: 2, kind: DeliveryTerminal},
		{name: "long Retry-After", status: 503, fails: all, retryAfter: "3600", wantPosts: 2, kind: DeliveryRetryExhausted},
		{name: "delayed resize", status: 451, fails: all, retryAfter: "1", wantPosts: 2, kind: DeliveryTerminal},
	} {
		t.Run(test.name, func(t *testing.T) {
			const count = 21
			entered := make(chan struct{}, 1)
			blocked, release := gate()
			arrivals := make(chan string, count)
			type result struct {
				event string
				err   error
			}
			results := make(chan result, 2*count)
			cli, flush := newFlushClient(t, Config{
				BatchSize:        1,
				DisableGzip:      true,
				maxRetryDuration: 100 * time.Millisecond,
				RetryAfter:       func(int) time.Duration { return time.Minute },
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					event := orderedTracks(t, req)[0].Event
					arrivals <- event
					if event == "0" {
						entered <- struct{}{}
						<-blocked
					}
					if index, _ := strconv.Atoi(event); !test.fails(index) {
						return testTransportOK.RoundTrip(req)
					}
					resp, err := deliveryResponse(req, test.status, "outage")
					resp.Header = http.Header{"Retry-After": []string{test.retryAfter}}
					return resp, err
				}),
				Callback: testCallback{
					func(msg Message) { results <- result{event: msg.(Track).Event} },
					func(msg Message, err error) {
						var outcome DeliveryError
						if !errors.As(err, &outcome) || outcome.Final {
							results <- result{msg.(Track).Event, err}
						}
					},
				},
			})
			defer cli.Close()
			defer release()
			orderedEnqueue(t, cli, Track{UserId: "user", Event: "0"})
			orderedReceive(t, entered)
			if test.wait {
				release()
				if err := flush.Flush(flushCtx(t)); err != nil {
					t.Fatal(err)
				}
			}
			for index := 1; index < count; index++ {
				orderedEnqueue(t, cli, Track{UserId: "user", Event: strconv.Itoa(index)})
			}
			reply := make(chan []*delivery, 1)
			cli.(*client).flushes <- reply
			if pending := len(orderedReceive(t, reply)); pending != count {
				t.Fatalf("got %d pending batches before Close, want %d", pending, count)
			}
			closed := make(chan error, 1)
			go func() { closed <- cli.Close() }()
			orderedReceive(t, cli.(*client).quit)
			release()
			if err := orderedReceive(t, closed); err != nil {
				t.Fatal(err)
			}
			if len(arrivals) != test.wantPosts {
				t.Fatalf("got %d posts, want %d", len(arrivals), test.wantPosts)
			}
			for index := 0; index < test.wantPosts; index++ {
				if event := <-arrivals; event != strconv.Itoa(index) {
					t.Errorf("post %d: got event %q", index, event)
				}
			}
			seen := make(map[string]bool)
			for len(results) > 0 {
				result := <-results
				index, err := strconv.Atoi(result.event)
				if err != nil || index < 0 || index >= count || seen[result.event] {
					t.Fatalf("unexpected final callback: %+v", result)
				}
				seen[result.event] = true
				switch {
				case index >= test.wantPosts:
					outcome := requireOutcome(t, result.err, DeliveryTerminal, 0)
					var api APIError
					if !errors.As(outcome, &api) || api.StatusCode != test.status {
						t.Errorf("event %s: expected API error %d, got %v", result.event, test.status, outcome)
					}
				case test.fails(index):
					requireOutcome(t, result.err, test.kind, 1)
				default:
					if result.err != nil {
						t.Errorf("event %s: %v", result.event, result.err)
					}
				}
			}
			if len(seen) != count {
				t.Fatalf("got %d final callbacks, want %d", len(seen), count)
			}
		})
	}
}

func TestOrderedDeliveryFlushHeldBatch(t *testing.T) {
	arrivals := make(chan string, 4)
	var recoverServer atomic.Bool
	cli, flush := newFlushClient(t, Config{
		BatchSize:        1,
		DisableGzip:      true,
		maxRetryDuration: 150 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return 220 * time.Millisecond },
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			event := orderedTracks(t, req)[0].Event
			arrivals <- event
			if !recoverServer.Load() {
				return deliveryResponse(req, 503, "busy")
			}
			return testTransportOK.RoundTrip(req)
		}),
	})
	defer cli.Close()
	for _, event := range []string{"oldest", "second", "third"} {
		orderedEnqueue(t, cli, Track{UserId: "user", Event: event})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := flush.Flush(ctx); err != nil {
		t.Fatalf("Flush waited behind the held batch: %v", err)
	}
	orderedEvents(t, arrivals, "oldest")
	recoverServer.Store(true)
	if event := orderedReceive(t, arrivals); event != "oldest" {
		t.Fatalf("first request after recovery was %q", event)
	}
	if err := flush.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	orderedEvents(t, arrivals, "second", "third")
}

func TestParallelDeliveryBatches(t *testing.T) {
	const count = 3
	started := make(chan struct{}, count)
	blocked, release := gate()
	cli, _ := newFlushClient(t, Config{
		BatchSize:        1,
		ParallelDelivery: true,
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			started <- struct{}{}
			<-blocked
			return testTransportOK.RoundTrip(req)
		}),
	})
	defer cli.Close()
	defer release()
	for index := 0; index < count; index++ {
		orderedEnqueue(t, cli, Track{UserId: "user", Event: strconv.Itoa(index)})
	}
	for index := 0; index < count; index++ {
		orderedReceive(t, started)
	}
}

func TestOrderedExecutor(t *testing.T) {
	ex := newExecutor(3, false)
	defer ex.close()
	blocked, release := gate()
	defer release()
	started := make(chan struct{})
	finished := make(chan string, 5)
	dropped := make(chan string, 5)
	add := func(name string, run func()) {
		if !ex.do(task{
			run:  func() { run(); finished <- name },
			drop: func() { dropped <- name },
		}) {
			t.Fatalf("%s task rejected", name)
		}
	}
	add("running", func() { close(started); <-blocked })
	orderedReceive(t, started)
	for _, name := range []string{"1", "2", "3", "4"} {
		add(name, func() {})
	}
	// The running task counts towards the limit but is never dropped
	orderedEvents(t, dropped, "1", "2")
	if len(finished) != 0 {
		t.Fatalf("%s finished before the running task", <-finished)
	}
	release()
	orderedEvents(t, finished, "running", "3", "4")
}

func TestOrderedDeliveryFullQueueDropsOldest(t *testing.T) {
	entered := make(chan struct{}, 1)
	blocked, release := gate()
	arrivals := make(chan string, 5)
	dropped := make(chan string, 5)
	cli, flush := newFlushClient(t, Config{
		BatchSize:             1,
		DisableGzip:           true,
		maxConcurrentRequests: 3,
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			event := orderedTracks(t, req)[0].Event
			arrivals <- event
			if event == "0" {
				entered <- struct{}{}
				<-blocked
			}
			return testTransportOK.RoundTrip(req)
		}),
		Callback: testCallback{nil, func(msg Message, err error) {
			requireOutcome(t, err, DeliveryQueueFull, 0)
			dropped <- msg.(Track).Event
		}},
	})
	defer cli.Close()
	defer release()
	orderedEnqueue(t, cli, Track{UserId: "user", Event: "0"})
	orderedReceive(t, entered)
	for _, event := range []string{"1", "2", "3"} {
		orderedEnqueue(t, cli, Track{UserId: "user", Event: event})
	}
	if event := orderedReceive(t, dropped); event != "1" {
		t.Fatalf("dropped event %q, want the oldest waiting one", event)
	}
	release()
	if err := flush.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	orderedEvents(t, arrivals, "0", "2", "3")
}

func TestQueueFullCallbackCanEnqueue(t *testing.T) {
	// More messages than the client's channel holds
	const size = 150
	blocked, release := gate()
	var requeued atomic.Int32
	done := make(chan struct{})
	var cli Client
	cli, _ = newFlushClient(t, Config{
		BatchSize:             size,
		maxConcurrentRequests: 1,
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			<-blocked
			return testTransportOK.RoundTrip(req)
		}),
		Callback: testCallback{nil, func(msg Message, err error) {
			if errors.Is(err, ErrTooManyRequests) && requeued.Load() < size {
				if err := cli.Enqueue(msg); err != nil {
					t.Error(err)
				}
				if requeued.Add(1) == size {
					close(done)
				}
			}
		}},
	})
	for index := 0; index < 2*size; index++ {
		orderedEnqueue(t, cli, Track{UserId: "user", Event: strconv.Itoa(index)})
	}
	orderedReceive(t, done)
	release()
	cli.Close()
}

func TestQueueFullCallbackEnqueueDuringClose(t *testing.T) {
	blocked, release := gate()
	results := make(chan error, 10)
	var accepted, reported atomic.Int32
	var cli Client
	cli, _ = newFlushClient(t, Config{
		BatchSize:             1,
		maxConcurrentRequests: 1,
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			<-blocked
			return testTransportOK.RoundTrip(req)
		}),
		Callback: testCallback{
			func(Message) { reported.Add(1) },
			func(msg Message, err error) {
				reported.Add(1)
				if errors.Is(err, ErrTooManyRequests) && msg.(Track).Event != "again" {
					<-cli.(*client).quit
					err := cli.Enqueue(Track{UserId: "user", Event: "again"})
					if err == nil {
						accepted.Add(1)
					}
					results <- err
				}
			},
		},
	})
	for index := 0; index < 10; index++ {
		orderedEnqueue(t, cli, Track{UserId: "user", Event: strconv.Itoa(index)})
		accepted.Add(1)
	}
	closed := make(chan error, 1)
	go func() { closed <- cli.Close() }()
	for index := 0; index < 9; index++ {
		if err := orderedReceive(t, results); err != nil && !errors.Is(err, ErrClosed) {
			t.Errorf("Enqueue during Close: %v", err)
		}
	}
	release()
	if err := orderedReceive(t, closed); err != nil {
		t.Fatal(err)
	}
	if accepted.Load() != reported.Load() {
		t.Errorf("accepted %d events but reported %d", accepted.Load(), reported.Load())
	}
}

func TestOrderedDeliveryWaitingBatchKeepsPayload(t *testing.T) {
	arrivals := make(chan Track, 2)
	cli, flush := newFlushClient(t, Config{
		BatchSize:        1,
		DisableGzip:      true,
		maxRetryDuration: 100 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return time.Minute },
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			track := orderedTracks(t, req)[0]
			arrivals <- track
			if track.Event == "held" {
				return deliveryResponse(req, 503, "busy")
			}
			return testTransportOK.RoundTrip(req)
		}),
	})
	shared := Properties{"value": "original"}
	for _, event := range []string{"held", "waiting"} {
		orderedEnqueue(t, cli, Track{UserId: "user", Event: event, Properties: shared})
	}
	if err := flush.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	shared["value"] = "changed"
	cli.Close()
	for _, event := range []string{"held", "waiting"} {
		track := orderedReceive(t, arrivals)
		if track.Event != event || track.Properties["value"] != "original" {
			t.Errorf("sent %q with value %q, want %q with the original value", track.Event, track.Properties["value"], event)
		}
		if !track.SentAt.After(track.OriginalTimestamp) {
			t.Errorf("event %q has sentAt %v, want it after %v", event, track.SentAt, track.OriginalTimestamp)
		}
	}
}
