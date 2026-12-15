package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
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
	baseURL     string
	apiKey      string
	model       string
	temperature float64
	timeout     time.Duration
	override    bool
}

type modelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

func (c *Client) defaultEndpoint() targetEndpoint {
	return targetEndpoint{
		baseURL:     c.cfg.LLMBaseURL,
		apiKey:      c.cfg.LLMAPIKey,
		model:       c.cfg.LLMModel,
		temperature: c.cfg.LLMTemperature,
		timeout:     c.cfg.LLMTimeout,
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
