package analytics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grafana/jsonparser"
)

// Version of the client.
const Version = "4.5.2" // x-release-please-version

// This interface is the main API exposed by the analytics package.
// Values that satisfy this interface are returned by the client constructors
// provided by the package and provide a way to send messages via the HTTP API.
type Client interface {
	io.Closer

	// Queues a message to be sent by the client when the conditions for a batch
	// upload are met.
	// This is the main method you'll be using, a typical flow would look like
	// this:
	//
	//	client, err := analytics.New(writeKey, dataPlaneUrl)
	//	...
	//	client.Enqueue(analytics.Track{ ... })
	//	...
	//	client.Close()
	//
	// The method returns an error if the message could not be queued, which
	// happens if the client was already closed at the time the method was
	// called or if the message was malformed.
	Enqueue(Message) error

	// Flush sends queued messages without closing the client. It blocks until
	// those sends finish, successfully or after their retry cycle, or until
	// ctx is done.
	Flush(context.Context) error
}

type client struct {
	Config
	key string

	// This channel is where the `Enqueue` method writes messages so they can be
	// picked up and pushed by the backend goroutine taking care of applying the
	// batching rules.
	msgs chan Message

	// These two channels are used to synchronize the client shutting down when
	// `Close` is called.
	// The first channel is closed to signal the backend goroutine that it has
	// to stop, then the second one is closed by the backend goroutine to signal
	// that it has finished flushing all queued messages.
	quit         chan struct{}
	shutdown     chan struct{}
	totalNodes   atomic.Int64
	requestSlots chan struct{}

	// Flush sends a reply channel here; the backend goroutine answers with a
	// channel closed once every send started before the request has finished.
	flushes chan chan (<-chan struct{})

	// Sends started since the last flush request. Owned by the loop goroutine.
	inflight *sync.WaitGroup

	// This HTTP client is used to send requests to the backend, it uses the
	// HTTP transport provided in the configuration.
	http http.Client
}

// Instantiate a new client that uses the write key and data plane URL passed
// as arguments to send messages to the backend.
// The client is created with the default configuration.
// Returns an error if dataPlaneUrl is empty or invalid.
func New(writeKey string, dataPlaneUrl string) (Client, error) {
	return NewWithConfig(writeKey, Config{
		DataPlaneUrl: dataPlaneUrl,
	})
}

// Instantiate a new client that uses the write key and configuration passed as
// arguments to send messages to the backend.
// The function will return an error if the configuration contained impossible
// values (like a negative flush interval for example).
// When the function returns an error the returned client will always be nil.
func NewWithConfig(writeKey string, config Config) (cli Client, err error) {
	if err = config.validate(); err != nil {
		return
	}

	config = makeConfig(config)
	c := &client{
		Config:       config,
		requestSlots: make(chan struct{}, config.maxConcurrentRequests),
		key:          writeKey,
		msgs:         make(chan Message, 100),
		quit:         make(chan struct{}),
		shutdown:     make(chan struct{}),
		flushes:      make(chan chan (<-chan struct{})),
		http:         makeHttpClient(config.Transport),
	}
	c.totalNodes.Store(1)

	go c.loop()

	cli = c
	return
}

func makeHttpClient(transport http.RoundTripper) http.Client {
	httpClient := http.Client{
		Transport: transport,
	}
	if supportsTimeout(transport) {
		httpClient.Timeout = 10 * time.Second
	}
	return httpClient
}

func makeAnonymousId(anonymousId string) string {
	if anonymousId == "" {
		return uid()
	} else {
		return anonymousId
	}
}

func dereferenceMessage(msg Message) Message {
	switch m := msg.(type) {
	case *Alias:
		if m == nil {
			return nil
		}

		return *m
	case *Group:
		if m == nil {
			return nil
		}

		return *m
	case *Identify:
		if m == nil {
			return nil
		}

		return *m
	case *Page:
		if m == nil {
			return nil
		}

		return *m
	case *Screen:
		if m == nil {
			return nil
		}

		return *m
	case *Track:
		if m == nil {
			return nil
		}

		return *m
	}

	return msg
}

func (c *client) Enqueue(msg Message) (err error) {
	msg = dereferenceMessage(msg)
	if msg == nil {
		return fmt.Errorf("messages with custom types cannot be enqueued: %T", msg)
	}
	original := msg
	if c.BeforeEnqueue == nil {
		if err = msg.Validate(); err != nil {
			return
		}
	}

	id := c.uid()
	ts := c.now()

	switch m := msg.(type) {
	case Alias:
		m.Type = "alias"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	case Group:
		m.Type = "group"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
		m.AnonymousId = makeAnonymousId(m.AnonymousId)
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	case Identify:
		m.Type = "identify"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	case Page:
		m.Type = "page"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
		m.AnonymousId = makeAnonymousId(m.AnonymousId)
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	case Screen:
		m.Type = "screen"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
		m.AnonymousId = makeAnonymousId(m.AnonymousId)
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	case Track:
		m.Type = "track"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
		m.AnonymousId = makeAnonymousId(m.AnonymousId)
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	default:
		err = fmt.Errorf("messages with custom types cannot be enqueued: %T", msg)
		return
	}

	if c.BeforeEnqueue != nil {
		// A closed client must not run the hook; a drop would hide ErrClosed
		select {
		case <-c.quit:
			return ErrClosed
		default:
		}
		if msg, err = c.beforeEnqueue(msg, original); err != nil || msg == nil {
			return
		}
	}

	defer func() {
		// When the `msgs` channel is closed writing to it will trigger a panic.
		// To avoid letting the panic propagate to the caller we recover from it
		// and instead report that the client has been closed and shouldn't be
		// used anymore.
		if recover() != nil {
			err = ErrClosed
		}
	}()

	c.msgs <- msg
	return
}

// Close and flush metrics.
func (c *client) Close() (err error) {
	defer func() {
		// Always recover, a panic could be raised if `c`.quit was closed which
		// means the method was called more than once.
		if recover() != nil {
			err = ErrClosed
		}
	}()
	close(c.quit)
	<-c.shutdown
	return
}

// Flush sends every message whose Enqueue call returned before Flush was
// called, including a partially filled batch, without closing the client. It
// blocks until those sends finish, successfully or after their final retry,
// and returns nil. Messages enqueued concurrently with Flush may or may not be
// included.
//
// If ctx is done first, Flush returns ctx.Err() and the sends carry on in the
// background. It returns ErrClosed if the client was closed before the call.
// Flush is safe to call concurrently with Enqueue and with other Flush calls.
func (c *client) Flush(ctx context.Context) error {
	select {
	case <-c.quit:
		return ErrClosed
	default:
	}

	reply := make(chan (<-chan struct{}), 1)
	select {
	case c.flushes <- reply:
	case <-c.quit:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}

	// The loop answers as soon as it takes the request.
	done := <-reply
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Asychronously send a batched requests.
func (c *client) sendAsync(msgs []message, wg *sync.WaitGroup, ex *executor) {
	wg.Add(1)
	inflight := c.inflight
	inflight.Add(1)
	var flushOnce sync.Once
	releaseFlush := func() { flushOnce.Do(inflight.Done) }

	if !ex.do(func() {
		defer wg.Done()
		defer releaseFlush()
		defer func() {
			// In case a bug is introduced in the send function that triggers
			// a panic, we don't want this to ever crash the application so we
			// catch it here and log it instead.
			if err := recover(); err != nil {
				c.errorf("panic - %s", err)
			}
		}()
		c.send(msgs, 0, releaseFlush)
	}) {
		wg.Done()
		releaseFlush()
		c.errorf("sending messages failed - %s", ErrTooManyRequests)
		c.notifyFailure(msgs, ErrTooManyRequests)
	}
}

// Split based on Anonymous ID
func (c *client) getNodePayload(msgs []message, totalNodes int) map[int][]message {
	nodePayload := make(map[int][]message)
	for _, msg := range msgs {
		userID, err := jsonparser.GetString(msg.json, "userId")
		if err != nil && !errors.Is(err, jsonparser.KeyPathNotFoundError) {
			c.errorf("failed to parse message payload: %v", err)
			continue
		}
		anonymousID, err := jsonparser.GetString(msg.json, "anonymousId")
		if err != nil && !errors.Is(err, jsonparser.KeyPathNotFoundError) {
			c.errorf("failed to parse message payload: %v", err)
			continue
		}
		rudderId := userID + ":" + anonymousID
		hashInt := crc32.ChecksumIEEE([]byte(rudderId))
		node := int(uint64(hashInt) % uint64(totalNodes))
		nodePayload[node] = append(nodePayload[node], msg)
	}
	return nodePayload
}

/*
In the nodepayload , we have sent the payloads till the nodeValue k,
So we get the payloads for remaining nodes to recompuute the nodePayload
based on the new targetNodes
*/
func (c *client) getRevisedMsgs(nodePayload map[int][]message, startFrom int) []message {
	msgs := make([]message, 0)
	for k, v := range nodePayload {
		if k >= startFrom {
			msgs = append(msgs, v...)
		}
	}
	return msgs
}

func (c *client) setNodeCount(ctx context.Context) {
	const attempts = 10
	for i := 0; i < attempts; i++ {
		if ctx.Err() != nil {
			return
		}
		if i != 0 {
			timer := time.NewTimer(200 * time.Millisecond)
			// Stop only when ctx ends. Background callers cancel ctx on Close; the
			// foreground drain keeps retrying until its own deadline.
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
		nodeCount, err := c.clusterNodeCount(ctx)
		if err != nil {
			c.errorf("fetching clusterInfo attempt #%d failed: %v", i+1, err)
			continue
		}
		if nodeCount <= 0 {
			c.errorf("clusterInfo attempt #%d returned a nonpositive nodeCount, ignoring it", i+1)
			continue
		}
		c.totalNodes.Store(int64(nodeCount))
		return
	}
}

// One batch can send to several nodes. Count requests across all batches,
// including cluster discovery, and release the slot before sleeping or retrying.
func (c *client) acquireRequestSlot(ctx context.Context) error {
	select {
	case c.requestSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *client) clusterNodeCount(ctx context.Context) (int, error) {
	if err := c.acquireRequestSlot(ctx); err != nil {
		return 0, err
	}
	defer func() { <-c.requestSlots }()
	url := c.Endpoint + "/cluster-info"
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, fmt.Errorf("creating request - %w", err)
	}

	req.Header.Add("User-Agent", "analytics-go (version: "+Version+")")
	req.SetBasicAuth(c.key, "")

	res, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("sending request - %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("got response code %s", res.Status)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, fmt.Errorf("failed to read cluster-info response: %w", err)
	}
	nodeCount, err := jsonparser.GetInt(body, "nodeCount")
	if err != nil {
		return 0, fmt.Errorf("failed to parse cluster-info response: %w", err)
	}
	return int(nodeCount), nil
}

func (c *client) getMarshalled(msgs []message) ([]byte, error) {
	nodeBatch, err := json.Marshal(batch{
		Messages: msgs,
	})
	return nodeBatch, err
}

func (c *client) isClosing() bool {
	select {
	case <-c.quit:
		return true
	default:
		return false
	}
}

func (c *client) backgroundAttemptContext(deadline time.Time) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	stop := make(chan struct{})
	go func() {
		select {
		case <-c.quit:
			cancel()
		case <-stop:
		}
	}()
	return ctx, func() {
		close(stop)
		cancel()
	}
}

// uploadBackground runs one background attempt. The deferred cancel releases
// the attempt's Close watcher even if the transport panics.
func (c *client) uploadBackground(b []byte, targetNode, totalNodes int) error {
	ctx, cancel := c.backgroundAttemptContext(time.Now().Add(c.maxRetryDuration))
	defer cancel()
	return c.upload(ctx, b, targetNode, totalNodes)
}

func (c *client) refreshNodeCountBackground() {
	ctx, cancel := c.backgroundAttemptContext(time.Now().Add(c.maxRetryDuration))
	defer cancel()
	c.setNodeCount(ctx)
}

type deferredNodeRetry struct {
	msgs               []message
	nextAttempt        int
	delay              time.Duration
	retryAttempt       int
	refreshClusterInfo bool
}

// Send batch request.
func (c *client) send(msgs []message, retryAttempt int, releaseFlush func()) {
	deferred := c.sendForeground(msgs, retryAttempt, 0, time.Now().Add(c.maxRetryDuration), nil)
	if releaseFlush != nil {
		releaseFlush()
	}
	if len(deferred) == 0 || c.isClosing() {
		return
	}
	c.sendDeferredBackground(deferred)
}

func (c *client) sendForeground(msgs []message, retryAttempt, startAttempt int, deadline time.Time, lastErr error) []deferredNodeRetry {
	ts := c.now()
	for i := range msgs {
		err := msgs[i].setSentAt(ts)
		if err != nil {
			c.errorf("%s - %v", err, msgs[i].msg)
			c.notifyFailure([]message{msgs[i]}, err)
		}
	}

	totalNodes := int(c.totalNodes.Load())
	nodePayload := c.getNodePayload(msgs, totalNodes)
	if len(nodePayload) == 1 {
		for k, b := range nodePayload {
			return c.sendNodeForeground(k, totalNodes, b, retryAttempt, startAttempt, deadline, lastErr)
		}
	}

	// Send to every node at the same time. A slow or failing node must not use up
	// the shared foreground deadline before another node gets its first attempt.
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		deferred []deferredNodeRetry
	)
	for k, b := range nodePayload {
		wg.Add(1)
		go func(k int, b []message) {
			defer wg.Done()
			defer func() {
				if err := recover(); err != nil {
					c.errorf("panic - %s", err)
				}
			}()
			more := c.sendNodeForeground(k, totalNodes, b, retryAttempt, startAttempt, deadline, lastErr)
			if len(more) > 0 {
				mu.Lock()
				deferred = append(deferred, more...)
				mu.Unlock()
			}
		}(k, b)
	}
	wg.Wait()
	return deferred
}

// sendNodeForeground sends one node's messages until they succeed, fail
// permanently, or the foreground deadline ends the retry cycle. It returns the
// work to continue in the background.
func (c *client) sendNodeForeground(k, totalNodes int, b []message, retryAttempt, startAttempt int, deadline time.Time, lastErr error) []deferredNodeRetry {
	const attempts = 10

	// endCycle reports the last attempt's error, so a timer that wakes just past
	// the deadline still gives the callback the server's details.
	endCycle := func(nextAttempt int, delay time.Duration) []deferredNodeRetry {
		err := lastErr
		if err == nil {
			err = context.DeadlineExceeded
		}
		c.errorf("%d messages failed foreground retry cycle after %d attempts: %s", len(b), nextAttempt, err)
		c.notifyFailure(b, err)
		if c.isClosing() {
			return nil
		}
		return []deferredNodeRetry{{
			msgs:         b,
			nextAttempt:  nextAttempt,
			delay:        delay,
			retryAttempt: retryAttempt,
		}}
	}

	for i := startAttempt; i < attempts; i++ {
		if time.Until(deadline) <= 0 {
			return endCycle(i, 0)
		}

		marshalB, err := c.getMarshalled(b)
		if err != nil {
			c.errorf("marshalling messages - %s", err)
			c.notifyFailure(b, err)
			return nil
		}

		attemptCtx, cancel := context.WithDeadline(context.Background(), deadline)
		err = c.upload(attemptCtx, marshalB, k, totalNodes)
		cancel()
		if errors.Is(err, errNodeCountChanged) {
			return c.sendForeground(b, retryAttempt, i, deadline, lastErr)
		}
		if err == nil {
			c.notifySuccess(b)
			return nil
		}
		lastErr = err

		var apiErr APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnavailableForLegalReasons {
			/*In case we have a scaleup/scaledown in the kubernetes nodes, We would recieve a status code of 451 from the Proxy server
			We would then reset the node count by making a call to configure-info end point, then regenerate the payload at a node level
			for this node's messages and then recursively call the send function with the updated payload.
			*/
			const maxSleepTime = 300 * time.Second
			sleepTimeOut := time.Duration(retryAttempt*5) * time.Second
			if sleepTimeOut > maxSleepTime {
				sleepTimeOut = maxSleepTime
			}
			remaining := time.Until(deadline)
			if remaining <= 0 || sleepTimeOut >= remaining {
				c.errorf("%d messages failed foreground retry cycle after HTTP 451: %s", len(b), err)
				c.notifyFailure(b, err)
				if c.isClosing() {
					return nil
				}
				return []deferredNodeRetry{{
					msgs:               b,
					nextAttempt:        0,
					delay:              sleepTimeOut,
					retryAttempt:       retryAttempt + 1,
					refreshClusterInfo: true,
				}}
			}
			if sleepTimeOut > 0 {
				c.debugf("Retrying in %d seconds", int(sleepTimeOut.Seconds()))
				timer := time.NewTimer(sleepTimeOut)
				select {
				case <-timer.C:
				case <-c.quit:
					timer.Stop()
					c.errorf("%d messages dropped because they failed to be sent and the client was closed", len(b))
					c.notifyFailure(b, err)
					return nil
				}
			}
			// Cluster discovery keeps retrying until the foreground deadline, also
			// while Close drains the queue, so a recoverable routing change is not lost.
			refreshCtx, refreshCancel := context.WithDeadline(context.Background(), deadline)
			c.setNodeCount(refreshCtx)
			refreshCancel()
			if time.Until(deadline) <= 0 {
				c.errorf("%d messages failed foreground retry cycle during cluster-info refresh: %s", len(b), err)
				c.notifyFailure(b, err)
				if c.isClosing() {
					return nil
				}
				return []deferredNodeRetry{{
					msgs:         b,
					nextAttempt:  0,
					delay:        0,
					retryAttempt: retryAttempt + 1,
				}}
			}
			return c.sendForeground(b, retryAttempt+1, 0, deadline, err)
		}

		if !isRetryableError(err) {
			c.errorf("%d messages dropped due to non-retryable error: %s", len(b), err)
			c.notifyFailure(b, err)
			return nil
		}

		if i == attempts-1 {
			c.errorf("%d messages dropped because they failed to be sent after %d attempts", len(b), attempts)
			c.notifyFailure(b, err)
			return nil
		}

		delay := c.RetryAfter(i)
		remaining := time.Until(deadline)
		if remaining <= 0 || delay >= remaining {
			return endCycle(i+1, delay)
		}

		// Wait for either a retry timeout or the client to be closed.
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-c.quit:
			timer.Stop()
			c.errorf("%d messages dropped because they failed to be sent and the client was closed", len(b))
			c.notifyFailure(b, err)
			return nil
		}
	}
	return nil
}

func (c *client) sendDeferredBackground(deferred []deferredNodeRetry) {
	for _, item := range deferred {
		if c.isClosing() {
			return
		}
		if item.delay > 0 {
			timer := time.NewTimer(item.delay)
			select {
			case <-timer.C:
			case <-c.quit:
				timer.Stop()
				c.errorf("%d messages dropped because they failed to be sent and the client was closed", len(item.msgs))
				return
			}
		}
		if item.refreshClusterInfo {
			c.refreshNodeCountBackground()
			if c.isClosing() {
				return
			}
		}
		c.sendBackground(item.msgs, item.retryAttempt, item.nextAttempt)
	}
}

func (c *client) sendBackground(msgs []message, retryAttempt int, startAttempt int) {
	const attempts = 10

	ts := c.now()
	for i := range msgs {
		err := msgs[i].setSentAt(ts)
		if err != nil {
			c.errorf("%s - %v", err, msgs[i].msg)
			c.notifyFailure([]message{msgs[i]}, err)
		}
	}

	totalNodes := int(c.totalNodes.Load())
	nodePayload := c.getNodePayload(msgs, totalNodes)
	keys := make([]int, 0, len(nodePayload))
	for k := range nodePayload {
		keys = append(keys, k)
	}
	sort.Ints(keys)

	for _, k := range keys {
		b := nodePayload[k]
		for i := startAttempt; i < attempts; i++ {
			if c.isClosing() {
				return
			}
			marshalB, err := c.getMarshalled(b)
			if err != nil {
				c.errorf("marshalling messages - %s", err)
				c.notifyFailure(b, err)
				break
			}

			err = c.uploadBackground(marshalB, k, totalNodes)
			if errors.Is(err, errNodeCountChanged) {
				c.sendBackground(b, retryAttempt, i)
				break
			}
			if err == nil {
				c.notifySuccess(b)
				break
			}

			var apiErr APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnavailableForLegalReasons {
				const maxSleepTime = 300 * time.Second
				sleepTimeOut := time.Duration(retryAttempt*5) * time.Second
				if sleepTimeOut > maxSleepTime {
					sleepTimeOut = maxSleepTime
				}
				if sleepTimeOut > 0 {
					c.debugf("Retrying in %d seconds", int(sleepTimeOut.Seconds()))
					timer := time.NewTimer(sleepTimeOut)
					select {
					case <-timer.C:
					case <-c.quit:
						timer.Stop()
						c.errorf("%d messages dropped because they failed to be sent and the client was closed", len(b))
						return
					}
				}
				c.refreshNodeCountBackground()
				if c.isClosing() {
					return
				}
				newMsgs := c.getRevisedMsgs(nodePayload, k)
				c.sendBackground(newMsgs, retryAttempt+1, 0)
				return
			}

			if !isRetryableError(err) {
				c.errorf("%d messages dropped due to non-retryable error: %s", len(b), err)
				c.notifyFailure(b, err)
				break
			}

			if i == attempts-1 {
				c.errorf("%d messages dropped because they failed to be sent after %d attempts", len(b), attempts)
				c.notifyFailure(b, err)
				break
			}

			delay := c.RetryAfter(i)
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-c.quit:
				timer.Stop()
				c.errorf("%d messages dropped because they failed to be sent and the client was closed", len(b))
				return
			}
		}
	}
}

func isRetryableError(err error) bool {
	var apiErr APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusTooManyRequests ||
			apiErr.StatusCode == http.StatusRequestTimeout ||
			(apiErr.StatusCode >= 500 && apiErr.StatusCode < 600)
	}
	return true
}

var errNodeCountChanged = errors.New("cluster node count changed")

// Upload with the same routing snapshot that grouped the messages.
func (c *client) upload(ctx context.Context, b []byte, targetNode, totalNodes int) error {
	if err := c.acquireRequestSlot(ctx); err != nil {
		return err
	}
	defer func() { <-c.requestSlots }()
	if int(c.totalNodes.Load()) != totalNodes {
		return errNodeCountChanged
	}
	url := c.Endpoint + "/v1/batch"
	var (
		req      *http.Request
		reqError error
	)
	if !c.Config.DisableGzip {
		gzipPayload := func(data []byte) (io.Reader, error) {
			var b bytes.Buffer
			gz, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
			if err != nil {
				return nil, err
			}
			if _, err := gz.Write(data); err != nil {
				return nil, err
			}
			if err = gz.Close(); err != nil {
				return nil, err
			}
			return &b, nil
		}

		payload, err := gzipPayload(b)
		if err != nil {
			c.errorf("gzip payload - %s", err)
			return err
		}
		req, reqError = http.NewRequestWithContext(ctx, "POST", url, payload)
		if reqError == nil {
			req.Header.Add("Content-Encoding", "gzip")
		}
	} else {
		req, reqError = http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	}

	if reqError != nil {
		c.errorf("creating request - %s", reqError)
		return reqError
	}

	req.Header.Add("User-Agent", "analytics-go (version: "+Version+")")
	req.Header.Add("Content-Type", "application/json")
	req.Header.Add("Content-Length", strconv.Itoa(len(b)))
	if !c.NoProxySupport {
		req.Header.Add("RS-targetNode", strconv.Itoa(targetNode))
		req.Header.Add("RS-nodeCount", strconv.Itoa(totalNodes))
		req.Header.Add("RS-userAgent", "serverSDK")
	}
	req.SetBasicAuth(c.key, "")

	res, err := c.http.Do(req)
	if err != nil {
		c.errorf("sending request - %s", err)
		return err
	}

	defer res.Body.Close()
	return c.report(res)
}

// Report on response body.
func (c *client) report(res *http.Response) (err error) {
	var body []byte
	if res.StatusCode < 300 {
		c.debugf("response %s", res.Status)
		return
	}

	statusText := resolveStatusText(res.StatusCode, res.Status)
	body, err = io.ReadAll(res.Body)
	reason := extractServerReason(body)
	if err != nil {
		// Reason holds only text the server sent. The local read error stays in ReadErr.
		c.errorf("response %d %s - %s", res.StatusCode, statusText, err)
		return APIError{
			StatusCode: res.StatusCode,
			StatusText: statusText,
			Reason:     reason,
			ReadErr:    err,
		}
	}

	c.logf("response %d %s – %s", res.StatusCode, statusText, string(body))
	return APIError{
		StatusCode: res.StatusCode,
		StatusText: statusText,
		Reason:     reason,
	}
}

func resolveStatusText(statusCode int, rawStatus string) string {
	statusText := strings.TrimSpace(rawStatus)
	prefix := strconv.Itoa(statusCode)
	if strings.HasPrefix(statusText, prefix) {
		statusText = strings.TrimSpace(strings.TrimPrefix(statusText, prefix))
	}
	if statusText != "" {
		return statusText
	}
	return http.StatusText(statusCode)
}

func extractServerReason(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		for _, key := range []string{"error", "message", "detail", "reason"} {
			val, ok := parsed[key]
			if !ok || val == nil {
				continue
			}
			if str, ok := val.(string); ok {
				if s := strings.TrimSpace(str); s != "" {
					return s
				}
			} else if nested, ok := val.(map[string]interface{}); ok {
				if msg, ok := nested["message"].(string); ok {
					if s := strings.TrimSpace(msg); s != "" {
						return s
					}
				}
			}
		}
	}
	return trimmed
}

// Batch loop.
func (c *client) loop() {
	defer close(c.shutdown)

	wg := &sync.WaitGroup{}
	defer wg.Wait()

	tick := time.NewTicker(c.Interval)
	defer tick.Stop()

	ex := newExecutor(c.maxConcurrentRequests)
	defer ex.close()

	mq := messageQueue{
		maxBatchSize:  c.BatchSize,
		maxBatchBytes: c.maxBatchBytes(),
	}

	c.inflight = &sync.WaitGroup{}
	// Closed once all sends before the latest flush request have finished.
	flushed := make(chan struct{})
	close(flushed)

	for {
		select {
		case msg := <-c.msgs:
			c.push(&mq, msg, wg, ex)

		case <-tick.C:
			c.flush(&mq, wg, ex)

		case reply := <-c.flushes:
			// Every message enqueued before Flush was called is either already
			// pushed or among the first len(c.msgs) in the channel. Bounding the
			// drain keeps concurrent Enqueue calls from starving the loop.
			for n := len(c.msgs); n > 0; n-- {
				c.push(&mq, <-c.msgs, wg, ex)
			}
			c.flush(&mq, wg, ex)

			// Chain to the previous flush so this one also covers sends that
			// started before it and are still running.
			sends, prev, done := c.inflight, flushed, make(chan struct{})
			go func() {
				sends.Wait()
				<-prev
				close(done)
			}()
			c.inflight = &sync.WaitGroup{}
			flushed = done
			reply <- done

		case <-c.quit:
			c.debugf("exit requested – draining messages")

			// Drain the msg channel, we have to close it first so no more
			// messages can be pushed and otherwise the loop would never end.
			close(c.msgs)
			for msg := range c.msgs {
				c.push(&mq, msg, wg, ex)
			}

			c.flush(&mq, wg, ex)
			c.debugf("exit")
			return
		}
	}
}

func (c *client) push(q *messageQueue, m Message, wg *sync.WaitGroup, ex *executor) {
	var msg message
	var err error

	if msg, err = makeMessage(m, c.MaxMessageBytes); err != nil {
		c.errorf("%s - %v", err, m)
		c.notifyFailure([]message{{m, nil}}, err)
		return
	}

	c.debugf("buffer (%d/%d) %v", len(q.pending), c.BatchSize, m)

	if msgs := q.push(msg); msgs != nil {
		c.debugf("exceeded messages batch limit with batch of %d messages – flushing", len(msgs))
		c.sendAsync(msgs, wg, ex)
	}
}

func (c *client) flush(q *messageQueue, wg *sync.WaitGroup, ex *executor) {
	if msgs := q.flush(); msgs != nil {
		c.debugf("flushing %d messages", len(msgs))
		c.sendAsync(msgs, wg, ex)
	}
}

func (c *client) debugf(format string, args ...interface{}) {
	if c.Verbose {
		c.logf(format, args...)
	}
}

func (c *client) logf(format string, args ...interface{}) {
	c.Logger.Logf(format, args...)
}

func (c *client) errorf(format string, args ...interface{}) {
	c.Logger.Errorf(format, args...)
}

func (c *client) maxBatchBytes() int {
	b, _ := json.Marshal(batch{})
	return c.MaxBatchBytes - len(b)
}

func (c *client) notifySuccess(msgs []message) {
	if c.Callback != nil {
		for _, m := range msgs {
			c.Callback.Success(m.msg)
		}
	}
}

func (c *client) notifyFailure(msgs []message, err error) {
	if c.Callback != nil {
		for _, m := range msgs {
			c.Callback.Failure(m.msg, err)
		}
	}
}
