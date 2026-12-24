package ccbridge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
)

func timingFixture(t *testing.T, response func([]byte) string) (*Route, routeFile, *Bridge) {
	t.Helper()
	r := &Route{}
	var rec routeRecord
	rec.ID, rec.Alias, rec.BaseURL, rec.Key, rec.Vision = legacyID, Alias, defaultURL, "fixture", "gpt-6.2-sol"
	f := routeFile{Scope: session.CallerScope("owner"), Routes: []routeRecord{rec}}
	b := r.bridge(rec, f.Scope)
	b.client = fixture(t, response).client
	return r, f, b
}

type slowFlush struct{ gin.ResponseWriter }

func (w slowFlush) Flush() {
	time.Sleep(4 * time.Millisecond)
	w.ResponseWriter.Flush()
}

func TestCCTimingStages(t *testing.T) {
	r, f, b := timingFixture(t, nil)
	b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(req.Context())
		trace.ConnectStart("tcp", "test.invalid")
		trace.ConnectDone("tcp", "test.invalid", nil)
		trace.TLSHandshakeStart()
		trace.TLSHandshakeDone(tls.ConnectionState{}, nil)
		trace.GotConn(httptrace.GotConnInfo{})
		time.Sleep(6 * time.Millisecond)
		trace.WroteRequest(httptrace.WroteRequestInfo{})
		time.Sleep(6 * time.Millisecond)
		stream := mockReply(true, "first", "second")
		split := strings.Index(stream, "second")
		body := io.MultiReader(strings.NewReader(stream[:split]), &delayedRead{body: stream[split:]})
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
	})
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil).WithContext(logging.WithRequestID(context.Background(), "0123abcd"))
	c.Set("accessProvider", access.DefaultAccessProviderName)
	c.Set("userApiKey", "owner")
	c.Writer = slowFlush{c.Writer}
	b.Handle(c, []byte(replyRequest(true)), false)
	rows := r.recentTimings(f)
	if len(rows) != 1 || rows[0].RequestID != "0123abcd" || rows[0].Failed || rows[0].VisionMS != nil || rows[0].Attempts != 1 {
		t.Fatalf("unexpected request count or attribution: %+v", rows)
	}
	s := rows[0]
	if s.ConnectMS == nil || s.TLSMS == nil || s.ReadyMS == nil || s.Reused == nil || *s.Reused || s.WriteMS == nil || s.HeadersMS == nil || s.ContentMS == nil || s.GapMS == nil || s.FlushMS == nil || s.TextMS == nil {
		t.Fatal("missing timing observation")
	}
	if *s.WriteMS-*s.ReadyMS < 5 || *s.HeadersMS-*s.WriteMS < 5 || *s.ContentMS < *s.HeadersMS || *s.GapMS < 5 || *s.FlushMS-*s.ContentMS < 3 || *s.TextMS < *s.FlushMS || s.TotalMS < *s.TextMS {
		data, _ := json.Marshal(s)
		t.Fatalf("unexpected timings %s", data)
	}
}

func TestCCTimingSSEWithoutContentType(t *testing.T) {
	r, f, b := timingFixture(t, func([]byte) string { return mockReply(true, "OK") })
	request(t, b, replyRequest(true), "owner", "", false, false)
	rows := r.recentTimings(f)
	if len(rows) != 1 || rows[0].ContentMS == nil || rows[0].FlushMS == nil || rows[0].Failed {
		t.Fatal("SSE content must be measured even without a Content-Type header")
	}
}

func TestCCTimingVisionAndPrivacy(t *testing.T) {
	calls := 0
	r, f, b := timingFixture(t, func([]byte) string { calls++; return reply })
	b.vision = func(context.Context, string, string) (string, error) {
		time.Sleep(6 * time.Millisecond)
		return "private-description", nil
	}
	image := pngFixture(t, 4)
	payload := `{"model":"cc-1214-sol","input":[{"role":"user","content":[{"type":"input_image","image_url":"` + image + `"}]}]}`
	for range 2 {
		if w := request(t, b, payload, "owner", "private-session", false, false); w.Code != 200 {
			t.Fatalf("unexpected vision status %d", w.Code)
		}
	}
	b.vision = func(context.Context, string, string) (string, error) { return "", errVision }
	request(t, b, payload, "owner", "private-session", true, false)
	request(t, b, payload, "foreign", "private-session", true, false)
	rows := r.recentTimings(f)
	if len(rows) != 3 || calls != 2 || !rows[0].Failed || rows[0].Attempts != 0 || rows[0].VisionMS == nil || rows[0].HeadersMS != nil || rows[1].VisionMS != nil || rows[2].VisionMS == nil || *rows[2].VisionMS < 5 || rows[2].TotalMS < *rows[2].VisionMS {
		t.Fatal("unexpected image, cache hit or failed vision timing")
	}
	data, _ := json.Marshal(rows)
	for _, value := range []string{image, "private-description", "private-session", "owner", f.Scope, b.key, defaultURL} {
		if strings.Contains(string(data), value) {
			t.Fatal("private value exposed in timings")
		}
	}
	f.Scope = "another-scope"
	if len(r.recentTimings(f)) != 0 {
		t.Fatal("other scope saw timings")
	}
	f.Scope = b.scope
	f.Routes[0].Key = "changed"
	if len(r.recentTimings(f)) != 0 {
		t.Fatal("changed route saw timings")
	}
}

func TestCCTimingRetryAndCancel(t *testing.T) {
	hits := 0
	r, f, b := timingFixture(t, func([]byte) string {
		hits++
		if hits == 1 {
			time.Sleep(6 * time.Millisecond)
			return mockReply(false, leakedAnalysis)
		}
		return reply
	})
	request(t, b, clientRequest, "owner", "", false, false)
	rows := r.recentTimings(f)
	if len(rows) != 1 || rows[0].Failed || rows[0].Attempts != 2 || rows[0].RetryMS == nil || *rows[0].RetryMS < 5 || rows[0].ContentMS == nil || *rows[0].ContentMS < *rows[0].RetryMS || rows[0].FlushMS == nil {
		t.Fatal("retry must retain one entry including first attempt latency")
	}
	b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(req.Context())
		trace.GotConn(httptrace.GotConnInfo{Reused: true})
		trace.WroteRequest(httptrace.WroteRequestInfo{Err: context.Canceled})
		return nil, context.Canceled
	})
	request(t, b, clientRequest, "owner", "", false, false)
	rows = r.recentTimings(f)
	if len(rows) != 2 || !rows[0].Failed || rows[0].Reused == nil || !*rows[0].Reused || rows[0].WriteMS != nil || rows[0].HeadersMS != nil || rows[0].FlushMS != nil {
		t.Fatal("cancelled attempt must expose observed phases only")
	}
}

func TestCCTimingConcurrentBound(t *testing.T) {
	r, f, b := timingFixture(t, nil)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil).WithContext(logging.WithRequestID(context.Background(), "private-request"))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 40 {
				b.timed(c).saveTiming(false)
				r.recentTimings(f)
			}
		})
	}
	wg.Wait()
	rows := r.recentTimings(f)
	if len(rows) != len(r.timings.rows) || rows[0].RequestID == "private-request" {
		t.Fatal("history must be bounded and restrict request IDs")
	}
}
