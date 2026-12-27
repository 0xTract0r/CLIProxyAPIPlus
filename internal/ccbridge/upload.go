package ccbridge

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"time"
)

// Only the fixed 1214 primary uses this operator-approved exception.
// Do not apply a response, read, or overall request timeout.
const uploadIdleLimit = 30 * time.Second

var errUploadStalled = errors.New("CC request upload stalled")

type uploadKey struct{}
type uploadProgress struct {
	active  atomic.Bool
	stalled atomic.Bool
}

type uploadConn struct {
	net.Conn
	progress *uploadProgress
	idle     time.Duration
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

// Each connection is single-use. The transport keeps request values on its
// dial context. GotConn arms the guard only after proxy setup and TLS.
func guardUpload(dial dialFunc, idle time.Duration) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		progress, _ := ctx.Value(uploadKey{}).(*uploadProgress)
		conn, err := dial(ctx, network, address)
		if err != nil || progress == nil {
			return conn, err
		}
		return &uploadConn{Conn: conn, progress: progress, idle: idle}, nil
	}
}

func (c *uploadConn) Write(data []byte) (int, error) {
	if !c.progress.active.Load() || len(data) == 0 {
		return c.Conn.Write(data)
	}
	// A blocking Write can hide early partial progress until its deadline.
	// Sample bytes accepted at most 250ms apart while blocked. Short writes
	// return immediately. Only the unsent suffix can be written again.
	defer func() { _ = c.Conn.SetWriteDeadline(time.Time{}) }()
	sent := 0
	until := time.Now().Add(c.idle)
	for sent < len(data) {
		next := time.Now().Add(250 * time.Millisecond)
		if next.After(until) {
			next = until
		}
		if err := c.Conn.SetWriteDeadline(next); err != nil {
			return sent, err
		}
		n, err := c.Conn.Write(data[sent:])
		sent += n
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return sent, err
		}
		if n > 0 {
			until = time.Now().Add(c.idle)
		} else if !time.Now().Before(until) {
			c.progress.stalled.Store(true)
			// The TLS close alert would itself block on the same socket.
			// The connection is dedicated to this one failed request.
			_ = c.Conn.Close()
			return sent, err
		}
	}
	return sent, nil
}
