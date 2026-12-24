package ccbridge

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
)

// Exercise the real bridge through an in-memory CONNECT proxy and TLS peer.
// The first upstream stops reading a large POST. No test data leaves the process.
func TestDesktopIndependentUploads(t *testing.T) {
	r := new(Route)
	rec := routeRecord{}
	rec.ID, rec.BaseURL, rec.Alias, rec.Vision, rec.Key = legacyID, defaultURL, Alias, "off", "fixture"
	f := routeFile{Scope: session.CallerScope("owner"), Routes: []routeRecord{rec}}
	b := r.bridge(rec, f.Scope)
	base, ok := b.client.Transport.(*http.Transport)
	if !ok || base == http.DefaultTransport || base == providerTransport || base.Proxy == nil || b.client.Timeout != 0 || base.ResponseHeaderTimeout != 0 {
		t.Fatal("expected dedicated transport with existing proxy policy and no response timeout")
	}
	tr := base.Clone()
	b.client.Transport = tr
	defer tr.CloseIdleConnections()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"inference.compute.cheap"}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.invalid:443"})
	var connects atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	dial := func(_ context.Context, network, address string) (net.Conn, error) {
		if address != "proxy.invalid:443" {
			t.Errorf("proxy bypass")
			return nil, net.ErrClosed
		}
		i := connects.Add(1)
		client, remote := net.Pipe()
		go func() {
			defer remote.Close()
			first, err := http.ReadRequest(bufio.NewReader(remote))
			if err != nil || first.Method != "CONNECT" || first.Host != "inference.compute.cheap:443" || first.Header.Get("Authorization") != "" {
				t.Error("unexpected CONNECT")
				return
			}
			if _, err = io.WriteString(remote, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
				return
			}
			peer := tls.Server(remote, &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, NextProtos: []string{"h2", "http/1.1"}})
			req, err := http.ReadRequest(bufio.NewReader(peer))
			if err != nil || req.ProtoMajor != 1 || !req.Close || req.URL.Path != "/v1"+completions || req.Method != "POST" || req.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("unexpected upstream request")
				return
			}
			if i == 5 {
				<-release
				return
			}
			if i == 1 {
				close(started)
				<-release
				return
			}
			_, _ = io.Copy(io.Discard, req.Body)
			if i == 3 {
				return
			}
			if i == 6 {
				time.Sleep(350 * time.Millisecond)
				_, _ = io.WriteString(peer, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Type: text/event-stream\r\n\r\n")
				time.Sleep(350 * time.Millisecond)
				_, _ = io.WriteString(peer, mockReply(true, "OK"))
				return
			}
			_, _ = io.WriteString(peer, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Type: text/event-stream\r\n\r\n"+mockReply(true, "OK"))
		}()
		return client, nil
	}
	tr.DialContext = guardUpload(dial, uploadIdleLimit)
	send := func(ctx context.Context, text string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
		c.Set("accessProvider", access.DefaultAccessProviderName)
		c.Set("userApiKey", "owner")
		b.Handle(c, []byte(`{"model":"cc-1214-sol","stream":true,"input":"`+text+`"}`), false)
		return w
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- send(ctx, strings.Repeat("a", 256<<10)) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not start")
	}
	bounded, done := context.WithTimeout(t.Context(), 5*time.Second)
	defer done()
	if w := send(bounded, "second"); w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("second request blocked: %d", w.Code)
	}
	cancel()
	select {
	case w := <-first:
		if w.Code == 200 || strings.Contains(w.Body.String(), "fixture") {
			t.Error("cancelled request reported success or leaked key")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation blocked")
	}
	if w := send(bounded, "third"); w.Code != 502 || strings.Contains(w.Body.String(), "fixture") {
		t.Fatal("broken connection should fail once")
	}
	if w := send(bounded, "fourth"); w.Code != 200 {
		t.Fatal("next request failed")
	}
	if connects.Load() != 4 {
		t.Fatalf("unexpected number of dials %d", connects.Load())
	}
	rows := r.recentTimings(f)
	if len(rows) != 4 || rows[0].Failed || !rows[1].Failed || !rows[2].Failed || rows[3].Failed {
		t.Fatalf("unexpected request outcomes: %d", len(rows))
	}
	if rows[1].TransportFailure != "before_headers" || rows[2].TransportFailure != "cancelled" {
		t.Fatalf("failure stages: %q and %q", rows[1].TransportFailure, rows[2].TransportFailure)
	}
	for _, row := range rows {
		if row.Reused == nil || *row.Reused || row.Attempts != 1 {
			t.Error("connection reuse or hidden retry")
		}
	}
	// Use a short test interval for the integrated TLS stall. A longer delay
	// before headers and again before SSE data must remain unrestricted.
	short := tr.Clone()
	short.DialContext = guardUpload(dial, 200*time.Millisecond)
	b.client.Transport = short
	defer short.CloseIdleConnections()
	if w := send(bounded, strings.Repeat("x", 256<<10)); w.Code != 504 || !strings.Contains(w.Body.String(), "CC request upload stalled") || strings.Contains(w.Body.String(), "fixture") {
		t.Fatalf("stalled upload: %d", w.Code)
	}
	rows = r.recentTimings(f)
	if len(rows) != 5 || !rows[0].Failed || rows[0].TransportFailure != "upload_stalled" || rows[0].Attempts != 1 || rows[0].HeadersMS != nil {
		t.Fatal("wrong upload classification")
	}
	if w := send(bounded, "slow response"); w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") || connects.Load() != 6 {
		t.Fatalf("slow response failed or replayed: %d", w.Code)
	}
}

func TestDesktopUploadScope(t *testing.T) {
	r := new(Route)
	rec := routeRecord{}
	rec.ID, rec.BaseURL, rec.Alias, rec.Vision = legacyID, defaultURL, Alias, "off"
	other := rec
	other.ID = "other"
	alt := rec
	alt.Upstream = "other"
	backup := rec
	backup.UseBackup = true
	for _, v := range []routeRecord{other, alt, backup} {
		if r.bridge(v, "test").client.Transport != nil {
			t.Fatal("non-primary CC transport changed")
		}
	}
	rec.BaseURL = "https://service.invalid/v1"
	if r.bridge(rec, "test").client.Transport != providerTransport {
		t.Fatal("custom provider lost restricted transport")
	}
}

func TestDesktopUploadFailureStages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		backup bool
		ready  bool
		want   string
	}{
		{"dial", false, false, "before_connection"},
		{"partial", false, true, "write_unconfirmed"},
		{"backup", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, f, b := timingFixture(t, nil)
			if tc.backup {
				b.backup = &textTarget{base: defaultURL, key: "fixture", model: upstream}
			}
			calls := 0
			b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if (req.GetBody != nil) != tc.backup {
					t.Error("unexpected request replay policy")
				}
				trace := httptrace.ContextClientTrace(req.Context())
				if tc.ready {
					trace.GotConn(httptrace.GotConnInfo{})
					trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrUnexpectedEOF})
				}
				return nil, io.ErrUnexpectedEOF
			})
			w := request(t, b, replyRequest(true), "owner", "", false, false)
			rows := r.recentTimings(f)
			if w.Code != 502 || calls != 1 || len(rows) != 1 || rows[0].TransportFailure != tc.want || rows[0].WriteMS != nil {
				t.Fatalf("unexpected upload failure: status %d calls %d", w.Code, calls)
			}
		})
	}
}

func TestDesktopUploadIdleLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		left, right := net.Pipe()
		defer left.Close()
		defer right.Close()
		state := new(uploadProgress)
		conn := &uploadConn{Conn: left, progress: state, idle: uploadIdleLimit}
		start := time.Now()
		go func() {
			// Proxy and TLS setup must not have a 30s upload timer.
			time.Sleep(40 * time.Second)
			data := make([]byte, 4)
			for i := range data {
				if i > 0 {
					time.Sleep(21 * time.Second)
				}
				if _, err := io.ReadFull(right, data[i:i+1]); err != nil {
					return
				}
			}
			if string(data) != "ABCD" {
				t.Error("partial write duplicated or dropped bytes")
			}
			time.Sleep(2 * time.Minute)
			_, _ = right.Write([]byte("OK"))
		}()
		if _, err := conn.Write([]byte("A")); err != nil {
			t.Fatal(err)
		}
		state.active.Store(true)
		if n, err := conn.Write([]byte("BCD")); err != nil || n != 3 || state.stalled.Load() {
			t.Fatal("progressing upload failed", n, err)
		}
		// Even with the guard armed, only a pending write has a deadline.
		reply := make([]byte, 2)
		if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "OK" || time.Since(start) < 3*time.Minute {
			t.Fatal("response read was limited")
		}
		start = time.Now()
		n, err := conn.Write([]byte("blocked"))
		if n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) || !state.stalled.Load() || time.Since(start) != 30*time.Second {
			t.Fatal("expected exactly 30 seconds of no progress", time.Since(start), err)
		}
	})
}

func TestDesktopUploadPartialThenStalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		left, right := net.Pipe()
		defer left.Close()
		defer right.Close()
		state := new(uploadProgress)
		state.active.Store(true)
		conn := &uploadConn{Conn: left, progress: state, idle: uploadIdleLimit}
		go func() {
			time.Sleep(5 * time.Second)
			var first [1]byte
			_, _ = io.ReadFull(right, first[:])
		}()
		start := time.Now()
		n, err := conn.Write([]byte("AB"))
		sinceProgress := time.Since(start) - 5*time.Second
		if n != 1 || !errors.Is(err, os.ErrDeadlineExceeded) || !state.stalled.Load() || sinceProgress < 30*time.Second || sinceProgress > 30250*time.Millisecond {
			t.Fatalf("after partial write: %v, wrote %d, err %v", sinceProgress, n, err)
		}
		at := time.Now()
		if _, err := conn.Write([]byte("close notify")); err == nil || time.Since(at) != 0 {
			t.Fatal("close alert waited for a second deadline")
		}
	})
}
