package analytics

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// A delivery lives until all messages from one queued batch have a final
// outcome. Flush observes this state without taking ownership of the retries.
type delivery struct {
	mu      sync.Mutex
	changed chan struct{}
	done    bool
	nodes   map[*nodeDelivery]struct{}
	// Each retained callback runs after the previous report. Final callbacks
	// join the same sequence before notifying the application.
	reportsDone <-chan struct{}
}

type retryHistory struct {
	started           time.Time
	attempts, resizes int
	lastErr           error
}

type nodeDelivery struct {
	msgs []message
	// Flush reads these fields under delivery.mu. The sender owns its working
	// copy of the retry history and publishes each completed failure here.
	failure  retryHistory
	retryAt  time.Time
	reported int
}

func newDelivery() *delivery {
	return &delivery{nodes: make(map[*nodeDelivery]struct{}), changed: make(chan struct{})}
}

// signal wakes all callers observing this delivery. Caller holds d.mu.
func (d *delivery) signal() {
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *delivery) finish() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.done = true
	d.signal()
}

func (d *delivery) wait(wait context.Context, deadline time.Time) {
	for {
		d.mu.Lock()
		deferred := len(d.nodes) > 0
		for n := range d.nodes {
			if n.retryAt.Before(deadline) {
				deferred = false
				break
			}
		}
		ready, changed := d.done || deferred, d.changed
		d.mu.Unlock()
		if ready {
			return
		}
		select {
		case <-changed:
		case <-wait.Done():
			return
		}
	}
}

func (d *delivery) reportRetained(c *client) <-chan struct{} {
	type report struct {
		msgs []message
		err  DeliveryError
	}
	var reports []report
	d.mu.Lock()
	previous := d.reportsDone
	for n := range d.nodes {
		h := n.failure
		if h.lastErr != nil && h.attempts > n.reported {
			n.reported = h.attempts
			reports = append(reports, report{n.msgs, newDeliveryError(DeliveryRetrying, h.lastErr, h.attempts, h.started)})
		}
	}
	if len(reports) == 0 {
		d.mu.Unlock()
		return previous
	}
	done := make(chan struct{})
	d.reportsDone = done
	d.mu.Unlock()

	// Hand off to the callback goroutine before releasing Flush. A slow
	// callback must not hold the caller beyond its deadline.
	started := make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		if previous != nil {
			<-previous
		}
		for _, r := range reports {
			c.notifyFailure(r.msgs, r.err)
		}
	}()
	<-started
	return done
}

func (d *delivery) schedule(n *nodeDelivery, h retryHistory, next time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n.failure, n.retryAt = h, next
	d.signal()
}

func (d *delivery) complete(c *client, n *nodeDelivery, err error) {
	// Clear the retained state before invoking user code. The node stays
	// active until its callback returns or the Flush deadline expires.
	d.mu.Lock()
	n.failure, n.retryAt = retryHistory{}, time.Time{}
	previous := d.reportsDone
	d.signal()
	d.mu.Unlock()
	if previous != nil {
		<-previous
	}
	if err == nil {
		c.notifySuccess(n.msgs)
	} else {
		c.notifyFailure(n.msgs, err)
	}
	d.mu.Lock()
	delete(d.nodes, n)
	d.signal()
	d.mu.Unlock()
}

func (c *client) sendBatch(d *delivery, msgs []message) {
	valid := msgs[:0]
	ts := c.now()
	for i := range msgs {
		if err := msgs[i].setSentAt(ts); err != nil {
			c.notifyFailure(msgs[i:i+1], newDeliveryError(DeliveryTerminal, err, 0, time.Time{}))
			continue
		}
		valid = append(valid, msgs[i])
	}
	c.route(d, nil, valid, retryHistory{})
}

// A topology change can split a failed batch. Every child inherits the
// attempts and start time for its own messages.
func (c *client) route(d *delivery, parent *nodeDelivery, msgs []message, h retryHistory) {
	total := int(c.totalNodes.Load())
	payload := c.getNodePayload(msgs, total)
	nodes := make(map[int]*nodeDelivery, len(payload))
	d.mu.Lock()
	for k, b := range payload {
		n := &nodeDelivery{msgs: b, failure: h}
		if parent != nil {
			n.reported = parent.reported
		}
		nodes[k] = n
		d.nodes[n] = struct{}{}
	}
	delete(d.nodes, parent)
	d.signal()
	d.mu.Unlock()
	var wg sync.WaitGroup
	for k, n := range nodes {
		wg.Add(1)
		go func(k int, n *nodeDelivery) {
			defer wg.Done()
			defer c.recoverSendPanic()
			c.sendNode(d, n, k, total, h)
		}(k, n)
	}
	wg.Wait()
}

func (c *client) attemptContext(h retryHistory) (context.Context, context.CancelFunc) {
	limit := h.started.Add(c.maxElapsedTime)
	foreground := h.started.Add(c.maxRetryDuration)
	if time.Now().Before(foreground) {
		if foreground.Before(limit) {
			limit = foreground
		}
		return context.WithDeadline(context.Background(), limit)
	}
	return c.backgroundAttemptContext(limit)
}

// A slot wait or stale routing snapshot does not consume an HTTP attempt.
func (c *client) post(h *retryHistory, body []byte, k, total int) (bool, error) {
	ctx := context.Background()
	if !h.started.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = c.attemptContext(*h)
		defer cancel()
	}
	if err := c.acquireRequestSlot(ctx); err != nil {
		return false, err
	}
	defer func() { <-c.requestSlots }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if int(c.totalNodes.Load()) != total {
		return false, errNodeCountChanged
	}
	if h.started.IsZero() {
		h.started = time.Now()
		var cancel context.CancelFunc
		ctx, cancel = c.attemptContext(*h)
		defer cancel()
	}
	h.attempts++
	return true, c.upload(ctx, body, k, total)
}

func (c *client) sendNode(d *delivery, n *nodeDelivery, k, total int, h retryHistory) {
	const maxAttempts = 10
	fail := func(kind DeliveryKind, err error) {
		c.errorf("%d messages dropped after %d attempts (%s): %v", len(n.msgs), h.attempts, kind, err)
		d.complete(c, n, newDeliveryError(kind, err, h.attempts, h.started))
	}
	body, err := c.getMarshalled(n.msgs)
	if err != nil {
		fail(DeliveryTerminal, err)
		return
	}
	for {
		if !h.started.IsZero() && time.Since(h.started) >= c.maxElapsedTime {
			if h.lastErr == nil {
				h.lastErr = context.DeadlineExceeded
			}
			fail(DeliveryRetryExhausted, h.lastErr)
			return
		}
		started, err := c.post(&h, body, k, total)
		if errors.Is(err, errNodeCountChanged) {
			c.route(d, n, n.msgs, h)
			return
		}
		if err == nil {
			d.complete(c, n, nil)
			return
		}
		// A slot wait never overwrites the result of a real HTTP attempt.
		if started || h.lastErr == nil {
			h.lastErr = err
		}
		var api APIError
		resize := errors.As(err, &api) && api.StatusCode == http.StatusUnavailableForLegalReasons
		if !resize && !isRetryableError(err) {
			fail(DeliveryTerminal, err)
			return
		}
		limit := h.started.Add(c.maxElapsedTime)
		if h.attempts >= maxAttempts || !time.Now().Before(limit) {
			fail(DeliveryRetryExhausted, h.lastErr)
			return
		}
		var delay time.Duration
		if resize {
			delay = time.Duration(h.resizes) * 5 * time.Second
			h.resizes++
		} else if started {
			delay = c.RetryAfter(h.attempts - 1)
		}
		next := time.Now().Add(delay)
		if !next.Before(limit) {
			fail(DeliveryRetryExhausted, h.lastErr)
			return
		}
		d.schedule(n, h, next)
		// Close drains the queue and permits immediate 451 discovery. A delayed
		// retry, including one previously reported as retained, ends on Close.
		if delay > 0 {
			timer := time.NewTimer(time.Until(next))
			select {
			case <-timer.C:
			case <-c.quit:
				timer.Stop()
			}
		}
		if c.isClosing() && !(resize && delay == 0 && time.Since(h.started) < c.maxRetryDuration) {
			fail(DeliveryTerminal, h.lastErr)
			return
		}
		d.schedule(n, h, time.Time{})
		if resize {
			c.refreshNodeCount(h)
			c.route(d, n, n.msgs, h)
			return
		}
	}
}

func (c *client) refreshNodeCount(h retryHistory) {
	ctx, cancel := c.attemptContext(h)
	defer cancel()
	c.setNodeCount(ctx)
}
