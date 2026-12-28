package config

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/internal/access"
	"github.com/mmionya/nyande-bot/internal/storagecrypt"
	"github.com/mmionya/nyande-bot/resources"
)

type Config struct {
	BotToken             string
	BotOwnerIDs          []string
	BannedUsersFile      string
	LLMSettingsFile      string
	FFmpegPath           string
	FFprobePath          string
	APIFYToken           string
	APIFYInstagramActor  string
	DonateURL            string
	AllowedLinksFile     string
	LinkModerationFile   string
	YTDownloadPath       string
	YTDownloadCookies    string
	YTDownloadBrowser    string
	RedditUserAgent      string
	MaxMediaItems        int
	MaxFileSize          int64
	RetryAttempts        int
	RetryDelay           time.Duration
	AdminCacheTTL        time.Duration
	LLMEnabled           bool
	LLMBaseURL           string
	LLMAPIKey            string
	LLMModel             string
	LLMSystemPrompt      string
	LLMOwnerPrompt       string
	LLMCooldown          time.Duration
	LLMTimeout           time.Duration
	LLMMaxTokens         int
	LLMTemperature       float64
	LLMThinkingEffort    string
	LLMMaxThinkingTokens int
	LLMMaxHistory        int
	LLMHistoryFile       string
	LLMRollingSummary    bool
	LLMTriggerWords      []string
	LLMMemoryEnabled     bool
	LLMMemoryFile        string
	LLMMemoryMax         int
	LLMMemoryRecall      int
	LLMChatMemoryRecall  int // 0 disables shared group-chat memory.
	LLMEmbeddingModel    string
	LLMWebSearch         bool
	LLMWebSearchResults  int
	LLMRPBaseURL         string
	LLMRPAPIKey          string
	LLMRPModel           string
	LLMRPTemperature     float64
	LLMRPTimeout         time.Duration
	LLMTimezone          string
	LLMVision            bool
	LLMVideoFrames       int
	StickerPythonPath    string
	LLMStickerPacks      []string
	StickerPacksFile     string
	WhisperEnabled       bool
	WhisperPath          string
	WhisperModel         string
	WhisperLanguage      string
	ChatLogEnabled       bool
	ChatLogFile          string
	ChatLogMaxPerChat    int
	ReminderDBFile       string
	QuoteDBFile          string
	StorageEncryptionKey []byte

	VideoCompressionEnabled bool
	VideoMaxSourceSize      int64
	VideoCompressionTimeout time.Duration
	VideoMaxDuration        time.Duration

	MonopolyListenAddr   string
	MonopolyPublicURL    string
	MonopolyAppShortName string
	MonopolyTLSCert      string
	MonopolyTLSKey       string
}

func Load() (Config, error) {
	if err := loadDotEnv(".env"); err != nil {
		return Config{}, fmt.Errorf(resources.Get("config.error.load_env"), err)
	}
	cfg := Config{
		BotToken:            firstEnv("BOT_TOKEN", "TELEGRAM_BOT_TOKEN"),
		BotOwnerIDs:         envList("BOT_OWNER_IDS", nil),
		BannedUsersFile:     envString("BANNED_USERS_FILE", ".nyande-banned-users.json"),
		LLMSettingsFile:     envString("TELEGRAM_LLM_SETTINGS_FILE", ".nyande-telegram-llm.json"),
		FFmpegPath:          envString("FFMPEG_PATH", "ffmpeg"),
		FFprobePath:         envString("FFPROBE_PATH", "ffprobe"),
		APIFYToken:          firstEnv("APIFY_TOKEN", "APIFY_API_TOKEN"),
		APIFYInstagramActor: envString("APIFY_INSTAGRAM_ACTOR", "elis~instagram-downloader-api"),
		DonateURL:           firstEnv("KOFI_URL", "DONATE_URL"),
		AllowedLinksFile:    envString("ALLOWED_LINKS_FILE", ".nyande-allowed-links.json"),
		LinkModerationFile:  envString("LINK_MODERATION_FILE", ".nyande-link-moderation.json"),
		YTDownloadPath:      envString("YTDLP_PATH", "yt-dlp"),
		YTDownloadCookies:   strings.TrimSpace(os.Getenv("YTDLP_COOKIES_FILE")),
		YTDownloadBrowser:   strings.TrimSpace(os.Getenv("YTDLP_COOKIES_FROM_BROWSER")),
		RedditUserAgent:     envString("REDDIT_USER_AGENT", "linux:nyande-bot:1.0"),
		MaxMediaItems:       envInt("MAX_MEDIA_ITEMS", 50, 1, 100),
		MaxFileSize:         envInt64("MAX_FILE_SIZE", 50*1024*1024, 1024, 2*1024*1024*1024),
		RetryAttempts:       envInt("RETRY_ATTEMPTS", 3, 1, 10),
		RetryDelay:          envDurationSeconds("RETRY_DELAY", 1200*time.Millisecond),
		AdminCacheTTL:       envDurationSeconds("ADMIN_CACHE_TTL", 60*time.Second),
		LLMEnabled:          envBool("LLM_ENABLED", false),
		LLMBaseURL:          strings.TrimRight(envString("LLM_BASE_URL", "https://openrouter.ai/api/v1"), "/"),
		LLMAPIKey:           strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		LLMModel:            strings.TrimSpace(os.Getenv("LLM_MODEL")),
		LLMSystemPrompt:     strings.TrimSpace(os.Getenv("LLM_SYSTEM_PROMPT")),
		LLMOwnerPrompt:      strings.TrimSpace(os.Getenv("LLM_OWNER_PROMPT")),
		LLMCooldown:         envDurationSeconds("LLM_COOLDOWN_SECONDS", 0),
		LLMTimeout:          envDurationSeconds("LLM_REQUEST_TIMEOUT_SECONDS", 120*time.Second),
		LLMMaxTokens:        envInt("LLM_MAX_TOKENS", 2048, 1, 65536),
		LLMTemperature:      envFloat("LLM_TEMPERATURE", 0.6, 0, 2),
		LLMThinkingEffort:   firstEnv("LLM_THINKING_EFFORT", "LLM_REASONING_EFFORT"),
		LLMMaxHistory:       envInt("LLM_MAX_HISTORY_MESSAGES", 8, 0, 100),
		LLMHistoryFile:      envString("LLM_HISTORY_FILE", ".nyande-llm-history.json"),
		LLMRollingSummary:   envBool("LLM_ROLLING_SUMMARY_ENABLED", true),
		LLMTriggerWords:     envList("LLM_TRIGGER_WORDS", []string{"мяу"}),
		LLMMemoryEnabled:    envBool("LLM_MEMORY_ENABLED", true),
		LLMMemoryFile:       envString("LLM_MEMORY_FILE", ".nyande-memory.db"),
		LLMMemoryMax:        envInt("LLM_MEMORY_MAX_PER_USER", 100, 1, 1000),
		LLMMemoryRecall:     envInt("LLM_MEMORY_RECALL_LIMIT", 5, 1, 20),
		LLMChatMemoryRecall: envInt("LLM_CHAT_MEMORY_RECALL_LIMIT", 5, 0, 20),
		LLMWebSearch:        envBool("LLM_WEB_SEARCH_ENABLED", false),
		LLMWebSearchResults: envInt("LLM_WEB_SEARCH_MAX_RESULTS", 5, 1, 10),
		LLMRPBaseURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("LLM_RP_BASE_URL")), "/"),
		LLMRPAPIKey:         envString("LLM_RP_API_KEY", "lm-studio"),
		LLMRPModel:          strings.TrimSpace(os.Getenv("LLM_RP_MODEL")),
		LLMRPTemperature:    envFloat("LLM_RP_TEMPERATURE", -1, 0, 2),
		LLMRPTimeout:        envDurationSeconds("LLM_RP_TIMEOUT_SECONDS", 180*time.Second),
		LLMTimezone:         firstNonEmpty(os.Getenv("LLM_TIMEZONE"), os.Getenv("LLM_TIMEZONE_OFFSET"), "Asia/Almaty"),
		LLMVision:           envBool("LLM_VISION_ENABLED", true),
		LLMVideoFrames:      envInt("LLM_VIDEO_FRAME_COUNT", 3, 1, 6),
		StickerPythonPath:   envString("STICKER_PYTHON_PATH", "python3"),
		LLMStickerPacks:     envRawList("LLM_STICKER_PACKS"),
		StickerPacksFile:    envString("STICKER_PACKS_FILE", ".nyande-sticker-packs.json"),
		WhisperEnabled:      envBool("WHISPER_ENABLED", false),
		WhisperPath:         envString("WHISPER_PATH", "whisper"),
		WhisperModel:        envString("WHISPER_MODEL_SIZE", "base"),
		WhisperLanguage:     envString("WHISPER_LANGUAGE", "auto"),
		ChatLogEnabled:      envBool("CHAT_LOG_ENABLED", true),
		ChatLogFile:         envString("CHAT_LOG_FILE", ".nyande-chatlog.db"),
		ChatLogMaxPerChat:   envInt("CHAT_LOG_MAX_PER_CHAT", 50000, 100, 1000000),
		ReminderDBFile:      envString("REMINDER_DB_FILE", ".nyande-reminders.db"),
		QuoteDBFile:         envString("QUOTE_DB_FILE", ".nyande-quotes.db"),

		VideoCompressionEnabled: envBool("VIDEO_COMPRESSION_ENABLED", true),
		VideoMaxSourceSize:      envInt64("VIDEO_MAX_SOURCE_SIZE", 300*1024*1024, 1024, 2*1024*1024*1024),
		VideoCompressionTimeout: envPositiveDurationSeconds("VIDEO_COMPRESSION_TIMEOUT_SECONDS", 5*time.Minute),
		VideoMaxDuration:        envPositiveDurationSeconds("VIDEO_MAX_DURATION_SECONDS", 10*time.Minute),

		MonopolyListenAddr:   strings.TrimSpace(os.Getenv("MONOPOLY_LISTEN_ADDR")),
		MonopolyPublicURL:    strings.TrimRight(strings.TrimSpace(os.Getenv("MONOPOLY_PUBLIC_URL")), "/"),
		MonopolyAppShortName: strings.TrimSpace(os.Getenv("MONOPOLY_APP_SHORT_NAME")),
		MonopolyTLSCert:      strings.TrimSpace(os.Getenv("MONOPOLY_TLS_CERT")),
		MonopolyTLSKey:       strings.TrimSpace(os.Getenv("MONOPOLY_TLS_KEY")),
	}
	cfg.LLMEmbeddingModel = envEmbeddingModel(cfg.LLMBaseURL)
	if cfg.BotToken == "" {
		return Config{}, errors.New(resources.Get("config.error.bot_token_is_required"))
	}
	if cfg.LLMEnabled && (cfg.LLMAPIKey == "" || cfg.LLMModel == "") {
		return Config{}, errors.New(resources.Get("config.error.llm_enabled_requires_llm_api_key_and_llm_model"))
	}
	if cfg.LLMThinkingEffort != "" {
		normalized, err := parseThinkingEffort(cfg.LLMThinkingEffort)
		if err != nil {
			return Config{}, err
		}
		cfg.LLMThinkingEffort = normalized
	}
	if rawMaxThinking := firstEnv("LLM_MAX_THINKING_TOKENS", "LLM_THINKING_MAX_TOKENS", "LLM_REASONING_MAX_TOKENS"); rawMaxThinking != "" {
		tokens, err := parseMaxThinkingTokens(rawMaxThinking)
		if err != nil {
			return Config{}, err
		}
		cfg.LLMMaxThinkingTokens = tokens
	}
	for _, id := range cfg.BotOwnerIDs {
		if _, err := access.ParseUserID(id); err != nil {
			return Config{}, fmt.Errorf("BOT_OWNER_IDS: %w", err)
		}
	}
	if path := strings.TrimSpace(os.Getenv("DATA_ENCRYPTION_KEY_FILE")); path != "" {
		key, err := storagecrypt.ReadKeyFile(path)
		if err != nil {
			return Config{}, fmt.Errorf(resources.Get("config.error.load_data_encryption_key_file"), err)
		}
		cfg.StorageEncryptionKey = key
	}
	return cfg, nil
}

func loadDotEnv(path string) error {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer file.Close()
	values := make(map[string]string)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(strings.TrimPrefix(key, "export "))
		value = strings.TrimSpace(value)
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
		if key != "" {
			values[key] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	for key, value := range values {
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func envString(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func envList(name string, fallback []string) []string {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return append([]string(nil), fallback...)
	}
	seen := make(map[string]struct{})
	values := make([]string, 0)
	for _, value := range strings.FieldsFunc(raw, func(character rune) bool {
		return character == ',' || character == ';' || character == '\n' || character == '\r'
	}) {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	if len(values) == 0 {
		return append([]string(nil), fallback...)
	}
	return values
}

func envRawList(name string) []string {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{})
	values := make([]string, 0)
	for _, value := range strings.FieldsFunc(raw, func(character rune) bool {
		return character == ',' || character == ';' || character == '\n' || character == '\r'
	}) {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		values = append(values, value)
	}
	return values
}

func parseThinkingEffort(raw string) (string, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "":
		return "", nil
	case "off", "disabled", "none":
		return "none", nil
	case "minimal", "low", "medium", "high", "xhigh":
		return value, nil
	default:
		return "", fmt.Errorf("LLM_THINKING_EFFORT: invalid value %q (allowed: none, minimal, low, medium, high, xhigh)", raw)
	}
}

func parseMaxThinkingTokens(raw string) (int, error) {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 0 || value > 131072 {
		return 0, fmt.Errorf("LLM_MAX_THINKING_TOKENS: invalid value %q (must be an integer between 0 and 131072)", raw)
	}
	return value, nil
}

func envEmbeddingModel(baseURL string) string {
	raw, set := os.LookupEnv("LLM_EMBEDDING_MODEL")
	if set {
		trimmed := strings.TrimSpace(raw)
		switch strings.ToLower(trimmed) {
		case "", "off", "none", "false":
			return ""
		default:
			return trimmed
		}
	}
	if strings.Contains(strings.ToLower(baseURL), "openrouter.ai") {
		return "openai/text-embedding-3-small"
	}
	return ""
}

func envBool(name string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func envInt(name string, fallback, minimum, maximum int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value < minimum || value > maximum {
		return fallback
	}
	return value
}

func envInt64(name string, fallback, minimum, maximum int64) int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(name)), 10, 64)
	if err != nil || value < minimum || value > maximum {
		return fallback
	}
	return value
}

func envFloat(name string, fallback, minimum, maximum float64) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(name)), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < minimum || value > maximum {
		return fallback
	}
	return value
}

func envDurationSeconds(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseFloat(raw, 64)
	nanoseconds := value * float64(time.Second)
	if err != nil || math.IsNaN(nanoseconds) || nanoseconds < 0 || nanoseconds >= float64(time.Duration(1<<63-1)) {
		return fallback
	}
	return time.Duration(nanoseconds)
}

func envPositiveDurationSeconds(name string, fallback time.Duration) time.Duration {
	value, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(name)), 64)
	nanoseconds := value * float64(time.Second)
	if err != nil || math.IsNaN(nanoseconds) || nanoseconds < 1 || nanoseconds >= float64(time.Duration(1<<63-1)) {
		return fallback
	}
	return time.Duration(nanoseconds)
}

func (c Config) String() string {
	return fmt.Sprintf(resources.Get("config.log.summary"), c.BotToken != "", c.LLMEnabled, c.LLMModel, c.LLMMemoryEnabled, c.ChatLogEnabled, c.LLMWebSearch, c.LLMVision, c.WhisperEnabled)
}
