package bot

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/monopoly"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

func (b *Bot) initMonopoly(ctx context.Context) {
	if b.monopoly == nil {
		b.monopoly = monopoly.NewManager(func(snap monopoly.RoomSnapshot) {
			if snap.ChatID == 0 || snap.WinnerID == 0 || b.telegram == nil {
				return
			}
			winnerName := ""
			winnerMoney := 0
			for _, p := range snap.Players {
				if p.ID == snap.WinnerID {
					winnerName = p.Name
					winnerMoney = p.Money
					break
				}
			}
			if winnerName == "" {
				return
			}
			notifyCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			text := fmt.Sprintf(resources.Get("telegram.monopoly.finished"), winnerName, winnerMoney)
			if _, err := b.telegram.SendMessage(notifyCtx, snap.ChatID, text, 0, nil); err != nil {
				log.Printf("[monopoly] failed to announce winner chat=%d: %v", snap.ChatID, err)
			}
		})
	}
	if b.cfg.MonopolyListenAddr == "" {
		return
	}
	srv := monopoly.NewServer(monopoly.ServerConfig{
		ListenAddr: b.cfg.MonopolyListenAddr,
		CertFile:   b.cfg.MonopolyTLSCert,
		KeyFile:    b.cfg.MonopolyTLSKey,
		BotToken:   b.cfg.BotToken,
	}, b.monopoly)
	if err := srv.Start(ctx); err != nil {
		log.Printf("[monopoly] Mini App server failed to start: %v", err)
	}
}

func (b *Bot) monopolyCommand(ctx context.Context, message *telegram.Message) error {
	if b.cfg.MonopolyPublicURL == "" || b.monopoly == nil {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("telegram.monopoly.disabled"), message.MessageID, nil)
		return err
	}
	if message.From == nil || message.SenderChat != nil {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("telegram.monopoly.account_required"), message.MessageID, nil)
		return err
	}
	room, created := b.monopoly.CreateOrGetForChat(message.Chat.ID, message.From.ID, message.From.DisplayName())
	return b.sendMonopolyInvite(ctx, message.Chat.ID, message.MessageID, message.IsPrivate(), room.ID(), created)
}

func (b *Bot) handleMonopolyStartParam(ctx context.Context, message *telegram.Message, arg string) (bool, error) {
	if !strings.HasPrefix(arg, "monopoly_") {
		return false, nil
	}
	roomID := strings.TrimSpace(strings.TrimPrefix(arg, "monopoly_"))
	if roomID == "" || b.cfg.MonopolyPublicURL == "" || b.monopoly == nil {
		return false, nil
	}
	if _, ok := b.monopoly.Get(roomID); !ok {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("telegram.monopoly.not_found"), message.MessageID, nil)
		return true, err
	}
	return true, b.sendMonopolyInvite(ctx, message.Chat.ID, message.MessageID, true, roomID, false)
}

func (b *Bot) sendMonopolyInvite(ctx context.Context, chatID int64, replyTo int, isPrivate bool, roomID string, created bool) error {
	webURL := b.cfg.MonopolyPublicURL + "?room=" + url.QueryEscape(roomID)
	var button telegram.InlineKeyboardButton
	if isPrivate {
		button = telegram.InlineKeyboardButton{
			Text:   resources.Get("telegram.monopoly.open_button"),
			WebApp: &telegram.WebAppInfo{URL: webURL},
		}
	} else if b.cfg.MonopolyAppShortName != "" && b.identity.Username != "" {
		directURL := fmt.Sprintf("https://t.me/%s/%s?startapp=room_%s",
			b.identity.Username, url.PathEscape(b.cfg.MonopolyAppShortName), url.QueryEscape(roomID))
		button = telegram.InlineKeyboardButton{
			Text: resources.Get("telegram.monopoly.open_button"),
			URL:  directURL,
		}
	} else if b.identity.Username != "" {
		deepLink := fmt.Sprintf("https://t.me/%s?start=monopoly_%s",
			b.identity.Username, url.QueryEscape(roomID))
		button = telegram.InlineKeyboardButton{
			Text: resources.Get("telegram.monopoly.open_button"),
			URL:  deepLink,
		}
	} else {
		button = telegram.InlineKeyboardButton{
			Text: resources.Get("telegram.monopoly.open_button"),
			URL:  webURL,
		}
	}

	key := "telegram.monopoly.existing"
	if created {
		key = "telegram.monopoly.created"
	}
	markup := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{{button}},
	}
	_, err := b.telegram.SendMessage(ctx, chatID, resources.Get(key), replyTo, markup)
	return err
}
