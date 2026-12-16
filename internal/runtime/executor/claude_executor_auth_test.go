package executor

import (
	"context"
	"errors"
	"net/http"
	"testing"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutorDuplicateMetadataIsRequestScoped(t *testing.T) {
	testCases := []struct {
		name string
		run  func(context.Context, *ClaudeExecutor, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) error
	}{
		{
			name: "execute",
			run: func(ctx context.Context, executor *ClaudeExecutor, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errExecute := executor.Execute(ctx, auth, req, opts)
				return errExecute
			},
		},
		{
			name: "stream",
			run: func(ctx context.Context, executor *ClaudeExecutor, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errStream := executor.ExecuteStream(ctx, auth, req, opts)
				return errStream
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			upstreamCalled := false
			transport := roundTripperFunc(func(*http.Request) (*http.Response, error) {
				upstreamCalled = true
				return nil, errors.New("unexpected upstream request")
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := &cliproxyauth.Auth{
				Provider:   "claude",
				Attributes: map[string]string{"api_key": "sk-ant-oat-duplicate-metadata", "auth_kind": "oauth"},
				Metadata: map[string]any{
					"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
					claudeauth.ClaudeDeviceIDsMetadataKey: []string{
						"0000000000000000000000000000000000000000000000000000000000000000",
					},
				},
			}
			req := cliproxyexecutor.Request{
				Model: "claude-opus-5",
				Payload: []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hello"}],` +
					`"metadata":{"user_id":"{}"},"metadata":{"user_id":"{}"}}`),
			}
			errRun := testCase.run(ctx, NewClaudeExecutor(&config.Config{}), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
			if errRun == nil {
				t.Fatal("duplicate metadata error = nil")
			}
			if upstreamCalled {
				t.Fatal("duplicate metadata reached upstream")
			}
			var requestErr cliproxyexecutor.RequestScopedError
			if !errors.As(errRun, &requestErr) || requestErr == nil || !requestErr.IsRequestScoped() {
				t.Fatalf("duplicate metadata error = %T %v, want request-scoped", errRun, errRun)
			}
			var statusErr interface{ StatusCode() int }
			if !errors.As(errRun, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest {
				t.Fatalf("duplicate metadata error = %T %v, want HTTP 400", errRun, errRun)
			}
		})
	}
}

// The v8 upstream OAuth preparer fetched GET /api/oauth/profile before the first
// request and stored account_uuid / organization / checked_at plus a RANDOM
// device pool. Production c6c3d3ab1 had none of that. These tests assert the
// restored production contract: preparation only pins claude_device_ids to the
// production device ID (container claude_device_id or salted SyntheticDeviceID),
// never touches account identity fields and never performs network I/O (there is
// no profile seam left to call).

const claudePrepareContainerDeviceID = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee01"

func claudePrepareAccountIdentityKeys() []string {
	return []string{"account_uuid", "email", "organization_uuid", "organization_name", "claude_account_profile_checked_at"}
}

func TestClaudeExecutorPrepareRequestAuthPinsContainerDeviceWithoutProfile(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{AuthDir: t.TempDir()})
	auth := &cliproxyauth.Auth{
		ID: "claude-farm-credential",
		Attributes: map[string]string{
			"api_key":                               "sk-ant-oat-prepare",
			cliproxyauth.ClaudeDeviceIDAttributeKey: claudePrepareContainerDeviceID,
		},
		Metadata: map[string]any{"type": "claude"},
	}

	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false for an unpinned device pool")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	deviceIDs := claudeauth.NormalizeDeviceIDPool(prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	if len(deviceIDs) != 1 || deviceIDs[0] != claudePrepareContainerDeviceID {
		t.Fatalf("device pool = %#v, want [container claude_device_id]", prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	}
	for _, key := range claudePrepareAccountIdentityKeys() {
		if _, exists := prepared.Metadata[key]; exists {
			t.Fatalf("metadata[%q] = %#v, want unset (no profile prefetch in production)", key, prepared.Metadata[key])
		}
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after the pool was pinned")
	}
}

func TestClaudeExecutorPrepareRequestAuthCorrectsPollutedRandomPool(t *testing.T) {
	const polluted = "0000000000000000000000000000000000000000000000000000000000000000"
	executor := NewClaudeExecutor(&config.Config{AuthDir: t.TempDir()})
	auth := &cliproxyauth.Auth{
		ID: "claude-polluted-credential",
		Attributes: map[string]string{
			"api_key":                               "sk-ant-oat-polluted",
			cliproxyauth.ClaudeDeviceIDAttributeKey: claudePrepareContainerDeviceID,
		},
		Metadata: map[string]any{
			"account_uuid":                        "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{polluted},
		},
	}
	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false for a pool that differs from the container device")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	deviceIDs, ok := prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey].([]string)
	if !ok || len(deviceIDs) != 1 || deviceIDs[0] != claudePrepareContainerDeviceID {
		t.Fatalf("device pool = %#v, want corrected [container claude_device_id]", prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	}
	if got := prepared.Metadata["account_uuid"]; got != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account_uuid = %#v, want existing value left untouched", got)
	}
}

func TestClaudeExecutorPrepareRequestAuthPinsSaltedSyntheticDeviceWithoutContainer(t *testing.T) {
	authDir := t.TempDir()
	executor := NewClaudeExecutor(&config.Config{AuthDir: authDir})
	legacy := []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"1111111111111111111111111111111111111111111111111111111111111111",
	}
	auth := &cliproxyauth.Auth{
		ID:         "claude-non-farm-credential",
		FileName:   "claude-non-farm-credential.json",
		Attributes: map[string]string{"api_key": "sk-ant-oat-non-farm"},
		Metadata:   map[string]any{claudeauth.ClaudeDeviceIDsMetadataKey: legacy},
	}
	want := helps.SyntheticDeviceID(authDir, auth, "sk-ant-oat-non-farm")
	if want == legacy[0] || !claudeauth.ValidDeviceID(want) {
		t.Fatalf("salted SyntheticDeviceID = %q, want a valid value distinct from the legacy pool", want)
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	deviceIDs := claudeauth.NormalizeDeviceIDPool(prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	if len(deviceIDs) != 1 || deviceIDs[0] != want {
		t.Fatalf("device pool = %#v, want [salted SyntheticDeviceID %s]", deviceIDs, want)
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after the salted device was pinned")
	}
}

func TestClaudeExecutorPrepareRequestAuthSkipsAPIKeyCredentials(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{AuthDir: t.TempDir()})
	auth := &cliproxyauth.Auth{
		ID:         "claude-api-key",
		Attributes: map[string]string{"api_key": "sk-ant-api03-not-oauth"},
		Metadata:   map[string]any{},
	}
	if executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = true for an API key credential")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil || prepared != auth {
		t.Fatalf("PrepareRequestAuth() = %p, %v; want unchanged auth", prepared, errPrepare)
	}
	if _, exists := auth.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey]; exists {
		t.Fatal("API key credential received a device pool")
	}
}
