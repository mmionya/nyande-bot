package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/mmionya/nyande-bot/internal/config"
	"github.com/mmionya/nyande-bot/internal/documents"
	"github.com/mmionya/nyande-bot/resources"
)

const (
	maxAgentSteps          = 3
	serverSearchRetryDelay = 5 * time.Minute
	summaryMaxIdle         = 24 * time.Hour
	maxSummaryRunes        = 1200
)

var errAnswerLimit = errors.New(resources.Get("llm.error.answer_limit"))

type Image struct {
	MIME string
	Data []byte
}

type Request struct {
	ChatID         int64
	UserName       string
	IsOwner        bool   // True only when the current message author is a configured bot owner.
	Text           string
	ReplyContext   string // Request-only quoted context; excluded from conversation history.
	StickerContext string // Request-only instructions about sticker frames and visible text.
	Images         []Image
	Transcripts    []string
	Documents      []documents.Document // Request-only attachment context, excluded from history.
	Memories       []Memory // Long-term memories about the current user.
	ChatMemories   []Memory // Long-term memories shared by the whole chat.
	Tools          []Tool
	CheckAnswer    func(answer string) string
	Agent          *AgentOptions     // Optional isolated, bounded multi-step task.
	Endpoint       *EndpointOverride // Optional endpoint/model override (e.g. local LM Studio).
}

type Memory struct {
	ID        int64
	Content   string
	Kind      string    // fact, pinned or temporary.
	AddedBy   string    // Display name of the author of a shared chat memory.
	ExpiresAt time.Time // Zero when the memory never expires.
}

// Tool describes an application-provided function that the model can call.
// Execute may perform a scoped side effect, such as sending generated media,
// and returns a short observation that is fed back to the model.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
	Execute     func(context.Context, map[string]string) (string, error)
}

type Client struct {
	cfg                 config.Config
	http                *http.Client
	mu                  sync.Mutex
	history             map[int64][]chatMessage
	summaries           map[int64]chatSummary
	summarizing         map[int64]bool
	summaryGen          map[int64]uint64
	summaryWG           sync.WaitGroup
	historyErr          error
	serverSearchRetryAt time.Time // guarded by mu
	embedRetryAt        time.Time // guarded by mu
	now                 func() time.Time
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
}

type completionResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Annotations []struct {
				Type     string `json:"type"`
				Citation struct {
					URL     string `json:"url"`
					Title   string `json:"title"`
					Content string `json:"content"`
				} `json:"url_citation"`
			} `json:"annotations"`
			Role      string     `json:"role"`
			Content   string     `json:"content"`
			ToolCalls []toolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

func New(cfg config.Config) *Client {
	client := &Client{
		cfg: cfg,
		http: &http.Client{
			Timeout: cfg.LLMTimeout,
		},
		history:     make(map[int64][]chatMessage),
		summaries:   make(map[int64]chatSummary),
		summarizing: make(map[int64]bool),
		summaryGen:  make(map[int64]uint64),
		now:         time.Now,
	}
	if err := client.loadHistory(); err != nil {
		client.historyErr = fmt.Errorf(resources.Get("llm.error.history_unavailable"), err)
		log.Printf(resources.Get("llm.log.history_unavailable"), client.historyErr)
	}
	return client
}

func (c *Client) Enabled() bool {
	return c.cfg.LLMEnabled
}

func (c *Client) Reset(chatID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.historyErr != nil {
		log.Printf(resources.Get("llm.log.cannot_reset_history"), c.historyErr)
		return false
	}
	_, exists := c.history[chatID]
	_, summaryExists := c.summaries[chatID]
	delete(c.history, chatID)
	delete(c.summaries, chatID)
	c.summaryGen[chatID]++
	if exists || summaryExists {
		if err := c.persistHistoryLocked(); err != nil {
			log.Printf(resources.Get("llm.log.could_not_persist_history_reset"), err)
		}
	}
	return exists || summaryExists
}

// WaitSummaries waits for any in-flight asynchronous rolling summary tasks.
func (c *Client) WaitSummaries() {
	if c == nil {
		return
	}
	c.summaryWG.Wait()
}

func (c *Client) Ask(ctx context.Context, request Request) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if request.Agent == nil && c.historyErr != nil {
		return "", c.historyErr
	}
	if !c.cfg.LLMEnabled {
		return "", errors.New(resources.Get("llm.error.disabled"))
	}
	ep := c.defaultEndpoint()
	if request.Endpoint != nil {
		model, err := c.ResolveModel(ctx, request.Endpoint.BaseURL, request.Endpoint.APIKey, request.Endpoint.Model)
		if err != nil {
			return "", err
		}
		ep = targetEndpoint{
			baseURL:     strings.TrimRight(strings.TrimSpace(request.Endpoint.BaseURL), "/"),
			apiKey:      strings.TrimSpace(request.Endpoint.APIKey),
			model:       model,
			temperature: c.cfg.LLMTemperature,
			timeout:     c.cfg.LLMTimeout,
			override:    true,
		}
		if request.Endpoint.Temperature >= 0 {
			ep.temperature = request.Endpoint.Temperature
		}
		if request.Endpoint.Timeout > 0 {
			ep.timeout = request.Endpoint.Timeout
		}
	}
	started := time.Now()
	userName := strings.TrimSpace(request.UserName)
	if userName == "" {
		userName = resources.Get("llm.default_user_name")
	}
	text := strings.TrimSpace(request.Text)
	if text == "" {
		switch {
		case request.StickerContext != "" && len(request.Images) > 0:
			text = resources.Get("llm.prompt.sticker_only")
		case len(request.Images) > 0:
			text = resources.Get("llm.prompt.images_only")
		case len(request.Transcripts) > 0:
			text = resources.Get("llm.prompt.audio_only")
		case len(request.Documents) > 0:
			text = resources.Get("llm.prompt.documents_only")
		default:
			return "", errors.New(resources.Get("llm.error.empty_request"))
		}
	}
	userText := userName + ": " + text
	if len(request.Transcripts) > 0 {
		userText += resources.Get("llm.prompt.media_transcript_heading")
		for index, transcript := range request.Transcripts {
			userText += resources.Format("llm.prompt.audio_transcript", map[string]any{
				"index": index + 1, "transcript": transcript,
			}) + "\n\n"
		}
	}

	requestText := userText
	if request.StickerContext != "" {
		requestText += "\n\n" + request.StickerContext
	}
	documentText, documentImages := documentContext(request.Documents, 12-len(request.Images))
	requestText += documentText
	if request.ReplyContext != "" {
		requestText += "\n\n" + request.ReplyContext
	}
	var content any = requestText
	images := append(append([]Image(nil), request.Images...), documentImages...)
	if len(images) > 0 {
		parts := []map[string]any{{"type": "text", "text": requestText}}
		for _, image := range images {
			if len(image.Data) == 0 {
				continue
			}
			mimeType := image.MIME
			if mimeType == "" {
				mimeType = "image/jpeg"
			}
			parts = append(parts, map[string]any{
				"type": "image_url",
				"image_url": map[string]string{
					"url": "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(image.Data),
				},
			})
		}
		content = parts
	}

	systemPrompt := c.cfg.LLMSystemPrompt
	if systemPrompt == "" {
		systemPrompt = resources.Get("llm.default_system_prompt")
	}
	systemPrompt += "\n\n" + currentTime(c.cfg.LLMTimezone) + resources.Get("llm.prompt.current_date_instruction")
	if capabilities := strings.TrimSpace(resources.Get("llm.prompt.bot_capabilities")); capabilities != "" {
		systemPrompt += "\n\n" + capabilities
	}
	if request.IsOwner {
		ownerPrompt := strings.TrimSpace(c.cfg.LLMOwnerPrompt)
		if ownerPrompt == "" {
			ownerPrompt = resources.Get("llm.prompt.owner_instruction")
		}
		if ownerPrompt != "" {
			systemPrompt += "\n\n" + ownerPrompt
		}
	}
	if c.webSearchAvailableFor(ep) {
		systemPrompt += resources.Get("llm.prompt.web_search_instruction")
		if request.Agent == nil {
			systemPrompt += resources.Get("llm.prompt.web_search_no_links")
		}
	}
	tools := c.requestToolsForEndpoint(ep, request.Tools...)
	if ep.override && len(tools) > 0 {
		systemPrompt += rpToolsPrompt(tools)
	} else if len(request.Tools) > 0 {
		systemPrompt += applicationToolsPrompt(request.Tools)
	}
	if len(request.Memories) > 0 {
		systemPrompt += longTermMemoryPrompt("llm.prompt.long_term_memory_heading", request.Memories, c.cfg.LLMTimezone)
	}
	if len(request.ChatMemories) > 0 {
		systemPrompt += longTermMemoryPrompt("llm.prompt.chat_memory_heading", request.ChatMemories, c.cfg.LLMTimezone)
	}
	if len(request.Memories) > 0 || len(request.ChatMemories) > 0 {
		systemPrompt += resources.Get("llm.prompt.long_term_memory_instruction")
	}
	if request.Agent != nil {
		systemPrompt += "\n\n" + agentSystemInstruction
	}

	var historyTail []chatMessage
	var summary chatSummary
	if request.Agent == nil {
		c.mu.Lock()
		historyTail = append([]chatMessage(nil), c.history[request.ChatID]...)
		summary = c.summaries[request.ChatID]
		c.mu.Unlock()
		if summary.Text != "" && c.now().UTC().Unix()-summary.UpdatedAt <= int64(summaryMaxIdle.Seconds()) {
			systemPrompt += resources.Get("llm.prompt.conversation_summary_heading") +
				summary.Text + resources.Get("llm.prompt.conversation_summary_instruction")
		}
	}

	messages := []chatMessage{{Role: "system", Content: systemPrompt}}
	messages = append(messages, historyTail...)
	messages = append(messages, chatMessage{Role: "user", Content: content})
	if c.cfg.LLMCooldown > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(c.cfg.LLMCooldown):
		}
	}

	var response completionResponse
	searchCache := map[string]string{}
	run := newAgentRun(request.Agent)
	checkedAnswer := false
	for step := 0; step < run.maxSteps; step++ {
		run.progress(step+1, "thinking", "")
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var err error
		response, err = c.completeWithEndpoint(ctx, ep, messages, tools, true)
		if err != nil && ctx.Err() == nil && isTransientLLMError(err) {
			// Retry transient upstream 5xx/429 errors while keeping tools intact
			// so the model stays in tool-calling mode instead of hallucinating actions.
			for retry := 1; retry <= 2 && err != nil && ctx.Err() == nil && isTransientLLMError(err); retry++ {
				if retry == 2 {
					if fallback, replaced := localSearchFallback(tools); replaced {
						log.Printf(resources.Get("llm.log.server_search_fallback"), serverSearchRetryDelay, err)
						tools = fallback
					}
				}
				log.Printf("[llm] transient error on step=%d (retry %d/2): %v", step+1, retry, err)
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(llmTransientRetryDelay * time.Duration(retry)):
				}
				response, err = c.completeWithEndpoint(ctx, ep, messages, tools, true)
			}
		}
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "server tool request failed") {
			fallback, replaced := localSearchFallback(tools)
			if replaced {
				c.mu.Lock()
				c.serverSearchRetryAt = time.Now().Add(serverSearchRetryDelay)
				c.mu.Unlock()
				log.Printf(resources.Get("llm.log.server_search_fallback"), serverSearchRetryDelay, err)
				tools = fallback
				response, err = c.completeWithEndpoint(ctx, ep, messages, tools, true)
			}
		}
		if err != nil {
			if step == 0 && len(tools) > 0 && ctx.Err() == nil && isToolUnsupportedError(err) {
				log.Printf(resources.Get("llm.log.retry_without_tools"), err)
				response, err = c.completeWithEndpoint(ctx, ep, messages, nil, false)
				tools = nil
			}
			if err != nil {
				return "", err
			}
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if len(response.Choices) == 0 {
			return "", errors.New(resources.Get("llm.error.no_choices"))
		}
		choice := response.Choices[0]
		calls := choice.Message.ToolCalls
		if len(calls) == 0 && len(tools) > 0 {
			calls = parseTextToolCalls(choice.Message.Content, step)
		}
		if len(calls) == 0 {
			answer := formatAnswer(choice.Message.Content)
			if answer == "" {
				log.Printf(resources.Get("llm.log.empty_answer"),
					request.ChatID, choice.FinishReason, len(choice.Message.Content))
				return "", errors.New(resources.Get("llm.error.no_final_answer"))
			}
			if !checkedAnswer && request.CheckAnswer != nil && len(tools) > 0 && step < run.maxSteps-1 {
				if correction := strings.TrimSpace(request.CheckAnswer(answer)); correction != "" {
					checkedAnswer = true
					log.Printf(resources.Get("llm.log.answer_recheck"), request.ChatID, step+1)
					messages = append(messages,
						chatMessage{Role: "assistant", Content: answer},
						chatMessage{Role: "user", Content: correction},
					)
					continue
				}
			}
			if err := c.saveRequestHistory(ctx, request, userText, answer); err != nil {
				return "", err
			}
			log.Printf(resources.Get("llm.log.answer_completed"), request.ChatID, time.Since(started).Milliseconds(), len([]rune(answer)))
			return answer, nil
		}
		calls, callArgErrs := normalizeToolCalls(calls, step)
		unsentText := formatAnswer(choice.Message.Content) != ""
		// Intermediate assistant content alongside tool_calls is never shown to the
		// user; omit it from the next turn so the model does not assume it was
		// already delivered and truncate its final reply.
		messages = append(messages, chatMessage{
			Role: "assistant", ToolCalls: calls,
		})
		for idx, call := range calls {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			toolStarted := time.Now()
			toolFailed := false
			arguments := decodeArguments(call.Function.Arguments)
			var result string
			cacheKey := canonicalToolCall(call)
			cached, repeated := run.results[cacheKey]
			switch {
			case run.limitReached():
				result = agentSkippedToolResult
			case !advertisesFunction(tools, call.Function.Name) || (call.Function.Name == "web_search" && !c.cfg.LLMWebSearch):
				run.toolCalls++
				toolFailed = true
				result = resources.Get("llm.prompt.unknown_tool")
			case callArgErrs[idx] != nil:
				run.toolCalls++
				toolFailed = true
				result = fmt.Sprintf("Error: invalid JSON arguments for tool %s (%v); retry with a valid JSON object.", call.Function.Name, callArgErrs[idx])
			case request.Agent != nil && repeated:
				run.toolCalls++
				result = cached
			default:
				run.toolCalls++
				run.progress(step+1, "tool", call.Function.Name)
				if err := ctx.Err(); err != nil {
					return "", err
				}
				log.Printf(resources.Get("llm.log.tool_started"), request.ChatID, step+1, call.Function.Name)
				switch call.Function.Name {
				case "current_time":
					result = currentTime(c.cfg.LLMTimezone)
				case "web_search":
					query := strings.TrimSpace(arguments["query"])
					if query == "" {
						result = resources.Get("llm.prompt.empty_search")
					} else if cached, exists := searchCache[strings.ToLower(query)]; exists {
						result = resources.Format("llm.prompt.repeated_search", map[string]any{"cached": cached})
					} else {
						result = c.searchWeb(ctx, query)
						searchCache[strings.ToLower(query)] = result
					}
				default:
					custom := findTool(request.Tools, call.Function.Name)
					if custom == nil || custom.Execute == nil {
						toolFailed = true
						result = resources.Get("llm.prompt.unknown_tool")
					} else {
						result, err = custom.Execute(ctx, arguments)
						if err != nil {
							toolFailed = true
							result = resources.Get("llm.tool.failed_prefix") + err.Error()
						}
					}
				}
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if request.Agent != nil {
				result = boundedToolResult(result)
				run.results[cacheKey] = result
			}
			if unsentText && idx == len(calls)-1 {
				result += "\n\n(Note: any text you wrote alongside this tool call was not shown to the user. Include your complete answer in your final reply.)"
			}
			log.Printf(resources.Get("llm.log.tool_returned"), request.ChatID, step+1, call.Function.Name, toolFailed, time.Since(toolStarted).Milliseconds())
			messages = append(messages, chatMessage{
				Role: "tool", ToolCallID: call.ID, Name: call.Function.Name, Content: result,
			})
		}
		if run.limitReached() {
			break
		}
	}

	run.progress(run.step, "finalizing", "")
	finalMessages := append([]chatMessage(nil), messages...)
	finalInstruction := resources.Format("llm.prompt.force_final", map[string]any{"original_prompt": text})
	if request.Agent != nil {
		finalInstruction += "\n\nThe task's step or tool-call budget is exhausted. No more tools can run. State what was actually completed and what remains incomplete."
	}
	finalMessages = append(finalMessages, chatMessage{
		Role:    "user",
		Content: finalInstruction,
	})
	response, err := c.completeWithEndpoint(ctx, ep, finalMessages, nil, false)
	if err != nil || len(response.Choices) == 0 {
		if err == nil {
			err = errors.New(resources.Get("llm.error.no_choices"))
		}
		return "", err
	}
	answer := formatAnswer(response.Choices[0].Message.Content)
	if answer == "" {
		return "", errors.New(resources.Get("llm.error.no_final_answer"))
	}
	if request.Agent != nil {
		answer += run.budgetSuffix()
	}
	if err := c.saveRequestHistory(ctx, request, userText, answer); err != nil {
		return "", err
	}
	return answer, nil
}

var llmTransientRetryDelay = 600 * time.Millisecond

func isTransientLLMError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errAnswerLimit) || errors.Is(err, ErrEndpointOffline) || errors.Is(err, ErrNoModelLoaded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, code := range []string{"llm http 429:", "llm http 500:", "llm http 502:", "llm http 503:", "llm http 504:"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

func isToolUnsupportedError(err error) bool {
	if err == nil || isTransientLLMError(err) || errors.Is(err, errAnswerLimit) ||
		errors.Is(err, ErrEndpointOffline) || errors.Is(err, ErrNoModelLoaded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "llm http 400:") ||
		strings.Contains(msg, "llm http 404:") ||
		strings.Contains(msg, "llm http 422:")
}

func isReasoningUnsupportedError(err error) bool {
	if err == nil || isTransientLLMError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return (strings.Contains(msg, "llm http 400:") || strings.Contains(msg, "llm http 422:")) &&
		strings.Contains(msg, "reasoning")
}

func (c *Client) complete(ctx context.Context, messages []chatMessage, tools []map[string]any, allowTools bool) (completionResponse, error) {
	return c.completeWithEndpoint(ctx, c.defaultEndpoint(), messages, tools, allowTools)
}

func (c *Client) completeWithEndpoint(ctx context.Context, ep targetEndpoint, messages []chatMessage, tools []map[string]any, allowTools bool) (completionResponse, error) {
	maxTokens := c.cfg.LLMMaxTokens
	// ponytail: one retry, capped at 32768 tokens; larger outputs need split requests
	// or an explicitly higher LLM_MAX_TOKENS. Never replay already executed tools.
	retryTokens := min(32768, max(8192, min(maxTokens, 16384)*2))
	for {
		if err := ctx.Err(); err != nil {
			return completionResponse{}, err
		}
		response, err := c.completeAttemptWithEndpoint(ctx, ep, messages, tools, allowTools, maxTokens)
		if err != nil && len(ep.reasoningCfg) == 0 && ep.reasoningMaxTokens > 0 && isReasoningUnsupportedError(err) {
			log.Printf("[llm] endpoint rejected max thinking tokens %d, falling back: %v", ep.reasoningMaxTokens, err)
			ep.reasoningMaxTokens = 0
			response, err = c.completeAttemptWithEndpoint(ctx, ep, messages, tools, allowTools, maxTokens)
		}
		if err != nil && len(ep.reasoningCfg) == 0 && ep.reasoningEffort != "" && isReasoningUnsupportedError(err) {
			log.Printf("[llm] endpoint rejected reasoning effort %q, retrying without it: %v", ep.reasoningEffort, err)
			ep.reasoningEffort = ""
			response, err = c.completeAttemptWithEndpoint(ctx, ep, messages, tools, allowTools, maxTokens)
		}
		if err != nil || len(response.Choices) == 0 || response.Choices[0].FinishReason != "length" {
			return response, err
		}
		if retryTokens <= maxTokens {
			return completionResponse{}, errAnswerLimit
		}
		log.Printf(resources.Get("llm.log.retry_output_limit"), retryTokens)
		maxTokens = retryTokens
	}
}

// CompleteJSON runs a single non-tool completion at low temperature for
// structured background tasks such as rolling summaries and memory sleep.
func (c *Client) CompleteJSON(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	if !c.cfg.LLMEnabled {
		return "", errors.New(resources.Get("llm.error.disabled"))
	}
	if maxTokens <= 0 {
		maxTokens = 1024
	}
	messages := []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userPrompt},
	}
	ep := c.defaultEndpoint()
	ep.temperature = 0.2
	ep.reasoningEffort = ""
	ep.reasoningMaxTokens = 0
	const reasoningBudget = 2048
	var reasoningModes []map[string]any
	if endpointUsesOpenRouter(ep) {
		if maxTokens >= reasoningBudget*2 {
			reasoningModes = append(reasoningModes, map[string]any{"max_tokens": reasoningBudget})
		}
		reasoningModes = append(reasoningModes, map[string]any{"effort": "low"})
	}
	reasoningModes = append(reasoningModes, nil)
	modeIdx := 0
	retryTokens := min(16384, max(4096, maxTokens*2))
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		ep.reasoningCfg = reasoningModes[modeIdx]
		response, err := c.completeAttemptWithEndpoint(ctx, ep, messages, nil, false, maxTokens)
		if err != nil {
			if ep.reasoningCfg != nil && modeIdx+1 < len(reasoningModes) && strings.Contains(err.Error(), "LLM HTTP 400:") {
				modeIdx++
				continue
			}
			return "", err
		}
		if len(response.Choices) == 0 {
			return "", errors.New(resources.Get("llm.error.no_choices"))
		}
		choice := response.Choices[0]
		if choice.FinishReason == "length" && retryTokens > maxTokens {
			log.Printf(resources.Get("llm.log.retry_output_limit"), retryTokens)
			maxTokens = retryTokens
			continue
		}
		if choice.FinishReason == "length" {
			return "", errAnswerLimit
		}
		return formatAnswer(choice.Message.Content), nil
	}
}

func (c *Client) completeAttempt(ctx context.Context, messages []chatMessage, tools []map[string]any, allowTools bool, maxTokens int) (completionResponse, error) {
	return c.completeAttemptWithEndpoint(ctx, c.defaultEndpoint(), messages, tools, allowTools, maxTokens)
}

func (c *Client) completeAttemptWithEndpoint(ctx context.Context, ep targetEndpoint, messages []chatMessage, tools []map[string]any, allowTools bool, maxTokens int) (completionResponse, error) {
	payload := map[string]any{
		"model": ep.model, "messages": messages,
		"temperature": ep.temperature, "max_tokens": maxTokens,
	}
	if len(ep.reasoningCfg) > 0 {
		payload["reasoning"] = ep.reasoningCfg
	} else if ep.reasoningMaxTokens > 0 {
		payload["reasoning"] = map[string]any{"max_tokens": ep.reasoningMaxTokens}
	} else if ep.reasoningEffort != "" {
		if endpointUsesOpenRouter(ep) {
			payload["reasoning"] = map[string]any{"effort": ep.reasoningEffort}
		} else {
			payload["reasoning_effort"] = ep.reasoningEffort
		}
	}
	if allowTools && len(tools) > 0 {
		payload["tools"] = tools
		payload["tool_choice"] = "auto"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return completionResponse{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.baseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return completionResponse{}, err
	}
	if ep.apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+ep.apiKey)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("HTTP-Referer", "https://github.com/mmionya/nyande-bot")
	request.Header.Set("X-Title", "nyande-bot")

	httpClient := c.http
	if ep.override && ep.timeout > 0 && ep.timeout != c.http.Timeout {
		copied := *c.http
		copied.Timeout = ep.timeout
		httpClient = &copied
	}
	response, err := httpClient.Do(request)
	if err != nil {
		if ep.override && ctx.Err() == nil {
			return completionResponse{}, fmt.Errorf("%w: %v", ErrEndpointOffline, err)
		}
		return completionResponse{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024))
	if err != nil {
		return completionResponse{}, err
	}
	var parsed completionResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return completionResponse{}, fmt.Errorf(resources.Get("llm.error.invalid_json"), response.StatusCode, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		message := strings.TrimSpace(string(body))
		if parsed.Error != nil && parsed.Error.Message != "" {
			message = parsed.Error.Message
		}
		return completionResponse{}, fmt.Errorf(resources.Get("llm.error.http"), response.StatusCode, truncate(message, 1000))
	}
	return parsed, nil
}

func (c *Client) saveHistory(chatID int64, user, assistant string) {
	c.saveHistoryWithContext(context.Background(), chatID, user, assistant)
}

func (c *Client) saveHistoryWithContext(ctx context.Context, chatID int64, user, assistant string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if c.historyErr != nil {
		log.Printf(resources.Get("llm.log.cannot_save_history"), c.historyErr)
		return
	}
	history := append(c.history[chatID],
		chatMessage{Role: "user", Content: user},
		chatMessage{Role: "assistant", Content: assistant},
	)
	var evicted []chatMessage
	if maximum := c.cfg.LLMMaxHistory; maximum > 0 && len(history) > maximum {
		evicted = append([]chatMessage(nil), history[:len(history)-maximum]...)
		history = history[len(history)-maximum:]
	}
	c.history[chatID] = history
	if err := c.persistHistoryLocked(); err != nil {
		log.Printf(resources.Get("llm.log.could_not_persist_history"), err)
	}
	if len(evicted) > 0 && c.cfg.LLMEnabled && c.cfg.LLMRollingSummary && !c.summarizing[chatID] {
		var prevSummary string
		if existing := c.summaries[chatID]; existing.Text != "" &&
			c.now().UTC().Unix()-existing.UpdatedAt <= int64(summaryMaxIdle.Seconds()) {
			prevSummary = existing.Text
		}
		gen := c.summaryGen[chatID]
		c.summarizing[chatID] = true
		c.summaryWG.Add(1)
		go c.runRollingSummary(chatID, gen, prevSummary, evicted)
	}
}

func (c *Client) runRollingSummary(chatID int64, gen uint64, prevSummary string, evicted []chatMessage) {
	defer c.summaryWG.Done()
	defer func() {
		c.mu.Lock()
		delete(c.summarizing, chatID)
		c.mu.Unlock()
	}()

	var prompt strings.Builder
	if prevSummary != "" {
		prompt.WriteString("Previous summary:\n")
		prompt.WriteString(prevSummary)
		prompt.WriteString("\n\n")
	}
	prompt.WriteString("Newly evicted messages:\n")
	for _, msg := range evicted {
		text, _ := msg.Content.(string)
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		prompt.WriteString(msg.Role)
		prompt.WriteString(": ")
		prompt.WriteString(text)
		prompt.WriteByte('\n')
	}

	bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	summary, err := c.CompleteJSON(bgCtx, resources.Get("llm.prompt.rolling_summary_system"), prompt.String(), 512)
	if err != nil {
		log.Printf(resources.Get("llm.log.summary_failed"), chatID, err)
		return
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return
	}
	if runes := []rune(summary); len(runes) > maxSummaryRunes {
		summary = strings.TrimSpace(string(runes[:maxSummaryRunes]))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.summaryGen[chatID] != gen || c.historyErr != nil {
		return
	}
	if c.summaries == nil {
		c.summaries = make(map[int64]chatSummary)
	}
	c.summaries[chatID] = chatSummary{Text: summary, UpdatedAt: c.now().UTC().Unix()}
	if err := c.persistHistoryLocked(); err != nil {
		log.Printf(resources.Get("llm.log.could_not_persist_history"), err)
	}
}

func currentTimeTool() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "current_time",
			"description": resources.Get("llm.tool.current_time.description"),
			"parameters":  map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
	}
}

func webSearchTool() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "web_search", "description": resources.Get("llm.tool.web_search.description"),
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]string{"type": "string"}},
				"required":   []string{"query"}, "additionalProperties": false,
			},
		},
	}
}

func openRouterWebSearchTool(maximum int) map[string]any {
	if maximum < 1 {
		maximum = 5
	}
	return map[string]any{
		"type": "openrouter:web_search",
		"parameters": map[string]any{
			"engine": "perplexity", "max_results": maximum,
			"max_total_results": maximum, "max_uses": 1,
		},
	}
}

func (c *Client) requestTools(custom ...Tool) []map[string]any {
	return c.requestToolsForEndpoint(c.defaultEndpoint(), custom...)
}

func (c *Client) requestToolsForEndpoint(ep targetEndpoint, custom ...Tool) []map[string]any {
	tools := make([]map[string]any, 0, 2+len(custom))
	if !nativePerplexitySearchFor(ep) {
		tools = append(tools, currentTimeTool())
		if c.cfg.LLMWebSearch {
			if endpointUsesOpenRouter(ep) && c.serverSearchReady() {
				tools = append(tools, openRouterWebSearchTool(c.cfg.LLMWebSearchResults))
			} else {
				tools = append(tools, webSearchTool())
			}
		}
	}
	for _, tool := range custom {
		if strings.TrimSpace(tool.Name) == "" {
			continue
		}
		parameters := tool.Parameters
		if parameters == nil {
			parameters = map[string]any{
				"type": "object", "properties": map[string]any{}, "additionalProperties": false,
			}
		}
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": tool.Name, "description": tool.Description, "parameters": parameters,
			},
		})
	}
	return tools
}

func (c *Client) serverSearchReady() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !time.Now().Before(c.serverSearchRetryAt)
}

func findTool(tools []Tool, name string) *Tool {
	for index := range tools {
		if tools[index].Name == name {
			return &tools[index]
		}
	}
	return nil
}

// Keep application tools available when OpenRouter's hosted search fails.
func localSearchFallback(tools []map[string]any) ([]map[string]any, bool) {
	fallback := make([]map[string]any, 0, len(tools))
	replaced := false
	for _, tool := range tools {
		if tool["type"] == "openrouter:web_search" {
			fallback = append(fallback, webSearchTool())
			replaced = true
		} else {
			fallback = append(fallback, tool)
		}
	}
	return fallback, replaced
}

func applicationToolsPrompt(tools []Tool) string {
	var prompt strings.Builder
	prompt.WriteString(resources.Get("llm.prompt.application_tools_heading"))
	for _, tool := range tools {
		if strings.TrimSpace(tool.Name) == "" {
			continue
		}
		prompt.WriteString("- ")
		prompt.WriteString(tool.Name)
		prompt.WriteString(": ")
		prompt.WriteString(tool.Description)
		prompt.WriteByte('\n')
	}
	prompt.WriteString(resources.Get("llm.prompt.application_tools_instruction"))
	return prompt.String()
}

func longTermMemoryPrompt(heading string, memories []Memory, timezone string) string {
	type storedMemory struct {
		ID      int64  `json:"id"`
		Content string `json:"content"`
		Kind    string `json:"kind,omitempty"`
		AddedBy string `json:"added_by,omitempty"`
		Expires string `json:"expires,omitempty"`
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		location = parseOffset(timezone)
	}
	stored := make([]storedMemory, 0, len(memories))
	for _, item := range memories {
		content := strings.TrimSpace(item.Content)
		if content == "" {
			continue
		}
		entry := storedMemory{ID: item.ID, Content: content, AddedBy: strings.TrimSpace(item.AddedBy)}
		if item.Kind != "" && item.Kind != "fact" {
			entry.Kind = item.Kind
		}
		if !item.ExpiresAt.IsZero() {
			entry.Expires = item.ExpiresAt.In(location).Format("2006-01-02")
		}
		stored = append(stored, entry)
	}
	if len(stored) == 0 {
		return ""
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return ""
	}
	return resources.Get(heading) + string(data)
}

func (c *Client) webSearchAvailable() bool {
	return c.webSearchAvailableFor(c.defaultEndpoint())
}

func (c *Client) webSearchAvailableFor(ep targetEndpoint) bool {
	return c.cfg.LLMWebSearch || nativePerplexitySearchFor(ep)
}

func nativePerplexitySearchFor(ep targetEndpoint) bool {
	baseURL := strings.ToLower(ep.baseURL)
	model := strings.ToLower(strings.TrimSpace(ep.model))
	return strings.Contains(baseURL, "api.perplexity.ai") ||
		(endpointUsesOpenRouter(ep) && strings.HasPrefix(model, "perplexity/"))
}

func endpointUsesOpenRouter(ep targetEndpoint) bool {
	return strings.Contains(strings.ToLower(ep.baseURL), "openrouter.ai")
}

func (c *Client) usesOpenRouter() bool {
	return endpointUsesOpenRouter(c.defaultEndpoint())
}

func currentTime(timezone string) string {
	location, err := time.LoadLocation(timezone)
	if err != nil {
		location = parseOffset(timezone)
	}
	now := time.Now().In(location)
	_, offsetSeconds := now.Zone()
	sign := "+"
	if offsetSeconds < 0 {
		sign = "-"
		offsetSeconds = -offsetSeconds
	}
	offset := fmt.Sprintf("%s%02d:%02d", sign, offsetSeconds/3600, offsetSeconds%3600/60)
	return resources.Format("llm.time.current", map[string]any{
		"date": now.Format("2006-01-02"), "time": now.Format("15:04:05"),
		"offset": offset, "utc_seconds": now.Unix(),
	})
}

func parseOffset(value string) *time.Location {
	match := regexp.MustCompile(`^([+-])(\d{1,2}):?(\d{2})$`).FindStringSubmatch(strings.TrimSpace(value))
	if len(match) != 4 {
		return time.UTC
	}
	hours, _ := strconv.Atoi(match[2])
	minutes, _ := strconv.Atoi(match[3])
	if hours > 23 || minutes > 59 {
		return time.UTC
	}
	seconds := hours*3600 + minutes*60
	if match[1] == "-" {
		seconds = -seconds
	}
	return time.FixedZone(value, seconds)
}

func normalizeToolCalls(raw []toolCall, step int) ([]toolCall, []error) {
	normalized := make([]toolCall, len(raw))
	parseErrs := make([]error, len(raw))
	seenIDs := make(map[string]bool, len(raw))
	for index, call := range raw {
		if strings.TrimSpace(call.Type) == "" {
			call.Type = "function"
		}
		id := strings.TrimSpace(call.ID)
		if id == "" || seenIDs[id] {
			id = fmt.Sprintf("call_%d_%d", step, index)
		}
		seenIDs[id] = true
		call.ID = id
		argsJSON, err := normalizeToolCallArguments(call.Function.Arguments)
		call.Function.Arguments = argsJSON
		normalized[index] = call
		parseErrs[index] = err
	}
	return normalized, parseErrs
}

func normalizeToolCallArguments(raw any) (string, error) {
	switch value := raw.(type) {
	case nil:
		return "{}", nil
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return "{}", nil
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
			return "{}", err
		}
		if decoded == nil {
			return "{}", nil
		}
		return trimmed, nil
	case map[string]any:
		data, err := json.Marshal(value)
		if err != nil {
			return "{}", err
		}
		return string(data), nil
	default:
		return "{}", fmt.Errorf("unexpected tool arguments type %T", raw)
	}
}

func decodeArguments(raw any) map[string]string {
	result := map[string]string{}
	switch value := raw.(type) {
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(value), &decoded) == nil {
			for key, item := range decoded {
				if item == nil {
					continue
				}
				result[key] = fmt.Sprint(item)
			}
		}
	case map[string]any:
		for key, item := range value {
			if item == nil {
				continue
			}
			result[key] = fmt.Sprint(item)
		}
	}
	return result
}

var (
	completeToolPattern = regexp.MustCompile(`(?is)<tool_call>.*?</tool_call>`)
	toolBodyPattern     = regexp.MustCompile(`(?is)<tool_call>(.*?)</tool_call>`)
	codeFencePattern    = regexp.MustCompile("(?s)^```[a-zA-Z0-9_-]*\\s*(.*?)\\s*```$")
	toolPattern         = regexp.MustCompile(`(?is)<tool_call>\s*([a-zA-Z0-9_]+)\s*(.*?)</tool_call>`)
	argumentPattern     = regexp.MustCompile(`(?is)<arg_key>\s*([^<]+?)\s*</arg_key>\s*<arg_value>(.*?)</arg_value>`)
	reasoningPattern    = regexp.MustCompile(`(?is)<tool_call>.*?</tool_call>|</?(?:analysis|think)>|<\|?channel\|>\s*(?:analysis|final)\b`)
	controlPattern      = regexp.MustCompile(`(?i)<\|(?:channel|im_start|im_end|im_sep|start|message|end|eot|assistant|user|system)\|>`)
	truncatedKaomoji    = regexp.MustCompile(`>[wWoOvV/^_.-]{1,8}$`)
)

func stripToolCodeFence(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if match := codeFencePattern.FindStringSubmatch(trimmed); len(match) == 2 {
		return strings.TrimSpace(match[1])
	}
	return trimmed
}

func decodeJSONToolCall(raw string, step, index int) (toolCall, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return toolCall{}, false
	}
	var parsed struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || strings.TrimSpace(parsed.Name) == "" {
		return toolCall{}, false
	}
	args := map[string]string{}
	for k, v := range parsed.Arguments {
		if v == nil {
			continue
		}
		args[k] = fmt.Sprint(v)
	}
	data, _ := json.Marshal(args)
	return toolCall{
		ID:       fmt.Sprintf("text_tool_call_json_%d_%d", step, index),
		Type:     "function",
		Function: toolFunction{Name: strings.TrimSpace(parsed.Name), Arguments: string(data)},
	}, true
}

func parseTextToolCalls(content string, step int) []toolCall {
	content = stripReasoning(content)
	var result []toolCall

	// Match JSON-format tool calls: <tool_call>{"name": "...", "arguments": {...}}</tool_call>
	// including optional markdown code fences inside the tag.
	for _, match := range toolBodyPattern.FindAllStringSubmatch(content, -1) {
		if len(match) != 2 {
			continue
		}
		if call, ok := decodeJSONToolCall(stripToolCodeFence(match[1]), step, len(result)); ok {
			result = append(result, call)
		}
	}
	if len(result) > 0 {
		return result
	}

	// Match name + XML/JSON arguments: <tool_call>name ...</tool_call>
	matches := toolPattern.FindAllStringSubmatch(content, -1)
	for index, match := range matches {
		if len(match) != 3 {
			continue
		}
		name := strings.TrimSpace(match[1])
		payload := strings.TrimSpace(match[2])
		arguments := map[string]string{}
		for _, argument := range argumentPattern.FindAllStringSubmatch(payload, -1) {
			if len(argument) == 3 {
				arguments[strings.TrimSpace(argument[1])] = argument[2]
			}
		}
		if len(arguments) == 0 && strings.HasPrefix(payload, "{") {
			var decoded map[string]any
			if json.Unmarshal([]byte(payload), &decoded) == nil {
				for k, v := range decoded {
					if v == nil {
						continue
					}
					arguments[k] = fmt.Sprint(v)
				}
			}
		}
		data, _ := json.Marshal(arguments)
		result = append(result, toolCall{
			ID: fmt.Sprintf("text_tool_call_%d_%d", step, index), Type: "function",
			Function: toolFunction{Name: name, Arguments: string(data)},
		})
	}
	if len(result) > 0 {
		return result
	}

	// Fallback for an unclosed trailing <tool_call>{...} emitted at the end of a turn.
	if idx := strings.LastIndex(strings.ToLower(content), "<tool_call>"); idx >= 0 {
		tail := stripToolCodeFence(content[idx+len("<tool_call>"):])
		if call, ok := decodeJSONToolCall(tail, step, 0); ok {
			return []toolCall{call}
		}
	}
	return result
}

// Complete tool payloads are opaque: generated code may contain literal reasoning
// tags. Tool calls inside a reasoning block are discarded with that block.
func stripReasoning(value string) string {
	var visible strings.Builder
	depth, previous := 0, 0
	analysis := false
	for _, match := range reasoningPattern.FindAllStringIndex(value, -1) {
		if depth == 0 && !analysis {
			visible.WriteString(value[previous:match[0]])
		}
		token := value[match[0]:match[1]]
		previous = match[1]
		if len(token) >= len("<tool_call>") && strings.EqualFold(token[:len("<tool_call>")], "<tool_call>") {
			if depth == 0 && !analysis {
				visible.WriteString(token)
			}
			continue
		}
		switch strings.ToLower(token) {
		case "<think>", "<analysis>":
			depth++
		case "</think>", "</analysis>":
			if depth > 0 {
				depth--
			} else {
				// Some providers omit the opening tag; only text after the close is public.
				visible.Reset()
			}
		default:
			if depth == 0 {
				analysis = strings.HasSuffix(strings.ToLower(token), "analysis")
				if !analysis {
					visible.Reset()
				}
			}
		}
	}
	if depth == 0 && !analysis {
		visible.WriteString(value[previous:])
	}
	return visible.String()
}

func formatAnswer(value string) string {
	value = stripReasoning(value)
	value = completeToolPattern.ReplaceAllString(value, "")
	if index := strings.Index(strings.ToLower(value), "<tool_call>"); index >= 0 {
		value = value[:index]
	}
	value = controlPattern.ReplaceAllString(value, "")
	value = strings.TrimSpace(value)
	if truncatedKaomoji.MatchString(value) {
		value += "<"
	}
	return value
}

func truncate(value string, maximum int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maximum {
		return value
	}
	return value[:maximum] + "…"
}
