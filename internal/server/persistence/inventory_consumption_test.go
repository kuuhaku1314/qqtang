package persistence

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"qqtang/internal/protocol/game"
)

func TestConsumeInventoryItemsIsAtomicAcrossPlayers(t *testing.T) {
	store, err := OpenPlayerStore(filepath.Join(t.TempDir(), "players.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	profiles := []struct {
		uin      uint32
		playerID uint16
	}{
		{uin: 1_000_001, playerID: 1},
		{uin: 1_000_002, playerID: 2},
	}
	for _, entry := range profiles {
		profile := game.DefaultPlayerProfile()
		profile.PlayerID = entry.playerID
		profile.Inventory = []game.ItemInfo{game.NewPermanentItemInfo(460, 1)}
		if _, err = store.LoadOrCreate(ctx, entry.uin, profile); err != nil {
			t.Fatal(err)
		}
	}

	_, err = store.ConsumeInventoryItems(ctx, []InventoryConsumption{
		{UIN: profiles[0].uin, ItemID: 460, Quantity: 1},
		{UIN: profiles[1].uin, ItemID: 460, Quantity: 2},
	})
	if !errors.Is(err, ErrInventoryItemMissing) {
		t.Fatalf("partial Boss summon debit error = %v", err)
	}
	for _, entry := range profiles {
		item, found, loadErr := store.InventoryItem(ctx, entry.uin, 460)
		if loadErr != nil || !found || item.NumOfItem != 1 {
			t.Fatalf("UIN %d item after rejected debit = found:%t item:%+v err:%v", entry.uin, found, item, loadErr)
		}
	}

	changed, err := store.ConsumeInventoryItems(ctx, []InventoryConsumption{
		{UIN: profiles[0].uin, ItemID: 460, Quantity: 1},
		{UIN: profiles[1].uin, ItemID: 460, Quantity: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed[profiles[0].uin][0].NumOfItem != 0 || changed[profiles[1].uin][0].NumOfItem != 0 {
		t.Fatalf("committed Boss summon debit = %+v", changed)
	}
}

func TestPreparedItemChecksStatusAndRoleBeforeDebit(t *testing.T) {
	store, err := OpenPlayerStore(filepath.Join(t.TempDir(), "players.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	const uin = 1000001
	if _, err := store.LoadOrCreate(ctx, uin, game.DefaultPlayerProfile()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status, role byte
		allowed      bool
	}{
		{game.ItemStatusAvailable, 0, false}, {game.ItemStatusCollected, 0, false},
		{game.ItemStatusLearnedRecipe, 0, false}, {game.ItemStatusActive, 2, false},
		{game.ItemStatusActive, 7, true}, {game.ItemStatusActive, 0, true},
	} {
		item := game.NewPermanentItemInfo(game.LargeStaminaPotionItemID, 1)
		item.ItemStatus, item.ItemRoleID = tc.status, tc.role
		if err := store.SetInventoryItem(ctx, uin, item); err != nil {
			t.Fatal(err)
		}
		remaining, err := store.ConsumePreparedItem(ctx, uin, 7, item.ItemID)
		if (err == nil) != tc.allowed {
			t.Fatalf("consume %+v: %v", tc, err)
		}
		if tc.allowed && (remaining.ItemID != item.ItemID || remaining.NumOfItem != 0) {
			t.Fatalf("last potion = %+v", remaining)
		}
		got, found, err := store.InventoryItem(ctx, uin, item.ItemID)
		if err != nil || found == tc.allowed || (found && got != item) {
			t.Fatalf("quantity changed unexpectedly for %+v: %+v, %v", tc, got, err)
		}
	}
}

func TestStatusBatchChangesOnlyOwnedRowsAndRollsBack(t *testing.T) {
	store, err := OpenPlayerStore(filepath.Join(t.TempDir(), "players.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	seed := game.DefaultPlayerProfile()
	potion := game.NewPermanentItemInfo(game.LargeStaminaPotionItemID, 500)
	seed.Inventory = []game.ItemInfo{potion}
	if _, err := store.LoadOrCreate(ctx, 1, seed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("CREATE TRIGGER forbid_replacement BEFORE DELETE ON player_inventory BEGIN SELECT RAISE(ABORT, 'inventory replaced'); END"); err != nil {
		t.Fatal(err)
	}
	prepare := ItemStatusUpdate{ItemID: potion.ItemID, Status: game.ItemStatusActive}
	err = store.SaveItemStatusChanges(ctx, 1, []ItemStatusUpdate{prepare, {ItemID: 99}})
	if !errors.Is(err, ErrInventoryItemMissing) {
		t.Fatalf("status batch = %v", err)
	}
	if got, ok, err := store.InventoryItem(ctx, 1, potion.ItemID); err != nil || !ok || got != potion {
		t.Fatalf("partial update: %+v, %v", got, err)
	}
	if err := store.SaveItemStatusChanges(ctx, 1, []ItemStatusUpdate{prepare}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ConsumePreparedItem(ctx, 1, 7, potion.ItemID); err != nil || got.NumOfItem != 499 {
		t.Fatalf("prepared debit: %+v, %v", got, err)
	}
}
