package ccbridge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

func TestDesktopRejectionMetadata(t *testing.T) {
	bad := "data:image/png;base64,QUJD"
	pic := pngFixture(t, 3)
	item := func(s string) string { return `{"type":"input_image","image_url":"` + s + `"}` }
	for _, tc := range []struct {
		stage, items string
		status       int
	}{
		{"input_image", item(bad), 400},
		{"tool_image", webResult("function_call", []any{map[string]any{"type": "input_image", "image_url": bad}}), 400},
		{"tool_encoding", webResult("custom_tool_call", "PRIVATE"+bad), 400},
		{"tool_fields", webResult("function_call", []any{map[string]any{"type": "input_text", "text": cssFixture, "exit_code": 1}}), 400},
		{"residual_media", `{"role":"user","content":"PRIVATE` + bad + `"}`, 400},
		{"desktop_receipt", `{"type":"function_call_output","namespace":"codex_app","name":"create_thread","id":"fco","output":"` + bad + `"}`, 400},
		{"image_count", strings.Repeat(item(pic)+",", maxPictures) + item(pic), 413},
		{"vision_disabled", item(pic), 502},
		{"vision_failed", item(pic), 502},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			r, f, b := timingFixture(t, func([]byte) string { t.Fatal("unexpected text egress"); return "" })
			if tc.stage == "vision_disabled" {
				b.model = "off"
			}
			b.vision = func(context.Context, string, string) (string, error) {
				if tc.stage != "vision_failed" {
					t.Error("unexpected vision request")
				}
				return "", errors.New("PRIVATE")
			}
			w := request(t, b, compatInput(tc.items), "owner", "PRIVATE", false, false)
			rows := r.recentTimings(f)
			if w.Code != tc.status || len(rows) != 1 || !rows[0].Failed || rows[0].InputFailure != tc.stage || rows[0].Attempts != 0 {
				t.Fatal("status or category", w.Code, rows)
			}
			data, _ := json.Marshal(rows)
			if strings.Contains(string(data), "PRIVATE") || strings.Contains(string(data), "image/") || strings.Contains(w.Body.String(), "PRIVATE") {
				t.Fatal("sensitive input retained")
			}
			b.backup = &textTarget{base: defaultURL, key: "fixture", model: upstream}
			request(t, b, compatInput(item(bad)), "owner", "PRIVATE", false, false)
			if r.recentTimings(f)[0].InputFailure != "" {
				t.Fatal("backup scope changed")
			}
		})
	}
}

func TestDesktopConnectionCause(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{io.ErrUnexpectedEOF, "eof"}, {syscall.ECONNRESET, "reset"}, {syscall.ECONNREFUSED, "refused"},
		{&net.DNSError{Name: "PRIVATE"}, "dns"}, {context.DeadlineExceeded, "timeout"},
		{&tls.CertificateVerificationError{Err: errors.New("PRIVATE")}, "certificate"}, {errors.New("PRIVATE"), "other"},
	} {
		r, f, b := timingFixture(t, nil)
		b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
			tr := httptrace.ContextClientTrace(req.Context())
			tr.TLSHandshakeStart()
			tr.TLSHandshakeDone(tls.ConnectionState{}, tc.cause)
			return nil, &url.Error{URL: "PRIVATE", Err: tc.cause}
		})
		request(t, b, replyRequest(true), "owner", historySession, false, false)
		row := r.recentTimings(f)[0]
		data, _ := json.Marshal(row)
		if row.ConnectionStage != "tls_failed" || row.ConnectionError != tc.want || row.Attempts != 1 || strings.Contains(string(data), "PRIVATE") {
			t.Fatal("unexpected connection metadata", tc.want, row.ConnectionError)
		}
	}
}
