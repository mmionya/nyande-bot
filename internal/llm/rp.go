package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/resources"
)

var (
	ErrEndpointOffline = errors.New("local RP endpoint is offline")
	ErrNoModelLoaded   = errors.New("no model is loaded on local RP endpoint")
)

const rpProbeTimeout = 5 * time.Second

// EndpointOverride redirects a single Ask call to an alternate OpenAI-compatible
// endpoint (such as a local LM Studio server) while preserving history and tools.
type EndpointOverride struct {
	BaseURL     string
	APIKey      string
	Model       string
	Temperature float64 // Negative keeps the client's default temperature.
	Timeout     time.Duration
}

type targetEndpoint struct {
	baseURL            string
	apiKey             string
	model              string
	temperature        float64
	timeout            time.Duration
	override           bool
	reasoningCfg       map[string]any
	reasoningEffort    string
	reasoningMaxTokens int
}

type modelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

func (c *Client) defaultEndpoint() targetEndpoint {
	return targetEndpoint{
		baseURL:            c.cfg.LLMBaseURL,
		apiKey:             c.cfg.LLMAPIKey,
		model:              c.cfg.LLMModel,
		temperature:        c.cfg.LLMTemperature,
		timeout:            c.cfg.LLMTimeout,
		reasoningEffort:    c.cfg.LLMThinkingEffort,
		reasoningMaxTokens: c.cfg.LLMMaxThinkingTokens,
	}
}

// ResolveModel returns configuredModel when non-empty, or queries GET /models
// on baseURL to pick the currently loaded chat model.
func (c *Client) ResolveModel(ctx context.Context, baseURL, apiKey, configuredModel string) (string, error) {
	if model := strings.TrimSpace(configuredModel); model != "" {
		return model, nil
	}
	return c.fetchLoadedModel(ctx, baseURL, apiKey)
}

// ProbeEndpoint checks whether override is reachable and returns the active
// model ID (using override.Model if explicitly configured, otherwise /models).
func (c *Client) ProbeEndpoint(ctx context.Context, override EndpointOverride) (string, error) {
	detected, err := c.fetchLoadedModel(ctx, override.BaseURL, override.APIKey)
	if err != nil {
		return "", err
	}
	if configured := strings.TrimSpace(override.Model); configured != "" {
		return configured, nil
	}
	return detected, nil
}

func (c *Client) fetchLoadedModel(ctx context.Context, baseURL, apiKey string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", ErrEndpointOffline
	}
	probeCtx, cancel := context.WithTimeout(ctx, rpProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrEndpointOffline, err)
	}
	if key := strings.TrimSpace(apiKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %v", ErrEndpointOffline, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrEndpointOffline, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("%w: HTTP %d", ErrEndpointOffline, resp.StatusCode)
	}
	var parsed modelsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("%w: invalid /models JSON: %v", ErrEndpointOffline, err)
	}
	first := ""
	for _, entry := range parsed.Data {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if first == "" {
			first = id
		}
		if !strings.Contains(strings.ToLower(id), "embed") {
			return id, nil
		}
	}
	if first != "" {
		return first, nil
	}
	return "", ErrNoModelLoaded
}

func rpToolsPrompt(tools []map[string]any) string {
	var prompt strings.Builder
	prompt.WriteString(resources.Get("llm.prompt.application_tools_heading"))

	hasWebSearch := false
	hasSendSticker := false
	firstStickerPack := ""

	for _, tool := range tools {
		if tool["type"] != "function" {
			continue
		}
		fn, ok := tool["function"].(map[string]any)
		if !ok {
			continue
		}
		name, _ := fn["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		desc, _ := fn["description"].(string)
		params, _ := fn["parameters"].(map[string]any)

		if name == "web_search" {
			hasWebSearch = true
		}
		if name == "send_sticker" {
			hasSendSticker = true
			firstStickerPack = firstEnumValue(params, "pack")
		}

		prompt.WriteString("- ")
		prompt.WriteString(name)
		prompt.WriteByte('(')
		prompt.WriteString(formatRPParams(params))
		prompt.WriteString("): ")
		prompt.WriteString(strings.TrimSpace(desc))
		prompt.WriteByte('\n')
	}

	prompt.WriteString(resources.Get("llm.prompt.rp_tools_instruction"))
	if hasWebSearch {
		prompt.WriteString("Example: <tool_call>{\"name\":\"web_search\",\"arguments\":{\"query\":\"weather in Astana today\"}}</tool_call>\n")
	}
	if hasSendSticker {
		if firstStickerPack != "" {
			payload, _ := json.Marshal(map[string]any{
				"name":      "send_sticker",
				"arguments": map[string]string{"pack": firstStickerPack, "emoji": "😺"},
			})
			prompt.WriteString("Example: <tool_call>")
			prompt.Write(payload)
			prompt.WriteString("</tool_call>\n")
		} else {
			prompt.WriteString("Example: <tool_call>{\"name\":\"send_sticker\",\"arguments\":{\"emoji\":\"😺\"}}</tool_call>\n")
		}
	}
	return prompt.String()
}

func formatRPParams(params map[string]any) string {
	props, ok := params["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return ""
	}
	required := map[string]bool{}
	for _, key := range asStringSlice(params["required"]) {
		required[key] = true
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		marker := "?"
		if required[key] {
			marker = "*"
		}
		parts = append(parts, key+marker+": "+formatRPParamType(props[key]))
	}
	return strings.Join(parts, ", ")
}

func formatRPParamType(schema any) string {
	var typeName string
	var enumValues []string
	switch m := schema.(type) {
	case map[string]any:
		typeName, _ = m["type"].(string)
		enumValues = asStringSlice(m["enum"])
	case map[string]string:
		typeName = m["type"]
	}
	if len(enumValues) > 0 {
		limit := len(enumValues)
		truncated := false
		if limit > 6 {
			limit = 6
			truncated = true
		}
		quoted := make([]string, 0, limit)
		for _, v := range enumValues[:limit] {
			quoted = append(quoted, `"`+v+`"`)
		}
		joined := strings.Join(quoted, "|")
		if truncated {
			joined += "|..."
		}
		return joined
	}
	if strings.TrimSpace(typeName) != "" {
		return strings.TrimSpace(typeName)
	}
	return "any"
}

func firstEnumValue(params map[string]any, key string) string {
	props, ok := params["properties"].(map[string]any)
	if !ok {
		return ""
	}
	prop, ok := props[key].(map[string]any)
	if !ok {
		return ""
	}
	vals := asStringSlice(prop["enum"])
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func asStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}
