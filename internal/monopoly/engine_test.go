package monopoly

import (
	"testing"
)

func TestMonopolyBasicTurnBuyRentAndWin(t *testing.T) {
	mgr := NewManager(nil)
	room, created := mgr.CreateOrGetForChat(-1001, 10, "Алиса")
	if !created {
		t.Fatal("expected new room")
	}
	room.botStepDelay = 0

	if _, err := room.Join(20, "Боб"); err != nil {
		t.Fatal(err)
	}
	if _, err := room.Start(10); err != nil {
		t.Fatal(err)
	}

	// Deterministic dice: Alice rolls 1+2=3 (Нагатинская ул., index 3, price 60).
	room.mu.Lock()
	room.rollFunc = func() (int, int) { return 1, 2 }
	room.mu.Unlock()

	snap, err := room.Roll(10)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Phase != PhaseBuy || snap.Players[0].Position != 3 {
		t.Fatalf("expected PhaseBuy at pos 3, got phase=%s pos=%d", snap.Phase, snap.Players[0].Position)
	}

	// Alice buys Нагатинская ул. for 60₽.
	snap, err = room.Buy(10)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Players[0].Money != StartingCash-60 || snap.Properties[3].OwnerID != 10 {
		t.Fatalf("unexpected buy state: money=%d prop=%+v", snap.Players[0].Money, snap.Properties[3])
	}
	if _, err := room.EndTurn(10); err != nil {
		t.Fatal(err)
	}

	// Bob rolls 1+2=3, lands on Alice's Нагатинская ул. (rent 4₽).
	snap, err = room.Roll(20)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Players[1].Money != StartingCash-4 || snap.Players[0].Money != StartingCash-60+4 {
		t.Fatalf("rent not transferred: alice=%d bob=%d", snap.Players[0].Money, snap.Players[1].Money)
	}

	// Bob surrenders -> Alice wins.
	snap, err = room.Surrender(20)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Status != StatusFinished || snap.WinnerID != 10 {
		t.Fatalf("expected Alice win, got status=%s winner=%d", snap.Status, snap.WinnerID)
	}
}

func TestMonopolyDoublesAndThreeDoublesJail(t *testing.T) {
	mgr := NewManager(nil)
	room, _ := mgr.CreateOrGetForChat(-1002, 10, "Алиса")
	_, _ = room.UpdateSettings(10, GameSettings{StartingCash: 1500, DoubleOnStart: true, Auctions: false})
	_, _ = room.Join(20, "Боб")
	_, _ = room.Start(10)

	room.mu.Lock()
	room.rollFunc = func() (int, int) { return 2, 2 }
	room.mu.Unlock()

	// 1st double: pos 4 (Подоходный налог), canRollAgain=true.
	snap, err := room.Roll(10)
	if err != nil || !snap.CanRollAgain || snap.Players[0].InJail {
		t.Fatalf("1st double failed: err=%v canRollAgain=%t inJail=%t", err, snap.CanRollAgain, snap.Players[0].InJail)
	}
	// 2nd double: pos 8 (Хайфа), PhaseBuy -> skip.
	snap, err = room.Roll(10)
	if err != nil || snap.Phase != PhaseBuy {
		t.Fatalf("2nd double failed: err=%v phase=%s", err, snap.Phase)
	}
	snap, err = room.SkipBuy(10)
	if err != nil || !snap.CanRollAgain {
		t.Fatalf("expected canRollAgain after skip on double: err=%v canRollAgain=%t", err, snap.CanRollAgain)
	}
	// 3rd double: sent to jail!
	snap, err = room.Roll(10)
	if err != nil || !snap.Players[0].InJail || snap.Players[0].Position != JailIndex || snap.CanRollAgain {
		t.Fatalf("3rd double should jail player: err=%v p=%+v canRollAgain=%t", err, snap.Players[0], snap.CanRollAgain)
	}
}

func TestMonopolyAuctionAndTradeAndSellHouse(t *testing.T) {
	mgr := NewManager(nil)
	room, _ := mgr.CreateOrGetForChat(-1004, 10, "Алиса")
	_, _ = room.Join(20, "Боб")
	_, _ = room.Start(10)

	room.mu.Lock()
	room.rollFunc = func() (int, int) { return 1, 2 } // lands on index 3 (Рио, $60)
	room.mu.Unlock()

	if _, err := room.Roll(10); err != nil {
		t.Fatal(err)
	}
	// Skip buy triggers auction (default Auctions=true).
	snap, err := room.SkipBuy(10)
	if err != nil || snap.Phase != PhaseAuction || snap.Auction == nil {
		t.Fatalf("expected auction phase, got phase=%s err=%v", snap.Phase, err)
	}
	// Bob bids $30, Alice passes -> Bob wins Рио for $30!
	if _, err := room.Bid(20, 30); err != nil {
		t.Fatal(err)
	}
	snap, err = room.PassAuction(10)
	if err != nil || snap.Phase != PhasePostRoll || snap.Properties[3].OwnerID != 20 || snap.Players[1].Money != StartingCash-30 {
		t.Fatalf("auction resolution failed: phase=%s prop=%+v bobMoney=%d err=%v", snap.Phase, snap.Properties[3], snap.Players[1].Money, err)
	}

	// Alice proposes trade: $80 for Bob's Рио (index 3).
	snap, err = room.ProposeTrade(10, 20, 80, 0, nil, []int{3})
	if err != nil || len(snap.Trades) != 1 {
		t.Fatalf("propose trade failed: trades=%d err=%v", len(snap.Trades), err)
	}
	snap, err = room.AcceptTrade(20, snap.Trades[0].ID)
	if err != nil || snap.Properties[3].OwnerID != 10 || snap.Players[0].Money != StartingCash-80 || snap.Players[1].Money != StartingCash-30+80 {
		t.Fatalf("accept trade failed: prop=%+v alice=%d bob=%d err=%v", snap.Properties[3], snap.Players[0].Money, snap.Players[1].Money, err)
	}

	// Give Alice Сальвадор (1) too, build and sell house.
	room.mu.Lock()
	room.properties[1] = PropertyState{OwnerID: 10}
	room.mu.Unlock()
	if _, err := room.BuildHouse(10, 1); err != nil {
		t.Fatal(err)
	}
	snap, err = room.SellHouse(10, 1)
	if err != nil || snap.Properties[1].Houses != 0 {
		t.Fatalf("sell house failed: houses=%d err=%v", snap.Properties[1].Houses, err)
	}
}

func TestMonopolyBuildEvenlyAndMortgage(t *testing.T) {
	mgr := NewManager(nil)
	room, _ := mgr.CreateOrGetForChat(-1003, 10, "Алиса")
	_, _ = room.Join(20, "Боб")
	_, _ = room.Start(10)

	// Give Alice full brown monopoly (indices 1 and 3).
	room.mu.Lock()
	room.properties[1] = PropertyState{OwnerID: 10}
	room.properties[3] = PropertyState{OwnerID: 10}
	room.mu.Unlock()

	// Build 1st house on 1.
	snap, err := room.BuildHouse(10, 1)
	if err != nil || snap.Properties[1].Houses != 1 {
		t.Fatalf("expected 1 house on 1: err=%v prop=%+v", err, snap.Properties[1])
	}
	// Trying to build 2nd house on 1 before building on 3 must fail (even-build rule).
	if _, err := room.BuildHouse(10, 1); err == nil {
		t.Fatal("expected even-build error")
	}
	// Build 1st house on 3 succeeds.
	if _, err := room.BuildHouse(10, 3); err != nil {
		t.Fatalf("building on 3 failed: %v", err)
	}
	// Cannot mortgage a street that has houses.
	if _, err := room.Mortgage(10, 1); err == nil {
		t.Fatal("expected error mortgaging street with houses")
	}
}

func TestVerifyInitData(t *testing.T) {
	const token = "123456:TEST-BOT-TOKEN"
	initData := buildSignedInitData(token, 728870755, "momoka", "momoka_u")
	user, err := verifyTelegramInitData(initData, token)
	if err != nil {
		t.Fatalf("verifyTelegramInitData failed: %v", err)
	}
	if user.ID != 728870755 || user.FirstName != "momoka" {
		t.Fatalf("unexpected user: %+v", user)
	}
	if _, err := verifyTelegramInitData(initData+"tamper", token); err == nil {
		t.Fatal("tampered initData must be rejected")
	}
}
