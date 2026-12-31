package ccbridge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"golang.org/x/crypto/nacl/box"
)

func TestUNIsolatedDNS(t *testing.T) {
	if providerClient(unlidURL).Transport != unlidTransport || unlidTransport.Proxy != nil || providerClient(unlidURL+".invalid").Transport != providerTransport || providerClient(defaultURL).Transport != nil {
		t.Fatal("transport scope")
	}
	if _, err := dialUnlid(t.Context(), "tcp", "example.org:443"); err != errDestination {
		t.Fatal("wrong host")
	}
	doc := `{"Status":0,"Answer":[{"name":"other.example","type":1,"data":"8.8.8.8"},{"name":"api.unlid.ai","type":1,"data":"127.0.0.1"},{"name":"api.unlid.ai.","type":1,"data":"198.18.0.95"},{"name":"api.unlid.ai","type":1,"data":"104.21.65.244"}]}`
	for _, bad := range []string{`{"Status":2}`, `{}`, doc + strings.Repeat(" ", 16385)} {
		if _, err := unlidAnswers(200, strings.NewReader(bad)); err == nil {
			t.Fatal("invalid DNS reply")
		}
	}
	called := 0
	_, err := dialPublicUnlid(t.Context(), "tcp", func(context.Context) ([]string, error) { return unlidAnswers(200, strings.NewReader(doc)) }, func(_ context.Context, n, a string) (net.Conn, error) {
		called++
		if a != "104.21.65.244:443" || n != "tcp" {
			t.Fatalf("unsafe destination %s", a)
		}
		return nil, io.EOF
	})
	if called != 1 || err != io.EOF {
		t.Fatal("expected exactly one public attempt")
	}
}

func TestTextProbeBindingAndNoSave(t *testing.T) {
	r := visionFixture(t)
	data, _ := os.ReadFile(r.path)
	view := visionManagement(t, r, nil, 200)
	if !view.Get("text_probe").Bool() || view.Get("native_targets.0.upstream_model").String() != unlidModel {
		t.Fatal("missing advertised capability")
	}
	rev := view.Get("revision").String()
	f := routeFields{BaseURL: defaultURL, Settings: Settings{Upstream: upstream}}
	p := routeChange{Action: "test_text", Revision: rev, ID: legacyID, Fields: &f}
	target, code := r.probeTarget(p)
	if code != 0 || target.key != mainFixtureKey {
		t.Fatal("saved binding")
	}
	f.BaseURL = unlidURL
	if _, code = r.probeTarget(p); code != 400 {
		t.Fatal("reused saved key on URL change")
	}
	f.Upstream = unlidModel
	pub, sk, _ := box.GenerateKey(rand.Reader)
	var nonce [24]byte
	_, _ = rand.Read(nonce[:])
	pk, _ := base64.StdEncoding.DecodeString(view.Get("key_public").String())
	sealed := box.Seal(nil, []byte(strings.Join([]string{rev, "test_text", legacyID, unlidURL, "test-key-un"}, "\n")), &nonce, (*[32]byte)(pk), sk)
	p.KeyBox = base64.StdEncoding.EncodeToString(append(append(pub[:], nonce[:]...), sealed...))
	if target, code = r.probeTarget(p); code != 0 || target.key != "test-key-un" {
		t.Fatal("new key binding")
	}
	f.BaseURL = "https://other.example"
	if _, code = r.probeTarget(p); code != 400 {
		t.Fatal("unbound key")
	}
	f.BaseURL = unlidURL
	p.Revision = "stale"
	if _, code = r.probeTarget(p); code != 409 {
		t.Fatal("stale probe")
	}
	if after, _ := os.ReadFile(r.path); string(after) != string(data) {
		t.Fatal("probe wrote settings")
	}
	for _, status := range []int{200, 401, 429, 500, 204} {
		client := &http.Client{Transport: sendFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			if req.URL.String() != unlidURL+completions || req.Header.Get("Authorization") != "Bearer test-key-un" || len(req.Header) != 2 || strings.Contains(string(raw), "test-key") || gjson.GetBytes(raw, "model").String() != unlidModel {
				t.Fatal("probe request")
			}
			c := strings.TrimPrefix(gjson.GetBytes(raw, "messages.0.content").String(), "Reply only with ")
			body := fmt.Sprintf(`{"choices":[{"message":{"content":"%s"},"finish_reason":"stop"}]}`, c)
			if status == 204 {
				body = reply
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		if err := probeCompletion(t.Context(), client, target); (err == nil) != (status == 200) {
			t.Errorf("status %d error %v", status, err)
		}
	}
}

func TestPrivateRouteTextProbeHandler(t *testing.T) {
	r := visionFixture(t)
	f, err := loadRoutes(r.path)
	if err != nil {
		t.Fatal(err)
	}
	rec := &f.Routes[0]
	rec.Key = "fixture-un-secret"
	rec.BaseURL = unlidURL
	rec.Upstream = unlidModel
	rec.Provider = "unlid"
	if err := f.save(r.path, nil); err != nil {
		t.Fatal(err)
	}
	view := visionManagement(t, r, nil, 200)
	dials := 0
	old := unlidTransport
	t.Cleanup(func() { unlidTransport = old })
	unlidTransport = old.Clone()
	unlidTransport.DialContext = func(_ context.Context, network, address string) (net.Conn, error) {
		dials++
		if address != "api.unlid.ai:443" || network != "tcp" {
			t.Errorf("unexpected probe address %s", address)
		}
		return nil, errDestination
	}
	p := map[string]any{"id": legacyID, "revision": view.Get("revision").String(), "action": "test_text", "settings": map[string]string{"base_url": unlidURL, "upstream_model": unlidModel}}
	got := visionManagement(t, r, p, 502)
	if dials != 1 || got.Get("error").String() != "text_destination" || strings.Contains(got.Raw, rec.Key) {
		t.Fatal("probe was not isolated")
	}
	p["revision"] = "stale"
	visionManagement(t, r, p, 409)
	if dials != 1 || visionManagement(t, r, nil, 200).Get("revision").String() != view.Get("revision").String() {
		t.Fatal("stale probe sent or changed configuration")
	}
}
