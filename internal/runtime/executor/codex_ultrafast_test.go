package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexUltrafastAccountPolicy(t *testing.T) {
	const ultra = `{"service_tier":"ultrafast"}`
	const model = "gpt-6.2-sol"
	for _, tc := range []struct {
		name, claim, quota, fastModels, model, client, want string
		enabled                                             bool
	}{
		{"matching raw signals", "promax", "promax", "*", model, ultra, "ultrafast", true},
		{"claim only", "proMax", "", "*", "gpt-6-astra", ultra, "ultrafast", true},
		{"quota only", "", "promax", "*", "gpt-6.1-sol", ultra, "ultrafast", true},
		{"enabled model list", "promax", "", "gpt-6.2-astra", "gpt-6.2-astra", ultra, "ultrafast", true},
		{"ordinary pro", "pro", "pro", "*", model, ultra, "priority", true},
		{"unknown raw plan", "", "", "*", model, ultra, "priority", true},
		{"quota conflicts", "promax", "pro", "*", model, ultra, "priority", true},
		{"claim conflicts", "pro", "promax", "*", model, ultra, "priority", true},
		{"Fast and Ultrafast both disabled", "promax", "promax", "", model, ultra, "default", false},
		{"outside fast list", "promax", "", "gpt-6-astra", model, ultra, "default", false},
		{"unsupported model", "promax", "promax", "*", "gpt-6.2-luna", ultra, "priority", true},
		{"omitted client tier", "promax", "", "*", model, "{}", "ultrafast", true},
		{"Ultrafast off ignores client opt-in", "promax", "promax", "*", model, ultra, "priority", false},
		{"independent switch", "promax", "", "", model, `{"service_tier":"auto"}`, "ultrafast", true},
		{"unsupported with Fast off", "promax", "", "", "gpt-5.6", "{}", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{
				Provider: "codex", Attributes: map[string]string{"plan_type": tc.claim, "fast_models": tc.fastModels},
				Metadata: map[string]any{
					"ultrafast": tc.enabled, "plan_type": "pro", "tier_override": "codex_pro",
					"quota_snapshot": map[string]any{"usage": map[string]any{"plan_type": tc.quota}},
				},
			}
			out := applyCodexServiceTierPolicy([]byte(tc.client), auth, tc.model)
			if got := gjson.GetBytes(out, "service_tier").String(); got != tc.want {
				t.Fatalf("tier = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCodexFastLeaseIndependenceIgnoresServiceTier guards decision point 2: the
// independenceBody is lease-only, and the fast-lease independence decision must not
// change when the account-owned service_tier changes (including the new ultrafast
// tier). codexFastIndependentRequestEligibility never reads service_tier, so a
// request that is lease-independent at priority/default must stay independent at
// ultrafast, and never flips because of the premium tier.
func TestCodexFastLeaseIndependenceIgnoresServiceTier(t *testing.T) {
	req := cliproxyexecutor.Request{Model: "gpt-6.2-sol", Payload: []byte(`{"model":"gpt-6.2-sol","input":"hello"}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("codex")}

	// Same complete request, only service_tier differs. fast is held true so the only
	// variable is the tier the account policy would stamp onto the independence body.
	base, baseReason := codexFastIndependentRequestEligibility(context.Background(), req,
		opts, []byte(`{"model":"gpt-6.2-sol","input":"hello"}`), true)
	if !base {
		t.Fatalf("base request must be lease-independent for the invariant to be meaningful; reason=%s", baseReason)
	}
	for _, tier := range []string{"default", "priority", "ultrafast", "fast", "auto", "flex"} {
		body := []byte(`{"model":"gpt-6.2-sol","input":"hello","service_tier":"` + tier + `"}`)
		got, reason := codexFastIndependentRequestEligibility(context.Background(), req, opts, body, true)
		if got != base {
			t.Fatalf("service_tier=%q changed lease independence: got=%t want=%t reason=%s", tier, got, base, reason)
		}
	}

	// The real independenceBody is produced by applyCodexServiceTierPolicy. An
	// Ultrafast account (ultrafast tier) and a priority account (priority tier) both
	// keep the same lease-independence result as the untiered base.
	ultra := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"plan_type": "promax"},
		Metadata: map[string]any{"ultrafast": true}}
	priority := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"plan_type": "pro", "fast_models": "*"}}
	for _, auth := range []*cliproxyauth.Auth{ultra, priority} {
		policyBody := applyCodexServiceTierPolicy([]byte(`{"model":"gpt-6.2-sol","input":"hello"}`), auth, "gpt-6.2-sol")
		fast := codexFastEnabled(auth, "gpt-6.2-sol")
		if !fast {
			t.Fatalf("account %q must be fast-enabled for this check", auth.Attributes["plan_type"])
		}
		got, reason := codexFastIndependentRequestEligibility(context.Background(), req, opts, policyBody, fast)
		if got != base {
			t.Fatalf("policy tier %q changed lease independence: got=%t want=%t reason=%s; body=%s",
				gjson.GetBytes(policyBody, "service_tier").String(), got, base, reason, policyBody)
		}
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
		{"compact server enabled", "openai-response", "promax", "", "ultrafast", false, false, true},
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
				Metadata:   map[string]any{"access_token": "fixture", "ultrafast": tc.want == "ultrafast"}}
			body := `{"model":"gpt-6.2-sol","input":"hello","service_tier":"ultrafast","prompt_cache_key":"ultra-fixture"}`
			if tc.format == "openai" {
				body = `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hello"}],"service_tier":"ultrafast"}`
			}
			if tc.want == "ultrafast" {
				body = strings.ReplaceAll(body, `"service_tier":"ultrafast",`, "")
				body = strings.ReplaceAll(body, `,"service_tier":"ultrafast"`, "")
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
