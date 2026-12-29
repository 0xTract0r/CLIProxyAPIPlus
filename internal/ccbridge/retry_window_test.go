package ccbridge

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func TestDesktopRetryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"502", 502, "upstream_unavailable"}, {"503", 503, "upstream_unavailable"}, {"dial", 0, "upstream_unavailable"},
		{"recovered", 503, "response.completed"}, {"auth", 401, ""}, {"backup", 503, ""}, {"no thread", 502, ""}, {"nonstream", 503, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, f, b := timingFixture(t, nil)
			if tc.name == "backup" {
				v := b.textTarget()
				b.backup = &v
			}
			hits := 0
			b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
				hits++
				if tc.status == 0 {
					tr := httptrace.ContextClientTrace(req.Context())
					tr.TLSHandshakeStart()
					tr.TLSHandshakeDone(tls.ConnectionState{}, io.ErrUnexpectedEOF)
					return nil, io.ErrUnexpectedEOF
				}
				code, data := tc.status, "{}"
				if tc.name == "recovered" && hits == 3 {
					code, data = 200, mockReply(true, "ok")
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(data))}, nil
			})
			sid := historySession
			if tc.name == "no thread" {
				sid = ""
			}
			for i := 1; i <= 4; i++ {
				w := request(t, b, replyRequest(tc.name != "nonstream"), "owner", sid, false, false)
				if hits != i {
					t.Fatal("extra upstream call")
				}
				if i == 3 && tc.want != "" {
					if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) {
						t.Fatal("missing terminal event", w.Code)
					}
					if tc.want == "upstream_unavailable" {
						row := r.recentTimings(f)[0]
						if !row.Failed || row.Attempts != 1 || row.OutputFailure != tc.want || strings.Contains(w.Body.String(), "response.completed") || strings.Count(w.Body.String(), "event: response.incomplete") != 1 {
							t.Fatal("false success")
						}
						if tc.status == 0 && (row.ConnectionStage != "tls_failed" || row.TransportFailure != "before_connection") {
							t.Fatal("missing connection stage")
						}
					}
				} else if w.Code != 502 {
					t.Fatalf("unexpected retry policy at %d: %d", i, w.Code)
				}
			}
		})
	}
}
func TestDesktopRetryIsolation(t *testing.T) {
	h := new(timingHistory)
	b := &Bridge{timings: h, scope: "owner"}
	body := []byte("test-body")
	if b.stopReplay("a", body, true) || b.stopReplay("a", body, true) || b.stopReplay("b", body, true) || b.stopReplay("a", []byte("different"), true) {
		t.Fatal("counter crossed requests")
	}
	x := *b
	x.scope = "other"
	if x.stopReplay("a", body, true) {
		t.Fatal("counter crossed owner")
	}
	x = *b
	x.timingKey[0] = 1
	if x.stopReplay("a", body, true) {
		t.Fatal("counter crossed route")
	}
	if !b.stopReplay("a", body, true) {
		t.Fatal("third failure not terminal")
	}
	now := time.Now()
	for _, d := range []time.Duration{0, time.Second, 3 * time.Minute, 3*time.Minute + time.Second} {
		if h.exhausted([32]byte{12}, true, now.Add(d)) {
			t.Fatal("expired failure counted")
		}
	}
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), "test-body") {
		t.Fatal("leak")
	}
}
func TestDesktopInterruptedStream(t *testing.T) {
	r, f, b := timingFixture(t, func([]byte) string { return strings.Split(mockReply(true, "partial"), "data: [DONE]")[0] })
	w := request(t, b, replyRequest(true), "owner", historySession, false, false)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "upstream_interrupted") || strings.Contains(w.Body.String(), "response.completed") || r.recentTimings(f)[0].Attempts != 1 {
		t.Fatal("expected interrupted terminal")
	}
}

func TestDesktopAmbiguousUploadStops(t *testing.T) {
	for _, stage := range []string{"upload_stalled", "write_unconfirmed", "before_headers"} {
		r, f, b := timingFixture(t, nil)
		hits := 0
		b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
			hits++
			tr := httptrace.ContextClientTrace(req.Context())
			tr.GotConn(httptrace.GotConnInfo{})
			if stage == "upload_stalled" {
				req.Context().Value(uploadKey{}).(*uploadProgress).stalled.Store(true)
			}
			if stage == "before_headers" {
				tr.WroteRequest(httptrace.WroteRequestInfo{})
			}
			return nil, io.ErrUnexpectedEOF
		})
		w := request(t, b, replyRequest(true), "owner", historySession, false, false)
		row := r.recentTimings(f)[0]
		if w.Code != 200 || strings.Count(w.Body.String(), "event: response.incomplete") != 1 || !strings.Contains(w.Body.String(), "upstream_interrupted") || strings.Contains(w.Body.String(), "response.completed") || row.TransportFailure != stage || !row.Failed || hits != 1 {
			t.Fatal(stage, w.Code, hits)
		}
	}
}

func TestDesktopRetryConsecutiveFailures(t *testing.T) {
	h := new(timingHistory)
	now := time.Now()
	for i, d := range []int{0, 70, 130, 131, 252, 253} {
		if h.exhausted([32]byte{1}, true, now.Add(time.Duration(d)*time.Second)) != (i == 2) {
			t.Fatalf("failure sequence at %ds", d)
		}
	}
}
