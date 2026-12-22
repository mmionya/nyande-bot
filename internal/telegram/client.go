package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mmionya/nyande-bot/resources"
)

const maxRequestAttempts = 4

type Client struct {
	token      string
	apiBaseURL string
	fileBase   string
	http       *http.Client
}

func New(token string) *Client {
	return &Client{
		token:      token,
		apiBaseURL: "https://api.telegram.org/bot" + token + "/",
		fileBase:   "https://api.telegram.org/file/bot" + token + "/",
		http: &http.Client{
			Timeout: 70 * time.Second,
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New(resources.Get("telegram.error.too_many_redirects"))
				}
				return nil
			},
		},
	}
}

type apiEnvelope[T any] struct {
	OK          bool   `json:"ok"`
	Result      T      `json:"result"`
	ErrorCode   int    `json:"error_code,omitempty"`
	Description string `json:"description,omitempty"`
	Parameters  struct {
		RetryAfter int `json:"retry_after,omitempty"`
	} `json:"parameters,omitempty"`
}

func (c *Client) call(ctx context.Context, method string, payload any, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.do(ctx, method, "application/json", data, result)
}

func (c *Client) do(ctx context.Context, method, contentType string, body []byte, result any) error {
	// A lost response may follow a successful send. Retry ambiguous failures only for reads.
	retryAmbiguous := strings.HasPrefix(method, "get")
	var last error
	for attempt := 1; attempt <= maxRequestAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+method, bytes.NewReader(body))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", contentType)
		response, err := c.http.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = sanitizeError(err, c.token)
			if retryAmbiguous && attempt < maxRequestAttempts {
				time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
				continue
			}
			return last
		}
		responseData, readErr := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024))
		response.Body.Close()
		if readErr != nil {
			last = readErr
			if retryAmbiguous && attempt < maxRequestAttempts {
				continue
			}
			return last
		}

		var raw apiEnvelope[json.RawMessage]
		if err := json.Unmarshal(responseData, &raw); err != nil {
			last = fmt.Errorf(resources.Get("telegram.error.api_returned_invalid_json_http"), response.StatusCode)
			if retryAmbiguous && attempt < maxRequestAttempts && response.StatusCode >= 500 {
				time.Sleep(time.Duration(attempt) * time.Second)
				continue
			}
			return last
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 && raw.OK {
			if result == nil || len(raw.Result) == 0 || string(raw.Result) == "true" {
				return nil
			}
			if err := json.Unmarshal(raw.Result, result); err != nil {
				return fmt.Errorf(resources.Get("telegram.error.decode_telegram_result"), method, err)
			}
			return nil
		}
		apiErr := &APIError{
			StatusCode: response.StatusCode, ErrorCode: raw.ErrorCode,
			Description: raw.Description, RetryAfter: raw.Parameters.RetryAfter,
		}
		last = apiErr
		retryable := response.StatusCode == http.StatusTooManyRequests || (retryAmbiguous && response.StatusCode >= 500)
		if !retryable || attempt == maxRequestAttempts {
			return apiErr
		}
		delay := time.Duration(apiErr.RetryAfter) * time.Second
		if delay <= 0 {
			delay = time.Duration(attempt) * time.Second
		}
		log.Printf(resources.Get("telegram.log.temporary_failure_in_retry_in"), method, attempt, maxRequestAttempts, delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return last
}

func sanitizeError(err error, token string) error {
	if err == nil {
		return nil
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "<redacted>"))
}

func (c *Client) GetMe(ctx context.Context) (User, error) {
	var result User
	err := c.call(ctx, "getMe", struct{}{}, &result)
	return result, err
}

func (c *Client) GetUpdates(ctx context.Context, offset int64) ([]Update, error) {
	var result []Update
	err := c.call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": 50,
		"allowed_updates": []string{"message", "edited_message", "callback_query", "pre_checkout_query"},
	}, &result)
	return result, err
}

func (c *Client) SendMessage(ctx context.Context, chatID int64, text string, replyTo int, markup any) (Message, error) {
	return c.sendMessage(ctx, chatID, text, nil, replyTo, markup)
}

// SendMessageWithEntities sends rendered text without interpreting its contents
// as markup. Only an explicit entity rejection permits a plain-text fallback;
// retrying a lost or ambiguous response could duplicate an already sent message.
func (c *Client) SendMessageWithEntities(ctx context.Context, chatID int64, text string, entities []MessageEntity, replyTo int, markup any) (Message, error) {
	result, err := c.sendMessage(ctx, chatID, text, entities, replyTo, markup)
	var apiErr *APIError
	if len(entities) > 0 && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest && apiErr.ErrorCode == http.StatusBadRequest {
		description := strings.ToLower(apiErr.Description)
		if strings.Contains(description, "entity") || strings.Contains(description, "entities") {
			return c.sendMessage(ctx, chatID, text, nil, replyTo, markup)
		}
	}
	return result, err
}

func (c *Client) sendMessage(ctx context.Context, chatID int64, text string, entities []MessageEntity, replyTo int, markup any) (Message, error) {
	payload := map[string]any{"chat_id": chatID, "text": text}
	if len(entities) > 0 {
		payload["entities"] = entities
	}
	if replyTo != 0 {
		payload["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	var result Message
	err := c.call(ctx, "sendMessage", payload, &result)
	return result, err
}

func (c *Client) EditMessageText(ctx context.Context, chatID int64, messageID int, text string, markup any) error {
	payload := map[string]any{"chat_id": chatID, "message_id": messageID, "text": text}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	return c.call(ctx, "editMessageText", payload, nil)
}

func (c *Client) EditMessageReplyMarkup(ctx context.Context, chatID int64, messageID int, markup any) error {
	return c.call(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id": chatID, "message_id": messageID, "reply_markup": markup,
	}, nil)
}

func (c *Client) DeleteMessage(ctx context.Context, chatID int64, messageID int) error {
	return c.call(ctx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID}, nil)
}

func (c *Client) SendChatAction(ctx context.Context, chatID int64, action string) error {
	return c.call(ctx, "sendChatAction", map[string]any{"chat_id": chatID, "action": action}, nil)
}

func (c *Client) AnswerCallback(ctx context.Context, id, text, callbackURL string, alert bool) error {
	payload := map[string]any{"callback_query_id": id, "cache_time": 0}
	if text != "" {
		payload["text"] = text
		payload["show_alert"] = alert
	}
	if callbackURL != "" {
		payload["url"] = callbackURL
	}
	return c.call(ctx, "answerCallbackQuery", payload, nil)
}

func (c *Client) SendInvoice(ctx context.Context, chatID int64, title, description, payload string, amount int) error {
	return c.call(ctx, "sendInvoice", map[string]any{
		"chat_id": chatID, "title": title, "description": description,
		"payload": payload, "currency": "XTR",
		"prices": []map[string]any{{"label": title, "amount": amount}},
	}, nil)
}

func (c *Client) AnswerPreCheckout(ctx context.Context, id string, ok bool, errorMessage string) error {
	payload := map[string]any{"pre_checkout_query_id": id, "ok": ok}
	if errorMessage != "" {
		payload["error_message"] = errorMessage
	}
	return c.call(ctx, "answerPreCheckoutQuery", payload, nil)
}

func (c *Client) GetChatMember(ctx context.Context, chatID, userID int64) (ChatMember, error) {
	var result ChatMember
	err := c.call(ctx, "getChatMember", map[string]any{"chat_id": chatID, "user_id": userID}, &result)
	return result, err
}

func (c *Client) GetChatAdministrators(ctx context.Context, chatID int64) ([]ChatMember, error) {
	var result []ChatMember
	err := c.call(ctx, "getChatAdministrators", map[string]any{"chat_id": chatID}, &result)
	return result, err
}

func (c *Client) SetCommands(ctx context.Context, commands []map[string]string) error {
	return c.call(ctx, "setMyCommands", map[string]any{"commands": commands}, nil)
}

func (c *Client) GetFile(ctx context.Context, fileID string) (File, error) {
	var result File
	err := c.call(ctx, "getFile", map[string]any{"file_id": fileID}, &result)
	return result, err
}

func (c *Client) GetUserProfilePhotos(ctx context.Context, userID int64, limit int) (UserProfilePhotos, error) {
	if limit <= 0 {
		limit = 1
	}
	var result UserProfilePhotos
	err := c.call(ctx, "getUserProfilePhotos", map[string]any{
		"user_id": userID, "offset": 0, "limit": limit,
	}, &result)
	return result, err
}

func (c *Client) DownloadFile(ctx context.Context, fileID string, maxBytes int64) ([]byte, string, error) {
	file, err := c.GetFile(ctx, fileID)
	if err != nil {
		return nil, "", err
	}
	if file.FileSize > maxBytes && maxBytes > 0 {
		return nil, "", fmt.Errorf(resources.Get("telegram.error.file_is_too_large_bytes"), file.FileSize)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.fileBase+file.FilePath, nil)
	if err != nil {
		return nil, "", err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, "", sanitizeError(err, c.token)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, "", fmt.Errorf(resources.Get("telegram.error.file_http"), response.StatusCode)
	}
	limit := maxBytes
	if limit <= 0 {
		limit = 100 * 1024 * 1024
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf(resources.Get("telegram.error.file_exceeds_bytes"), limit)
	}
	return data, file.FilePath, nil
}

func (c *Client) SendUpload(ctx context.Context, chatID int64, upload Upload, replyTo int) (Message, error) {
	field := upload.Kind
	var method string
	switch field {
	case "photo":
		method = "sendPhoto"
	case "video":
		method = "sendVideo"
	case "animation":
		method = "sendAnimation"
	case "video_note":
		method = "sendVideoNote"
	case "voice":
		method = "sendVoice"
	case "audio":
		method = "sendAudio"
	default:
		field = "document"
		method = "sendDocument"
	}
	if len(upload.Data) == 0 {
		payload := map[string]any{"chat_id": chatID, field: upload.URL}
		if upload.Caption != "" && field != "video_note" {
			payload["caption"] = upload.Caption
		}
		if field == "video" {
			payload["supports_streaming"] = true
		}
		if field == "video" || field == "animation" {
			if upload.Width > 0 {
				payload["width"] = upload.Width
			}
			if upload.Height > 0 {
				payload["height"] = upload.Height
			}
			if upload.Duration > 0 {
				payload["duration"] = upload.Duration
			}
		}
		if field == "audio" {
			if upload.Title != "" {
				payload["title"] = upload.Title
			}
			if upload.Performer != "" {
				payload["performer"] = upload.Performer
			}
			if upload.Duration > 0 {
				payload["duration"] = upload.Duration
			}
		}
		if replyTo != 0 {
			payload["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
		}
		var result Message
		err := c.call(ctx, method, payload, &result)
		return result, err
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if upload.Caption != "" && field != "video_note" {
		_ = writer.WriteField("caption", upload.Caption)
	}
	if field == "video" {
		_ = writer.WriteField("supports_streaming", "true")
	}
	if field == "video" || field == "animation" {
		if upload.Width > 0 {
			_ = writer.WriteField("width", strconv.Itoa(upload.Width))
		}
		if upload.Height > 0 {
			_ = writer.WriteField("height", strconv.Itoa(upload.Height))
		}
		if upload.Duration > 0 {
			_ = writer.WriteField("duration", strconv.Itoa(upload.Duration))
		}
	}
	if field == "audio" {
		if upload.Title != "" {
			_ = writer.WriteField("title", upload.Title)
		}
		if upload.Performer != "" {
			_ = writer.WriteField("performer", upload.Performer)
		}
		if upload.Duration > 0 {
			_ = writer.WriteField("duration", strconv.Itoa(upload.Duration))
		}
	}
	if replyTo != 0 {
		value, _ := json.Marshal(map[string]any{"message_id": replyTo, "allow_sending_without_reply": true})
		_ = writer.WriteField("reply_parameters", string(value))
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, field, safeFilename(upload.Name)))
	header.Set("Content-Type", first(upload.MIME, "application/octet-stream"))
	part, err := writer.CreatePart(header)
	if err != nil {
		return Message{}, err
	}
	if _, err := part.Write(upload.Data); err != nil {
		return Message{}, err
	}
	if field == "audio" && len(upload.Thumbnail) > 0 {
		if err := writer.WriteField("thumbnail", "attach://cover"); err != nil {
			return Message{}, err
		}
		coverHeader := make(textproto.MIMEHeader)
		coverHeader.Set("Content-Disposition", `form-data; name="cover"; filename="cover.jpg"`)
		coverHeader.Set("Content-Type", "image/jpeg")
		cover, err := writer.CreatePart(coverHeader)
		if err != nil {
			return Message{}, err
		}
		if _, err := cover.Write(upload.Thumbnail); err != nil {
			return Message{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return Message{}, err
	}
	var result Message
	err = c.do(ctx, method, writer.FormDataContentType(), body.Bytes(), &result)
	return result, err
}

func (c *Client) SendVideoNote(ctx context.Context, chatID int64, data []byte, replyTo int) (Message, error) {
	return c.SendUpload(ctx, chatID, Upload{
		Kind: "video_note",
		Name: "video_note.mp4",
		MIME: "video/mp4",
		Data: data,
	}, replyTo)
}

func (c *Client) SendVoice(ctx context.Context, chatID int64, data []byte, caption string, replyTo int) (Message, error) {
	return c.SendUpload(ctx, chatID, Upload{
		Kind:    "voice",
		Name:    "voice.ogg",
		MIME:    "audio/ogg",
		Caption: caption,
		Data:    data,
	}, replyTo)
}

// SendAnimation sends an animation by URL through Telegram's native
// sendAnimation method.
func (c *Client) SendAnimation(ctx context.Context, chatID int64, animationURL string, replyTo int) (Message, error) {
	payload := map[string]any{"chat_id": chatID, "animation": animationURL}
	if replyTo != 0 {
		payload["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
	}
	var result Message
	err := c.call(ctx, "sendAnimation", payload, &result)
	return result, err
}

func (c *Client) GetStickerSet(ctx context.Context, name string) (StickerSet, error) {
	var result StickerSet
	err := c.call(ctx, "getStickerSet", map[string]any{"name": name}, &result)
	return result, err
}

func (c *Client) SendSticker(ctx context.Context, chatID int64, fileID string, replyTo int) (Message, error) {
	payload := map[string]any{"chat_id": chatID, "sticker": fileID}
	if replyTo != 0 {
		payload["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
	}
	var result Message
	err := c.call(ctx, "sendSticker", payload, &result)
	return result, err
}

func (c *Client) SendMediaGroup(ctx context.Context, chatID int64, uploads []Upload, replyTo int) ([]Message, error) {
	if len(uploads) < 2 || len(uploads) > 10 {
		return nil, errors.New(resources.Get("telegram.error.media_group_must_contain_2_10_items"))
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if replyTo != 0 {
		value, _ := json.Marshal(map[string]any{"message_id": replyTo, "allow_sending_without_reply": true})
		_ = writer.WriteField("reply_parameters", string(value))
	}
	media := make([]map[string]any, 0, len(uploads))
	for index, upload := range uploads {
		kind := upload.Kind
		if kind != "photo" && kind != "video" && kind != "document" {
			kind = "document"
		}
		item := map[string]any{"type": kind}
		if kind == "video" {
			item["supports_streaming"] = true
			if upload.Width > 0 {
				item["width"] = upload.Width
			}
			if upload.Height > 0 {
				item["height"] = upload.Height
			}
			if upload.Duration > 0 {
				item["duration"] = upload.Duration
			}
		}
		if upload.Caption != "" {
			item["caption"] = upload.Caption
		}
		if len(upload.Data) == 0 {
			item["media"] = upload.URL
		} else {
			attachment := fmt.Sprintf("file%d", index)
			item["media"] = "attach://" + attachment
			header := make(textproto.MIMEHeader)
			header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, attachment, safeFilename(upload.Name)))
			header.Set("Content-Type", first(upload.MIME, "application/octet-stream"))
			part, err := writer.CreatePart(header)
			if err != nil {
				return nil, err
			}
			if _, err := part.Write(upload.Data); err != nil {
				return nil, err
			}
		}
		media = append(media, item)
	}
	encoded, err := json.Marshal(media)
	if err != nil {
		return nil, err
	}
	_ = writer.WriteField("media", string(encoded))
	if err := writer.Close(); err != nil {
		return nil, err
	}
	var result []Message
	err = c.do(ctx, "sendMediaGroup", writer.FormDataContentType(), body.Bytes(), &result)
	return result, err
}

func safeFilename(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(name, "\r", ""), "\n", ""))
	name = strings.ReplaceAll(name, `"`, "_")
	if name == "" {
		return "media.bin"
	}
	return name
}

func first(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func EncodeQuery(values map[string]string) string {
	query := url.Values{}
	for key, value := range values {
		query.Set(key, value)
	}
	return query.Encode()
}
