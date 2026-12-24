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
	// Only time a pending socket write. A partial write at the deadline is
	// still progress. Continue with the unsent suffix, never replay the POST.
	defer func() { _ = c.Conn.SetWriteDeadline(time.Time{}) }()
	sent := 0
	for sent < len(data) {
		if err := c.Conn.SetWriteDeadline(time.Now().Add(c.idle)); err != nil {
			return sent, err
		}
		n, err := c.Conn.Write(data[sent:])
		sent += n
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return sent, err
		}
		if n == 0 {
			c.progress.stalled.Store(true)
			return sent, err
		}
	}
	return sent, nil
}
