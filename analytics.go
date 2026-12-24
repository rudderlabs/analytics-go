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
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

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

	// Flush sends queued messages without closing the client. It waits up to 45 seconds
	// for delivery, or until ctx is done. If every remaining retry is scheduled
	// at or beyond the deadline, Flush may return early. A nil result means
	// the wait completed. Callback reports delivery outcomes.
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

	// Held for reading while Enqueue sends to msgs, and for writing to close it.
	sendMu sync.RWMutex

	// Batches in a row that hit a retryable failure while the client was
	// closing, and the last error. Only the ordered delivery goroutine uses them.
	closeFailures int
	closeErr      error

	// The loop snapshots pending deliveries after draining messages accepted before Flush.
	flushes   chan chan []*delivery
	pendingMu sync.Mutex
	pending   map[*delivery]uint64
	nextBatch uint64
	reports   reportQueue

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
		flushes:      make(chan chan []*delivery, 1),
		pending:      make(map[*delivery]uint64),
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

// isBlankId matches the gateway, which removes spaces and invisible characters
// from IDs and rejects the whole batch if an event has neither ID left.
func isBlankId(id string) bool {
	// Invisible characters that unicode.IsPrint reports as printable.
	const invisible = "\u034F\u115F\u1160\u17B4\u17B5\u2800\u3164\uFFA0"
	for _, r := range id {
		if r != ' ' && unicode.IsPrint(r) && !strings.ContainsRune(invisible, r) {
			return false
		}
	}
	return true
}

// addAnonymousId adds a random anonymousId only if both IDs are blank. The
// server orders events by anonymousId, falling back to userId, so a random one
// next to a userId would break that user's event order.
func addAnonymousId(msg Message) Message {
	add := func(anonymousId *string, userId string) {
		if isBlankId(*anonymousId) && isBlankId(userId) {
			*anonymousId = uid()
		}
	}
	switch m := msg.(type) {
	case Group:
		add(&m.AnonymousId, m.UserId)
		return m
	case Page:
		add(&m.AnonymousId, m.UserId)
		return m
	case Screen:
		add(&m.AnonymousId, m.UserId)
		return m
	case Track:
		add(&m.AnonymousId, m.UserId)
		return m
	}
	return msg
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
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	case Screen:
		m.Type = "screen"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
		m.Context = c.makeContext(m.Context)
		m.Channel = "server"
		msg = m

	case Track:
		m.Type = "track"
		m.MessageId = makeMessageId(m.MessageId, id)
		m.OriginalTimestamp = makeTimestamp(m.OriginalTimestamp, ts)
		m.SentAt = m.OriginalTimestamp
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
	msg = addAnonymousId(msg)

	// The loop closes msgs only after quit is closed and no send is in progress.
	c.sendMu.RLock()
	defer c.sendMu.RUnlock()
	if c.isClosing() {
		return ErrClosed
	}
	select {
	case c.msgs <- msg:
		return nil
	case <-c.quit:
		return ErrClosed
	}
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

// Flush sends messages accepted before the call, including partial batches.
// It waits up to 45 seconds. It can return earlier when every remaining retry
// is scheduled at or beyond the deadline. A nil return ends the wait. Use
// Callback to observe delivery. Before returning nil, Flush queues any new
// retained failure reports. The callback can run later. A caller deadline
// returns ctx.Err() and leaves the open client responsible for outstanding messages.
func (c *client) Flush(ctx context.Context) error {
	select {
	case <-c.quit:
		return ErrClosed
	default:
	}
	deadline := time.Now().Add(c.maxRetryDuration)
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	reply := make(chan []*delivery, 1)
	var pending []*delivery
	select {
	case c.flushes <- reply:
		select {
		case pending = <-reply:
		case <-c.quit:
			return ErrClosed
		case <-wait.Done():
			pending = c.pendingDeliveries()
		}
	case <-c.quit:
		return ErrClosed
	case <-wait.Done():
		pending = c.pendingDeliveries()
	}
	for _, d := range pending {
		if d.wait(wait, deadline) && !c.ParallelDelivery {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, d := range pending {
		d.reportRetained(c)
	}
	return ctx.Err()
}

func (c *client) pendingDeliveries() []*delivery {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	pending := make([]*delivery, 0, len(c.pending))
	for d := range c.pending {
		pending = append(pending, d)
	}
	sort.Slice(pending, func(left, right int) bool {
		return c.pending[pending[left]] < c.pending[pending[right]]
	})
	return pending
}

func (c *client) sendAsync(msgs []message, wg *sync.WaitGroup, ex *executor) {
	d := newDelivery()
	c.pendingMu.Lock()
	c.pending[d] = c.nextBatch
	c.nextBatch++
	c.pendingMu.Unlock()
	finish := func() {
		d.finish()
		c.pendingMu.Lock()
		delete(c.pending, d)
		c.pendingMu.Unlock()
		wg.Done()
	}

	drop := func() {
		c.errorf("sending messages failed - %s", ErrTooManyRequests)
		// Not on the client loop, or a callback that calls Enqueue can block it.
		go func() {
			defer finish()
			c.notifyFailure(msgs, newDeliveryError(DeliveryQueueFull, ErrTooManyRequests, 0, time.Time{}))
		}()
	}

	wg.Add(1)
	if !ex.do(task{drop: drop, run: func() {
		defer finish()
		defer c.recoverSendPanic()
		if c.ParallelDelivery {
			c.sendBatch(d, msgs)
			return
		}
		// One failure can be a blip. After two in a row, trying every waiting
		// batch could keep Close busy for a long time.
		if c.closeFailures == 2 {
			c.errorf("%d messages dropped after 0 attempts (%s): %v", len(msgs), DeliveryTerminal, c.closeErr)
			c.notifyFailure(msgs, newDeliveryError(DeliveryTerminal, c.closeErr, 0, time.Time{}))
			return
		}
		c.sendBatch(d, msgs)
		if d.retryErr != nil && c.isClosing() {
			c.closeFailures++
			c.closeErr = d.retryErr
		} else {
			c.closeFailures = 0
		}
	}}) {
		drop()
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
		// int64, because int(hashInt) can be negative on 32-bit builds
		node := int(int64(hashInt) % int64(totalNodes))
		nodePayload[node] = append(nodePayload[node], msg)
	}
	return nodePayload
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

func (c *client) getMarshalled(msgs []message, retry bool) ([]byte, error) {
	if retry {
		sentAt, err := c.now().MarshalJSON()
		if err != nil {
			return nil, err
		}
		// Retained callbacks can read msgs, and the application can edit its maps.
		patched := make([]message, len(msgs))
		for i, msg := range msgs {
			patched[i].json, err = jsonparser.Set(msg.json, sentAt, "sentAt")
			if err != nil {
				return nil, err
			}
		}
		msgs = patched
	}
	return json.Marshal(batch{Messages: msgs})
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
	const maxDiagnosticBytes = 64 << 10
	body, err = io.ReadAll(io.LimitReader(res.Body, maxDiagnosticBytes))
	reason := extractServerReason(body)
	apiErr := APIError{
		StatusCode: res.StatusCode,
		StatusText: statusText,
		Reason:     reason,
		ReadErr:    err,
		RetryAfter: parseRetryAfter(res.Header.Get("Retry-After")),
	}
	if err != nil {
		c.errorf("response %d %s - %s", res.StatusCode, statusText, err)
	} else {
		c.logf("response %d %s – %s", res.StatusCode, statusText, string(body))
	}
	return apiErr
}

func parseRetryAfter(header string) time.Duration {
	value := strings.TrimSpace(header)
	if value == "" || strings.Trim(value, "0123456789") != "" {
		return 0
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds > math.MaxInt64/int64(time.Second) {
		// A valid delay larger than a Duration exceeds the batch's lifetime.
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds) * time.Second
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
	// Join the callback worker after the delivery workers finish queuing reports.
	defer c.reports.worker.Wait()

	wg := &sync.WaitGroup{}
	defer wg.Wait()

	tick := time.NewTicker(c.Interval)
	defer tick.Stop()

	ex := newExecutor(c.maxConcurrentRequests, c.ParallelDelivery)
	defer ex.close()

	mq := messageQueue{
		maxBatchSize:  c.BatchSize,
		maxBatchBytes: c.maxBatchBytes(),
	}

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

			reply <- c.pendingDeliveries()

		case <-c.quit:
			c.debugf("exit requested – draining messages")

			// Drain the msg channel, we have to close it first so no more
			// messages can be pushed and otherwise the loop would never end.
			c.sendMu.Lock()
			close(c.msgs)
			c.sendMu.Unlock()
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
		kind := DeliveryTerminal
		if errors.Is(err, ErrMessageTooBig) {
			kind = DeliveryPayloadTooLarge
		}
		c.notifyFailure([]message{{m, nil}}, newDeliveryError(kind, err, 0, time.Time{}))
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

// A panic in application code must not stop sibling callbacks or delivery.
func (c *client) recoverSendPanic() {
	if v := recover(); v != nil {
		c.errorf("panic - %v", v)
	}
}

func (c *client) notifySuccess(msgs []message) {
	if c.Callback != nil {
		for _, m := range msgs {
			func() {
				defer c.recoverSendPanic()
				c.Callback.Success(m.msg)
			}()
		}
	}
}

func (c *client) notifyFailure(msgs []message, err error) {
	if c.Callback != nil {
		for _, m := range msgs {
			func() {
				defer c.recoverSendPanic()
				c.Callback.Failure(m.msg, err)
			}()
		}
	}
}
