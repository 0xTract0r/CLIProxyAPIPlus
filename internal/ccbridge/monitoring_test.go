package ccbridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

type delayedRead struct {
	body    string
	started bool
}

func (r *delayedRead) Read(p []byte) (int, error) {
	if r.body == "" {
		return 0, io.EOF
	}
	time.Sleep(6 * time.Millisecond)
	if !r.started {
		p = p[:1]
		r.started = true
	}
	n := copy(p, r.body)
	r.body = r.body[n:]
	return n, nil
}

func TestCCMonitoring(t *testing.T) {
	enabled := redisqueue.Enabled()
	redisqueue.SetEnabled(true)
	defer redisqueue.SetEnabled(enabled)
	updates, unsubscribe := redisqueue.SubscribeUsage()
	defer unsubscribe()
	const caller = "synthetic-private-client"
	const upstreamKey = "synthetic-private-inference"
	const sid = "01a26493-667a-7aff-b4ed-33bdf1a3a34c"
	const secret = "fixture-prompt-not-telemetry"
	digest := sha256.Sum256([]byte(caller))
	expected := "ccbridge:cc-1214-sol:sha256:" + hex.EncodeToString(digest[:])
	for _, tc := range []struct {
		name, header, value, expectedID string
		stream, compact, failed         bool
	}{
		{"sse", "Session-Id", sid, "codex:" + sid, true, false, false},
		{"json", "Session_id", sid, "codex:" + sid, false, false, false},
		{"compact", "", "", "codex:" + sid, false, true, false},
		{"failure", "X-Session-ID", secret, "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.NewString()
			b := fixture(t, nil)
			b.key = upstreamKey
			b.scope = session.CallerScope(caller)
			b.client.Transport = sendFunc(func(r *http.Request) (*http.Response, error) {
				if len(r.Header) != 2 || r.Header.Get("Authorization") != "Bearer "+upstreamKey {
					t.Error("client identity leaked into headers")
				}
				data, _ := io.ReadAll(r.Body)
				if strings.Contains(string(data), sid) || strings.Contains(string(data), caller) {
					t.Error("identity leaked to CC")
				}
				status, content, kind := 200, reply, "application/json"
				if tc.failed {
					status, content = 429, secret
				}
				if tc.stream {
					kind = "text/event-stream"
					content = "data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":2,\"total_tokens\":14}}\n\ndata: [DONE]\n\n"
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {kind}, "Set-Cookie": {secret}}, Body: io.NopCloser(&delayedRead{body: content})}, nil
			})
			path := "/v1/responses"
			if tc.compact {
				path += "/compact"
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", path, nil).WithContext(logging.WithRequestID(context.Background(), id))
			c.Set("accessProvider", access.DefaultAccessProviderName)
			c.Set("userApiKey", caller)
			if tc.header != "" {
				c.Request.Header.Set(tc.header, tc.value)
			}
			raw := `{"model":"cc-1214-sol","input":"` + secret + `"`
			if tc.stream {
				raw += `,"stream":true`
			}
			if tc.compact {
				raw += `,"prompt_cache_key":"` + sid + `"`
			}
			if !b.Handle(c, []byte(raw+"}"), tc.compact) {
				t.Fatal("request not handled")
			}
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			for {
				select {
				case <-timer.C:
					t.Fatal("usage not published")
				case data := <-updates:
					evt := gjson.ParseBytes(data)
					if evt.Get("request_id").String() != id {
						continue
					}
					for _, v := range []string{caller, upstreamKey, secret, b.scope} {
						if strings.Contains(string(data), v) {
							t.Error("private value in usage")
						}
					}
					if evt.Get("api_key").String() != expected || evt.Get("source").String() != "compute-cheap" || evt.Get("monitor_thread_id").String() != tc.expectedID || evt.Get("endpoint").String() != "POST "+path {
						t.Error("invalid attribution")
					}
					if evt.Get("failed").Bool() != tc.failed {
						t.Error("status mismatch")
					}
					if tc.failed {
						if evt.Get("fail.status_code").Int() != 429 || evt.Get("ttft_ms").Int() != 0 {
							t.Error("expected header-only rejection")
						}
					} else {
						first, total := evt.Get("ttft_ms").Int(), evt.Get("latency_ms").Int()
						if first < 5 || total-first < 5 || evt.Get("telemetry.first_body_ms").Int() < 5 || evt.Get("telemetry.attempt_id").String() == "" || evt.Get("tokens.total_tokens").Int() != 14 {
							t.Errorf("invalid timing or usage first=%d total=%d", first, total)
						}
					}
					return
				}
			}
		})
	}
}
