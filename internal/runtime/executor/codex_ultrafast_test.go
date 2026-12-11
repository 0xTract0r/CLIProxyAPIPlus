package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexUltrafastAccountPolicy(t *testing.T) {
	const ultra = `{"service_tier":"ultrafast"}`
	const model = "gpt-6.2-sol"
	for _, tc := range []struct {
		name, claim, quota, fastModels, model, client, want string
	}{
		{"matching raw signals", "promax", "promax", "*", model, ultra, "ultrafast"},
		{"claim only", "proMax", "", "*", "gpt-6-astra", ultra, "ultrafast"},
		{"quota only", "", "promax", "*", "gpt-6.1-sol", ultra, "ultrafast"},
		{"enabled model list", "promax", "", "gpt-6.2-astra", "gpt-6.2-astra", ultra, "ultrafast"},
		{"ordinary pro", "pro", "pro", "*", model, ultra, "priority"},
		{"unknown raw plan", "", "", "*", model, ultra, "priority"},
		{"quota conflicts", "promax", "pro", "*", model, ultra, "priority"},
		{"claim conflicts", "pro", "promax", "*", model, ultra, "priority"},
		{"fast disabled", "promax", "promax", "", model, ultra, "default"},
		{"outside fast list", "promax", "", "gpt-6-astra", model, ultra, "default"},
		{"unsupported model", "promax", "promax", "*", "gpt-6.2-luna", ultra, "priority"},
		{"injected tier without client opt-in", "promax", "", "*", model, "{}", "priority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{
				Provider: "codex", Attributes: map[string]string{"plan_type": tc.claim, "fast_models": tc.fastModels},
				Metadata: map[string]any{
					"plan_type": "pro", "tier_override": "codex_pro",
					"quota_snapshot": map[string]any{"usage": map[string]any{"plan_type": tc.quota}},
				},
			}
			out := applyCodexServiceTierPolicy([]byte(ultra), []byte(tc.client), auth, tc.model)
			if got := gjson.GetBytes(out, "service_tier").String(); got != tc.want {
				t.Fatalf("tier = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodexUltrafastOutbound(t *testing.T) {
	const model = "gpt-6.2-sol"
	for _, tc := range []struct {
		name, format, plan, fast, want string
		ws, stream, compact            bool
	}{
		{"HTTP execute", "openai-response", "promax", "*", "ultrafast", false, false, false},
		{"HTTP stream", "openai", "promax", "*", "ultrafast", false, true, false},
		{"WS prewarm and main", "openai-response", "promax", "*", "ultrafast", true, false, false},
		{"WS stream", "openai-response", "promax", "*", "ultrafast", true, true, false},
		{"WS ordinary pro", "openai-response", "pro", "*", "priority", true, false, false},
		{"HTTP disabled", "openai-response", "promax", "", "default", false, false, false},
		{"compact disabled", "openai-response", "promax", "", "default", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prewarm, main := make(chan []byte, 1), make(chan []byte, 1)
			var server *httptest.Server
			if tc.ws {
				server = fastPrewarmUpstream(t, "resp_warm", "resp_main", prewarm, main)
			} else {
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					main <- body
					if tc.compact {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"id":"resp_1","object":"response.compaction","output":[]}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_main","object":"response","output":[]}}`+"\n\n")
				}))
			}
			defer server.Close()
			auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "codex", ProxyURL: "direct",
				Attributes: map[string]string{"fast_models": tc.fast, "plan_type": tc.plan, "base_url": server.URL},
				Metadata:   map[string]any{"access_token": "fixture"}}
			body := `{"model":"gpt-6.2-sol","input":"hello","service_tier":"ultrafast","prompt_cache_key":"ultra-fixture"}`
			if tc.format == "openai" {
				body = `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hello"}],"service_tier":"ultrafast"}`
			}
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(body)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(tc.format), Stream: tc.stream}
			if tc.compact {
				opts.Alt = "responses/compact"
			}
			cfg := &config.Config{}
			var exec cliproxyauth.ProviderExecutor = NewCodexExecutor(cfg)
			if tc.ws {
				auto := NewCodexAutoExecutor(cfg)
				defer auto.CloseExecutionSession(codexFastSessionFallbackID(opts, req))
				exec = auto
			}
			if tc.stream {
				result, err := exec.ExecuteStream(context.Background(), auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if _, err := exec.Execute(context.Background(), auth, req, opts); err != nil {
				t.Fatal(err)
			}
			if tc.ws {
				if got := gjson.GetBytes(receiveFrame(t, prewarm, "prewarm"), "service_tier").String(); got != tc.want {
					t.Errorf("prewarm tier = %q, want %q", got, tc.want)
				}
			}
			if got := gjson.GetBytes(receiveFrame(t, main, "main"), "service_tier").String(); got != tc.want {
				t.Errorf("outbound tier = %q, want %q", got, tc.want)
			}
		})
	}
}
