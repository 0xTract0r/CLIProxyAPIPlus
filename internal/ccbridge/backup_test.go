package ccbridge

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

func TestPrivateBackupSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes")
	t.Setenv("CPA_CC_CONFIG", path)
	id := strings.Repeat("c", 32)
	primary := routeRecord{routeView: routeView{ID: legacyID, routeFields: routeFields{
		Settings: Settings{Alias: "ds-primary", Upstream: upstream, Vision: "gpt-6-luna", DisplayName: "Daily"},
		BaseURL:  defaultURL, Provider: "Compute Cheap", Mode: recentMode, BackupRouteID: &id,
	}}, Key: "cck_primaryFixture"}
	backup := routeRecord{routeView: routeView{ID: id, routeFields: routeFields{
		Settings: Settings{Alias: "standby", Upstream: "lab/model", Vision: "off", DisplayName: "Rescue"},
		BaseURL:  "https://backup.example.org/v1", Provider: "Alternative",
	}}, Key: "standby-fixture"}
	f := routeFile{Version: 2, Scope: session.CallerScope("owner"), Routes: []routeRecord{primary, backup}}
	save := func() {
		t.Helper()
		data, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save()
	r := New(auth.NewManager(nil, nil, nil))
	current := r.active(Alias)
	if current == nil || current.textTarget().base != defaultURL {
		t.Fatal("expected primary until explicitly activated")
	}
	f.Routes[0].UseBackup = true
	save()
	b := r.active(primary.Alias)
	if b == nil || b.client.Transport != providerTransport || b.key != primary.Key || !b.enhanced() || b.model != primary.Vision {
		t.Fatal("expected isolated text target and original identity")
	}
	calls := 0
	b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		raw, _ := io.ReadAll(req.Body)
		if req.Header.Get("Authorization") != "Bearer "+backup.Key || req.URL.String() != backup.BaseURL+completions ||
			gjson.GetBytes(raw, "model").String() != backup.Upstream || gjson.GetBytes(raw, "reasoning_effort").Exists() || strings.Contains(string(raw), primary.Key) {
			t.Fatal("wrong upstream, model or credential")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	payload := `{"model":"ds-primary","input":"hello"}`
	if code := request(t, b, payload, "owner", "s", false, false).Code; code != 200 || calls != 1 {
		t.Fatalf("HTTP %d, calls %d", code, calls)
	}
	if err := b.checkBackupBody([]byte(`{"messages":[],"max_tokens":150000}`)); err != errLimit {
		t.Fatal("missing window check")
	}
	if err := b.checkBackupBody([]byte(`{"messages":[{"role":"tool","tool_call_id":"missing"}]}`)); err != errFormat {
		t.Fatal("orphan tool result accepted")
	}
	if current.textTarget().key != primary.Key || current.backup != nil {
		t.Fatal("switched in-flight request")
	}
	if !f.activeBackup(id) || !f.validBackups() {
		t.Fatal("active selection missing")
	}
	f.Routes[1].Disabled = true
	if f.valid() {
		t.Fatal("disabled backup accepted")
	}
	f.Routes[1].Disabled = false
	cycle := primary.ID
	f.Routes[1].BackupRouteID = &cycle
	if f.valid() {
		t.Fatal("backup chain accepted")
	}
	f.Routes = f.Routes[:1]
	if f.valid() {
		t.Fatal("dangling backup accepted")
	}
}
