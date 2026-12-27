package ccbridge

import (
	"encoding/json"
	"testing"

	"github.com/tidwall/gjson"
)

func TestDesktopForcedChoiceEffort(t *testing.T) {
	type M = map[string]any
	for _, v := range []struct {
		name                   string
		choice                 any
		wantChoice, wantEffort string
	}{
		{"default", nil, "", "high"},
		{"automatic", "auto", "auto", "high"},
		{"disabled", "none", "none", "high"},
		{"required", "required", "required", ""},
		{"named", M{"type": "function", "name": "fixture_echo"}, "fixture_echo", ""},
		{"custom", M{"type": "custom", "name": "patch"}, "patch", ""},
	} {
		t.Run(v.name, func(t *testing.T) {
			for _, stream := range []bool{true, false} {
				root := M{"model": Alias, "stream": stream, "input": "hello", "tools": []any{M{"type": "function", "name": "fixture_echo"}, M{"type": "custom", "name": "patch"}}, "reasoning": M{"effort": "high"}}
				if v.choice != nil {
					root["tool_choice"] = v.choice
				}
				raw, _ := json.Marshal(root)
				for _, target := range []string{"primary", "other", "alternate"} {
					b := desktopFixture(t, func([]byte) string { return reply })
					var req M
					if err := json.Unmarshal(raw, &req); err != nil {
						t.Fatal(err)
					}
					model := upstream
					if target == "alternate" {
						model = "alternate-model"
					}
					if target == "other" {
						b.id = "other"
					}
					body, _, err := b.toChat(req, false, model)
					if err != nil {
						t.Fatal(err)
					}
					choice := gjson.GetBytes(body, "tool_choice")
					effort := gjson.GetBytes(body, "reasoning_effort")
					if target != "primary" {
						if effort.String() != "high" {
							t.Error("changed another route")
						}
						continue
					}
					actual := choice.String()
					if choice.IsObject() {
						actual = choice.Get("function.name").String()
					}
					if actual != v.wantChoice || effort.String() != v.wantEffort || (v.wantEffort == "" && effort.Exists()) {
						t.Errorf("stream=%t choice=%s effort=%s", stream, actual, effort.String())
					}
				}
			}
		})
	}
}

func TestChoiceBoundaries(t *testing.T) {
	type M = map[string]any
	for _, v := range []struct {
		name                   string
		tools, compact         bool
		choice                 any
		wantChoice, wantEffort string
	}{
		{"without tools", false, false, "required", "", "high"},
		{"with namespace", true, false, M{"type": "function", "namespace": "beta", "name": "lookup"}, "beta__lookup", ""},
		{"compact", true, true, "required", "", ""},
		{"regular", true, false, "auto", "auto", "high"},
	} {
		t.Run(v.name, func(t *testing.T) {
			for _, effort := range []string{"", "ultra", "high", "none"} {
				b := desktopFixture(t, func([]byte) string { return reply })
				req := M{"model": Alias, "input": "hello", "tool_choice": v.choice}
				if effort != "" {
					req["reasoning"] = M{"effort": effort}
				}
				if v.tools {
					req["tools"] = []any{M{"type": "namespace", "name": "beta", "tools": []any{M{"type": "function", "name": "lookup"}}}}
				}
				data, _, err := b.toChat(req, v.compact, upstream)
				if err != nil {
					t.Fatal(err)
				}
				choice := gjson.GetBytes(data, "tool_choice")
				got := choice.String()
				if choice.IsObject() {
					got = choice.Get("function.name").String()
				}
				want := v.wantEffort
				if effort == "none" {
					want = ""
				}
				e := gjson.GetBytes(data, "reasoning_effort")
				if got != v.wantChoice || e.String() != want || e.Exists() != (want != "") || choice.Exists() != (v.wantChoice != "") {
					t.Fatalf("wrong projection for %q, choice %q, effort %q", effort, got, e.String())
				}
			}
		})
	}
}
