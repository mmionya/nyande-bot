package monopoly

type SpaceKind string

const (
	SpaceGo       SpaceKind = "go"
	SpaceStreet   SpaceKind = "street"
	SpaceRailroad SpaceKind = "railroad"
	SpaceUtility  SpaceKind = "utility"
	SpaceTax      SpaceKind = "tax"
	SpaceChance   SpaceKind = "chance"
	SpaceChest    SpaceKind = "chest"
	SpaceJail     SpaceKind = "jail"
	SpaceParking  SpaceKind = "parking"
	SpaceGoToJail SpaceKind = "gotojail"
)

type Space struct {
	Index     int       `json:"index"`
	Name      string    `json:"name"`
	ShortName string    `json:"short_name"`
	Flag      string    `json:"flag,omitempty"`
	Kind      SpaceKind `json:"kind"`
	Group     string    `json:"group,omitempty"`
	Color     string    `json:"color,omitempty"`
	Price     int       `json:"price,omitempty"`
	HouseCost int       `json:"house_cost,omitempty"`
	Rent      [6]int    `json:"rent,omitempty"` // 0..4 houses, 5 = hotel
	TaxAmount int       `json:"tax_amount,omitempty"`
}

const (
	StartingCash  = 1500
	GoReward      = 200
	JailFine      = 50
	JailIndex     = 10
	BoardSize     = 40
	MaxPlayers    = 6
	MaxHouseLevel = 5 // 4 houses + 1 hotel
)

// Board defines the classic RichUp.io 40-space world-cities board.
var Board = [BoardSize]Space{
	{Index: 0, Name: "Старт", ShortName: "СТАРТ", Flag: "➡️", Kind: SpaceGo},
	{Index: 1, Name: "Сальвадор", ShortName: "Сальвадор", Flag: "🇧🇷", Kind: SpaceStreet, Group: "brown", Color: "#9A6B4C", Price: 60, HouseCost: 50, Rent: [6]int{2, 10, 30, 90, 160, 250}},
	{Index: 2, Name: "Казна", ShortName: "Казна", Flag: "🎁", Kind: SpaceChest},
	{Index: 3, Name: "Рио", ShortName: "Рио", Flag: "🇧🇷", Kind: SpaceStreet, Group: "brown", Color: "#9A6B4C", Price: 60, HouseCost: 50, Rent: [6]int{4, 20, 60, 180, 320, 450}},
	{Index: 4, Name: "Подоходный налог", ShortName: "Налог", Flag: "💸", Kind: SpaceTax, TaxAmount: 200},
	{Index: 5, Name: "Аэропорт TLV", ShortName: "TLV", Flag: "✈️", Kind: SpaceRailroad, Group: "railroad", Color: "#6366F1", Price: 200},
	{Index: 6, Name: "Тель-Авив", ShortName: "Тель-Авив", Flag: "🇮🇱", Kind: SpaceStreet, Group: "lightblue", Color: "#38BDF8", Price: 100, HouseCost: 50, Rent: [6]int{6, 30, 90, 270, 400, 550}},
	{Index: 7, Name: "Сюрприз", ShortName: "Сюрприз", Flag: "❓", Kind: SpaceChance},
	{Index: 8, Name: "Хайфа", ShortName: "Хайфа", Flag: "🇮🇱", Kind: SpaceStreet, Group: "lightblue", Color: "#38BDF8", Price: 100, HouseCost: 50, Rent: [6]int{6, 30, 90, 270, 400, 550}},
	{Index: 9, Name: "Иерусалим", ShortName: "Иерусалим", Flag: "🇮🇱", Kind: SpaceStreet, Group: "lightblue", Color: "#38BDF8", Price: 120, HouseCost: 50, Rent: [6]int{8, 40, 100, 300, 450, 600}},
	{Index: 10, Name: "Тюрьма", ShortName: "Тюрьма", Flag: "⛓️", Kind: SpaceJail},
	{Index: 11, Name: "Венеция", ShortName: "Венеция", Flag: "🇮🇹", Kind: SpaceStreet, Group: "pink", Color: "#EC4899", Price: 140, HouseCost: 100, Rent: [6]int{10, 50, 150, 450, 625, 750}},
	{Index: 12, Name: "Электросеть", ShortName: "Электро", Flag: "⚡", Kind: SpaceUtility, Group: "utility", Color: "#FACC15", Price: 150},
	{Index: 13, Name: "Милан", ShortName: "Милан", Flag: "🇮🇹", Kind: SpaceStreet, Group: "pink", Color: "#EC4899", Price: 140, HouseCost: 100, Rent: [6]int{10, 50, 150, 450, 625, 750}},
	{Index: 14, Name: "Рим", ShortName: "Рим", Flag: "🇮🇹", Kind: SpaceStreet, Group: "pink", Color: "#EC4899", Price: 160, HouseCost: 100, Rent: [6]int{12, 60, 180, 500, 700, 900}},
	{Index: 15, Name: "Аэропорт MUC", ShortName: "MUC", Flag: "✈️", Kind: SpaceRailroad, Group: "railroad", Color: "#6366F1", Price: 200},
	{Index: 16, Name: "Франкфурт", ShortName: "Франкфурт", Flag: "🇩🇪", Kind: SpaceStreet, Group: "orange", Color: "#F97316", Price: 180, HouseCost: 100, Rent: [6]int{14, 70, 200, 550, 750, 950}},
	{Index: 17, Name: "Казна", ShortName: "Казна", Flag: "🎁", Kind: SpaceChest},
	{Index: 18, Name: "Мюнхен", ShortName: "Мюнхен", Flag: "🇩🇪", Kind: SpaceStreet, Group: "orange", Color: "#F97316", Price: 180, HouseCost: 100, Rent: [6]int{14, 70, 200, 550, 750, 950}},
	{Index: 19, Name: "Берлин", ShortName: "Берлин", Flag: "🇩🇪", Kind: SpaceStreet, Group: "orange", Color: "#F97316", Price: 200, HouseCost: 100, Rent: [6]int{16, 80, 220, 600, 800, 1000}},
	{Index: 20, Name: "Отпуск", ShortName: "Отпуск", Flag: "🏖️", Kind: SpaceParking},
	{Index: 21, Name: "Шэньчжэнь", ShortName: "Шэньчж.", Flag: "🇨🇳", Kind: SpaceStreet, Group: "red", Color: "#EF4444", Price: 220, HouseCost: 150, Rent: [6]int{18, 90, 250, 700, 875, 1050}},
	{Index: 22, Name: "Сюрприз", ShortName: "Сюрприз", Flag: "❓", Kind: SpaceChance},
	{Index: 23, Name: "Пекин", ShortName: "Пекин", Flag: "🇨🇳", Kind: SpaceStreet, Group: "red", Color: "#EF4444", Price: 220, HouseCost: 150, Rent: [6]int{18, 90, 250, 700, 875, 1050}},
	{Index: 24, Name: "Шанхай", ShortName: "Шанхай", Flag: "🇨🇳", Kind: SpaceStreet, Group: "red", Color: "#EF4444", Price: 240, HouseCost: 150, Rent: [6]int{20, 100, 300, 750, 925, 1100}},
	{Index: 25, Name: "Аэропорт CDG", ShortName: "CDG", Flag: "✈️", Kind: SpaceRailroad, Group: "railroad", Color: "#6366F1", Price: 200},
	{Index: 26, Name: "Лион", ShortName: "Лион", Flag: "🇫🇷", Kind: SpaceStreet, Group: "yellow", Color: "#EAB308", Price: 260, HouseCost: 150, Rent: [6]int{22, 110, 330, 800, 975, 1150}},
	{Index: 27, Name: "Тулуза", ShortName: "Тулуза", Flag: "🇫🇷", Kind: SpaceStreet, Group: "yellow", Color: "#EAB308", Price: 260, HouseCost: 150, Rent: [6]int{22, 110, 330, 800, 975, 1150}},
	{Index: 28, Name: "Водоканал", ShortName: "Вода", Flag: "💧", Kind: SpaceUtility, Group: "utility", Color: "#38BDF8", Price: 150},
	{Index: 29, Name: "Париж", ShortName: "Париж", Flag: "🇫🇷", Kind: SpaceStreet, Group: "yellow", Color: "#EAB308", Price: 280, HouseCost: 150, Rent: [6]int{24, 120, 360, 850, 1025, 1200}},
	{Index: 30, Name: "В тюрьму", ShortName: "В тюрьму", Flag: "🚔", Kind: SpaceGoToJail},
	{Index: 31, Name: "Ливерпуль", ShortName: "Ливерпуль", Flag: "🇬🇧", Kind: SpaceStreet, Group: "green", Color: "#22C55E", Price: 300, HouseCost: 200, Rent: [6]int{26, 130, 390, 900, 1100, 1275}},
	{Index: 32, Name: "Манчестер", ShortName: "Манчестер", Flag: "🇬🇧", Kind: SpaceStreet, Group: "green", Color: "#22C55E", Price: 300, HouseCost: 200, Rent: [6]int{26, 130, 390, 900, 1100, 1275}},
	{Index: 33, Name: "Казна", ShortName: "Казна", Flag: "🎁", Kind: SpaceChest},
	{Index: 34, Name: "Лондон", ShortName: "Лондон", Flag: "🇬🇧", Kind: SpaceStreet, Group: "green", Color: "#22C55E", Price: 320, HouseCost: 200, Rent: [6]int{28, 150, 450, 1000, 1200, 1400}},
	{Index: 35, Name: "Аэропорт JFK", ShortName: "JFK", Flag: "✈️", Kind: SpaceRailroad, Group: "railroad", Color: "#6366F1", Price: 200},
	{Index: 36, Name: "Сюрприз", ShortName: "Сюрприз", Flag: "❓", Kind: SpaceChance},
	{Index: 37, Name: "Сан-Франциско", ShortName: "С.-Франц.", Flag: "🇺🇸", Kind: SpaceStreet, Group: "darkblue", Color: "#3B82F6", Price: 350, HouseCost: 200, Rent: [6]int{35, 175, 500, 1100, 1300, 1500}},
	{Index: 38, Name: "Налог на роскошь", ShortName: "Роскошь", Flag: "💎", Kind: SpaceTax, TaxAmount: 100},
	{Index: 39, Name: "Нью-Йорк", ShortName: "Нью-Йорк", Flag: "🇺🇸", Kind: SpaceStreet, Group: "darkblue", Color: "#3B82F6", Price: 400, HouseCost: 200, Rent: [6]int{50, 200, 600, 1400, 1700, 2000}},
}

func groupSpaces(group string) []int {
	var indices []int
	for _, s := range Board {
		if s.Group == group {
			indices = append(indices, s.Index)
		}
	}
	return indices
}

func isBuyable(kind SpaceKind) bool {
	return kind == SpaceStreet || kind == SpaceRailroad || kind == SpaceUtility
}
