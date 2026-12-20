package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexPrivateVisionTransport(t *testing.T) {
	const model = "gpt-6.2-sol"
	raw := []byte(`{"model":"gpt-6.2-sol","input":[{"role":"user","content":[{"type":"input_text","text":"inspect"},{"type":"input_image","image_url":"data:image/png;base64,fixture"}]}]}`)
	req := executor.Request{Model: model, Payload: raw}
	opts := executor.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: raw, Alt: executor.PrivateVisionAlt}
	a := &auth.Auth{Provider: "codex", Attributes: map[string]string{"websockets": "true", "api_key": "test"}}
	calls := 0
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		data, err := io.ReadAll(r.Body)
		if err != nil || r.URL.String() != "https://chatgpt.com/backend-api/codex/responses" || gjson.GetBytes(data, "tools").Exists() || gjson.GetBytes(data, "store").Bool() || gjson.GetBytes(data, "input.0.content.1.type").String() != "input_image" || gjson.GetBytes(data, "model").String() != model {
			t.Error("unexpected upstream envelope")
		}
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader("private payload"))}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
	e := NewCodexAutoExecutor(&config.Config{})
	if _, err := e.Execute(ctx, a, req, opts); err == nil || strings.Contains(err.Error(), "private payload") || calls != 1 {
		t.Errorf("unexpected redirect or disclosure, requests=%d", calls)
	}
	a.Attributes["base_url"] = "https://example.invalid"
	if _, err := e.Execute(ctx, a, req, opts); err == nil || calls != 1 {
		t.Fatal("custom endpoint not blocked")
	}
}
