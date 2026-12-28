package monopoly

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/*
var webFiles embed.FS

type ServerConfig struct {
	ListenAddr string
	CertFile   string
	KeyFile    string
	BotToken   string
}

type WebUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

func (u WebUser) DisplayName() string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name != "" {
		return name
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return fmt.Sprintf("Игрок %d", u.ID)
}

type Server struct {
	cfg     ServerConfig
	manager *Manager
	httpSrv *http.Server
}

func NewServer(cfg ServerConfig, manager *Manager) *Server {
	s := &Server{
		cfg:     cfg,
		manager: manager,
	}
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFiles, "web")
	fileServer := http.FileServer(http.FS(sub))

	mux.HandleFunc("/monopoly", func(w http.ResponseWriter, r *http.Request) {
		data, err := webFiles.ReadFile("web/index.html")
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	})
	mux.Handle("/monopoly/", http.StripPrefix("/monopoly/", fileServer))
	mux.HandleFunc("/api/monopoly/state", s.handleState)
	mux.HandleFunc("/api/monopoly/action", s.handleAction)
	mux.HandleFunc("/api/monopoly/events", s.handleEvents)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	s.httpSrv = &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

func (s *Server) Start(ctx context.Context) error {
	if strings.TrimSpace(s.cfg.ListenAddr) == "" {
		return nil
	}
	if s.cfg.CertFile != "" && s.cfg.KeyFile != "" {
		reloader := newCertReloader(s.cfg.CertFile, s.cfg.KeyFile)
		if _, err := reloader.GetCertificate(nil); err != nil {
			return fmt.Errorf("monopoly TLS certificate: %w", err)
		}
		s.httpSrv.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: reloader.GetCertificate,
		}
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.httpSrv.Shutdown(shutdownCtx)
	}()

	go func() {
		var err error
		if s.httpSrv.TLSConfig != nil {
			log.Printf("[monopoly] HTTPS Mini App listening on %s", s.cfg.ListenAddr)
			err = s.httpSrv.ListenAndServeTLS("", "")
		} else {
			log.Printf("[monopoly] HTTP Mini App listening on %s", s.cfg.ListenAddr)
			err = s.httpSrv.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[monopoly] server stopped: %v", err)
		}
	}()
	return nil
}

func (s *Server) authenticate(r *http.Request, initData string) (WebUser, error) {
	if initData == "" {
		initData = r.Header.Get("X-Telegram-Init-Data")
	}
	if initData == "" {
		initData = r.URL.Query().Get("initData")
	}
	return verifyTelegramInitData(initData, s.cfg.BotToken)
}

func (s *Server) resolveRoom(roomID string, user WebUser) (*Room, error) {
	roomID = strings.TrimSpace(strings.TrimPrefix(roomID, "room_"))
	if roomID != "" {
		if r, ok := s.manager.Get(roomID); ok {
			return r, nil
		}
		return nil, errors.New("комната не найдена — создай новую командой /monopoly в чате")
	}
	// Opened directly without a room code: create or resume personal room for this user.
	r, _ := s.manager.CreateOrGetForChat(user.ID, user.ID, user.DisplayName())
	return r, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user, err := s.authenticate(r, "")
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	room, err := s.resolveRoom(r.URL.Query().Get("room"), user)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"me":   user,
		"room": room.Snapshot(),
	})
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Room         string        `json:"room"`
		Action       string        `json:"action"`
		Space        int           `json:"space"`
		Amount       int           `json:"amount"`
		TradeID      string        `json:"trade_id"`
		ToID         int64         `json:"to_id"`
		OfferCash    int           `json:"offer_cash"`
		RequestCash  int           `json:"request_cash"`
		OfferProps   []int         `json:"offer_props"`
		RequestProps []int         `json:"request_props"`
		Settings     *GameSettings `json:"settings"`
		InitData     string        `json:"initData"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "некорректный запрос"})
		return
	}
	user, err := s.authenticate(r, body.InitData)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	room, err := s.resolveRoom(body.Room, user)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}

	var snap RoomSnapshot
	switch body.Action {
	case "join":
		snap, err = room.Join(user.ID, user.DisplayName())
	case "add_bot":
		snap, err = room.AddBot(user.ID)
	case "update_settings":
		if body.Settings == nil {
			err = errors.New("не переданы настройки")
		} else {
			snap, err = room.UpdateSettings(user.ID, *body.Settings)
		}
	case "start":
		snap, err = room.Start(user.ID)
	case "roll":
		snap, err = room.Roll(user.ID)
	case "pay_jail":
		snap, err = room.PayJailFine(user.ID)
	case "buy":
		snap, err = room.Buy(user.ID)
	case "skip_buy":
		snap, err = room.SkipBuy(user.ID)
	case "bid":
		snap, err = room.Bid(user.ID, body.Amount)
	case "pass_auction":
		snap, err = room.PassAuction(user.ID)
	case "build":
		snap, err = room.BuildHouse(user.ID, body.Space)
	case "sell_house":
		snap, err = room.SellHouse(user.ID, body.Space)
	case "mortgage":
		snap, err = room.Mortgage(user.ID, body.Space)
	case "propose_trade":
		snap, err = room.ProposeTrade(user.ID, body.ToID, body.OfferCash, body.RequestCash, body.OfferProps, body.RequestProps)
	case "accept_trade":
		snap, err = room.AcceptTrade(user.ID, body.TradeID)
	case "decline_trade":
		snap, err = room.DeclineTrade(user.ID, body.TradeID)
	case "end_turn":
		snap, err = room.EndTurn(user.ID)
	case "surrender":
		snap, err = room.Surrender(user.ID)
	default:
		err = errors.New("неизвестное действие")
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"me":   user,
		"room": snap,
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	user, err := s.authenticate(r, "")
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	room, err := s.resolveRoom(r.URL.Query().Get("room"), user)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	initial, ch := room.Subscribe()
	defer room.Unsubscribe(ch)

	send := func(snap RoomSnapshot) bool {
		data, err := json.Marshal(snap)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !send(initial) {
		return
	}
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case snap := <-ch:
			if !send(snap) {
				return
			}
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// verifyTelegramInitData validates the HMAC-SHA256 signature of Telegram WebApp initData.
func verifyTelegramInitData(initData, botToken string) (WebUser, error) {
	if strings.TrimSpace(initData) == "" {
		return WebUser{}, errors.New("открой игру внутри Telegram")
	}
	values, err := url.ParseQuery(initData)
	if err != nil {
		return WebUser{}, errors.New("некорректные данные авторизации Telegram")
	}
	gotHash := strings.TrimSpace(values.Get("hash"))
	if gotHash == "" {
		return WebUser{}, errors.New("отсутствует подпись Telegram")
	}
	if authDateStr := values.Get("auth_date"); authDateStr != "" {
		if authDate, err := strconv.ParseInt(authDateStr, 10, 64); err == nil {
			if time.Since(time.Unix(authDate, 0)) > 24*time.Hour {
				return WebUser{}, errors.New("сессия устарела — переоткрой Mini App")
			}
		}
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		if k == "hash" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+values.Get(k))
	}
	dataCheckString := strings.Join(lines, "\n")

	secretMAC := hmac.New(sha256.New, []byte("WebAppData"))
	secretMAC.Write([]byte(botToken))
	secretKey := secretMAC.Sum(nil)

	checkMAC := hmac.New(sha256.New, secretKey)
	checkMAC.Write([]byte(dataCheckString))
	expectedHash := hex.EncodeToString(checkMAC.Sum(nil))
	if !hmac.Equal([]byte(strings.ToLower(gotHash)), []byte(expectedHash)) {
		return WebUser{}, errors.New("неверная подпись Telegram")
	}

	userRaw := values.Get("user")
	var user WebUser
	if err := json.Unmarshal([]byte(userRaw), &user); err != nil || user.ID == 0 {
		return WebUser{}, errors.New("не удалось прочитать профиль игрока")
	}
	return user, nil
}

// buildSignedInitData is used in unit tests to generate valid Telegram initData.
func buildSignedInitData(botToken string, userID int64, firstName, username string) string {
	userJSON, _ := json.Marshal(WebUser{ID: userID, FirstName: firstName, Username: username})
	authDate := strconv.FormatInt(time.Now().Unix(), 10)
	v := url.Values{}
	v.Set("auth_date", authDate)
	v.Set("user", string(userJSON))

	keys := []string{"auth_date", "user"}
	lines := []string{"auth_date=" + authDate, "user=" + string(userJSON)}
	_ = keys
	secretMAC := hmac.New(sha256.New, []byte("WebAppData"))
	secretMAC.Write([]byte(botToken))
	checkMAC := hmac.New(sha256.New, secretMAC.Sum(nil))
	checkMAC.Write([]byte(strings.Join(lines, "\n")))
	v.Set("hash", hex.EncodeToString(checkMAC.Sum(nil)))
	return v.Encode()
}

type certReloader struct {
	certFile string
	keyFile  string
	mu       sync.Mutex
	cert     *tls.Certificate
	loadedAt time.Time
}

func newCertReloader(certFile, keyFile string) *certReloader {
	return &certReloader{certFile: certFile, keyFile: keyFile}
}

func (c *certReloader) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && time.Since(c.loadedAt) < 12*time.Hour {
		return c.cert, nil
	}
	loaded, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		if c.cert != nil {
			return c.cert, nil
		}
		return nil, err
	}
	c.cert = &loaded
	c.loadedAt = time.Now()
	return c.cert, nil
}
