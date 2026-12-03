package channel

import (
	"context"
	"encoding/json"
	"testing"
)

func TestConvToolsManifest(t *testing.T) {
	m := Manifest()
	if len(m.Tools) != 5 {
		t.Fatalf("tools: %d", len(m.Tools))
	}
	methods := map[string]bool{}
	for _, tool := range m.Tools {
		methods[tool.Method] = true
		if !tool.AccountRequired {
			t.Fatalf("%s must require account", tool.ID)
		}
		var schema map[string]any
		if err := json.Unmarshal(tool.Params, &schema); err != nil {
			t.Fatal(err)
		}
		if _, ok := schema["properties"].(map[string]any)["auth"]; ok {
			t.Fatalf("%s exposes auth", tool.ID)
		}
		if tool.DefaultEnabled {
			t.Fatalf("%s enabled", tool.ID)
		}
		if err := tool.Validate(); err != nil {
			t.Fatalf("%s: %v", tool.ID, err)
		}
		found := false
		for _, method := range m.Capabilities.Control {
			if method == tool.Method {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing control %s", tool.Method)
		}
	}
	for _, method := range []string{"conv.list", "conv.history", "conv.rename", "conv.delete", "images.generate"} {
		if !methods[method] {
			t.Fatalf("missing tool for %s", method)
		}
	}
}
func TestConvToolsRejectInvalidOffline(t *testing.T) {
	ch, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		method string
		params string
		kind   string
	}{
		{"list", `{}`, "bad_params"},
		{"list", `{"uid":"auto"}`, "bad_params"},
		{"list", `{"uid":"missing","limit":101}`, "bad_params"},
		{"list", `{"uid":"missing","offset":-1}`, "bad_params"},
		{"list", `{"uid":"missing","order":"evil"}`, "bad_params"},
		{"list", `{"uid":"missing","extra":1}`, "bad_params"},
		{"list", `{"uid":1}`, "bad_params"},
		{"list", `{"uid":"missing"}`, "not_found"},
		{"history", `{"uid":"missing","conversation_id":"../x"}`, "bad_params"},
		{"rename", `{"uid":"missing","conversation_id":"abc","title":" "}`, "bad_params"},
		{"delete", `{"uid":"missing","conversation_id":"abc"}`, "bad_params"},
		{"delete", `{"uid":"missing","conversation_id":"abc","confirm":false}`, "bad_params"},
	}
	for _, tc := range cases {
		t.Run(tc.method+tc.params, func(t *testing.T) {
			var eKind string
			switch tc.method {
			case "list":
				_, x := ch.ConvList(context.Background(), json.RawMessage(tc.params))
				if x != nil {
					eKind = x.Kind
				}
			case "history":
				_, x := ch.ConvHistory(context.Background(), json.RawMessage(tc.params))
				if x != nil {
					eKind = x.Kind
				}
			case "rename":
				_, x := ch.ConvRename(context.Background(), json.RawMessage(tc.params))
				if x != nil {
					eKind = x.Kind
				}
			case "delete":
				_, x := ch.ConvDelete(context.Background(), json.RawMessage(tc.params))
				if x != nil {
					eKind = x.Kind
				}
			}
			if eKind != tc.kind {
				t.Fatalf("kind=%q want %q", eKind, tc.kind)
			}
		})
	}
}
