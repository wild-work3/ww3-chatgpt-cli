package channel

import (
	"context"
	"encoding/json"
	"testing"
)

func TestImageToolOffline(t *testing.T) {
	ch, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var toolFound bool
	for _, tool := range Manifest().Tools {
		if tool.ID == "images-generate" {
			toolFound = true
			var schema map[string]any
			if err := json.Unmarshal(tool.Params, &schema); err != nil {
				t.Fatal(err)
			}
			if tool.Method != "images.generate" {
				t.Fatalf("method: %s", tool.Method)
			}
			required := schema["required"].([]any)
			if len(required) != 1 || required[0] != "prompt" {
				t.Fatalf("required: %v", required)
			}
		}
	}
	if !toolFound {
		t.Fatal("missing images-generate")
	}
	for _, tc := range []struct{ params, kind, scope string }{
		{`null`, "bad_params", "request"},
		{`{"uid":"auto","prompt":"draw"}`, "bad_params", "request"},
		{`{"uid":"chatgpt-anon","prompt":"draw"}`, "bad_params", "request"},
		{`{"uid":"../x","prompt":"draw"}`, "bad_params", "request"},
		{`{"uid":"missing","config":{},"prompt":"draw"}`, "not_found", "account"},
		{`{"uid":"missing","prompt":"draw"}`, "not_found", "account"},
		{`{"prompt":" "}`, "bad_params", "request"},
		{`{"prompt":"draw","n":5}`, "bad_params", "request"},
	} {
		t.Run(tc.params, func(t *testing.T) {
			_, e := ch.ImagesGenerate(context.Background(), json.RawMessage(tc.params))
			if e == nil || e.Kind != tc.kind || e.Scope != tc.scope {
				t.Fatalf("error=%+v want %s/%s", e, tc.kind, tc.scope)
			}
		})
	}
}
