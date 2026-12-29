package bot

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

const (
	meowFactsEndpoint    = "https://meowfacts.herokuapp.com/?lang=rus&count=10"
	catFactFetchTimeout  = 1200 * time.Millisecond
	catFactRefillTimeout = 4 * time.Second
)

type catFactCache struct {
	mu        sync.Mutex
	facts     []string
	refilling bool
	endpoint  string
	client    *http.Client
}

func newCatFactCache(endpoint string) *catFactCache {
	if endpoint == "" {
		endpoint = meowFactsEndpoint
	}
	return &catFactCache{
		endpoint: endpoint,
		client:   &http.Client{Timeout: catFactRefillTimeout},
	}
}

func (c *catFactCache) Next(ctx context.Context) string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	if len(c.facts) > 0 {
		fact := c.facts[0]
		c.facts = c.facts[1:]
		needRefill := len(c.facts) <= 2 && !c.refilling
		if needRefill {
			c.refilling = true
		}
		c.mu.Unlock()
		if needRefill {
			go c.refillAsync()
		}
		return fact
	}
	if c.refilling {
		c.mu.Unlock()
		return ""
	}
	c.refilling = true
	c.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, catFactFetchTimeout)
	defer cancel()
	facts := c.fetch(fetchCtx)

	c.mu.Lock()
	c.refilling = false
	if len(facts) == 0 {
		c.mu.Unlock()
		return ""
	}
	first := facts[0]
	if len(facts) > 1 {
		c.facts = append(c.facts, facts[1:]...)
	}
	c.mu.Unlock()
	return first
}

func (c *catFactCache) refillAsync() {
	ctx, cancel := context.WithTimeout(context.Background(), catFactRefillTimeout)
	defer cancel()
	facts := c.fetch(ctx)
	c.mu.Lock()
	c.refilling = false
	if len(facts) > 0 {
		c.facts = append(c.facts, facts...)
	}
	c.mu.Unlock()
}

func (c *catFactCache) fetch(ctx context.Context) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	var payload struct {
		Data []string `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&payload); err != nil {
		return nil
	}
	out := make([]string, 0, len(payload.Data))
	for _, raw := range payload.Data {
		fact := strings.TrimSpace(raw)
		if fact != "" {
			out = append(out, fact)
		}
	}
	return out
}

func (b *Bot) catFactsEnabled(chatID int64) bool {
	if b == nil {
		return false
	}
	return b.llmConfig.CatFactsEnabled(chatID, b.cfg.DownloadCatFactsEnabled)
}

func (b *Bot) fetchCatFact(ctx context.Context) string {
	if b == nil {
		return ""
	}
	if b.catFacts == nil {
		b.catFacts = newCatFactCache("")
	}
	return b.catFacts.Next(ctx)
}

func (b *Bot) nextDownloadCatFact(ctx context.Context, chatID int64) string {
	if !b.catFactsEnabled(chatID) {
		return ""
	}
	return b.fetchCatFact(ctx)
}

func (b *Bot) factCommand(ctx context.Context, message *telegram.Message) error {
	fact := b.fetchCatFact(ctx)
	if fact == "" {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("facts.command.failed"), message.MessageID, nil)
		return err
	}
	_, err := b.telegram.SendMessage(ctx, message.Chat.ID, "=^. .^= "+fact, message.MessageID, nil)
	return err
}

func (b *Bot) catFactTool() llm.Tool {
	return llm.Tool{
		Name:        "get_cat_fact",
		Description: resources.Get("tool.cat_fact.description"),
		Parameters: map[string]any{
			"type": "object", "properties": map[string]any{}, "additionalProperties": false,
		},
		Execute: func(ctx context.Context, _ map[string]string) (string, error) {
			fact := b.fetchCatFact(ctx)
			if fact == "" {
				return resources.Get("tool.cat_fact.failed"), nil
			}
			return fact, nil
		},
	}
}

func appendDownloadFact(text, fact string) string {
	fact = strings.TrimSpace(fact)
	if fact == "" {
		return text
	}
	return text + "\n\n=^. .^= " + fact
}

func (b *Bot) configureFacts(ctx context.Context, message *telegram.Message, arguments string) error {
	mode := strings.ToLower(strings.TrimSpace(arguments))
	switch mode {
	case "", "status":
		key := "facts.control.disabled"
		if b.catFactsEnabled(message.Chat.ID) {
			key = "facts.control.enabled"
		}
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get(key), message.MessageID, nil)
		return err
	case "on", "off":
	default:
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("facts.control.usage"), message.MessageID, nil)
		return err
	}
	if !message.IsPrivate() {
		admin, err := b.isAdmin(ctx, message)
		if err != nil {
			return err
		}
		if !admin {
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("facts.control.admin_only"), message.MessageID, nil)
			return err
		}
	}
	enabled := mode == "on"
	if err := b.llmConfig.SetCatFactsEnabled(message.Chat.ID, enabled); err != nil {
		_, _ = b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("facts.control.save_failed"), message.MessageID, nil)
		return err
	}
	log.Printf("[bot] cat facts chat=%d enabled=%t", message.Chat.ID, enabled)
	key := "facts.control.disabled"
	if enabled {
		key = "facts.control.enabled"
	}
	_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get(key), message.MessageID, nil)
	return err
}
