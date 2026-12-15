package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/resources"
)

const (
	embedRetryDelay   = 5 * time.Minute
	embedTimeout      = 8 * time.Second
	maxEmbeddingRunes = 2000
)

type embeddingResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// EmbeddingsEnabled reports whether semantic embedding requests are configured.
func (c *Client) EmbeddingsEnabled() bool {
	return c != nil && c.cfg.LLMEnabled && strings.TrimSpace(c.cfg.LLMEmbeddingModel) != ""
}

// EmbeddingModel returns the configured embedding model identifier.
func (c *Client) EmbeddingModel() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.cfg.LLMEmbeddingModel)
}

func (c *Client) embedReady() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !time.Now().Before(c.embedRetryAt)
}

func (c *Client) markEmbedFailed(err error) {
	c.mu.Lock()
	c.embedRetryAt = time.Now().Add(embedRetryDelay)
	c.mu.Unlock()
	log.Printf(resources.Get("llm.log.embedding_failed"), embedRetryDelay, err)
}

// Embed fetches an embedding vector for input, returning (nil, nil) when
// disabled, empty, or in temporary backoff after a recent failure.
func (c *Client) Embed(ctx context.Context, input string) ([]float32, error) {
	if !c.EmbeddingsEnabled() || !c.embedReady() {
		return nil, nil
	}
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, nil
	}
	runes := []rune(input)
	if len(runes) > maxEmbeddingRunes {
		input = string(runes[:maxEmbeddingRunes])
	}
	embedCtx, cancel := context.WithTimeout(ctx, embedTimeout)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"model": c.EmbeddingModel(),
		"input": input,
	})
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(c.cfg.LLMBaseURL, "/") + "/embeddings"
	request, err := http.NewRequestWithContext(embedCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.cfg.LLMAPIKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("HTTP-Referer", "https://github.com/mmionya/nyande-bot")
	request.Header.Set("X-Title", "nyande-bot")

	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() == nil {
			c.markEmbedFailed(err)
		}
		return nil, err
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024))
	if err != nil {
		if ctx.Err() == nil {
			c.markEmbedFailed(err)
		}
		return nil, err
	}
	var parsed embeddingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		err = fmt.Errorf("decode embeddings (HTTP %d): %w", response.StatusCode, err)
		c.markEmbedFailed(err)
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		err = fmt.Errorf("embeddings HTTP %d: %s", response.StatusCode, truncate(msg, 500))
		c.markEmbedFailed(err)
		return nil, err
	}
	if len(parsed.Data) == 0 || len(parsed.Data[0].Embedding) == 0 {
		err = fmt.Errorf("embeddings response contained no vector")
		c.markEmbedFailed(err)
		return nil, err
	}
	raw := parsed.Data[0].Embedding
	vec := make([]float32, len(raw))
	for i, v := range raw {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			err = fmt.Errorf("embeddings vector contained non-finite value")
			c.markEmbedFailed(err)
			return nil, err
		}
		f := float32(v)
		if math.IsInf(float64(f), 0) {
			err = fmt.Errorf("embeddings vector overflowed float32")
			c.markEmbedFailed(err)
			return nil, err
		}
		vec[i] = f
	}
	return vec, nil
}
