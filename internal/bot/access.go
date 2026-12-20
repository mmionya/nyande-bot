package bot

import (
	"context"
	"errors"
	"log"
	"strconv"

	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func isChannelMessage(message *telegram.Message) bool {
	if message == nil {
		return false
	}
	if message.IsAutomaticForward {
		return true
	}
	if message.SenderChat == nil {
		return false
	}
	return message.SenderChat.Type == "channel" || (message.SenderChat.Type == "" && message.SenderChat.ID != message.Chat.ID)
}

func (b *Bot) blockedMessage(message *telegram.Message) bool {
	// Telegram does not identify the person behind sender_chat. By default,
	// block sender_chat so a banned user cannot switch to a channel identity to
	// bypass bans, unless an admin explicitly enabled channel replies for the chat.
	if b.access == nil {
		return false
	}
	if message.SenderChat != nil {
		if b.channelRepliesEnabled(message.Chat.ID) && isChannelMessage(message) {
			return false
		}
		return true
	}
	return message.From == nil || b.access.IsBanned(strconv.FormatInt(message.From.ID, 10))
}

func (b *Bot) rejectBlockedUpdate(ctx context.Context, update telegram.Update) (bool, error) {
	if query := update.PreCheckoutQuery; query != nil && b.access != nil && b.access.IsBanned(strconv.FormatInt(query.From.ID, 10)) {
		return true, b.telegram.AnswerPreCheckout(ctx, query.ID, false, resources.Get("access.blocked"))
	}
	if callback := update.CallbackQuery; callback != nil && b.access != nil && b.access.IsBanned(strconv.FormatInt(callback.From.ID, 10)) {
		if callback.Message != nil && b.silentModeration(callback.Message.Chat.ID) {
			return true, nil
		}
		return true, b.telegram.AnswerCallback(ctx, callback.ID, resources.Get("access.blocked"), "", true)
	}
	message := update.Message
	if message == nil {
		message = update.EditedMessage
	}
	if message == nil || !b.blockedMessage(message) {
		return false, nil
	}
	// Bans stop bot services, but must not exempt a user from link moderation.
	if b.linkDeletionEnabled(message.Chat.ID) {
		if urls := extractURLs(message); len(urls) > 0 {
			return true, b.handleLinks(ctx, message, urls, false)
		}
	}
	return true, nil
}

func (b *Bot) isBotOwner(message *telegram.Message) bool {
	return b.access != nil && message != nil && message.SenderChat == nil &&
		message.From != nil && !message.From.IsBot &&
		b.access.IsOwner(strconv.FormatInt(message.From.ID, 10))
}

func (b *Bot) botBanCommand(ctx context.Context, message *telegram.Message, command, arguments string) error {
	if message.ForwardOrigin != nil || message.IsAutomaticForward {
		return nil
	}
	respond := func(key string) error {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get(key), message.MessageID, nil)
		return err
	}
	if !b.isBotOwner(message) {
		return respond("access.owner_only")
	}
	// Ban commands accept exactly the same unambiguous reply/ID targets as link permissions.
	target, err := linkPermissionTarget(message, arguments)
	if err != nil {
		return respond("access.telegram_usage")
	}
	id := strconv.FormatInt(target, 10)
	if target == b.identity.ID || b.access.IsOwner(id) {
		return respond("access.protected")
	}
	banned := command == "botban"
	if err := b.access.SetBanned(id, banned); err != nil {
		return errors.Join(err, respond("access.save_failed"))
	}
	if banned {
		b.cancelAgentUser(target)
	}
	log.Printf(resources.Get("telegram.log.access"), message.From.ID, target, banned)
	key := "access.unbanned"
	if banned {
		key = "access.banned"
	}
	_, err = b.telegram.SendMessage(ctx, message.Chat.ID, resources.Format(key, map[string]any{"id": id}), message.MessageID, nil)
	return err
}
