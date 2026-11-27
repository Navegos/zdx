// Package wire is the monitor's read-only client for the engine
// socket ($ZDX_HOME/run/engine.sock, NDJSON, one request per
// connection). The transport and wire types are the shared module's
// (apps/shared: protocol, socket); this package re-exports what the monitor
// uses and keeps its read-only surface: it sends only `status` and view ops,
// never a submit, subscribe, cancel, or release.
package wire

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tallesborges/zdx/apps/shared/protocol"
	"github.com/tallesborges/zdx/apps/shared/socket"
)

// Shared wire types (package protocol).
type (
	StatusReport   = protocol.StatusReport
	ThreadStatus   = protocol.ThreadStatus
	Route          = protocol.Route
	WorkerSnapshot = protocol.WorkerSnapshot
	View           = protocol.View
	Output         = protocol.Output
	ServiceError   = protocol.ServiceError
	ErrUnsupported = protocol.ErrUnsupported
)

// Capabilities the monitor's views need.
const (
	CapThreadViews   = protocol.CapThreadViews
	CapMonitorViews  = protocol.CapMonitorViews
	CapThreadContext = protocol.CapThreadContext
)

// View ops the monitor uses.
const (
	ViewThreadsList      = protocol.ViewThreadsList
	ViewThreadView       = protocol.ViewThreadView
	ViewThreadTrajectory = protocol.ViewThreadTrajectory
	ViewMonitorSnapshot  = protocol.ViewMonitorSnapshot
	ViewActiveAgents     = protocol.ViewActiveAgents
	ViewWorkspaces       = protocol.ViewWorkspaces
	ViewUsageReport      = protocol.ViewUsageReport
	ViewThreadContext    = protocol.ViewThreadContext
)

// ReplyTimeout bounds one reply.
const ReplyTimeout = socket.ReplyTimeout

// ProbeTimeout bounds a `status` call: the monitor's connection check and
// the capability check before each view. A healthy service answers it in
// milliseconds, so a socket that accepts and stays silent counts as
// unreachable after this, not after ReplyTimeout.
const ProbeTimeout = 2 * time.Second

// QuotasTimeout is the budget for one in-process quota.Fetch
// (source.Quotas), which asks every provider account over the network. It
// is not a socket reply budget.
const QuotasTimeout = 2 * time.Minute

// ErrNotRunning means nothing listens on the socket. Nothing was sent.
var ErrNotRunning = socket.ErrNotRunning

// ErrViewStalled wraps a view's missing reply when its status check did
// answer: the service runs, but this view did not come back in time.
var ErrViewStalled = errors.New("view not answered")

// ViewCapability is the capability a view op needs, or "" for an unknown op.
func ViewCapability(op string) string { return protocol.ViewCapability(op) }

// SocketPath is the engine socket of a ZDX home.
func SocketPath(home string) string { return protocol.SocketPath(home) }

// DecodeViewReply reads a `{"reply":"view",...}` line (also the stdout of
// `zdx views`). An error reply's text carries its code.
func DecodeViewReply(line []byte, op string) (Output, error) {
	out, err := protocol.DecodeViewReply(line, op)
	return out, monitorError(err)
}

// Client talks to one socket. A zero ReplyTimeout means ReplyTimeout.
type Client struct {
	Socket       string
	ReplyTimeout time.Duration
}

// NewClient returns a client for the socket at path.
func NewClient(socketPath string) *Client {
	return &Client{Socket: socketPath, ReplyTimeout: ReplyTimeout}
}

func (c *Client) shared() *socket.Client {
	return &socket.Client{Socket: c.Socket, ReplyTimeout: c.ReplyTimeout}
}

// Status returns the service status of every thread, within ProbeTimeout.
func (c *Client) Status(ctx context.Context) (*StatusReport, error) {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	report, err := c.shared().Status(ctx, nil)
	return report, monitorError(err)
}

// View runs one view after checking its capability (within ProbeTimeout);
// without it nothing is sent (*ErrUnsupported). It asks for status on every
// call: the service can restart onto another build at any time.
func (c *Client) View(ctx context.Context, v View) (Output, error) {
	capability := protocol.ViewCapability(v.Op)
	if capability == "" {
		return Output{}, fmt.Errorf("%w: unknown view %q", socket.ErrRequestNotSent, v.Op)
	}
	probe, cancel := context.WithTimeout(ctx, ProbeTimeout)
	err := c.shared().Require(probe, capability)
	cancel()
	if err != nil {
		return Output{}, monitorError(err)
	}
	line, err := v.Encode()
	if err != nil {
		return Output{}, fmt.Errorf("%w: encode request: %w", socket.ErrRequestNotSent, err)
	}
	reply, err := c.shared().Call(ctx, line, protocol.ViewBudget(v.Op, c.shared().Budget()))
	if err != nil {
		if errors.Is(err, socket.ErrNoAnswer) {
			err = fmt.Errorf("%w: %w", ErrViewStalled, err)
		}
		return Output{}, monitorError(err)
	}
	out, err := protocol.DecodeViewReply(reply, v.Op)
	return out, monitorError(err)
}

// Unreachable reports whether err means the socket gave no usable answer
// (nothing listens, the connection failed, no reply in time, or the service
// lacks the view), as opposed to a refusal the service answered with. A
// view is read-only, so building it elsewhere after such an error is safe.
func Unreachable(err error) bool {
	var unsupported *ErrUnsupported
	var se *ServiceError
	switch {
	case err == nil:
		return false
	case errors.As(err, &unsupported):
		return true
	case errors.As(err, &se):
		return false
	}
	return errors.Is(err, socket.ErrNotRunning) || errors.Is(err, socket.ErrNoAnswer) ||
		errors.Is(err, socket.ErrRequestNotSent) || errors.Is(err, socket.ErrRequestOutcomeUnknown)
}

// monitorError rewords two shared errors for the screen and keeps the
// original in the chain, so errors.Is and errors.As still match it.
func monitorError(err error) error {
	var se *protocol.ServiceError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &se) && se.Code != "":
		// The shared Error is the message alone; the monitor shows the code.
		return &codedError{se}
	case errors.Is(err, socket.ErrNoAnswer):
		// A view is read-only, so "the request may still complete" does
		// not apply.
		return &noAnswer{err}
	}
	return err
}

type codedError struct{ se *protocol.ServiceError }

func (e *codedError) Error() string { return e.se.Code + ": " + e.se.Message }
func (e *codedError) Unwrap() error { return e.se }

type noAnswer struct{ cause error }

func (e *noAnswer) Error() string { return "the engine service did not answer in time" }
func (e *noAnswer) Unwrap() error { return e.cause }
