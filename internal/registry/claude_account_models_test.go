package registry

import (
	"slices"
	"testing"
)

func TestClaudeAccountModelsReadAllPagesAndCapabilities(t *testing.T) {
	list, err := ReadClaudeAccountModels(func(after string) ([]byte, error) {
		switch after {
		case "":
			return []byte(`{"data":[{"id":"claude-new","display_name":"New","max_input_tokens":1000000,"max_tokens":128000,
    "capabilities":{"image_input":{"supported":true},"thinking":{"supported":true,"types":{"adaptive":{"supported":true},"between_tools":{"supported":true}}},
    "effort":{"supported":true,"low":{"supported":true},"high":{"supported":false},"xhigh":{"supported":true}},
    "server_tools":{"web_search":{"supported":true}}}}],"has_more":true,"last_id":"claude-new"}`), nil
		case "claude-new":
			return []byte(`{"data":[{"id":"claude-next"}],"has_more":false}`), nil
		default:
			t.Fatalf("unexpected cursor %q", after)
			return nil, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	models := list.Models()
	if len(models) != 2 || models[1].ID != "claude-next" {
		t.Fatalf("incomplete list: %v", models)
	}
	m := models[0]
	if m.DisplayName != "New" || m.ContextLength != 1000000 || m.MaxCompletionTokens != 128000 || !slices.Contains(m.SupportedInputModalities, "image") || !*m.NativeCapabilities.WebSearch {
		t.Fatalf("missing metadata: %+v", m)
	}
	if m.Thinking == nil || !m.Thinking.DynamicAllowed || m.Thinking.DisableType != "between_tools" || !slices.Equal(m.Thinking.Levels, []string{"low", "xhigh"}) {
		t.Fatalf("thinking: %+v", m.Thinking)
	}
	m.Thinking.Levels[0] = "changed"
	if list.Models()[0].Thinking.Levels[0] != "low" {
		t.Fatal("registration mutated cached capabilities")
	}
}

func TestClaudeAccountModelsRejectPartialSnapshots(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":[]}`, `{"data":[{}]}`, `{"data":[{"id":"a"}],"has_more":true}`, `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`} {
		if _, err := ReadClaudeAccountModels(func(string) ([]byte, error) { return []byte(body), nil }); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}
