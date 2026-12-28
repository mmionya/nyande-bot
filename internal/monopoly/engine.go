package monopoly

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"
)

type Status string

const (
	StatusLobby    Status = "lobby"
	StatusPlaying  Status = "playing"
	StatusFinished Status = "finished"
)

type TurnPhase string

const (
	PhaseRoll     TurnPhase = "roll"      // Current player must roll dice (or pay jail fine)
	PhaseBuy      TurnPhase = "buy"       // Landed on unowned property: buy or auction/skip
	PhaseAuction  TurnPhase = "auction"   // Live bidding among all non-bankrupt players
	PhasePostRoll TurnPhase = "post_roll" // May build/sell/mortgage/trade or end turn
)

type GameSettings struct {
	StartingCash  int  `json:"starting_cash"`  // 1500, 2000, or 2500
	DoubleOnStart bool `json:"double_on_start"` // +$300 when landing directly on Start
	Auctions      bool `json:"auctions"`       // Trigger auction when player declines to buy
	NoRentInJail  bool `json:"no_rent_in_jail"` // Owners in jail don't collect rent
}

func defaultSettings() GameSettings {
	return GameSettings{
		StartingCash:  StartingCash,
		DoubleOnStart: true,
		Auctions:      true,
		NoRentInJail:  false,
	}
}

type Player struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Token         string `json:"token"`
	Color         string `json:"color"`
	IsBot         bool   `json:"is_bot"`
	Money         int    `json:"money"`
	Position      int    `json:"position"`
	InJail        bool   `json:"in_jail"`
	JailTurns     int    `json:"jail_turns"`
	JailFreeCards int    `json:"jail_free_cards"`
	Bankrupt      bool   `json:"bankrupt"`
}

type PropertyState struct {
	OwnerID   int64 `json:"owner_id"`
	Houses    int   `json:"houses"` // 0..4 houses, 5 = hotel
	Mortgaged bool  `json:"mortgaged"`
}

type AuctionState struct {
	SpaceIndex int             `json:"space_index"`
	HighestBid int             `json:"highest_bid"`
	BidderID   int64           `json:"bidder_id"`
	Passed     map[int64]bool  `json:"passed"`
}

type TradeOffer struct {
	ID          string `json:"id"`
	FromID      int64  `json:"from_id"`
	ToID        int64  `json:"to_id"`
	OfferCash   int    `json:"offer_cash"`
	RequestCash int    `json:"request_cash"`
	OfferProps  []int  `json:"offer_props"`
	RequestProps []int `json:"request_props"`
}

type LogEntry struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type RoomSnapshot struct {
	ID           string                `json:"id"`
	ChatID       int64                 `json:"chat_id"`
	HostID       int64                 `json:"host_id"`
	Status       Status                `json:"status"`
	Phase        TurnPhase             `json:"phase"`
	TurnIndex    int                   `json:"turn_index"`
	LastDice     [2]int                `json:"last_dice"`
	DoublesCount int                   `json:"doubles_count"`
	CanRollAgain bool                  `json:"can_roll_again"`
	Settings     GameSettings          `json:"settings"`
	Players      []Player              `json:"players"`
	Properties   map[int]PropertyState `json:"properties"`
	Auction      *AuctionState         `json:"auction,omitempty"`
	Trades       []TradeOffer          `json:"trades,omitempty"`
	Log          []LogEntry            `json:"log"`
	WinnerID     int64                 `json:"winner_id,omitempty"`
	Version      int                   `json:"version"`
	Board        [BoardSize]Space      `json:"board"`
}

type card struct {
	text       string
	moneyDelta int
	moveTo     int
	moveDelta  int
	toJail     bool
	jailFree   bool
	fromEach   int
	perHouse   int
	perHotel   int
}

var chanceDeck = []card{
	{text: "Отправляйтесь на Старт (+$200)", moveTo: 0},
	{text: "Перелёт в Нью-Йорк!", moveTo: 39},
	{text: "Перелёт в Шанхай!", moveTo: 24},
	{text: "Перелёт в Венецию!", moveTo: 11},
	{text: "Дивиденды от банка: +$50", moneyDelta: 50, moveTo: -1},
	{text: "Выиграли в турнире: +$150", moneyDelta: 150, moveTo: -1},
	{text: "Штраф за парковку: -$15", moneyDelta: -15, moveTo: -1},
	{text: "Вернитесь на 3 клетки назад", moveTo: -1, moveDelta: -3},
	{text: "Карта «Выход из тюрьмы бесплатно»!", moveTo: -1, jailFree: true},
	{text: "Отправляйтесь прямо в тюрьму!", moveTo: -1, toJail: true},
	{text: "Ремонт недвижимости: $25 за дом, $100 за отель", moveTo: -1, perHouse: 25, perHotel: 100},
}

var chestDeck = []card{
	{text: "Банковская ошибка в вашу пользу: +$200", moneyDelta: 200, moveTo: -1},
	{text: "С днём рождения! Каждый игрок дарит вам $10", moveTo: -1, fromEach: 10},
	{text: "Возврат налога: +$20", moneyDelta: 20, moveTo: -1},
	{text: "Наследство: +$100", moneyDelta: 100, moveTo: -1},
	{text: "Оплата страховки: -$50", moneyDelta: -50, moveTo: -1},
	{text: "Счёт из клиники: -$100", moneyDelta: -100, moveTo: -1},
	{text: "Карта «Выход из тюрьмы бесплатно»!", moveTo: -1, jailFree: true},
	{text: "Отправляйтесь на Старт (+$200)", moveTo: 0},
	{text: "Отправляйтесь в тюрьму!", moveTo: -1, toJail: true},
	{text: "Налог на благоустройство: $40 за дом, $115 за отель", moveTo: -1, perHouse: 40, perHotel: 115},
}

var (
	playerTokens = []string{"🐱", "🦊", "🐰", "🐼", "🐸", "🦄"}
	playerColors = []string{"#A855F7", "#F97316", "#EC4899", "#10B981", "#38BDF8", "#FACC15"}
)

type Room struct {
	mu           sync.Mutex
	id           string
	chatID       int64
	hostID       int64
	status       Status
	phase        TurnPhase
	turnIndex    int
	lastDice     [2]int
	doublesCount int
	canRollAgain bool
	settings     GameSettings
	players      []Player
	properties   map[int]PropertyState
	auction      *AuctionState
	trades       []TradeOffer
	log          []LogEntry
	nextLogID    int
	winnerID     int64
	version      int
	updatedAt    time.Time
	subscribers  map[chan RoomSnapshot]struct{}
	rollFunc     func() (int, int)
	botStepDelay time.Duration
	botScheduled bool
	onFinish     func(RoomSnapshot)
}

type Manager struct {
	mu       sync.Mutex
	rooms    map[string]*Room
	byChat   map[int64]string
	onFinish func(RoomSnapshot)
}

func NewManager(onFinish func(RoomSnapshot)) *Manager {
	return &Manager{
		rooms:    make(map[string]*Room),
		byChat:   make(map[int64]string),
		onFinish: onFinish,
	}
}

func randomID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func randomDie() int {
	n, err := rand.Int(rand.Reader, big.NewInt(6))
	if err != nil {
		return 1
	}
	return int(n.Int64()) + 1
}

func randomInt(max int) int {
	if max <= 1 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return 0
	}
	return int(n.Int64())
}

func (m *Manager) CreateOrGetForChat(chatID, hostID int64, hostName string) (*Room, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	if existingID, ok := m.byChat[chatID]; ok {
		if r, exists := m.rooms[existingID]; exists {
			r.mu.Lock()
			active := r.status != StatusFinished
			r.mu.Unlock()
			if active {
				return r, false
			}
		}
	}
	id := randomID()
	r := &Room{
		id:           id,
		chatID:       chatID,
		hostID:       hostID,
		status:       StatusLobby,
		phase:        PhaseRoll,
		settings:     defaultSettings(),
		properties:   make(map[int]PropertyState),
		subscribers:  make(map[chan RoomSnapshot]struct{}),
		updatedAt:    time.Now(),
		rollFunc:     func() (int, int) { return randomDie(), randomDie() },
		botStepDelay: 850 * time.Millisecond,
		onFinish:     m.onFinish,
	}
	r.addPlayerLocked(hostID, hostName, false)
	r.appendLogLocked(fmt.Sprintf("%s создал(а) комнату", hostName))
	m.rooms[id] = r
	if chatID != 0 {
		m.byChat[chatID] = id
	}
	return r, true
}

func (m *Manager) Get(id string) (*Room, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rooms[id]
	return r, ok
}

func (m *Manager) pruneLocked() {
	cutoff := time.Now().Add(-24 * time.Hour)
	for id, r := range m.rooms {
		r.mu.Lock()
		stale := r.updatedAt.Before(cutoff)
		chatID := r.chatID
		r.mu.Unlock()
		if stale {
			delete(m.rooms, id)
			if m.byChat[chatID] == id {
				delete(m.byChat, chatID)
			}
		}
	}
}

func (r *Room) ID() string { return r.id }

func (r *Room) Snapshot() RoomSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked()
}

func (r *Room) snapshotLocked() RoomSnapshot {
	players := make([]Player, len(r.players))
	copy(players, r.players)
	props := make(map[int]PropertyState, len(r.properties))
	for k, v := range r.properties {
		props[k] = v
	}
	logs := make([]LogEntry, len(r.log))
	copy(logs, r.log)
	var auctionCopy *AuctionState
	if r.auction != nil {
		passed := make(map[int64]bool, len(r.auction.Passed))
		for k, v := range r.auction.Passed {
			passed[k] = v
		}
		auctionCopy = &AuctionState{
			SpaceIndex: r.auction.SpaceIndex,
			HighestBid: r.auction.HighestBid,
			BidderID:   r.auction.BidderID,
			Passed:     passed,
		}
	}
	trades := make([]TradeOffer, len(r.trades))
	for i, tr := range r.trades {
		trades[i] = TradeOffer{
			ID:           tr.ID,
			FromID:       tr.FromID,
			ToID:         tr.ToID,
			OfferCash:    tr.OfferCash,
			RequestCash:  tr.RequestCash,
			OfferProps:   append([]int(nil), tr.OfferProps...),
			RequestProps: append([]int(nil), tr.RequestProps...),
		}
	}
	return RoomSnapshot{
		ID:           r.id,
		ChatID:       r.chatID,
		HostID:       r.hostID,
		Status:       r.status,
		Phase:        r.phase,
		TurnIndex:    r.turnIndex,
		LastDice:     r.lastDice,
		DoublesCount: r.doublesCount,
		CanRollAgain: r.canRollAgain,
		Settings:     r.settings,
		Players:      players,
		Properties:   props,
		Auction:      auctionCopy,
		Trades:       trades,
		Log:          logs,
		WinnerID:     r.winnerID,
		Version:      r.version,
		Board:        Board,
	}
}

func (r *Room) Subscribe() (RoomSnapshot, chan RoomSnapshot) {
	ch := make(chan RoomSnapshot, 8)
	r.mu.Lock()
	r.subscribers[ch] = struct{}{}
	snap := r.snapshotLocked()
	r.mu.Unlock()
	return snap, ch
}

func (r *Room) Unsubscribe(ch chan RoomSnapshot) {
	r.mu.Lock()
	delete(r.subscribers, ch)
	r.mu.Unlock()
}

func (r *Room) broadcastLocked() {
	r.version++
	r.updatedAt = time.Now()
	snap := r.snapshotLocked()
	for ch := range r.subscribers {
		select {
		case ch <- snap:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- snap:
			default:
			}
		}
	}
}

func (r *Room) appendLogLocked(text string) {
	r.nextLogID++
	r.log = append(r.log, LogEntry{ID: r.nextLogID, Text: text})
	if len(r.log) > 50 {
		r.log = r.log[len(r.log)-50:]
	}
}

func (r *Room) addPlayerLocked(userID int64, name string, isBot bool) error {
	for _, p := range r.players {
		if p.ID == userID {
			return nil
		}
	}
	if len(r.players) >= MaxPlayers {
		return errors.New("в комнате уже максимум 6 игроков")
	}
	idx := len(r.players)
	if name == "" {
		name = fmt.Sprintf("Игрок %d", idx+1)
	}
	r.players = append(r.players, Player{
		ID:    userID,
		Name:  name,
		Token: playerTokens[idx%len(playerTokens)],
		Color: playerColors[idx%len(playerColors)],
		IsBot: isBot,
		Money: r.settings.StartingCash,
	})
	return nil
}

func (r *Room) UpdateSettings(requesterID int64, next GameSettings) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != StatusLobby {
		return RoomSnapshot{}, errors.New("настройки можно менять только в лобби")
	}
	if requesterID != r.hostID {
		return RoomSnapshot{}, errors.New("только хост может менять правила")
	}
	if next.StartingCash != 1500 && next.StartingCash != 2000 && next.StartingCash != 2500 {
		next.StartingCash = StartingCash
	}
	r.settings = next
	for i := range r.players {
		r.players[i].Money = next.StartingCash
	}
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) Join(userID int64, name string) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.players {
		if p.ID == userID {
			return r.snapshotLocked(), nil
		}
	}
	if r.status != StatusLobby {
		return RoomSnapshot{}, errors.New("игра уже началась")
	}
	if err := r.addPlayerLocked(userID, name, false); err != nil {
		return RoomSnapshot{}, err
	}
	r.appendLogLocked(fmt.Sprintf("%s вошёл(ла) в комнату", name))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) AddBot(requesterID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != StatusLobby {
		return RoomSnapshot{}, errors.New("бота можно добавить только в лобби")
	}
	if requesterID != r.hostID {
		return RoomSnapshot{}, errors.New("только хост может добавить бота")
	}
	botNum := 1
	for _, p := range r.players {
		if p.IsBot {
			botNum++
		}
	}
	botID := -int64(botNum)
	name := "Нянде 🤖"
	if botNum > 1 {
		name = fmt.Sprintf("Нянде #%d 🤖", botNum)
	}
	if err := r.addPlayerLocked(botID, name, true); err != nil {
		return RoomSnapshot{}, err
	}
	r.appendLogLocked(fmt.Sprintf("Добавлен бот %s", name))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) Start(requesterID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != StatusLobby {
		return RoomSnapshot{}, errors.New("игра уже идёт")
	}
	if requesterID != r.hostID {
		return RoomSnapshot{}, errors.New("только хост может начать игру")
	}
	if len(r.players) < 2 {
		return RoomSnapshot{}, errors.New("нужно минимум 2 игрока (или добавь бота Нянде)")
	}
	for i := range r.players {
		r.players[i].Money = r.settings.StartingCash
	}
	r.status = StatusPlaying
	r.turnIndex = 0
	r.phase = PhaseRoll
	r.doublesCount = 0
	r.canRollAgain = false
	r.appendLogLocked(fmt.Sprintf("Игра началась! Первым ходит %s", r.players[0].Name))
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) playerIndexLocked(userID int64) int {
	for i, p := range r.players {
		if p.ID == userID {
			return i
		}
	}
	return -1
}

func (r *Room) requireCurrentTurnLocked(userID int64) (*Player, error) {
	if r.status != StatusPlaying {
		return nil, errors.New("игра сейчас не идёт")
	}
	if r.turnIndex < 0 || r.turnIndex >= len(r.players) {
		return nil, errors.New("некорректный ход")
	}
	p := &r.players[r.turnIndex]
	if p.ID != userID {
		return nil, fmt.Errorf("сейчас ход игрока %s", p.Name)
	}
	if p.Bankrupt {
		return nil, errors.New("игрок выбыл")
	}
	return p, nil
}

func (r *Room) Roll(userID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.requireCurrentTurnLocked(userID)
	if err != nil {
		return RoomSnapshot{}, err
	}
	if r.phase != PhaseRoll && !(r.phase == PhasePostRoll && r.canRollAgain) {
		return RoomSnapshot{}, errors.New("сейчас нельзя бросать кубики")
	}
	d1, d2 := r.rollFunc()
	r.lastDice = [2]int{d1, d2}
	total := d1 + d2
	isDouble := d1 == d2
	r.canRollAgain = false

	if p.InJail {
		if isDouble {
			p.InJail = false
			p.JailTurns = 0
			r.doublesCount = 0
			r.appendLogLocked(fmt.Sprintf("%s выбросил(а) дубль %d+%d и вышел(ла) из тюрьмы!", p.Name, d1, d2))
			r.moveAndResolveLocked(p, total, false)
		} else {
			p.JailTurns++
			if p.JailTurns >= 3 {
				p.InJail = false
				p.JailTurns = 0
				r.appendLogLocked(fmt.Sprintf("%s выбросил(а) %d+%d — 3-й ход в тюрьме, штраф $%d", p.Name, d1, d2, JailFine))
				if r.chargePlayerLocked(p, JailFine, 0) {
					r.moveAndResolveLocked(p, total, false)
				}
			} else {
				r.appendLogLocked(fmt.Sprintf("%s выбросил(а) %d+%d и остаётся в тюрьме (%d/3)", p.Name, d1, d2, p.JailTurns))
				r.phase = PhasePostRoll
			}
		}
	} else {
		if isDouble {
			r.doublesCount++
			if r.doublesCount >= 3 {
				r.appendLogLocked(fmt.Sprintf("%s выбросил(а) 3 дубля подряд (%d+%d) — в тюрьму!", p.Name, d1, d2))
				r.sendToJailLocked(p)
				r.phase = PhasePostRoll
				r.broadcastLocked()
				r.maybeScheduleBotLocked()
				return r.snapshotLocked(), nil
			}
			r.appendLogLocked(fmt.Sprintf("%s выбросил(а) дубль %d+%d = %d", p.Name, d1, d2, total))
		} else {
			r.doublesCount = 0
			r.appendLogLocked(fmt.Sprintf("%s выбросил(а) %d+%d = %d", p.Name, d1, d2, total))
		}
		r.moveAndResolveLocked(p, total, isDouble)
	}

	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) PayJailFine(userID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.requireCurrentTurnLocked(userID)
	if err != nil {
		return RoomSnapshot{}, err
	}
	if !p.InJail || r.phase != PhaseRoll {
		return RoomSnapshot{}, errors.New("вы не в тюрьме или уже бросили кубики")
	}
	if p.JailFreeCards > 0 {
		p.JailFreeCards--
		p.InJail = false
		p.JailTurns = 0
		r.appendLogLocked(fmt.Sprintf("%s использовал(а) карту выхода из тюрьмы", p.Name))
		r.broadcastLocked()
		return r.snapshotLocked(), nil
	}
	if p.Money < JailFine {
		return RoomSnapshot{}, errors.New("недостаточно средств для оплаты штрафа $50")
	}
	p.Money -= JailFine
	p.InJail = false
	p.JailTurns = 0
	r.appendLogLocked(fmt.Sprintf("%s заплатил(а) $%d и вышел(ла) из тюрьмы", p.Name, JailFine))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) sendToJailLocked(p *Player) {
	p.Position = JailIndex
	p.InJail = true
	p.JailTurns = 0
	r.doublesCount = 0
	r.canRollAgain = false
}

func (r *Room) moveAndResolveLocked(p *Player, steps int, grantExtraRoll bool) {
	oldPos := p.Position
	newPos := (oldPos + steps) % BoardSize
	if newPos < 0 {
		newPos += BoardSize
	}
	if steps > 0 && oldPos+steps >= BoardSize {
		reward := GoReward
		if newPos == 0 && r.settings.DoubleOnStart {
			reward = 300
		}
		p.Money += reward
		r.appendLogLocked(fmt.Sprintf("%s прошёл(ла) Старт и получил(а) +$%d", p.Name, reward))
	}
	p.Position = newPos
	r.resolveCurrentSpaceLocked(p, grantExtraRoll)
}

func (r *Room) moveToSpaceLocked(p *Player, target int, grantExtraRoll bool) {
	if target <= p.Position {
		reward := GoReward
		if target == 0 && r.settings.DoubleOnStart {
			reward = 300
		}
		p.Money += reward
		r.appendLogLocked(fmt.Sprintf("%s прошёл(ла) Старт и получил(а) +$%d", p.Name, reward))
	}
	p.Position = target
	r.resolveCurrentSpaceLocked(p, grantExtraRoll)
}

func (r *Room) resolveCurrentSpaceLocked(p *Player, grantExtraRoll bool) {
	space := Board[p.Position]
	r.canRollAgain = grantExtraRoll
	switch space.Kind {
	case SpaceGo, SpaceJail, SpaceParking:
		r.phase = PhasePostRoll
	case SpaceGoToJail:
		r.appendLogLocked(fmt.Sprintf("%s попадает на «В тюрьму»!", p.Name))
		r.sendToJailLocked(p)
		r.phase = PhasePostRoll
	case SpaceTax:
		r.appendLogLocked(fmt.Sprintf("%s платит «%s»: -$%d", p.Name, space.Name, space.TaxAmount))
		if r.chargePlayerLocked(p, space.TaxAmount, 0) {
			r.phase = PhasePostRoll
		}
	case SpaceChance:
		r.drawCardLocked(p, chanceDeck, "Сюрприз", grantExtraRoll)
	case SpaceChest:
		r.drawCardLocked(p, chestDeck, "Казна", grantExtraRoll)
	case SpaceStreet, SpaceRailroad, SpaceUtility:
		prop, owned := r.properties[space.Index]
		if !owned || prop.OwnerID == 0 {
			r.phase = PhaseBuy
			return
		}
		if prop.OwnerID == p.ID {
			r.phase = PhasePostRoll
			return
		}
		if prop.Mortgaged {
			r.appendLogLocked(fmt.Sprintf("%s в %s (в залоге, аренда $0)", p.Name, space.Name))
			r.phase = PhasePostRoll
			return
		}
		ownerIdx := r.playerIndexLocked(prop.OwnerID)
		if ownerIdx >= 0 && r.settings.NoRentInJail && r.players[ownerIdx].InJail {
			r.appendLogLocked(fmt.Sprintf("%s в %s (владелец в тюрьме, аренда $0)", p.Name, space.Name))
			r.phase = PhasePostRoll
			return
		}
		rent := r.calculateRentLocked(space, prop)
		ownerName := "владельцу"
		if ownerIdx >= 0 {
			ownerName = r.players[ownerIdx].Name
		}
		r.appendLogLocked(fmt.Sprintf("%s платит аренду $%d игроку %s за %s", p.Name, rent, ownerName, space.Name))
		if r.chargePlayerLocked(p, rent, prop.OwnerID) {
			r.phase = PhasePostRoll
		}
	}
}

func (r *Room) drawCardLocked(p *Player, deck []card, label string, grantExtraRoll bool) {
	c := deck[randomInt(len(deck))]
	r.appendLogLocked(fmt.Sprintf("%s (%s): %s", p.Name, label, c.text))
	if c.jailFree {
		p.JailFreeCards++
		r.phase = PhasePostRoll
		return
	}
	if c.toJail {
		r.sendToJailLocked(p)
		r.phase = PhasePostRoll
		return
	}
	if c.moveTo >= 0 {
		r.moveToSpaceLocked(p, c.moveTo, grantExtraRoll)
		return
	}
	if c.moveDelta != 0 {
		r.moveAndResolveLocked(p, c.moveDelta, grantExtraRoll)
		return
	}
	if c.fromEach > 0 {
		for i := range r.players {
			other := &r.players[i]
			if other.ID == p.ID || other.Bankrupt {
				continue
			}
			amount := c.fromEach
			if other.Money < amount {
				amount = other.Money
			}
			other.Money -= amount
			p.Money += amount
		}
		r.phase = PhasePostRoll
		return
	}
	if c.perHouse > 0 || c.perHotel > 0 {
		cost := 0
		for _, prop := range r.properties {
			if prop.OwnerID != p.ID {
				continue
			}
			if prop.Houses == MaxHouseLevel {
				cost += c.perHotel
			} else {
				cost += prop.Houses * c.perHouse
			}
		}
		if cost > 0 {
			r.appendLogLocked(fmt.Sprintf("%s платит за ремонт $%d", p.Name, cost))
			if !r.chargePlayerLocked(p, cost, 0) {
				return
			}
		}
		r.phase = PhasePostRoll
		return
	}
	if c.moneyDelta > 0 {
		p.Money += c.moneyDelta
		r.phase = PhasePostRoll
		return
	}
	if c.moneyDelta < 0 {
		if r.chargePlayerLocked(p, -c.moneyDelta, 0) {
			r.phase = PhasePostRoll
		}
		return
	}
	r.phase = PhasePostRoll
}

func (r *Room) ownsFullGroupLocked(ownerID int64, group string) bool {
	for _, idx := range groupSpaces(group) {
		prop, ok := r.properties[idx]
		if !ok || prop.OwnerID != ownerID {
			return false
		}
	}
	return true
}

func (r *Room) calculateRentLocked(space Space, prop PropertyState) int {
	switch space.Kind {
	case SpaceStreet:
		if prop.Houses > 0 {
			lvl := prop.Houses
			if lvl > MaxHouseLevel {
				lvl = MaxHouseLevel
			}
			return space.Rent[lvl]
		}
		rent := space.Rent[0]
		if r.ownsFullGroupLocked(prop.OwnerID, space.Group) {
			rent *= 2
		}
		return rent
	case SpaceRailroad:
		count := 0
		for _, idx := range groupSpaces("railroad") {
			if pr, ok := r.properties[idx]; ok && pr.OwnerID == prop.OwnerID && !pr.Mortgaged {
				count++
			}
		}
		switch count {
		case 1:
			return 25
		case 2:
			return 50
		case 3:
			return 100
		default:
			return 200
		}
	case SpaceUtility:
		count := 0
		for _, idx := range groupSpaces("utility") {
			if pr, ok := r.properties[idx]; ok && pr.OwnerID == prop.OwnerID && !pr.Mortgaged {
				count++
			}
		}
		diceSum := r.lastDice[0] + r.lastDice[1]
		if diceSum <= 0 {
			diceSum = 7
		}
		if count >= 2 {
			return diceSum * 10
		}
		return diceSum * 4
	}
	return 0
}

func (r *Room) chargePlayerLocked(p *Player, amount int, creditorID int64) bool {
	if p.Money >= amount {
		p.Money -= amount
		if creditorID != 0 {
			if idx := r.playerIndexLocked(creditorID); idx >= 0 {
				r.players[idx].Money += amount
			}
		}
		return true
	}
	for p.Money < amount {
		sold := false
		for idx, prop := range r.properties {
			if prop.OwnerID == p.ID && prop.Houses > 0 {
				prop.Houses--
				r.properties[idx] = prop
				p.Money += Board[idx].HouseCost / 2
				r.appendLogLocked(fmt.Sprintf("%s продал(а) дом в %s (+$%d)", p.Name, Board[idx].ShortName, Board[idx].HouseCost/2))
				sold = true
				break
			}
		}
		if sold {
			continue
		}
		mortgaged := false
		for idx, prop := range r.properties {
			if prop.OwnerID == p.ID && !prop.Mortgaged && prop.Houses == 0 {
				prop.Mortgaged = true
				r.properties[idx] = prop
				p.Money += Board[idx].Price / 2
				r.appendLogLocked(fmt.Sprintf("%s заложил(а) %s (+$%d)", p.Name, Board[idx].ShortName, Board[idx].Price/2))
				mortgaged = true
				break
			}
		}
		if !mortgaged {
			break
		}
	}
	if p.Money >= amount {
		p.Money -= amount
		if creditorID != 0 {
			if idx := r.playerIndexLocked(creditorID); idx >= 0 {
				r.players[idx].Money += amount
			}
		}
		return true
	}
	r.bankruptPlayerLocked(p, creditorID)
	return false
}

func (r *Room) bankruptPlayerLocked(p *Player, creditorID int64) {
	if creditorID != 0 {
		if idx := r.playerIndexLocked(creditorID); idx >= 0 {
			r.players[idx].Money += p.Money
		}
	}
	p.Money = 0
	p.Bankrupt = true
	for idx, prop := range r.properties {
		if prop.OwnerID != p.ID {
			continue
		}
		if creditorID != 0 {
			prop.OwnerID = creditorID
			prop.Houses = 0
			r.properties[idx] = prop
		} else {
			delete(r.properties, idx)
		}
	}
	// Remove trades involving the bankrupt player.
	filtered := r.trades[:0]
	for _, tr := range r.trades {
		if tr.FromID != p.ID && tr.ToID != p.ID {
			filtered = append(filtered, tr)
		}
	}
	r.trades = filtered
	r.appendLogLocked(fmt.Sprintf("💀 %s обанкротился(лась) и выбыл(а)!", p.Name))
	r.canRollAgain = false
	r.doublesCount = 0
	if !r.checkWinnerLocked() {
		r.advanceTurnLocked()
	}
}

func (r *Room) checkWinnerLocked() bool {
	alive := 0
	var lastAlive Player
	for _, p := range r.players {
		if !p.Bankrupt {
			alive++
			lastAlive = p
		}
	}
	if alive <= 1 && r.status == StatusPlaying {
		r.status = StatusFinished
		r.winnerID = lastAlive.ID
		r.auction = nil
		r.appendLogLocked(fmt.Sprintf("🏆 Победитель: %s ($%d)!", lastAlive.Name, lastAlive.Money))
		if r.onFinish != nil {
			snap := r.snapshotLocked()
			go r.onFinish(snap)
		}
		return true
	}
	return false
}

func (r *Room) Buy(userID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.requireCurrentTurnLocked(userID)
	if err != nil {
		return RoomSnapshot{}, err
	}
	if r.phase != PhaseBuy {
		return RoomSnapshot{}, errors.New("сейчас нет недвижимости для покупки")
	}
	space := Board[p.Position]
	if !isBuyable(space.Kind) {
		return RoomSnapshot{}, errors.New("эту клетку нельзя купить")
	}
	if prop, ok := r.properties[space.Index]; ok && prop.OwnerID != 0 {
		return RoomSnapshot{}, errors.New("у этой клетки уже есть владелец")
	}
	if p.Money < space.Price {
		return RoomSnapshot{}, fmt.Errorf("недостаточно денег: нужно $%d, есть $%d", space.Price, p.Money)
	}
	p.Money -= space.Price
	r.properties[space.Index] = PropertyState{OwnerID: p.ID}
	r.appendLogLocked(fmt.Sprintf("%s купил(а) %s за $%d", p.Name, space.Name, space.Price))
	r.phase = PhasePostRoll
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) SkipBuy(userID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.requireCurrentTurnLocked(userID)
	if err != nil {
		return RoomSnapshot{}, err
	}
	if r.phase != PhaseBuy {
		return RoomSnapshot{}, errors.New("сейчас не этап покупки")
	}
	space := Board[p.Position]
	if r.settings.Auctions {
		r.auction = &AuctionState{
			SpaceIndex: space.Index,
			HighestBid: 0,
			BidderID:   0,
			Passed:     make(map[int64]bool),
		}
		r.phase = PhaseAuction
		r.appendLogLocked(fmt.Sprintf("🔨 %s выставил(а) %s на аукцион!", p.Name, space.Name))
	} else {
		r.appendLogLocked(fmt.Sprintf("%s пропустил(а) покупку %s", p.Name, space.Name))
		r.phase = PhasePostRoll
	}
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) Bid(userID int64, amount int) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != StatusPlaying || r.phase != PhaseAuction || r.auction == nil {
		return RoomSnapshot{}, errors.New("сейчас нет активного аукциона")
	}
	idx := r.playerIndexLocked(userID)
	if idx < 0 || r.players[idx].Bankrupt {
		return RoomSnapshot{}, errors.New("вы не участвуете в игре")
	}
	if r.auction.Passed[userID] {
		return RoomSnapshot{}, errors.New("вы уже спасовали в этом аукционе")
	}
	minBid := r.auction.HighestBid + 10
	if r.auction.HighestBid == 0 {
		minBid = 10
	}
	if amount < minBid {
		return RoomSnapshot{}, fmt.Errorf("минимальная ставка — $%d", minBid)
	}
	if r.players[idx].Money < amount {
		return RoomSnapshot{}, fmt.Errorf("недостаточно средств ($%d)", r.players[idx].Money)
	}
	r.auction.HighestBid = amount
	r.auction.BidderID = userID
	r.appendLogLocked(fmt.Sprintf("🔨 %s ставит $%d за %s", r.players[idx].Name, amount, Board[r.auction.SpaceIndex].Name))
	r.checkAuctionEndLocked()
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) PassAuction(userID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != StatusPlaying || r.phase != PhaseAuction || r.auction == nil {
		return RoomSnapshot{}, errors.New("сейчас нет активного аукциона")
	}
	idx := r.playerIndexLocked(userID)
	if idx < 0 || r.players[idx].Bankrupt {
		return RoomSnapshot{}, errors.New("вы не участвуете в игре")
	}
	if r.auction.BidderID == userID {
		return RoomSnapshot{}, errors.New("вы уже лидируете в аукционе")
	}
	r.auction.Passed[userID] = true
	r.checkAuctionEndLocked()
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) checkAuctionEndLocked() {
	if r.auction == nil {
		return
	}
	remaining := 0
	var lastRemaining int64
	for _, p := range r.players {
		if p.Bankrupt || r.auction.Passed[p.ID] {
			continue
		}
		remaining++
		lastRemaining = p.ID
	}
	if remaining == 0 || (remaining == 1 && r.auction.BidderID == lastRemaining && r.auction.HighestBid > 0) {
		space := Board[r.auction.SpaceIndex]
		if r.auction.BidderID != 0 && r.auction.HighestBid > 0 {
			if idx := r.playerIndexLocked(r.auction.BidderID); idx >= 0 && r.players[idx].Money >= r.auction.HighestBid {
				r.players[idx].Money -= r.auction.HighestBid
				r.properties[space.Index] = PropertyState{OwnerID: r.auction.BidderID}
				r.appendLogLocked(fmt.Sprintf("🎉 %s выиграл(а) аукцион за %s ($%d)!", r.players[idx].Name, space.Name, r.auction.HighestBid))
			}
		} else {
			r.appendLogLocked(fmt.Sprintf("Аукцион за %s закрыт без ставок", space.Name))
		}
		r.auction = nil
		r.phase = PhasePostRoll
	}
}

func (r *Room) BuildHouse(userID int64, spaceIndex int) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.requireCurrentTurnLocked(userID)
	if err != nil {
		return RoomSnapshot{}, err
	}
	if spaceIndex < 0 || spaceIndex >= BoardSize {
		return RoomSnapshot{}, errors.New("некорректная клетка")
	}
	space := Board[spaceIndex]
	if space.Kind != SpaceStreet {
		return RoomSnapshot{}, errors.New("строить дома можно только в городах")
	}
	prop, ok := r.properties[spaceIndex]
	if !ok || prop.OwnerID != p.ID {
		return RoomSnapshot{}, errors.New("этот город вам не принадлежит")
	}
	if !r.ownsFullGroupLocked(p.ID, space.Group) {
		return RoomSnapshot{}, errors.New("нужно собрать всю цветовую группу")
	}
	minHouses := MaxHouseLevel
	for _, idx := range groupSpaces(space.Group) {
		pr := r.properties[idx]
		if pr.Mortgaged {
			return RoomSnapshot{}, errors.New("нельзя строить, пока город в группе в залоге")
		}
		if pr.Houses < minHouses {
			minHouses = pr.Houses
		}
	}
	if prop.Houses >= MaxHouseLevel {
		return RoomSnapshot{}, errors.New("здесь уже построен отель")
	}
	if prop.Houses > minHouses {
		return RoomSnapshot{}, errors.New("дома нужно строить равномерно по группе")
	}
	if p.Money < space.HouseCost {
		return RoomSnapshot{}, fmt.Errorf("недостаточно денег для постройки ($%d)", space.HouseCost)
	}
	p.Money -= space.HouseCost
	prop.Houses++
	r.properties[spaceIndex] = prop
	label := fmt.Sprintf("дом (%d/4)", prop.Houses)
	if prop.Houses == MaxHouseLevel {
		label = "отель 🏨"
	}
	r.appendLogLocked(fmt.Sprintf("%s построил(а) %s в %s (-$%d)", p.Name, label, space.Name, space.HouseCost))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) SellHouse(userID int64, spaceIndex int) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.requireCurrentTurnLocked(userID)
	if err != nil {
		return RoomSnapshot{}, err
	}
	if spaceIndex < 0 || spaceIndex >= BoardSize {
		return RoomSnapshot{}, errors.New("некорректная клетка")
	}
	space := Board[spaceIndex]
	prop, ok := r.properties[spaceIndex]
	if !ok || prop.OwnerID != p.ID || prop.Houses <= 0 {
		return RoomSnapshot{}, errors.New("здесь нет домов для продажи")
	}
	maxHouses := 0
	for _, idx := range groupSpaces(space.Group) {
		if pr := r.properties[idx]; pr.Houses > maxHouses {
			maxHouses = pr.Houses
		}
	}
	if prop.Houses < maxHouses {
		return RoomSnapshot{}, errors.New("продавайте дома равномерно по группе")
	}
	prop.Houses--
	r.properties[spaceIndex] = prop
	refund := space.HouseCost / 2
	p.Money += refund
	r.appendLogLocked(fmt.Sprintf("%s продал(а) постройку в %s (+$%d)", p.Name, space.Name, refund))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) Mortgage(userID int64, spaceIndex int) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.requireCurrentTurnLocked(userID)
	if err != nil {
		return RoomSnapshot{}, err
	}
	if spaceIndex < 0 || spaceIndex >= BoardSize {
		return RoomSnapshot{}, errors.New("некорректная клетка")
	}
	space := Board[spaceIndex]
	prop, ok := r.properties[spaceIndex]
	if !ok || prop.OwnerID != p.ID {
		return RoomSnapshot{}, errors.New("эта недвижимость вам не принадлежит")
	}
	if prop.Mortgaged {
		cost := int(float64(space.Price) * 0.55)
		if p.Money < cost {
			return RoomSnapshot{}, fmt.Errorf("нужно $%d для выкупа", cost)
		}
		p.Money -= cost
		prop.Mortgaged = false
		r.properties[spaceIndex] = prop
		r.appendLogLocked(fmt.Sprintf("%s выкупил(а) %s из залога (-$%d)", p.Name, space.Name, cost))
		r.broadcastLocked()
		return r.snapshotLocked(), nil
	}
	if prop.Houses > 0 {
		return RoomSnapshot{}, errors.New("сначала продайте дома в этом городе")
	}
	gain := space.Price / 2
	p.Money += gain
	prop.Mortgaged = true
	r.properties[spaceIndex] = prop
	r.appendLogLocked(fmt.Sprintf("%s заложил(а) %s (+$%d)", p.Name, space.Name, gain))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) ProposeTrade(fromID, toID int64, offerCash, requestCash int, offerProps, requestProps []int) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != StatusPlaying {
		return RoomSnapshot{}, errors.New("обмен доступен только во время игры")
	}
	if fromID == toID {
		return RoomSnapshot{}, errors.New("нельзя торговать с самим собой")
	}
	fromIdx := r.playerIndexLocked(fromID)
	toIdx := r.playerIndexLocked(toID)
	if fromIdx < 0 || toIdx < 0 || r.players[fromIdx].Bankrupt || r.players[toIdx].Bankrupt {
		return RoomSnapshot{}, errors.New("игрок не найден")
	}
	if offerCash < 0 || requestCash < 0 {
		return RoomSnapshot{}, errors.New("сумма не может быть отрицательной")
	}
	if offerCash > r.players[fromIdx].Money {
		return RoomSnapshot{}, errors.New("у вас недостаточно денег для предложения")
	}
	if offerCash == 0 && requestCash == 0 && len(offerProps) == 0 && len(requestProps) == 0 {
		return RoomSnapshot{}, errors.New("добавьте деньги или недвижимость в сделку")
	}
	for _, idx := range offerProps {
		pr, ok := r.properties[idx]
		if !ok || pr.OwnerID != fromID || pr.Houses > 0 {
			return RoomSnapshot{}, errors.New("можно обменивать только свои города без домов")
		}
	}
	for _, idx := range requestProps {
		pr, ok := r.properties[idx]
		if !ok || pr.OwnerID != toID || pr.Houses > 0 {
			return RoomSnapshot{}, errors.New("можно запрашивать только города партнёра без домов")
		}
	}
	offer := TradeOffer{
		ID:           randomID(),
		FromID:       fromID,
		ToID:         toID,
		OfferCash:    offerCash,
		RequestCash:  requestCash,
		OfferProps:   append([]int(nil), offerProps...),
		RequestProps: append([]int(nil), requestProps...),
	}
	// If target is a bot, evaluate immediately.
	if r.players[toIdx].IsBot {
		if r.botAcceptsTradeLocked(offer) {
			if err := r.executeTradeLocked(offer); err != nil {
				return RoomSnapshot{}, err
			}
		} else {
			r.appendLogLocked(fmt.Sprintf("🤝 %s отклонил(а) обмен от %s", r.players[toIdx].Name, r.players[fromIdx].Name))
		}
		r.broadcastLocked()
		return r.snapshotLocked(), nil
	}
	r.trades = append(r.trades, offer)
	r.appendLogLocked(fmt.Sprintf("🤝 %s предложил(а) обмен игроку %s", r.players[fromIdx].Name, r.players[toIdx].Name))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) botAcceptsTradeLocked(tr TradeOffer) bool {
	toIdx := r.playerIndexLocked(tr.ToID)
	if toIdx < 0 || r.players[toIdx].Money < tr.RequestCash {
		return false
	}
	gain := tr.OfferCash
	for _, idx := range tr.OfferProps {
		gain += Board[idx].Price
	}
	loss := tr.RequestCash
	for _, idx := range tr.RequestProps {
		loss += int(float64(Board[idx].Price) * 1.15)
	}
	return gain >= loss && gain > 0
}

func (r *Room) AcceptTrade(userID int64, tradeID string) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pos := -1
	for i, tr := range r.trades {
		if tr.ID == tradeID {
			pos = i
			break
		}
	}
	if pos < 0 {
		return RoomSnapshot{}, errors.New("сделка не найдена")
	}
	tr := r.trades[pos]
	if tr.ToID != userID {
		return RoomSnapshot{}, errors.New("принять сделку может только её получатель")
	}
	if err := r.executeTradeLocked(tr); err != nil {
		return RoomSnapshot{}, err
	}
	r.trades = append(r.trades[:pos], r.trades[pos+1:]...)
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) DeclineTrade(userID int64, tradeID string) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pos := -1
	for i, tr := range r.trades {
		if tr.ID == tradeID {
			pos = i
			break
		}
	}
	if pos < 0 {
		return RoomSnapshot{}, errors.New("сделка не найдена")
	}
	tr := r.trades[pos]
	if tr.ToID != userID && tr.FromID != userID {
		return RoomSnapshot{}, errors.New("нет доступа к этой сделке")
	}
	r.trades = append(r.trades[:pos], r.trades[pos+1:]...)
	if idx := r.playerIndexLocked(userID); idx >= 0 {
		r.appendLogLocked(fmt.Sprintf("🤝 %s отменил(а)/отклонил(а) сделку", r.players[idx].Name))
	}
	r.broadcastLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) executeTradeLocked(tr TradeOffer) error {
	fromIdx := r.playerIndexLocked(tr.FromID)
	toIdx := r.playerIndexLocked(tr.ToID)
	if fromIdx < 0 || toIdx < 0 || r.players[fromIdx].Bankrupt || r.players[toIdx].Bankrupt {
		return errors.New("участник сделки выбыл")
	}
	if r.players[fromIdx].Money < tr.OfferCash || r.players[toIdx].Money < tr.RequestCash {
		return errors.New("у одного из игроков недостаточно средств")
	}
	for _, idx := range tr.OfferProps {
		pr, ok := r.properties[idx]
		if !ok || pr.OwnerID != tr.FromID || pr.Houses > 0 {
			return errors.New("условия сделки больше недействительны")
		}
	}
	for _, idx := range tr.RequestProps {
		pr, ok := r.properties[idx]
		if !ok || pr.OwnerID != tr.ToID || pr.Houses > 0 {
			return errors.New("условия сделки больше недействительны")
		}
	}
	r.players[fromIdx].Money += tr.RequestCash - tr.OfferCash
	r.players[toIdx].Money += tr.OfferCash - tr.RequestCash
	for _, idx := range tr.OfferProps {
		pr := r.properties[idx]
		pr.OwnerID = tr.ToID
		r.properties[idx] = pr
	}
	for _, idx := range tr.RequestProps {
		pr := r.properties[idx]
		pr.OwnerID = tr.FromID
		r.properties[idx] = pr
	}
	r.appendLogLocked(fmt.Sprintf("🤝 Сделка между %s и %s завершена!", r.players[fromIdx].Name, r.players[toIdx].Name))
	return nil
}

func (r *Room) EndTurn(userID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.requireCurrentTurnLocked(userID); err != nil {
		return RoomSnapshot{}, err
	}
	if r.phase != PhasePostRoll {
		return RoomSnapshot{}, errors.New("сначала завершите действие хода")
	}
	if r.canRollAgain {
		return RoomSnapshot{}, errors.New("у вас дубль — бросьте кубики ещё раз!")
	}
	r.advanceTurnLocked()
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) Surrender(userID int64) (RoomSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status != StatusPlaying {
		return RoomSnapshot{}, errors.New("игра не идёт")
	}
	idx := r.playerIndexLocked(userID)
	if idx < 0 || r.players[idx].Bankrupt {
		return RoomSnapshot{}, errors.New("вы не участвуете в игре")
	}
	r.appendLogLocked(fmt.Sprintf("%s сдался(лась)", r.players[idx].Name))
	r.bankruptPlayerLocked(&r.players[idx], 0)
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
}

func (r *Room) advanceTurnLocked() {
	if len(r.players) == 0 || r.status != StatusPlaying {
		return
	}
	for step := 1; step <= len(r.players); step++ {
		next := (r.turnIndex + step) % len(r.players)
		if !r.players[next].Bankrupt {
			r.turnIndex = next
			r.phase = PhaseRoll
			r.doublesCount = 0
			r.canRollAgain = false
			return
		}
	}
}

func (r *Room) maybeScheduleBotLocked() {
	if r.status != StatusPlaying || r.botScheduled {
		return
	}
	// Check if any bot needs to act in an auction.
	if r.phase == PhaseAuction && r.auction != nil {
		for _, p := range r.players {
			if p.IsBot && !p.Bankrupt && !r.auction.Passed[p.ID] && r.auction.BidderID != p.ID {
				r.botScheduled = true
				delay := r.botStepDelay
				go func() {
					if delay > 0 {
						time.Sleep(delay)
					}
					r.runBotAuctionStep()
				}()
				return
			}
		}
		return
	}
	if r.turnIndex < 0 || r.turnIndex >= len(r.players) {
		return
	}
	if !r.players[r.turnIndex].IsBot || r.players[r.turnIndex].Bankrupt {
		return
	}
	r.botScheduled = true
	delay := r.botStepDelay
	go func() {
		if delay > 0 {
			time.Sleep(delay)
		}
		r.runBotStep()
	}()
}

func (r *Room) runBotAuctionStep() {
	r.mu.Lock()
	r.botScheduled = false
	if r.status != StatusPlaying || r.phase != PhaseAuction || r.auction == nil {
		r.mu.Unlock()
		return
	}
	var bot Player
	found := false
	for _, p := range r.players {
		if p.IsBot && !p.Bankrupt && !r.auction.Passed[p.ID] && r.auction.BidderID != p.ID {
			bot = p
			found = true
			break
		}
	}
	if !found {
		r.mu.Unlock()
		return
	}
	space := Board[r.auction.SpaceIndex]
	nextBid := r.auction.HighestBid + 10
	if r.auction.HighestBid == 0 {
		nextBid = 10
	}
	maxWilling := int(float64(space.Price) * 0.9)
	canBid := nextBid <= maxWilling && bot.Money-nextBid >= 120
	r.mu.Unlock()

	if canBid {
		_, _ = r.Bid(bot.ID, nextBid)
	} else {
		_, _ = r.PassAuction(bot.ID)
	}
}

func (r *Room) runBotStep() {
	r.mu.Lock()
	r.botScheduled = false
	if r.status != StatusPlaying || r.turnIndex < 0 || r.turnIndex >= len(r.players) {
		r.mu.Unlock()
		return
	}
	p := r.players[r.turnIndex]
	if !p.IsBot || p.Bankrupt {
		r.mu.Unlock()
		return
	}
	botID := p.ID
	phase := r.phase
	canRollAgain := r.canRollAgain
	inJail := p.InJail
	money := p.Money
	jailFree := p.JailFreeCards
	pos := p.Position
	r.mu.Unlock()

	switch phase {
	case PhaseRoll:
		if inJail && (jailFree > 0 || money >= 300) {
			_, _ = r.PayJailFine(botID)
		}
		_, _ = r.Roll(botID)
	case PhaseBuy:
		space := Board[pos]
		if money-space.Price >= 150 {
			_, _ = r.Buy(botID)
		} else {
			_, _ = r.SkipBuy(botID)
		}
	case PhasePostRoll:
		if canRollAgain {
			_, _ = r.Roll(botID)
			return
		}
		r.tryBotBuild(botID)
		_, _ = r.EndTurn(botID)
	}
}

func (r *Room) tryBotBuild(botID int64) {
	r.mu.Lock()
	idx := r.playerIndexLocked(botID)
	if idx < 0 || r.players[idx].Money < 400 {
		r.mu.Unlock()
		return
	}
	candidate := -1
	for _, s := range Board {
		if s.Kind != SpaceStreet {
			continue
		}
		prop, ok := r.properties[s.Index]
		if !ok || prop.OwnerID != botID || prop.Mortgaged || prop.Houses >= MaxHouseLevel {
			continue
		}
		if r.ownsFullGroupLocked(botID, s.Group) && r.players[idx].Money-s.HouseCost >= 250 {
			candidate = s.Index
			break
		}
	}
	r.mu.Unlock()
	if candidate >= 0 {
		_, _ = r.BuildHouse(botID, candidate)
	}
}
