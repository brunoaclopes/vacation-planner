package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	openai "github.com/sashabaranov/go-openai"
)

// fakeServer mimics an OpenAI-compatible server that rejects response_format.
func fakeServer(t *testing.T) (*httptest.Server, *[]string) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			json.NewEncoder(w).Encode(map[string]interface{}{"object": "list", "data": []map[string]string{
				{"id": "claude-sonnet", "object": "model", "owned_by": "proxy"},
				{"id": "text-embedding-3", "object": "model"},
			}})
		case "/v1/chat/completions":
			var req map[string]interface{}
			json.NewDecoder(r.Body).Decode(&req)
			if req["response_format"] != nil {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":{"message":"unsupported response_format","type":"invalid_request_error"}}`))
				return
			}
			json.NewEncoder(w).Encode(map[string]interface{}{
				"id": "x", "object": "chat.completion", "model": req["model"],
				"choices": []map[string]interface{}{{"index": 0, "message": map[string]string{"role": "assistant", "content": "Here: {\"dates\": [\"2027-05-28\"]}"}}},
			})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &auth
}

func TestOpenAICompatible(t *testing.T) {
	srv, auth := fakeServer(t)
	cfg := Config{Provider: ProviderOpenAICompatible, BaseURL: srv.URL + "/v1", Model: "claude-sonnet", APIKey: "k"}

	models, err := cfg.ListModels(context.Background())
	if err != nil || len(models) != 1 || models[0].ID != "claude-sonnet" {
		t.Fatalf("models: %v %v", models, err)
	}
	text, err := cfg.Chat(context.Background(), []openai.ChatCompletionMessage{{Role: "user", Content: "hi"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if ExtractJSON(text) != `{"dates": ["2027-05-28"]}` {
		t.Errorf("unexpected %q", text)
	}
	for _, a := range *auth {
		if a != "Bearer k" {
			t.Errorf("auth header %q", a)
		}
	}
}

func TestExtractJSON(t *testing.T) {
	cases := map[string]string{
		"```json\n[\"a\", \"b]\"]\n```": `["a", "b]"]`,
		"no json":                       "",
		`x {"a": {"b": "}"}} y`:         `{"a": {"b": "}"}}`,
	}
	for in, want := range cases {
		if got := ExtractJSON(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
