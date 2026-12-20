package bot

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func (b *Bot) llmDisabled(chatID int64) bool {
	return b.llmConfig.Disabled(chatID)
}

func (b *Bot) channelRepliesEnabled(chatID int64) bool {
	return b.llmConfig.ChannelRepliesEnabled(chatID)
}

func (b *Bot) configureChannels(ctx context.Context, message *telegram.Message, argument string) error {
	respond := func(key string) error {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get(key), message.MessageID, nil)
		return err
	}
	if message.IsPrivate() {
		return respond("channels.control.group_only")
	}
	admin, err := b.isAdmin(ctx, message)
	if err != nil {
		return err
	}
	if !admin {
		return respond("channels.control.admin_only")
	}
	value := strings.ToLower(strings.TrimSpace(argument))
	switch value {
	case "", "status":
		if b.channelRepliesEnabled(message.Chat.ID) {
			return respond("channels.control.enabled")
		}
		return respond("channels.control.disabled")
	case "on", "off":
		if b.llmConfig == nil {
			return respond("channels.control.save_failed")
		}
		enabled := value == "on"
		if err := b.llmConfig.SetChannelRepliesEnabled(message.Chat.ID, enabled); err != nil {
			return errors.Join(err, respond("channels.control.save_failed"))
		}
		log.Printf(resources.Get("channels.control.log_changed"), message.Chat.ID, enabled)
		if enabled {
			return respond("channels.control.enabled")
		}
		return respond("channels.control.disabled")
	default:
		return respond("channels.control.usage")
	}
}

func (b *Bot) llmStatus() string {
	if b.llm == nil || !b.llm.Enabled() {
		if b.chatlog == nil {
			return "llm.control.global_disabled"
		}
		return "llm.control.global_disabled_collecting"
	}
	if b.chatlog == nil {
		return "llm.control.enabled_no_archive"
	}
	return "llm.control.enabled"
}

func (b *Bot) configureLLM(ctx context.Context, message *telegram.Message, argument string) error {
	respond := func(key string) error {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get(key), message.MessageID, nil)
		return err
	}
	admin, err := b.isAdmin(ctx, message)
	if err != nil {
		return err
	}
	if !admin {
		return respond("llm.control.admin_only")
	}
	value := strings.ToLower(strings.TrimSpace(argument))
	if value == "" {
		if b.llmDisabled(message.Chat.ID) {
			return respond("llm.control.disabled")
		}
		return respond(b.llmStatus())
	}
	if value != "on" && value != "off" {
		return respond("llm.control.usage")
	}
	if b.llmConfig == nil {
		return respond("llm.control.save_failed")
	}
	disabled := value == "off"
	if err := b.llmConfig.SetDisabled(message.Chat.ID, disabled); err != nil {
		return errors.Join(err, respond("llm.control.save_failed"))
	}
	log.Printf(resources.Get("llm.control.log_changed"), message.Chat.ID, !disabled)
	if disabled {
		b.cancelAgentChat(message.Chat.ID)
		return respond("llm.control.disabled")
	}
	return respond(b.llmStatus())
}

func (b *Bot) rpConfigured() bool {
	return strings.TrimSpace(b.cfg.LLMRPBaseURL) != ""
}

func (b *Bot) rpEnabled(chatID int64) bool {
	return b.rpConfigured() && b.llmConfig != nil && b.llmConfig.RPEnabled(chatID)
}

func (b *Bot) rpEndpoint() *llm.EndpointOverride {
	if !b.rpConfigured() {
		return nil
	}
	return &llm.EndpointOverride{
		BaseURL:     b.cfg.LLMRPBaseURL,
		APIKey:      b.cfg.LLMRPAPIKey,
		Model:       b.cfg.LLMRPModel,
		Temperature: b.cfg.LLMRPTemperature,
		Timeout:     b.cfg.LLMRPTimeout,
	}
}

func (b *Bot) configureRP(ctx context.Context, message *telegram.Message, argument string) error {
	respondText := func(text string) error {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, text, message.MessageID, nil)
		return err
	}
	admin, err := b.isAdmin(ctx, message)
	if err != nil {
		return err
	}
	if !admin {
		return respondText(resources.Get("rp.control.admin_only"))
	}
	value := strings.ToLower(strings.TrimSpace(argument))
	switch value {
	case "", "status":
		if b.llmConfig == nil || !b.llmConfig.RPEnabled(message.Chat.ID) {
			return respondText(resources.Get("rp.control.disabled"))
		}
		if !b.rpConfigured() {
			return respondText(resources.Get("rp.control.not_configured"))
		}
		if b.llm == nil {
			return respondText(resources.Get("rp.control.status_offline"))
		}
		model, err := b.llm.ProbeEndpoint(ctx, *b.rpEndpoint())
		if err == nil {
			return respondText(resources.Format("rp.control.status_online", map[string]any{"model": model}))
		}
		if errors.Is(err, llm.ErrNoModelLoaded) {
			return respondText(resources.Get("rp.control.status_no_model"))
		}
		return respondText(resources.Get("rp.control.status_offline"))
	case "off":
		if b.llmConfig == nil {
			return respondText(resources.Get("rp.control.save_failed"))
		}
		if err := b.llmConfig.SetRPEnabled(message.Chat.ID, false); err != nil {
			return errors.Join(err, respondText(resources.Get("rp.control.save_failed")))
		}
		log.Printf(resources.Get("rp.control.log_changed"), message.Chat.ID, false)
		return respondText(resources.Get("rp.control.disabled_done"))
	case "on":
		if !b.rpConfigured() {
			return respondText(resources.Get("rp.control.not_configured"))
		}
		if b.llmConfig == nil {
			return respondText(resources.Get("rp.control.save_failed"))
		}
		if err := b.llmConfig.SetRPEnabled(message.Chat.ID, true); err != nil {
			return errors.Join(err, respondText(resources.Get("rp.control.save_failed")))
		}
		log.Printf(resources.Get("rp.control.log_changed"), message.Chat.ID, true)
		if b.llm == nil {
			return respondText(resources.Get("rp.control.enabled_offline"))
		}
		model, err := b.llm.ProbeEndpoint(ctx, *b.rpEndpoint())
		if err == nil {
			return respondText(resources.Format("rp.control.enabled_online", map[string]any{"model": model}))
		}
		if errors.Is(err, llm.ErrNoModelLoaded) {
			return respondText(resources.Get("rp.control.enabled_no_model"))
		}
		return respondText(resources.Get("rp.control.enabled_offline"))
	default:
		return respondText(resources.Get("rp.control.usage"))
	}
}
