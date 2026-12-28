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
	PhaseRoll      TurnPhase = "roll"       // Current player must roll dice (or pay jail fine)
	PhaseBuy       TurnPhase = "buy"        // Landed on unowned property: buy or skip
	PhasePostRoll  TurnPhase = "post_roll"  // May build/mortgage/sell or end turn (or roll again on doubles)
)

type Player struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Token          string `json:"token"`
	Color          string `json:"color"`
	IsBot          bool   `json:"is_bot"`
	Money          int    `json:"money"`
	Position       int    `json:"position"`
	InJail         bool   `json:"in_jail"`
	JailTurns      int    `json:"jail_turns"`
	JailFreeCards  int    `json:"jail_free_cards"`
	Bankrupt       bool   `json:"bankrupt"`
}

type PropertyState struct {
	OwnerID   int64 `json:"owner_id"`
	Houses    int   `json:"houses"` // 0..4 houses, 5 = hotel
	Mortgaged bool  `json:"mortgaged"`
}

type LogEntry struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type RoomSnapshot struct {
	ID            string                `json:"id"`
	ChatID        int64                 `json:"chat_id"`
	HostID        int64                 `json:"host_id"`
	Status        Status                `json:"status"`
	Phase         TurnPhase             `json:"phase"`
	TurnIndex     int                   `json:"turn_index"`
	LastDice      [2]int                `json:"last_dice"`
	DoublesCount  int                   `json:"doubles_count"`
	CanRollAgain  bool                  `json:"can_roll_again"`
	Players       []Player              `json:"players"`
	Properties    map[int]PropertyState `json:"properties"`
	Log           []LogEntry            `json:"log"`
	WinnerID      int64                 `json:"winner_id,omitempty"`
	Version       int                   `json:"version"`
	Board         [BoardSize]Space      `json:"board"`
}

type card struct {
	text       string
	moneyDelta int
	moveTo     int  // -1 = no move
	moveDelta  int  // relative move (e.g. -3)
	toJail     bool
	jailFree   bool
	fromEach   int  // collect from every other active player
	perHouse   int  // repair cost per house
	perHotel   int  // repair cost per hotel
}

var chanceDeck = []card{
	{text: "Отправляйтесь на Старт (+200₽)", moveTo: 0},
	{text: "Пройдите на ул. Арбат", moveTo: 39},
	{text: "Пройдите на ул. Тверская", moveTo: 21},
	{text: "Пройдите на ул. Полянка", moveTo: 11},
	{text: "Дивиденды от банка: +50₽", moneyDelta: 50, moveTo: -1},
	{text: "Выиграли в конкурсе красоты: +150₽", moneyDelta: 150, moveTo: -1},
	{text: "Штраф за превышение скорости: -15₽", moneyDelta: -15, moveTo: -1},
	{text: "Вернитесь на 3 клетки назад", moveTo: -1, moveDelta: -3},
	{text: "Карта «Выход из тюрьмы бесплатно»!", moveTo: -1, jailFree: true},
	{text: "Отправляйтесь прямо в тюрьму!", moveTo: -1, toJail: true},
	{text: "Капитальный ремонт: 25₽ за дом, 100₽ за отель", moveTo: -1, perHouse: 25, perHotel: 100},
}

var chestDeck = []card{
	{text: "Банковская ошибка в вашу пользу: +200₽", moneyDelta: 200, moveTo: -1},
	{text: "С днём рождения! Каждый игрок дарит вам 10₽", moveTo: -1, fromEach: 10},
	{text: "Возврат налога: +20₽", moneyDelta: 20, moveTo: -1},
	{text: "Наследство: +100₽", moneyDelta: 100, moveTo: -1},
	{text: "Оплата врача: -50₽", moneyDelta: -50, moveTo: -1},
	{text: "Оплата больницы: -100₽", moneyDelta: -100, moveTo: -1},
	{text: "Карта «Выход из тюрьмы бесплатно»!", moveTo: -1, jailFree: true},
	{text: "Отправляйтесь на Старт (+200₽)", moveTo: 0},
	{text: "Отправляйтесь в тюрьму!", moveTo: -1, toJail: true},
	{text: "Ремонт улиц: 40₽ за дом, 115₽ за отель", moveTo: -1, perHouse: 40, perHotel: 115},
}

var (
	playerTokens = []string{"🐱", "🦊", "🐰", "🐼", "🐸", "🦄"}
	playerColors = []string{"#A855F7", "#F97316", "#EC4899", "#10B981", "#3B82F6", "#EAB308"}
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
	players      []Player
	properties   map[int]PropertyState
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

// CreateOrGetForChat returns an active (lobby or playing) room for chatID,
// or creates a fresh lobby room hosted by hostID.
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
		properties:   make(map[int]PropertyState),
		subscribers:  make(map[chan RoomSnapshot]struct{}),
		updatedAt:    time.Now(),
		rollFunc:     func() (int, int) { return randomDie(), randomDie() },
		botStepDelay: 900 * time.Millisecond,
		onFinish:     m.onFinish,
	}
	r.addPlayerLocked(hostID, hostName, false)
	r.appendLogLocked(fmt.Sprintf("%s создал(а) комнату Монополии", hostName))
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
		Players:      players,
		Properties:   props,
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
	if len(r.log) > 40 {
		r.log = r.log[len(r.log)-40:]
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
		Money: StartingCash,
	})
	return nil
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
				r.appendLogLocked(fmt.Sprintf("%s выбросил(а) %d+%d — 3-й ход в тюрьме, оплачен штраф %d₽", p.Name, d1, d2, JailFine))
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
				r.appendLogLocked(fmt.Sprintf("%s выбросил(а) 3 дубля подряд (%d+%d) — отправляется в тюрьму!", p.Name, d1, d2))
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
		return RoomSnapshot{}, errors.New("недостаточно средств для оплаты штрафа 50₽")
	}
	p.Money -= JailFine
	p.InJail = false
	p.JailTurns = 0
	r.appendLogLocked(fmt.Sprintf("%s заплатил(а) %d₽ и вышел(ла) из тюрьмы", p.Name, JailFine))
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
		p.Money += GoReward
		r.appendLogLocked(fmt.Sprintf("%s прошёл(ла) Старт и получил(а) +%d₽", p.Name, GoReward))
	}
	p.Position = newPos
	r.resolveCurrentSpaceLocked(p, grantExtraRoll)
}

func (r *Room) moveToSpaceLocked(p *Player, target int, grantExtraRoll bool) {
	if target <= p.Position {
		p.Money += GoReward
		r.appendLogLocked(fmt.Sprintf("%s прошёл(ла) Старт и получил(а) +%d₽", p.Name, GoReward))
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
		r.appendLogLocked(fmt.Sprintf("%s платит «%s»: -%d₽", p.Name, space.Name, space.TaxAmount))
		if r.chargePlayerLocked(p, space.TaxAmount, 0) {
			r.phase = PhasePostRoll
		}
	case SpaceChance:
		r.drawCardLocked(p, chanceDeck, "Шанс", grantExtraRoll)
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
			r.appendLogLocked(fmt.Sprintf("%s на клетке %s (в залоге, аренда не взимается)", p.Name, space.Name))
			r.phase = PhasePostRoll
			return
		}
		rent := r.calculateRentLocked(space, prop)
		ownerIdx := r.playerIndexLocked(prop.OwnerID)
		ownerName := "владельцу"
		if ownerIdx >= 0 {
			ownerName = r.players[ownerIdx].Name
		}
		r.appendLogLocked(fmt.Sprintf("%s платит аренду %d₽ игроку %s за «%s»", p.Name, rent, ownerName, space.Name))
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
			r.appendLogLocked(fmt.Sprintf("%s платит за ремонт %d₽", p.Name, cost))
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

// chargePlayerLocked deducts amount from p (crediting creditorID if != 0).
// If p cannot pay, liquidates houses/mortgages automatically; if still short, bankrupts p.
// Returns true if p survived, false if p went bankrupt.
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
	// Auto-sell houses and mortgage properties to save player from accidental bankruptcy.
	for p.Money < amount {
		sold := false
		for idx, prop := range r.properties {
			if prop.OwnerID == p.ID && prop.Houses > 0 {
				prop.Houses--
				r.properties[idx] = prop
				p.Money += Board[idx].HouseCost / 2
				r.appendLogLocked(fmt.Sprintf("%s продал(а) дом на «%s» (+%d₽)", p.Name, Board[idx].ShortName, Board[idx].HouseCost/2))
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
				r.appendLogLocked(fmt.Sprintf("%s заложил(а) «%s» (+%d₽)", p.Name, Board[idx].ShortName, Board[idx].Price/2))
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
	r.appendLogLocked(fmt.Sprintf("💀 %s обанкротился(лась) и выбыл(а) из игры!", p.Name))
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
		r.appendLogLocked(fmt.Sprintf("🏆 Победитель: %s (%d₽)!", lastAlive.Name, lastAlive.Money))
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
		return RoomSnapshot{}, fmt.Errorf("недостаточно денег: нужно %d₽, есть %d₽", space.Price, p.Money)
	}
	p.Money -= space.Price
	r.properties[space.Index] = PropertyState{OwnerID: p.ID}
	r.appendLogLocked(fmt.Sprintf("%s купил(а) «%s» за %d₽", p.Name, space.Name, space.Price))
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
	r.appendLogLocked(fmt.Sprintf("%s отказался(лась) от покупки «%s»", p.Name, Board[p.Position].Name))
	r.phase = PhasePostRoll
	r.broadcastLocked()
	r.maybeScheduleBotLocked()
	return r.snapshotLocked(), nil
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
		return RoomSnapshot{}, errors.New("строить дома можно только на улицах")
	}
	prop, ok := r.properties[spaceIndex]
	if !ok || prop.OwnerID != p.ID {
		return RoomSnapshot{}, errors.New("эта улица вам не принадлежит")
	}
	if !r.ownsFullGroupLocked(p.ID, space.Group) {
		return RoomSnapshot{}, errors.New("нужно собрать всю цветовую группу")
	}
	minHouses := MaxHouseLevel
	for _, idx := range groupSpaces(space.Group) {
		pr := r.properties[idx]
		if pr.Mortgaged {
			return RoomSnapshot{}, errors.New("нельзя строить, пока улица в группе в залоге")
		}
		if pr.Houses < minHouses {
			minHouses = pr.Houses
		}
	}
	if prop.Houses >= MaxHouseLevel {
		return RoomSnapshot{}, errors.New("здесь уже построен отель")
	}
	if prop.Houses > minHouses {
		return RoomSnapshot{}, errors.New("дома нужно строить равномерно по всей группе")
	}
	if p.Money < space.HouseCost {
		return RoomSnapshot{}, fmt.Errorf("недостаточно денег для постройки (%d₽)", space.HouseCost)
	}
	p.Money -= space.HouseCost
	prop.Houses++
	r.properties[spaceIndex] = prop
	label := fmt.Sprintf("дом (%d/4)", prop.Houses)
	if prop.Houses == MaxHouseLevel {
		label = "отель 🏨"
	}
	r.appendLogLocked(fmt.Sprintf("%s построил(а) %s на «%s» (-%d₽)", p.Name, label, space.Name, space.HouseCost))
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
			return RoomSnapshot{}, fmt.Errorf("нужно %d₽ для выкупа", cost)
		}
		p.Money -= cost
		prop.Mortgaged = false
		r.properties[spaceIndex] = prop
		r.appendLogLocked(fmt.Sprintf("%s выкупил(а) «%s» из залога (-%d₽)", p.Name, space.Name, cost))
		r.broadcastLocked()
		return r.snapshotLocked(), nil
	}
	if prop.Houses > 0 {
		return RoomSnapshot{}, errors.New("сначала продайте дома на этой улице")
	}
	gain := space.Price / 2
	p.Money += gain
	prop.Mortgaged = true
	r.properties[spaceIndex] = prop
	r.appendLogLocked(fmt.Sprintf("%s заложил(а) «%s» (+%d₽)", p.Name, space.Name, gain))
	r.broadcastLocked()
	return r.snapshotLocked(), nil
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
		// Try building a house if bot has a monopoly and spare cash.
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
	var candidate = -1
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
