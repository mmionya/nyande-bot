package bot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mmionya/nyande-bot/internal/access"
	"github.com/mmionya/nyande-bot/internal/chatlog"
	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/downloader"
	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/memory"
	"github.com/mmionya/nyande-bot/internal/monopoly"
	"github.com/mmionya/nyande-bot/internal/quotes"
	"github.com/mmionya/nyande-bot/internal/reminders"
	"github.com/mmionya/nyande-bot/internal/telegram"
	"github.com/mmionya/nyande-bot/resources"
)

const silentModerationTrigger = "blahajblahajblahaj"

const maxConcurrentDownloads = 3

type adminKey struct {
	ChatID int64
	UserID int64
}

type Bot struct {
	cfg          config.Config
	access       *access.Store
	telegram     *telegram.Client
	downloader   *downloader.Downloader
	llm          *llm.Client
	memories     *memory.Store
	state        *State
	allowlist    *allowlist
	linkConfig   *linkDeletionSettings
	llmConfig    *llmChatSettings
	stickerPacks *stickerPackStore
	stickerCache stickerSetCache
	identity     telegram.User
	media        *mediaCache
	chatlog      *chatlog.Store
	reminders    *reminders.Store
	quotes       *quotes.Store
	musicMu      sync.Mutex
	music        *telegramMusic
	agentMu      sync.Mutex
	agentJobs    map[int64]*agentJob
	agentClosing bool
	agentWG      sync.WaitGroup
	lifecycleMu  sync.Mutex
	runCancel    context.CancelFunc
	runDone      chan struct{}
	closing      bool
	updateWG     sync.WaitGroup
	closeOnce    sync.Once
	closeErr     error

	updateLocks     sync.Map
	downloadSemOnce sync.Once
	downloadSem     chan struct{}
	adminMu         sync.Mutex
	adminCache      map[adminKey]adminEntry
	tttMu           sync.Mutex
	tttGames        map[int64]*ticTacToeGame
	tttPending      map[int64]gameChallenge
	checkersMu      sync.Mutex
	checkers        map[int64]*checkersGame
	checkersPending map[int64]gameChallenge
	wordleMu        sync.Mutex
	wordleGames     map[wordleKey]*wordleGame
	sleepMu         sync.Mutex
	sleepActive     map[int64]bool
	mentionAllMu    sync.Mutex
	mentionAllLast  map[int64]time.Time
	monopoly        *monopoly.Manager
}

func New(cfg config.Config) (*Bot, error) {
	banPath := cfg.BannedUsersFile
	if banPath == "" {
		banPath = ".nyande-banned-users.json"
	}
	users, err := access.Open(banPath, cfg.BotOwnerIDs)
	if err != nil {
		return nil, fmt.Errorf(resources.Get("telegram.error.load_bans"), err)
	}
	allowed, err := loadAllowlist(cfg.AllowedLinksFile)
	if err != nil {
		return nil, fmt.Errorf(resources.Get("telegram.error.load_allowed_links"), err)
	}
	linkConfig, err := loadLinkDeletionSettings(cfg.LinkModerationFile)
	if err != nil {
		return nil, fmt.Errorf(resources.Get("telegram.error.load_moderation"), err)
	}
	llmSettingsPath := cfg.LLMSettingsFile
	if llmSettingsPath == "" {
		llmSettingsPath = ".nyande-telegram-llm.json"
	}
	llmConfig, err := loadLLMChatSettings(llmSettingsPath)
	if err != nil {
		return nil, fmt.Errorf(resources.Get("llm.control.load_failed"), err)
	}
	stickerPacksPath := cfg.StickerPacksFile
	if stickerPacksPath == "" {
		stickerPacksPath = ".nyande-sticker-packs.json"
	}
	stickerPacks, err := loadStickerPackStore(stickerPacksPath)
	if err != nil {
		return nil, fmt.Errorf(resources.Get("telegram.stickers.load_failed"), err)
	}
	var memories *memory.Store
	if cfg.LLMMemoryEnabled {
		memories, err = memory.Open(cfg.LLMMemoryFile, cfg.LLMMemoryMax)
		if err != nil {
			return nil, fmt.Errorf(resources.Get("telegram.error.open_memory"), err)
		}
	}
	var chatlogStore *chatlog.Store
	if cfg.ChatLogEnabled {
		chatlogStore, err = chatlog.Open(cfg.ChatLogFile, cfg.ChatLogMaxPerChat, cfg.StorageEncryptionKey)
		if err != nil {
			if memories != nil {
				_ = memories.Close()
			}
			return nil, fmt.Errorf(resources.Get("chatlog.error.open_chat_log_database"), err)
		}
	}
	remindersStore, err := reminders.Open(cfg.ReminderDBFile)
	if err != nil {
		if memories != nil {
			_ = memories.Close()
		}
		if chatlogStore != nil {
			_ = chatlogStore.Close()
		}
		return nil, fmt.Errorf(resources.Get("reminders.error.open_reminders_database"), err)
	}
	quoteStore, err := quotes.Open(cfg.QuoteDBFile)
	if err != nil {
		_ = remindersStore.Close()
		if memories != nil {
			_ = memories.Close()
		}
		if chatlogStore != nil {
			_ = chatlogStore.Close()
		}
		return nil, fmt.Errorf(resources.Get("telegram.error.open_quotes"), err)
	}
	return &Bot{
		cfg: cfg, access: users, telegram: telegram.New(cfg.BotToken), downloader: downloader.New(cfg),
		llm: llm.New(cfg), memories: memories, chatlog: chatlogStore, reminders: remindersStore, state: NewState(), allowlist: allowed, linkConfig: linkConfig, media: newMediaCache(512),
		adminCache: make(map[adminKey]adminEntry),
		tttGames:   make(map[int64]*ticTacToeGame), tttPending: make(map[int64]gameChallenge),
		checkers: make(map[int64]*checkersGame), checkersPending: make(map[int64]gameChallenge),
		wordleGames: make(map[wordleKey]*wordleGame),
		sleepActive: make(map[int64]bool),
		quotes:       quoteStore,
		llmConfig:    llmConfig,
		stickerPacks: stickerPacks,
	}, nil
}

func (b *Bot) Close() error {
	b.closeOnce.Do(func() {
		b.lifecycleMu.Lock()
		b.closing = true
		if b.runCancel != nil {
			b.runCancel()
		}
		done := b.runDone
		b.lifecycleMu.Unlock()
		b.agentShutdown()
		if done != nil {
			<-done
		}
		b.updateWG.Wait()
		if b.llm != nil {
			b.llm.WaitSummaries()
		}
		var errs []error
		if b.quotes != nil {
			if err := b.quotes.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if b.memories != nil {
			if err := b.memories.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if b.chatlog != nil {
			if err := b.chatlog.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if b.reminders != nil {
			if err := b.reminders.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		b.closeErr = errors.Join(errs...)
	})
	return b.closeErr
}

func (b *Bot) Run(ctx context.Context) error {
	b.lifecycleMu.Lock()
	if b.closing || b.runDone != nil {
		b.lifecycleMu.Unlock()
		return errors.New("bot has already been started or closed")
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	b.runCancel, b.runDone = cancel, done
	b.lifecycleMu.Unlock()
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
		close(done)
	}()
	identity, err := b.telegram.GetMe(ctx)
	if err != nil {
		return fmt.Errorf(resources.Get("telegram.bot.error.identity"), err)
	}
	b.identity = identity
	log.Printf(resources.Get("telegram.log.started"), identity.Username, identity.ID, b.cfg.String())
	b.initMonopoly(ctx)
	workers.Go(func() { b.reminderLoop(ctx) })
	workers.Go(func() { b.memorySleepLoop(ctx) })
	workers.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if b.media != nil {
					b.media.prune()
				}
			}
		}
	})
	commands := []map[string]string{
		{"command": "help", "description": resources.Get("telegram.command.help")},
		{"command": "all", "description": resources.Get("telegram.command.all")},
		{"command": "agent", "description": resources.Get("telegram.command.agent")},
		{"command": "agentstatus", "description": resources.Get("telegram.command.agentstatus")},
		{"command": "agentstop", "description": resources.Get("telegram.command.agentstop")},
		{"command": "translate", "description": resources.Get("telegram.command.translate")},
		{"command": "search", "description": resources.Get("telegram.command.search")},
		{"command": "play", "description": resources.Get("telegram.command.play")},
		{"command": "botban", "description": resources.Get("telegram.command.botban")},
		{"command": "botunban", "description": resources.Get("telegram.command.botunban")},
		{"command": "linkdelete", "description": resources.Get("telegram.command.linkdelete")},
		{"command": "llm", "description": resources.Get("telegram.command.llm")},
		{"command": "channels", "description": resources.Get("telegram.command.channels")},
		{"command": "rp", "description": resources.Get("telegram.command.rp")},
		{"command": "permitlinks", "description": resources.Get("telegram.command.permitlinks")},
		{"command": "revokelinks", "description": resources.Get("telegram.command.revokelinks")},
		{"command": "ttt", "description": resources.Get("telegram.command.ttt")},
		{"command": "checkers", "description": resources.Get("telegram.command.checkers")},
		{"command": "wordle", "description": resources.Get("telegram.command.wordle")},
		{"command": "monopoly", "description": resources.Get("telegram.command.monopoly")},
		{"command": "quote", "description": resources.Get("telegram.command.quote")},
		{"command": "donate", "description": resources.Get("telegram.command.donate")},
		{"command": "stats", "description": resources.Get("telegram.command.stats")},
		{"command": "reset", "description": resources.Get("telegram.command.reset")},
		{"command": "remember", "description": resources.Get("telegram.command.remember")},
		{"command": "remember_chat", "description": resources.Get("telegram.command.remember_chat")},
		{"command": "memory", "description": resources.Get("telegram.command.memory")},
		{"command": "pin_memory", "description": resources.Get("telegram.command.pin_memory")},
		{"command": "forget", "description": resources.Get("telegram.command.forget")},
		{"command": "forget_all", "description": resources.Get("telegram.command.forget_all")},
		{"command": "memory_sleep", "description": resources.Get("telegram.command.memory_sleep")},
		{"command": "ping", "description": resources.Get("telegram.command.ping")},
		{"command": "round", "description": resources.Get("telegram.command.round")},
		{"command": "voice", "description": resources.Get("telegram.command.voice")},
		{"command": "audio", "description": resources.Get("telegram.command.audio")},
		{"command": "gif", "description": resources.Get("telegram.command.gif")},
		{"command": "video", "description": resources.Get("telegram.command.video")},
		{"command": "mediainfo", "description": resources.Get("telegram.command.mediainfo")},
		{"command": "stickers", "description": resources.Get("telegram.command.stickers")},
	}
	if err := b.telegram.SetCommands(ctx, commands); err != nil {
		log.Printf(resources.Get("telegram.log.commands_failed"), err)
	}

	var offset int64
	// ponytail: 24 shared workers bound resource use; separate worker pools
	// are needed if queued LLM requests regularly exhaust this capacity.
	semaphore := make(chan struct{}, 24)
	for {
		updates, err := b.telegram.GetUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf(resources.Get("telegram.log.polling_failed"), err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
			continue
		}
		for _, update := range updates {
			if update.UpdateID >= offset {
				offset = update.UpdateID + 1
			}
			select {
			case semaphore <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			workers.Add(1)
			go func(current telegram.Update) {
				defer workers.Done()
				defer func() { <-semaphore }()
				if err := b.HandleUpdate(ctx, current); err != nil {
					log.Printf(resources.Get("telegram.log.update_failed"), current.UpdateID, err)
				}
			}(update)
		}
	}
}

func (b *Bot) HandleUpdate(ctx context.Context, update telegram.Update) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.lifecycleMu.Lock()
	if b.closing {
		b.lifecycleMu.Unlock()
		return context.Canceled
	}
	b.updateWG.Add(1)
	b.lifecycleMu.Unlock()
	defer b.updateWG.Done()
	var chatID int64
	var text string
	switch {
	case update.Message != nil:
		chatID = update.Message.Chat.ID
		text = strings.TrimSpace(update.Message.ContentText())
	case update.EditedMessage != nil:
		chatID = update.EditedMessage.Chat.ID
	case update.CallbackQuery != nil && update.CallbackQuery.Message != nil:
		chatID = update.CallbackQuery.Message.Chat.ID
	}
	// Task controls must remain available while an ordinary conversation turn
	// holds the per-chat lock. They only touch the task registry under agentMu.
	if update.Message != nil {
		command, _, ok := parseCommand(text, b.identity.Username)
		if ok && (command == "agentstatus" || command == "agentstop") {
			if blocked, err := b.rejectBlockedUpdate(ctx, update); blocked {
				return err
			}
			if handled, err := b.moderateCommandLinks(ctx, update.Message); handled || err != nil {
				return err
			}
			if b.silentModeration(chatID) {
				return nil
			}
			b.state.MessagesTotal.Add(1)
			b.state.CommandsUsed.Add(1)
			return b.agentControlCommand(ctx, update.Message, command)
		}
	}
	// Match the supported-link branch in handleMessage. Commands and links
	// that may reach the LLM stay serialized with the conversation and /reset.
	mediaUpdate := update.Message != nil &&
		!strings.HasPrefix(text, "/") && text != silentModerationTrigger &&
		len(supportedURLs(extractURLs(update.Message))) > 0 && twitterTranslationRequest(update.Message) == ""
	musicUpdate := false
	translationUpdate := false
	if update.Message != nil {
		command, _, ok := parseCommand(text, b.identity.Username)
		translationUpdate = ok && command == "translate"
		if ok && (command == "search" || command == "music" || command == "play") {
			musicUpdate = true
		}
	}
	if update.CallbackQuery != nil && strings.HasPrefix(update.CallbackQuery.Data, "music:") {
		musicUpdate = true
	}
	if update.CallbackQuery != nil && strings.HasPrefix(update.CallbackQuery.Data, "twtranslate:") {
		translationUpdate = true
	}
	var unlock func()
	if musicUpdate || translationUpdate {
		lock := b.updateLock(chatID, musicUpdate)
		if !lock.TryLock() {
			if blocked, err := b.rejectBlockedUpdate(ctx, update); blocked {
				return err
			}
			if update.Message != nil {
				if handled, err := b.moderateCommandLinks(ctx, update.Message); handled || err != nil {
					return err
				}
			}
			if b.silentModeration(chatID) {
				return nil
			}
			busy := resources.Get("telegram.music.busy")
			if translationUpdate {
				busy = resources.Get("telegram.translate.busy")
			}
			if update.CallbackQuery != nil {
				return b.telegram.AnswerCallback(ctx, update.CallbackQuery.ID, busy, "", true)
			}
			_, err := b.telegram.SendMessage(ctx, chatID, busy, update.Message.MessageID, nil)
			return err
		}
		unlock = lock.Unlock
	} else if mediaUpdate {
		unlock = b.lockMediaDownload(chatID)
	} else {
		unlock = b.lockUpdates(chatID, false)
	}
	defer unlock()

	if blocked, err := b.rejectBlockedUpdate(ctx, update); blocked {
		return err
	}

	if update.EditedMessage != nil {
		if !b.silentModeration(update.EditedMessage.Chat.ID) {
			b.saveChatMessage(ctx, update.EditedMessage)
		}
		if b.linkDeletionEnabled(update.EditedMessage.Chat.ID) {
			return b.handleLinks(ctx, update.EditedMessage, extractURLs(update.EditedMessage), false)
		}
		return nil
	}
	switch {
	case update.CallbackQuery != nil:
		return b.handleCallback(ctx, update.CallbackQuery)
	case update.PreCheckoutQuery != nil:
		return b.handlePreCheckout(ctx, update.PreCheckoutQuery)
	case update.Message != nil:
		return b.handleMessage(ctx, update.Message)
	default:
		return nil
	}
}

func (b *Bot) handleMessage(ctx context.Context, message *telegram.Message) (err error) {
	if message.Chat.Type == "group" || message.Chat.Type == "supergroup" {
		if b.silentModeration(message.Chat.ID) {
			if message.IsAutomaticForward {
				return nil
			}
			if handled, err := b.handleLinkPermissionCommand(ctx, message); handled {
				return err
			}
			return b.handleLinks(ctx, message, extractURLs(message), false)
		}
		if strings.TrimSpace(message.ContentText()) == silentModerationTrigger {
			admin, err := b.isAdmin(ctx, message)
			if err != nil {
				return err
			}
			if !admin {
				return nil
			}
			if b.linkConfig == nil {
				return errors.New(resources.Get("telegram.error.link_settings_unavailable"))
			}
			unlockMedia := b.lockUpdates(message.Chat.ID, true)
			defer unlockMedia()
			if err := b.linkConfig.EnableSilent(message.Chat.ID); err != nil {
				return err
			}
			b.cancelAgentChat(message.Chat.ID)
			log.Printf(resources.Get("telegram.log.silent_enabled"), message.Chat.ID, userID(message), message.MessageID)
			return nil
		}
	}
	b.saveChatMessage(ctx, message)
	b.state.MessagesTotal.Add(1)
	b.state.TrackChat(message.Chat.ID)

	if payment := message.SuccessfulPayment; payment != nil {
		if strings.HasPrefix(payment.InvoicePayload, "nyande_donation:") {
			log.Printf(resources.Get("telegram.log.stars_received"), userID(message), payment.TotalAmount, payment.TelegramPaymentChargeID)
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID,
				resources.Format("bot.payment.thanks", map[string]any{"stars": payment.TotalAmount}),
				message.MessageID, nil)
			return err
		}
	}

	text := strings.TrimSpace(message.ContentText())
	if strings.HasPrefix(text, "/") {
		if handled, err := b.moderateCommandLinks(ctx, message); handled || err != nil {
			return err
		}
		command, arguments, ok := parseCommand(text, b.identity.Username)
		if !ok {
			return nil
		}
		started := time.Now()
		log.Printf(resources.Get("telegram.log.command_started"), message.Chat.ID, userID(message), message.MessageID, command)
		defer func() {
			log.Printf(resources.Get("telegram.log.command_finished"), message.Chat.ID, userID(message), message.MessageID, command, err != nil, time.Since(started).Milliseconds())
		}()
		b.state.CommandsUsed.Add(1)
		switch command {
		case "translate":
			return b.translateCommand(ctx, message, arguments)
		case "agent":
			return b.agentCommand(ctx, message, arguments)
		case "search", "music", "play":
			return b.musicCommand(ctx, message, command, arguments)
		case "botban", "botunban":
			unlockMedia := b.lockUpdates(message.Chat.ID, true)
			defer unlockMedia()
			return b.botBanCommand(ctx, message, command, arguments)
		case "start":
			if handled, err := b.handleMonopolyStartParam(ctx, message, strings.TrimSpace(arguments)); handled {
				return err
			}
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("bot.start"), message.MessageID, nil)
			return err
		case "help":
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("bot.help"), message.MessageID, nil)
			return err
		case "ping":
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("bot.ping"), message.MessageID, nil)
			return err
		case "reset":
			key := "bot.reset.empty"
			if b.llm.Reset(message.Chat.ID) {
				key = "bot.reset.done"
			}
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get(key), message.MessageID, nil)
			return err
		case "remember":
			return b.rememberCommand(ctx, message, arguments)
		case "remember_chat":
			return b.rememberChatCommand(ctx, message, arguments)
		case "memory":
			return b.memoryCommand(ctx, message)
		case "pin_memory":
			return b.pinMemoryCommand(ctx, message, arguments)
		case "forget":
			return b.forgetCommand(ctx, message, arguments)
		case "forget_all":
			return b.forgetAllCommand(ctx, message, arguments)
		case "memory_sleep":
			return b.memorySleepCommand(ctx, message, arguments)
		case "stats":
			return b.statsCommand(ctx, message)
		case "donate":
			return b.sendDonationMenu(ctx, message)
		case "paysupport":
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("bot.payment.support"), message.MessageID, nil)
			return err
		case "allowlink":
			return b.addAllowedLink(ctx, message, arguments)
		case "linkdelete":
			return b.configureLinkDeletion(ctx, message, arguments)
		case "llm":
			unlockMedia := b.lockUpdates(message.Chat.ID, true)
			defer unlockMedia()
			return b.configureLLM(ctx, message, arguments)
		case "channels":
			unlockMedia := b.lockUpdates(message.Chat.ID, true)
			defer unlockMedia()
			return b.configureChannels(ctx, message, arguments)
		case "rp":
			return b.configureRP(ctx, message, arguments)
		case "ttt":
			return b.startTicTacToe(ctx, message)
		case "checkers":
			return b.startCheckers(ctx, message)
		case "wordle":
			return b.startWordle(ctx, message)
		case "monopoly":
			return b.monopolyCommand(ctx, message)
		case "quote":
			return b.quoteCommand(ctx, message, arguments)
		case "round":
			return b.roundCommand(ctx, message)
		case "voice":
			return b.voiceCommand(ctx, message)
		case "audio":
			return b.audioCommand(ctx, message)
		case "gif":
			return b.gifCommand(ctx, message)
		case "video":
			return b.videoCommand(ctx, message)
		case "mediainfo":
			return b.mediainfoCommand(ctx, message)
		case "stickers":
			return b.stickersCommand(ctx, message, arguments)
		case "all", "everyone":
			return b.mentionAllCommand(ctx, message, arguments)
		default:
			log.Printf(resources.Get("telegram.log.command_unknown"), message.Chat.ID, message.MessageID, command)
			return nil
		}
	}

	urls := extractURLs(message)
	if len(urls) > 0 {
		if err := b.handleLinks(ctx, message, urls, true); err != nil {
			return err
		}
		return nil
	}
	if handled, err := b.handleQuoteTrigger(ctx, message); handled {
		return err
	}
	if handled, err := b.handleWordleGuess(ctx, message, text); handled {
		return err
	}
	return b.handleLLM(ctx, message)
}

func parseCommand(text, botUsername string) (string, string, bool) {
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", "", false
	}
	token, recipient, addressed := strings.Cut(fields[0], "@")
	if addressed && (botUsername == "" || !strings.EqualFold(recipient, botUsername)) {
		return "", "", false
	}
	command := strings.TrimPrefix(token, "/")
	arguments := ""
	if len(fields) > 1 {
		arguments = strings.TrimSpace(strings.TrimPrefix(text, fields[0]))
	}
	return strings.ToLower(command), arguments, true
}

func (b *Bot) handleLinks(ctx context.Context, message *telegram.Message, urls []string, download bool) error {
	if handled, err := b.moderateLinks(ctx, message, urls); handled || err != nil {
		return err
	}
	if !download || b.silentModeration(message.Chat.ID) {
		return nil
	}
	if b.blockedMessage(message) {
		return nil
	}
	if twitterTranslationRequest(message) != "" {
		return b.handleLLM(ctx, message)
	}
	supported := supportedURLs(urls)
	if len(supported) == 0 {
		if b.llm != nil && b.llm.Enabled() {
			return b.handleLLM(ctx, message)
		}
		if message.IsPrivate() {
			_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("links.unsupported_private"), message.MessageID, nil)
			return err
		}
		return nil
	}
	return b.handleMediaURL(ctx, message, supported[0])
}

// Let the LLM choose the source and language for translation requests instead
// of treating their X/Twitter links as automatic media downloads.
func twitterTranslationRequest(message *telegram.Message) string {
	if message == nil {
		return ""
	}
	urls := extractURLs(message)
	request := urlPattern.ReplaceAllString(message.ContentText(), "")
	words := strings.FieldsFunc(strings.ToLower(request), func(r rune) bool { return !unicode.IsLetter(r) })
	for _, word := range words {
		switch word {
		case "переведи", "переведите", "перевести", "translate":
			for _, rawURL := range urls {
				if twitterPostID(rawURL) != "" {
					return rawURL
				}
			}
		}
	}
	return ""
}

func (b *Bot) addAllowedLink(ctx context.Context, message *telegram.Message, argument string) error {
	admin, adminErr := b.isAdmin(ctx, message)
	if adminErr != nil {
		return adminErr
	}
	if !admin {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("links.admin_only"), message.MessageID, nil)
		return err
	}
	if strings.TrimSpace(argument) == "" {
		_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("links.usage"), message.MessageID, nil)
		return err
	}
	domain, added, err := b.allowlist.Add(message.Chat.ID, argument)
	if err != nil {
		_, sendErr := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("links.error.invalid_domain"), message.MessageID, nil)
		return errors.Join(err, sendErr)
	}
	key := "links.exists"
	if added {
		key = "links.added"
	}
	_, err = b.telegram.SendMessage(ctx, message.Chat.ID, resources.Format(key, map[string]any{"domain": domain}), message.MessageID, nil)
	return err
}

func (b *Bot) handleCallback(ctx context.Context, callback *telegram.CallbackQuery) error {
	if callback.Message != nil && b.silentModeration(callback.Message.Chat.ID) {
		return nil
	}
	switch {
	case strings.HasPrefix(callback.Data, "twtranslate:"):
		return b.handleTwitterTranslationCallback(ctx, callback)
	case strings.HasPrefix(callback.Data, "music:"):
		return b.handleMusicCallback(ctx, callback)
	case strings.HasPrefix(callback.Data, "donate:"):
		return b.handleDonationCallback(ctx, callback)
	case strings.HasPrefix(callback.Data, "ttt:") || strings.HasPrefix(callback.Data, "ttt_accept:"):
		return b.handleTicTacToeCallback(ctx, callback)
	case strings.HasPrefix(callback.Data, "chk:") || strings.HasPrefix(callback.Data, "chk_accept:"):
		return b.handleCheckersCallback(ctx, callback)
	default:
		return b.telegram.AnswerCallback(ctx, callback.ID, "", "", false)
	}
}

func (b *Bot) sendDonationMenu(ctx context.Context, message *telegram.Message) error {
	amounts := []int{10, 20, 50, 100, 250, 500}
	rows := make([][]map[string]any, 0)
	for index := 0; index < len(amounts); index += 2 {
		row := []map[string]any{}
		for _, amount := range amounts[index:min(index+2, len(amounts))] {
			row = append(row, map[string]any{"text": fmt.Sprintf("%d ⭐", amount), "callback_data": fmt.Sprintf("donate:%d", amount)})
		}
		rows = append(rows, row)
	}
	if strings.HasPrefix(b.cfg.DonateURL, "https://") || strings.HasPrefix(b.cfg.DonateURL, "http://") {
		rows = append(rows, []map[string]any{{"text": resources.Get("telegram.donate.kofi"), "url": b.cfg.DonateURL}})
	}
	_, err := b.telegram.SendMessage(ctx, message.Chat.ID, resources.Get("telegram.donate.menu"), message.MessageID,
		map[string]any{"inline_keyboard": rows})
	return err
}

func (b *Bot) handleDonationCallback(ctx context.Context, callback *telegram.CallbackQuery) error {
	if callback.Message == nil {
		return b.telegram.AnswerCallback(ctx, callback.ID, resources.Get("bot.callback.private_only"), "", true)
	}
	amount, _ := strconv.Atoi(strings.TrimPrefix(callback.Data, "donate:"))
	if !containsInt([]int{10, 20, 50, 100, 250, 500}, amount) {
		return b.telegram.AnswerCallback(ctx, callback.ID, resources.Get("bot.callback.invalid_amount"), "", true)
	}
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	payload := fmt.Sprintf("nyande_donation:%d:%d:%s", amount, callback.From.ID, hex.EncodeToString(nonce))
	if err := b.telegram.SendInvoice(ctx, callback.Message.Chat.ID,
		resources.Get("telegram.donate.invoice_title"), resources.Get("telegram.donate.description"), payload, amount); err != nil {
		_ = b.telegram.AnswerCallback(ctx, callback.ID, resources.Get("bot.callback.invoice_failed"), "", true)
		return err
	}
	return b.telegram.AnswerCallback(ctx, callback.ID, "", "", false)
}

func (b *Bot) handlePreCheckout(ctx context.Context, query *telegram.PreCheckoutQuery) error {
	parts := strings.Split(query.InvoicePayload, ":")
	valid := len(parts) == 4 && parts[0] == "nyande_donation" && query.Currency == "XTR"
	amount, expectedUser := 0, int64(0)
	if valid {
		amount, _ = strconv.Atoi(parts[1])
		expectedUser, _ = strconv.ParseInt(parts[2], 10, 64)
		valid = containsInt([]int{10, 20, 50, 100, 250, 500}, amount) &&
			query.TotalAmount == amount && query.From.ID == expectedUser
	}
	errorMessage := ""
	if !valid {
		errorMessage = resources.Get("bot.payment.invalid")
	}
	return b.telegram.AnswerPreCheckout(ctx, query.ID, valid, errorMessage)
}

func userID(message *telegram.Message) int64 {
	if message.From == nil {
		return 0
	}
	return message.From.ID
}

func (b *Bot) saveChatMessage(ctx context.Context, message *telegram.Message) {
	if b.chatlog == nil || message == nil || b.llmDisabled(message.Chat.ID) {
		return
	}
	// Control commands must not be archived before their switch takes effect.
	if command, _, ok := parseCommand(strings.TrimSpace(message.ContentText()), b.identity.Username); ok && command == "llm" {
		return
	}
	text := strings.TrimSpace(message.ContentText())
	var currentUserID int64
	var username, displayName string
	if message.SenderChat != nil {
		displayName = strings.TrimSpace(message.SenderChat.Title)
		if displayName == "" && message.From != nil {
			displayName = message.From.DisplayName()
		}
	} else if message.From != nil {
		currentUserID = message.From.ID
		username = message.From.Username
		displayName = message.From.DisplayName()
	}
	date := time.Now().UTC()
	if message.Date > 0 {
		date = time.Unix(message.Date, 0).UTC()
	}
	if err := b.chatlog.Save(ctx, chatlog.Message{
		ChatID:      message.Chat.ID,
		MessageID:   message.MessageID,
		UserID:      currentUserID,
		Username:    username,
		DisplayName: displayName,
		Text:        text,
		Date:        date,
	}); err != nil {
		log.Printf(resources.Get("telegram.log.chatlog_save_failed"), message.Chat.ID, message.MessageID, err)
	}
}

func (b *Bot) reminderLoop(ctx context.Context) {
	if b.reminders == nil {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			due, err := b.reminders.GetDue(ctx, now)
			if err != nil {
				log.Printf(resources.Get("telegram.log.reminders_due_failed"), err)
				continue
			}
			for _, r := range due {
				b.deliverReminder(ctx, r)
			}
		}
	}
}

// Serialize conversation updates per chat, while allowing multiple media
// downloads to run concurrently under a shared read lock. Exclusive barriers
// (silent activation, bans, link permissions, /llm, /channels) take the write
// lock so they wait for all in-flight media downloads to finish first.
func (b *Bot) lockUpdates(chatID int64, media bool) func() {
	lock := b.updateLock(chatID, media)
	lock.Lock()
	return lock.Unlock
}

func (b *Bot) lockMediaDownload(chatID int64) func() {
	lock := b.updateLock(chatID, true)
	lock.RLock()
	return lock.RUnlock
}

func (b *Bot) updateLock(chatID int64, media bool) *sync.RWMutex {
	key := struct {
		chatID int64
		media  bool
	}{chatID, media}
	value, _ := b.updateLocks.LoadOrStore(key, &sync.RWMutex{})
	return value.(*sync.RWMutex)
}

func (b *Bot) acquireDownloadSlot(ctx context.Context, onQueued func()) (func(), error) {
	b.downloadSemOnce.Do(func() {
		b.downloadSem = make(chan struct{}, maxConcurrentDownloads)
	})
	release := func() { <-b.downloadSem }
	select {
	case b.downloadSem <- struct{}{}:
		return release, nil
	default:
	}
	if onQueued != nil {
		onQueued()
	}
	select {
	case b.downloadSem <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *Bot) deliverReminder(ctx context.Context, r reminders.Reminder) {
	unlock := b.lockUpdates(r.ChatID, false)
	defer unlock()
	if b.silentModeration(r.ChatID) || b.access.IsBanned(strconv.FormatInt(r.UserID, 10)) {
		if err := b.reminders.MarkCompleted(ctx, r.ID); err != nil {
			log.Printf(resources.Get("telegram.log.reminder_discard_failed"), r.ID, err)
		}
		return
	}
	userTag := r.UserName
	if userTag == "" {
		userTag = resources.Get("telegram.reminder.default_user")
	}
	text := fmt.Sprintf(resources.Get("telegram.reminder.message"), userTag, r.Text)
	_, sendErr := b.telegram.SendMessage(ctx, r.ChatID, text, r.MessageID, nil)
	if sendErr != nil {
		log.Printf(resources.Get("telegram.log.reminder_send_failed"), r.ID, sendErr)
		errText := strings.ToLower(sendErr.Error())
		isPermanent := strings.Contains(errText, "kicked") ||
			strings.Contains(errText, "blocked") ||
			strings.Contains(errText, "not found") ||
			strings.Contains(errText, "deactivated") ||
			strings.Contains(errText, "migrated") ||
			time.Since(r.TriggerAt) > 5*time.Minute
		if !isPermanent {
			return
		}
	}
	if err := b.reminders.MarkCompleted(ctx, r.ID); err != nil {
		log.Printf(resources.Get("telegram.log.reminder_complete_failed"), r.ID, err)
	}
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func min(left, right int) int {
	if left < right {
		return left
	}
	return right
}
