package registry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type catalogTransport func(*http.Request) (*http.Response, error)

func (f catalogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCatalogOfflineRestart(t *testing.T) {
	originalModels, originalClient := modelsCatalogStore, codexClientCatalogStore
	originalTransport := http.DefaultTransport
	originalCallback, originalPending := refreshCallback, pendingRefreshChanges
	t.Cleanup(func() {
		modelsCatalogStore, codexClientCatalogStore = originalModels, originalClient
		http.DefaultTransport = originalTransport
		refreshCallback, pendingRefreshChanges = originalCallback, originalPending
	})
	reset := func() {
		modelsCatalogStore = &modelStore{data: originalModels.data}
		codexClientCatalogStore = &codexClientModelsStore{data: originalClient.data}
		refreshCallback, pendingRefreshChanges = nil, nil
	}
	reset()
	dir := t.TempDir()
	online := false
	clientData := testCodexClientCatalog(t, testCodexClientModel("gpt-5.5", 1), testCodexClientModel("future", 2))
	body := `{"claude":[{"id":"claude-future"}],"codex-pro":[{"id":"gpt-future"}]}`
	http.DefaultTransport = catalogTransport(func(req *http.Request) (*http.Response, error) {
		if !online {
			return nil, io.EOF
		}
		data := []byte(body)
		if strings.HasSuffix(req.URL.Path, clientCatalog.filename) {
			data = clientData
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	ctx := context.Background()
	if err := PrepareModelCatalogs(ctx, dir); err == nil {
		t.Fatal("empty volume and failed downloads must block replacement")
	}
	online = true
	if err := PrepareModelCatalogs(ctx, dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, modelCatalog.filename)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A bad or empty remote response must not erase either snapshot.
	for _, body = range []string{"{}", "null", `{"claude":[null]}`, `{"claude":[{"id":"x"},{"id":"x"}]}`} {
		if data := tryRefreshModels(ctx, "invalid"); data != nil {
			t.Fatalf("accepted %s", body)
		}
	}
	reset()
	online = false
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	modelCatalog.start(cancelled, dir)
	clientCatalog.start(cancelled, dir)
	if !bytes.Equal(GetCodexClientModelsJSON(), clientData) || len(GetGeminiModels()) == 0 {
		t.Fatal("lost templates or fallback sections")
	}
	r := GetGlobalRegistry()
	r.RegisterClient("catalog-codex", "codex", GetCodexProModels())
	r.RegisterClient("catalog-claude", "claude", GetClaudeModels())
	defer r.UnregisterClient("catalog-codex")
	defer r.UnregisterClient("catalog-claude")
	if !slices.Contains(r.GetModelProviders("gpt-future"), "codex") || !slices.Contains(r.GetModelProviders("claude-future"), "claude") {
		t.Fatal("remote-only models unavailable at first registration")
	}

	online = true
	body = `{"claude":[{"id":"claude-next"}]}`
	var changed []string
	SetModelRefreshCallback(func(providers []string) { changed = providers })
	next := tryRefreshModels(ctx, "retry")
	if !slices.Equal(changed, []string{"claude"}) || !bytes.Contains(next, []byte("gpt-future")) {
		t.Fatalf("unexpected providers %v or partial refresh lost codex", changed)
	}
	if err := persistCatalog(path, before, next); err != nil {
		t.Fatal(err)
	}
	if err := persistCatalog(path, next, next); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	reset()
	online = false
	if err := PrepareModelCatalogs(ctx, dir); err != nil || GetClaudeModels()[0].ID != "claude-future" {
		t.Fatalf("did not recover previous snapshot offline: %v", err)
	}
}

func TestCatalogRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls []time.Duration
		start := time.Now()
		u := catalogUpdater{refresh: func(context.Context, string) []byte {
			calls = append(calls, time.Since(start))
			if len(calls) < 5 {
				return nil
			}
			return []byte("ok")
		}}
		u.start(ctx, "")
		time.Sleep(modelsRefreshInterval + 76*time.Second)
		synctest.Wait()
		want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 35 * time.Second, 75 * time.Second, 75*time.Second + modelsRefreshInterval}
		if !slices.Equal(calls, want) {
			t.Fatalf("attempts %v, want %v", calls, want)
		}
		cancel()
		synctest.Wait()
	})
}

func TestCatalogFreshness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	data := []byte("snapshot")
	if err := persistCatalog(path, nil, data); err != nil {
		t.Fatal(err)
	}
	u := catalogUpdater{restore: func([]byte, string) error { return nil }}
	if _, delay := u.restoreSnapshot(path); delay < modelsRefreshInterval-time.Minute {
		t.Fatalf("unexpected refresh on fresh start: %s", delay)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if restored, delay := u.restoreSnapshot(path); !bytes.Equal(restored, data) || delay != time.Minute {
		t.Fatalf("stale catalog must serve immediately, delay=%s", delay)
	}
}
