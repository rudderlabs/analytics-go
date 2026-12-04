package analytics

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// APIError is returned to Callback.Failure when the RudderStack HTTP API
// responds with a non-2xx status code.
type APIError struct {
	// StatusCode is the numeric HTTP status code returned by the server.
	StatusCode int

	// StatusText is the HTTP status text (for example, "Unauthorized").
	StatusText string

	// Reason is the error message extracted from the server response body.
	Reason string

	// ReadErr is set if reading the HTTP error response body failed after the
	// status line was received.
	ReadErr error

	// RetryAfter is the minimum retry delay requested by the server, when present.
	RetryAfter time.Duration
}

func (e APIError) Unwrap() error {
	return e.ReadErr
}

func (e APIError) Error() string {
	statusText := strings.TrimSpace(e.StatusText)
	if statusText == "" {
		statusText = http.StatusText(e.StatusCode)
	}
	reason := strings.TrimSpace(e.Reason)
	if statusText != "" && reason != "" {
		return fmt.Sprintf("HTTP %d %s: %s", e.StatusCode, statusText, reason)
	}
	if statusText != "" {
		return fmt.Sprintf("HTTP %d %s", e.StatusCode, statusText)
	}
	if reason != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, reason)
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// Returned by the `NewWithConfig` function when the one of the configuration
// fields was set to an impossible value (like a negative duration).
type ConfigError struct {

	// A human-readable message explaining why the configuration field's value
	// is invalid.
	Reason string

	// The name of the configuration field that was carrying an invalid value.
	Field string

	// The value of the configuration field that caused the error.
	Value interface{}
}

func (e ConfigError) Error() string {
	return fmt.Sprintf("analytics.NewWithConfig: %s (analytics.Config.%s: %#v)", e.Reason, e.Field, e.Value)
}

// Instances of this type are used to represent errors returned when a field was
// no initialize properly in a structure passed as argument to one of the
// functions of this package.
type FieldError struct {

	// The human-readable representation of the type of structure that wasn't
	// initialized properly.
	Type string

	// The name of the field that wasn't properly initialized.
	Name string

	// The value of the field that wasn't properly initialized.
	Value interface{}
}

func (e FieldError) Error() string {
	return fmt.Sprintf("%s.%s: invalid field value: %#v", e.Type, e.Name, e.Value)
}

var (
	// This error is returned by methods of the `Client` interface when they are
	// called after the client was already closed.
	ErrClosed = errors.New("the client was already closed")

	// This error is used to notify the application that too many requests are
	// already being sent and no more messages can be accepted.
	ErrTooManyRequests = errors.New("too many requests are already in-flight")

	// This error is used to notify the client callbacks that a message send
	// failed because the JSON representation of a message exceeded the upper
	// limit.
	ErrMessageTooBig = errors.New("the message exceeds the maximum allowed size")
)

// DeliveryKind identifies what happened to a queued message.
type DeliveryKind string

const (
	DeliveryRetrying        DeliveryKind = "retrying"
	DeliveryRetryExhausted  DeliveryKind = "retry-exhausted"
	DeliveryTerminal        DeliveryKind = "terminal"
	DeliveryQueueFull       DeliveryKind = "queue-full"
	DeliveryPayloadTooLarge DeliveryKind = "payload-too-large"
)

// DeliveryError is passed to Failure. Attempts counts batch HTTP requests,
// including the original request. Elapsed includes retry delays and discovery.
type DeliveryError struct {
	Kind        DeliveryKind
	Final       bool
	RetryReason string
	Attempts    int
	Elapsed     time.Duration
	Err         error
}

func (e DeliveryError) Error() string { return e.Err.Error() }
func (e DeliveryError) Unwrap() error { return e.Err }

func newDeliveryError(kind DeliveryKind, err error, attempts int, start time.Time) DeliveryError {
	e := DeliveryError{Kind: kind, Final: kind != DeliveryRetrying, Attempts: attempts, Err: err}
	if !start.IsZero() {
		e.Elapsed = time.Since(start)
	}
	var api APIError
	var network net.Error
	switch {
	case errors.As(err, &api):
		if api.StatusCode == http.StatusUnauthorized {
			e.RetryReason = "invalid-write-key"
		} else {
			e.RetryReason = fmt.Sprintf("server-%d", api.StatusCode)
		}
	case errors.As(err, &network) && network.Timeout():
		e.RetryReason = "client-timeout"
	case errors.As(err, &network):
		e.RetryReason = "client-network"
	}
	return e
}
