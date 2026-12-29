package ccbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
)

// One row per inbound request, including preprocessing and retries.
// Only the last attempt is shown relative to the first. Missing milestones stay unset.
type routeTiming struct {
	key              [32]byte
	RouteID          string `json:"route_id"`
	RequestID        string `json:"request_id"`
	StartedAtMS      int64  `json:"started_at_ms"`
	TotalMS          int64  `json:"total_ms"`
	Attempts         int    `json:"attempts"`
	RetryMS          *int64 `json:"retry_ms,omitempty"`
	VisionMS         *int64 `json:"vision_ms,omitempty"`
	ConnectMS        *int64 `json:"connect_ms,omitempty"`
	TLSMS            *int64 `json:"tls_ms,omitempty"`
	ReadyMS          *int64 `json:"ready_ms,omitempty"`
	Reused           *bool  `json:"reused,omitempty"`
	WriteMS          *int64 `json:"write_ms,omitempty"`
	HeadersMS        *int64 `json:"headers_ms,omitempty"`
	ContentMS        *int64 `json:"content_ms,omitempty"`
	GapMS            *int64 `json:"gap_ms,omitempty"`
	FlushMS          *int64 `json:"flush_ms,omitempty"`
	TextMS           *int64 `json:"text_ms,omitempty"`
	Failed           bool   `json:"failed"`
	Excerpted        int    `json:"excerpted_tools,omitempty"`
	OmittedBytes     int    `json:"omitted_tool_bytes,omitempty"`
	OutputFailure    string `json:"output_failure,omitempty"`
	TransportFailure string `json:"transport_failure,omitempty"`
	ConnectionStage  string `json:"connection_stage,omitempty"`
	ConnectionError  string `json:"connection_error,omitempty"`
	InputFailure     string `json:"input_failure,omitempty"`
}

type timingHistory struct {
	window retryWindow
	mu     sync.Mutex
	rows   [128]routeTiming
	next   int
}

// Filter by configuration digest to avoid mixing old destinations under the same ID.
func routeTimingKey(scope string, rec routeRecord) [32]byte {
	data, _ := json.Marshal(rec)
	return sha256.Sum256(append(data, scope...))
}

func (r *Route) recentTimings(f routeFile) []routeTiming {
	active := make(map[string][32]byte, len(f.Routes))
	for _, rec := range f.Routes {
		if !rec.Disabled {
			active[rec.ID] = routeTimingKey(f.Scope, rec)
		}
	}
	h := &r.timings
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]routeTiming, 0)
	for i := range h.rows {
		row := h.rows[(h.next+len(h.rows)-1-i)%len(h.rows)]
		if row.RouteID == "" {
			break
		}
		if key, ok := active[row.RouteID]; ok && key == row.key {
			out = append(out, row)
		}
	}
	return out
}

type requestTiming struct {
	phase string
	routeTiming
	start, cc              time.Time
	visionStart, visionEnd time.Time
	text                   bool
	mu                     sync.Mutex // Concurrent vision and asynchronous httptrace callbacks.
}

func millis(d time.Duration) *int64 {
	ms := d.Milliseconds()
	return &ms
}

func (b *Bridge) timed(c *gin.Context) *Bridge {
	id := logging.GetRequestID(c.Request.Context())
	if id == "" {
		id = logging.GetGinRequestID(c)
	}
	// Accept only short hex CPA IDs, never arbitrary client headers.
	var decoded [4]byte
	// v8's GenerateRequestID returns (string, error); a failed random source is
	// negligible for an internal timing ID, so fall back to the empty string.
	if len(id) != 8 {
		id, _ = logging.GenerateRequestID()
	} else if _, err := hex.Decode(decoded[:], []byte(id)); err != nil {
		id, _ = logging.GenerateRequestID()
	}
	t := &requestTiming{start: time.Now(), routeTiming: routeTiming{key: b.timingKey, RouteID: b.id, RequestID: id}}
	// Keep request state local even when the bridge is reused.
	local := *b
	local.timing = t
	local.vision = func(ctx context.Context, data, question string) (string, error) {
		start := time.Now()
		text, err := b.vision(ctx, data, question)
		end := time.Now()
		t.mu.Lock()
		if t.visionStart.IsZero() || start.Before(t.visionStart) {
			t.visionStart = start
		}
		if end.After(t.visionEnd) {
			t.visionEnd = end
		}
		t.mu.Unlock()
		return text, err
	}
	return &local
}

func (b *Bridge) saveTiming(failed bool) {
	h := b.timings
	if h == nil {
		return
	}
	t := b.timing
	t.mu.Lock()
	row := t.routeTiming
	if !t.visionStart.IsZero() {
		row.VisionMS = millis(t.visionEnd.Sub(t.visionStart))
	}
	row.StartedAtMS, row.TotalMS, row.Failed = t.start.UnixMilli(), time.Since(t.start).Milliseconds(), failed
	t.mu.Unlock()

	h.mu.Lock()
	h.rows[h.next] = row
	h.next = (h.next + 1) % len(h.rows)
	h.mu.Unlock()
}

func (t *requestTiming) trace(req *http.Request, start time.Time) *http.Request {
	t.mu.Lock()
	t.phase = "acquire"
	t.Attempts++
	attempt := t.Attempts
	if attempt == 1 {
		t.cc = start
	} else {
		t.RetryMS = millis(start.Sub(t.cc))
		t.ReadyMS, t.Reused, t.WriteMS, t.ContentMS, t.text = nil, nil, nil, nil, false
	}
	t.mu.Unlock()
	upload, _ := req.Context().Value(uploadKey{}).(*uploadProgress)
	// Record fixed milestones only. DNS names, addresses and errors stay private.
	phase := func(name string) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.Attempts == attempt && t.ReadyMS == nil {
			t.phase = name
		}
	}
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { phase("dns") },
		DNSDone: func(v httptrace.DNSDoneInfo) {
			if v.Err != nil {
				phase("dns_failed")
			} else {
				phase("resolved")
			}
		},
		ConnectStart: func(string, string) { phase("dial") },
		ConnectDone: func(_, _ string, err error) {
			if err != nil {
				phase("dial_failed")
			} else {
				phase("connected")
			}
		},
		TLSHandshakeStart: func() { phase("tls") },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				phase("tls_failed")
			} else {
				phase("tls_ready")
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if upload != nil {
				upload.active.Store(true)
			}
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.Attempts == attempt {
				reused := info.Reused
				t.ReadyMS, t.Reused = millis(time.Since(t.cc)), &reused
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.Attempts == attempt && info.Err == nil {
				t.WriteMS = millis(time.Since(t.cc))
			}
		},
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
}

// Report observed milestones only. A local write cannot prove upstream receipt.
func (t *requestTiming) transportFailure(cancelled, stalled bool, cause error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case cancelled:
		t.TransportFailure = "cancelled"
	case stalled:
		t.TransportFailure = "upload_stalled"
	case t.ReadyMS == nil:
		t.TransportFailure = "before_connection"
		t.ConnectionStage = t.phase
		t.ConnectionError = connectionError(cause)
	case t.WriteMS == nil:
		t.TransportFailure = "write_unconfirmed"
	default:
		t.TransportFailure = "before_headers"
	}
}

func (t *requestTiming) writtenJSON(c *gin.Context) {
	if !c.IsAborted() && c.Writer.Size() > 0 {
		t.FlushMS = millis(time.Since(t.cc))
		if t.text {
			t.TextMS = t.FlushMS
		}
	}
}

func (t *requestTiming) observe(record *usage.Record) {
	// Copy only transport and SSE timing values from UsageReporter.
	if v := record.Telemetry; v != nil {
		t.ConnectMS, t.TLSMS, t.GapMS = v.ConnectMS, v.TLSMS, v.MaxContentGapMS
		offset := record.RequestedAt.Sub(t.cc).Milliseconds()
		t.HeadersMS = nil
		if v.ResponseHeadersMS != nil {
			ms := offset + *v.ResponseHeadersMS
			t.HeadersMS = &ms
		}
		if v.FirstContentMS != nil {
			ms := offset + *v.FirstContentMS
			t.ContentMS = &ms
		}
	}
}

func (t *requestTiming) observeMessage(msg gjson.Result) {
	t.text = msg.Get("content").String() != ""
	if t.text || msg.Get("reasoning_content").String() != "" || msg.Get("reasoning").String() != "" || msg.Get("tool_calls.#").Int() > 0 {
		t.ContentMS = millis(time.Since(t.cc))
	}
}

// Wait for downstream Flush and ignore empty lifecycle events.
type timedStream struct {
	gin.ResponseWriter
	timing        *requestTiming
	content, text bool
}

func (w *timedStream) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err == nil && n == len(p) && w.timing.TextMS == nil {
		event, _, _ := bytes.Cut(p, []byte{'\n'})
		switch string(event) {
		case "event: response.output_text.delta":
			w.content, w.text = true, true
		case "event: response.reasoning_summary_text.delta", "event: response.function_call_arguments.delta", "event: response.custom_tool_call_input.done", "event: response.output_item.done":
			w.content = true
		}
	}
	return n, err
}

func (w *timedStream) Flush() {
	w.ResponseWriter.Flush()
	if w.content {
		ms := millis(time.Since(w.timing.cc))
		if w.timing.FlushMS == nil {
			w.timing.FlushMS = ms
		}
		if w.text {
			w.timing.TextMS = ms
		}
		w.content, w.text = false, false
	}
}

// Only classify failures at the original 1214 target. Never retain error
// strings (they can include URLs, certificate names and proxy credentials).
func connectionError(err error) string {
	var cert *tls.CertificateVerificationError
	var dns *net.DNSError
	var network net.Error
	switch {
	case errors.As(err, &cert):
		return "certificate"
	case errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.As(err, &dns):
		return "dns"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	default:
		return "other"
	}
}

// Called during synchronous input processing, before the request is saved.
// Use only fixed category labels, never the input that failed validation.
func (b *Bridge) rejectInput(stage string, err error) error {
	if b.timing != nil && b.desktop1214() && b.backup == nil && b.timing.InputFailure == "" {
		b.timing.InputFailure = stage
	}
	return err
}
