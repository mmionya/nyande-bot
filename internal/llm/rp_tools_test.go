package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mmionya/nyande-bot/internal/config"
)

func TestRPToolsPromptIncludesBuiltInsParametersAndExamples(t *testing.T) {
	client := New(config.Config{
		LLMBaseURL:   "https://openrouter.ai/api/v1",
		LLMAPIKey:    "k",
		LLMModel:     "default-model",
		LLMWebSearch: true,
	})
	ep := targetEndpoint{baseURL: "http://127.0.0.1:1234/v1", override: true}
	tools := client.requestToolsForEndpoint(ep, Tool{
		Name:        "send_sticker",
		Description: "Send a Telegram sticker.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pack":  map[string]any{"type": "string", "enum": []string{"EdgyCatboy", "beecat_port"}},
				"emoji": map[string]any{"type": "string"},
				"count": map[string]any{"type": "integer"},
			},
		},
	})

	prompt := rpToolsPrompt(tools)
	for _, want := range []string{
		"- current_time():",
		"- web_search(query*: string):",
		`- send_sticker(count?: integer, emoji?: string, pack?: "EdgyCatboy"|"beecat_port"):`,
		`<tool_call>{"name":"web_search","arguments":{"query":"weather in Astana today"}}</tool_call>`,
		`"pack":"EdgyCatboy"`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("rpToolsPrompt missing %q in:\n%s", want, prompt)
		}
	}
}

func TestAskEndpointOverrideUsesRPToolsPromptWithoutAffectingDefault(t *testing.T) {
	var seenPrompts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if len(payload.Messages) > 0 {
			seenPrompts = append(seenPrompts, fmt.Sprint(payload.Messages[0].Content))
		}
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer server.Close()

	client := New(config.Config{
		LLMEnabled:   true,
		LLMBaseURL:   server.URL,
		LLMAPIKey:    "cloud-key",
		LLMModel:     "cloud-model",
		LLMWebSearch: true,
		LLMMaxTokens: 256,
	})
	tool := Tool{
		Name:        "send_sticker",
		Description: "Send sticker",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"emoji": map[string]any{"type": "string"},
			},
		},
	}

	if _, err := client.Ask(context.Background(), Request{
		ChatID: 1,
		Text:   "hi",
		Tools:  []Tool{tool},
		Endpoint: &EndpointOverride{
			BaseURL: server.URL,
			APIKey:  "lm-studio",
			Model:   "reforged-memories-12b-i1",
		},
	}); err != nil {
		t.Fatalf("RP Ask failed: %v", err)
	}
	if _, err := client.Ask(context.Background(), Request{
		ChatID: 2,
		Text:   "hi",
		Tools:  []Tool{tool},
	}); err != nil {
		t.Fatalf("Default Ask failed: %v", err)
	}

	if len(seenPrompts) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(seenPrompts))
	}
	if !strings.Contains(seenPrompts[0], "- web_search(query*: string):") {
		t.Fatalf("RP system prompt missing web_search signature:\n%s", seenPrompts[0])
	}
	if strings.Contains(seenPrompts[1], "- web_search(query*: string):") {
		t.Fatalf("Default system prompt should keep existing format, got RP format:\n%s", seenPrompts[1])
	}
}

func TestParseTextToolCallsFencedAndUnclosedRP(t *testing.T) {
	fenced := "*проверяет* <tool_call>\n```json\n{\"name\":\"web_search\",\"arguments\":{\"query\":\"погода Астана\"}}\n```\n</tool_call>"
	calls := parseTextToolCalls(fenced, 0)
	if len(calls) != 1 || calls[0].Function.Name != "web_search" {
		t.Fatalf("fenced tool call parse failed: %#v", calls)
	}
	if args := decodeArguments(calls[0].Function.Arguments); args["query"] != "погода Астана" {
		t.Fatalf("unexpected fenced args: %#v", args)
	}

	mixed := "*кивает* Сейчас посмотрю <tool_call>{\"name\":\"send_sticker\",\"arguments\":{\"pack\":\"EdgyCatboy\",\"emoji\":\"😺\"}}</tool_call> секунду"
	calls = parseTextToolCalls(mixed, 1)
	if len(calls) != 1 || calls[0].Function.Name != "send_sticker" {
		t.Fatalf("mixed RP tool call parse failed: %#v", calls)
	}

	unclosed := "*смотрит* <tool_call>{\"name\":\"web_search\",\"arguments\":{\"query\":\"astana weather\"}}"
	calls = parseTextToolCalls(unclosed, 2)
	if len(calls) != 1 || calls[0].Function.Name != "web_search" {
		t.Fatalf("unclosed trailing tool call parse failed: %#v", calls)
	}
	if got := formatAnswer(unclosed); got != "*смотрит*" {
		t.Fatalf("formatAnswer with unclosed tool call = %q, want %q", got, "*смотрит*")
	}
}
