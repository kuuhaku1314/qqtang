package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"

	"qqtang/internal/game/craftcatalog"
	"qqtang/internal/game/itemeffect"
	"qqtang/internal/protocol/game"
)

// InventoryConsumption is one account-item debit participating in a larger
// all-or-nothing operation. Duplicate rows are combined before validation.
type InventoryConsumption struct {
	UIN      uint32
	ItemID   uint16
	Quantity uint32
}

func validateInventoryKindLimitTx(ctx context.Context, tx *sql.Tx, uin uint32, itemIDs []uint16) error {
	var kindCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM player_inventory WHERE uin = ? AND quantity > 0`, uin).Scan(&kindCount); err != nil {
		return fmt.Errorf("count inventory kinds for UIN %d: %w", uin, err)
	}
	seen := make(map[uint16]struct{}, len(itemIDs))
	for _, itemID := range itemIDs {
		if itemID == 0 {
			continue
		}
		if _, ok := seen[itemID]; ok {
			continue
		}
		seen[itemID] = struct{}{}
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM player_inventory WHERE uin = ? AND item_id = ? AND quantity > 0`, uin, itemID).Scan(&active); errors.Is(err, sql.ErrNoRows) {
			kindCount++
		} else if err != nil {
			return fmt.Errorf("check inventory item %d for UIN %d: %w", itemID, uin, err)
		}
	}
	if kindCount > game.MaxItemInfoCount {
		return fmt.Errorf("UIN %d inventory would contain %d kinds: %w", uin, kindCount, ErrInventoryKindLimitReached)
	}
	return nil
}

// ExchangeInventoryItems atomically consumes account items and grants stack
// rewards. The returned rows are absolute post-transaction values for every
// touched item, including zero-quantity tombstones required by the old client.
func (store *PlayerStore) ExchangeInventoryItems(ctx context.Context, uin uint32, consumes []InventoryConsumption, grants []game.ItemInfo) ([]game.ItemInfo, error) {
	if store == nil || store.db == nil || uin == 0 {
		return nil, fmt.Errorf("inventory exchange requires a store and non-zero UIN")
	}
	consumeByID := make(map[uint16]uint64, len(consumes))
	grantByID := make(map[uint16]game.ItemInfo, len(grants))
	changedIDs := make(map[uint16]struct{}, len(consumes)+len(grants))
	for index, consume := range consumes {
		if consume.UIN != uin || consume.ItemID == 0 || consume.Quantity == 0 {
			return nil, fmt.Errorf("inventory exchange consumption %d is invalid: %+v", index, consume)
		}
		consumeByID[consume.ItemID] += uint64(consume.Quantity)
		if consumeByID[consume.ItemID] > math.MaxUint32 {
			return nil, fmt.Errorf("inventory exchange consumption for item %d exceeds uint32", consume.ItemID)
		}
		changedIDs[consume.ItemID] = struct{}{}
	}
	for index, grant := range grants {
		if grant.ItemID == 0 || grant.NumOfItem == 0 {
			return nil, fmt.Errorf("inventory exchange grant %d is invalid: %+v", index, grant)
		}
		current := grantByID[grant.ItemID]
		quantity := uint64(current.NumOfItem) + uint64(grant.NumOfItem)
		if quantity > math.MaxUint32 {
			return nil, fmt.Errorf("inventory exchange grant for item %d exceeds uint32", grant.ItemID)
		}
		if current.ItemID == 0 {
			current = grant
		}
		current.NumOfItem = uint32(quantity)
		current.BuyTime = 0
		current.AvailPeriod = game.LocalPermanentAvailablePeriod
		grantByID[grant.ItemID] = current
		changedIDs[grant.ItemID] = struct{}{}
	}
	if len(changedIDs) == 0 {
		return nil, fmt.Errorf("inventory exchange contains no changes")
	}
	ids := make([]uint16, 0, len(changedIDs))
	for itemID := range changedIDs {
		ids = append(ids, itemID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin inventory exchange for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	var playerExists int
	if err = tx.QueryRowContext(ctx, `SELECT 1 FROM local_players WHERE uin = ?`, uin).Scan(&playerExists); err != nil {
		return nil, fmt.Errorf("inventory exchange player UIN %d is unavailable: %w", uin, err)
	}
	zeroTemplates := make(map[uint16]game.ItemInfo, len(consumeByID))
	for _, itemID := range ids {
		required := consumeByID[itemID]
		if required == 0 {
			continue
		}
		row, err := consumeInventoryItemTx(ctx, tx, uin, itemID, uint32(required), nil)
		if err != nil {
			return nil, err
		}
		zeroTemplates[itemID] = row
	}
	grantIDs := make([]uint16, 0, len(grantByID))
	for itemID := range grantByID {
		grantIDs = append(grantIDs, itemID)
	}
	if err = validateInventoryKindLimitTx(ctx, tx, uin, grantIDs); err != nil {
		return nil, err
	}
	for _, itemID := range ids {
		grant, ok := grantByID[itemID]
		if !ok {
			continue
		}
		var existing uint64
		err = tx.QueryRowContext(ctx, `SELECT quantity FROM player_inventory WHERE uin = ? AND item_id = ?`, uin, itemID).Scan(&existing)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read reward item %d for UIN %d: %w", itemID, uin, err)
		}
		quantity := existing + uint64(grant.NumOfItem)
		if quantity > math.MaxUint32 {
			return nil, fmt.Errorf("reward item %d quantity %d exceeds uint32", itemID, quantity)
		}
		grant.NumOfItem = uint32(quantity)
		if _, err = tx.ExecContext(ctx, `INSERT INTO player_inventory(
			uin, item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uin, item_id) DO UPDATE SET
			quantity = excluded.quantity,
			available_period = max(player_inventory.available_period, excluded.available_period)`,
			uin, grant.ItemID, grant.NumOfItem, grant.ItemStatus, grant.ItemRoleID,
			grant.ItemEffect, grant.ItemColor, grant.BuyTime, grant.AvailPeriod); err != nil {
			return nil, fmt.Errorf("grant reward item %d to UIN %d: %w", itemID, uin, err)
		}
	}
	changed := make([]game.ItemInfo, 0, len(ids))
	for _, itemID := range ids {
		row, err := readInventoryItem(ctx, tx, uin, itemID)
		if errors.Is(err, sql.ErrNoRows) {
			row = zeroTemplates[itemID]
		} else if err != nil {
			return nil, fmt.Errorf("read exchanged item %d for UIN %d: %w", itemID, uin, err)
		}
		changed = append(changed, row)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit inventory exchange for UIN %d: %w", uin, err)
	}
	return changed, nil
}

// ConsumeInventoryItems verifies and debits every requested account/item in a
// single SQLite transaction. Multiplayer gates such as a Boss summon must
// never consume only a subset of the participating players' items.
func (store *PlayerStore) ConsumeInventoryItems(ctx context.Context, requests []InventoryConsumption) (map[uint32][]game.ItemInfo, error) {
	if store == nil || store.db == nil {
		return nil, fmt.Errorf("player store is nil")
	}
	type itemKey struct {
		uin    uint32
		itemID uint16
	}
	aggregated := make(map[itemKey]uint64, len(requests))
	for index, request := range requests {
		if request.UIN == 0 || request.ItemID == 0 || request.Quantity == 0 {
			return nil, fmt.Errorf("inventory consumption %d is incomplete: %+v", index, request)
		}
		key := itemKey{uin: request.UIN, itemID: request.ItemID}
		aggregated[key] += uint64(request.Quantity)
		if aggregated[key] > math.MaxUint32 {
			return nil, fmt.Errorf("inventory consumption for UIN %d item %d exceeds uint32", request.UIN, request.ItemID)
		}
	}
	if len(aggregated) == 0 {
		return map[uint32][]game.ItemInfo{}, nil
	}
	keys := make([]itemKey, 0, len(aggregated))
	for key := range aggregated {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].uin != keys[j].uin {
			return keys[i].uin < keys[j].uin
		}
		return keys[i].itemID < keys[j].itemID
	})
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin inventory consumption: %w", err)
	}
	defer tx.Rollback()
	result := make(map[uint32][]game.ItemInfo)
	for _, key := range keys {
		item, err := consumeInventoryItemTx(ctx, tx, key.uin, key.itemID, uint32(aggregated[key]), nil)
		if err != nil {
			return nil, err
		}
		result[key.uin] = append(result[key.uin], item)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit inventory consumption: %w", err)
	}
	return result, nil
}

// ConsumePreparedItem checks the role and preparation state in the same
// transaction as the debit. Exhausted items are removed before commit.
func (store *PlayerStore) ConsumePreparedItem(ctx context.Context, uin uint32, roleID byte, itemID uint16) (game.ItemInfo, error) {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return game.ItemInfo{}, err
	}
	defer tx.Rollback()
	item, err := consumeInventoryItemTx(ctx, tx, uin, itemID, 1, &roleID)
	if err != nil {
		return game.ItemInfo{}, err
	}
	if err := tx.Commit(); err != nil {
		return game.ItemInfo{}, err
	}
	return item, nil
}

func consumeInventoryItemTx(ctx context.Context, tx *sql.Tx, uin uint32, itemID uint16, required uint32, preparedRole *byte) (game.ItemInfo, error) {
	if required == 0 {
		return game.ItemInfo{}, fmt.Errorf("inventory debit must be positive")
	}
	item, err := readInventoryItem(ctx, tx, uin, itemID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return game.ItemInfo{}, fmt.Errorf("load item %d for UIN %d: %w", itemID, uin, err)
	}
	if item.NumOfItem < required {
		return game.ItemInfo{}, fmt.Errorf("UIN %d item %d requires %d: %w", uin, itemID, required, ErrInventoryItemMissing)
	}
	if preparedRole != nil && !item.EquippedFor(*preparedRole) {
		return game.ItemInfo{}, fmt.Errorf("item %d is not prepared for role %d", itemID, *preparedRole)
	}
	item.NumOfItem -= required
	if item.NumOfItem == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM player_loadouts WHERE uin = ? AND item_id = ?`, uin, itemID); err != nil {
			return game.ItemInfo{}, err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM player_inventory WHERE uin = ? AND item_id = ?`, uin, itemID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE player_inventory SET quantity = ? WHERE uin = ? AND item_id = ?`, item.NumOfItem, uin, itemID)
	}
	if err != nil {
		return game.ItemInfo{}, fmt.Errorf("consume item %d for UIN %d: %w", uin, itemID, err)
	}
	return item, nil
}

func (store *PlayerStore) SetInventoryItem(ctx context.Context, uin uint32, item game.ItemInfo) error {
	if store == nil || store.db == nil {
		return fmt.Errorf("player store is nil")
	}
	if uin == 0 || item.ItemID == 0 {
		return fmt.Errorf("inventory update requires non-zero UIN and item ID")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin inventory update for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	var playerExists int
	if err = tx.QueryRowContext(ctx, `SELECT 1 FROM local_players WHERE uin = ?`, uin).Scan(&playerExists); err != nil {
		return fmt.Errorf("inventory player UIN %d is unavailable: %w", uin, err)
	}
	if item.NumOfItem == 0 || item.ItemStatus == game.ItemStatusCollected {
		if _, err = tx.ExecContext(ctx, `DELETE FROM player_loadouts WHERE uin = ? AND item_id = ?`, uin, item.ItemID); err != nil {
			return fmt.Errorf("remove loadouts for item %d: %w", item.ItemID, err)
		}
	}
	if item.NumOfItem == 0 {
		if _, err = tx.ExecContext(ctx, `DELETE FROM player_inventory WHERE uin = ? AND item_id = ?`, uin, item.ItemID); err != nil {
			return fmt.Errorf("remove inventory item %d: %w", item.ItemID, err)
		}
		if item.ItemID == uint16(itemeffect.PetSlotExpansion10ItemID) || item.ItemID == uint16(itemeffect.PetSlotExpansion20ItemID) {
			if err = validatePlayerPetCapacityTx(ctx, tx, uin); err != nil {
				return err
			}
		}
	} else {
		item.BuyTime = 0
		item.AvailPeriod = game.LocalPermanentAvailablePeriod
		if err = validateInventoryKindLimitTx(ctx, tx, uin, []uint16{item.ItemID}); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO player_inventory(
			uin, item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uin, item_id) DO UPDATE SET
			quantity = excluded.quantity,
			item_status = excluded.item_status,
			item_role_id = excluded.item_role_id,
			item_effect = excluded.item_effect,
			item_color = excluded.item_color,
			buy_time = excluded.buy_time,
			available_period = excluded.available_period`,
			uin, item.ItemID, item.NumOfItem, item.ItemStatus, item.ItemRoleID,
			item.ItemEffect, item.ItemColor, item.BuyTime, item.AvailPeriod); err != nil {
			return fmt.Errorf("upsert inventory item %d: %w", item.ItemID, err)
		}
	}
	return tx.Commit()
}

// LearnCombineRecipe records the original client representation of a learned
// book: the owned book remains in inventory and its ItemStatus becomes the
// client's learned-recipe state.
func (store *PlayerStore) LearnCombineRecipe(ctx context.Context, uin uint32, recipe craftcatalog.CombineRecipe) (game.ItemInfo, error) {
	if store == nil || store.db == nil || uin == 0 || recipe.BookItemID == 0 || recipe.ProductItemID == 0 {
		return game.ItemInfo{}, fmt.Errorf("learn recipe requires a player, book, and product")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return game.ItemInfo{}, fmt.Errorf("begin learn recipe for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	item, err := readInventoryItem(ctx, tx, uin, recipe.BookItemID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return game.ItemInfo{}, fmt.Errorf("load combine book %d: %w", recipe.BookItemID, err)
	}
	if item.NumOfItem == 0 {
		return game.ItemInfo{}, fmt.Errorf("combine book %d: %w", recipe.BookItemID, ErrInventoryItemMissing)
	}
	item.ItemStatus = game.ItemStatusLearnedRecipe
	if _, err = tx.ExecContext(ctx, `UPDATE player_inventory SET item_status = ? WHERE uin = ? AND item_id = ?`, game.ItemStatusLearnedRecipe, uin, recipe.BookItemID); err != nil {
		return game.ItemInfo{}, fmt.Errorf("mark combine book %d learned: %w", recipe.BookItemID, err)
	}
	if err = tx.Commit(); err != nil {
		return game.ItemInfo{}, fmt.Errorf("commit learned combine recipe %d: %w", recipe.ProductItemID, err)
	}
	return item, nil
}

// PurchaseInventoryItem commits the money deduction and account-item grant in
// one SQLite transaction. Non-stackable products are rejected before money is
// changed when the account already owns the item.
func (store *PlayerStore) PurchaseInventoryItem(ctx context.Context, uin uint32, item game.ItemInfo, price uint32, stackable bool) (game.PlayerProfile, error) {
	if store == nil || store.db == nil {
		return game.PlayerProfile{}, fmt.Errorf("player store is nil")
	}
	if uin == 0 || item.ItemID == 0 || item.NumOfItem == 0 {
		return game.PlayerProfile{}, fmt.Errorf("purchase requires non-zero UIN, item ID, and quantity")
	}
	item.BuyTime = 0
	item.AvailPeriod = game.LocalPermanentAvailablePeriod
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return game.PlayerProfile{}, fmt.Errorf("begin purchase for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()

	profile, err := readProfileRecordTx(ctx, tx, uin)
	if err != nil {
		return game.PlayerProfile{}, err
	}

	var existing uint64
	err = tx.QueryRowContext(ctx, `SELECT quantity FROM player_inventory WHERE uin = ? AND item_id = ?`, uin, item.ItemID).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return game.PlayerProfile{}, fmt.Errorf("read purchase item %d for UIN %d: %w", item.ItemID, uin, err)
	}
	if err == nil && existing > 0 && !stackable {
		return game.PlayerProfile{}, fmt.Errorf("item %d: %w", item.ItemID, ErrInventoryItemOwned)
	}
	quantity := uint64(item.NumOfItem)
	if err == nil {
		quantity += existing
	}
	if quantity > uint64(^uint32(0)) {
		return game.PlayerProfile{}, fmt.Errorf("purchase item %d quantity %d exceeds uint32", item.ItemID, quantity)
	}
	if profile.GameInfo.Money < price {
		return game.PlayerProfile{}, fmt.Errorf("need %d, have %d: %w", price, profile.GameInfo.Money, ErrInsufficientGameMoney)
	}
	if err = validateInventoryKindLimitTx(ctx, tx, uin, []uint16{item.ItemID}); err != nil {
		return game.PlayerProfile{}, err
	}
	profile.GameInfo.Money -= price
	if err = writeProfileRecordTx(ctx, tx, uin, profile); err != nil {
		return game.PlayerProfile{}, fmt.Errorf("deduct purchase money for UIN %d: %w", uin, err)
	}
	item.NumOfItem = uint32(quantity)
	if _, err = tx.ExecContext(ctx, `INSERT INTO player_inventory(
		uin, item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(uin, item_id) DO UPDATE SET
		quantity = excluded.quantity,
		buy_time = excluded.buy_time,
		available_period = max(player_inventory.available_period, excluded.available_period)`,
		uin, item.ItemID, item.NumOfItem, item.ItemStatus, item.ItemRoleID,
		item.ItemEffect, item.ItemColor, item.BuyTime, item.AvailPeriod); err != nil {
		return game.PlayerProfile{}, fmt.Errorf("grant purchased item %d to UIN %d: %w", item.ItemID, uin, err)
	}
	if err = tx.Commit(); err != nil {
		return game.PlayerProfile{}, fmt.Errorf("commit purchase for UIN %d: %w", uin, err)
	}
	profile, err = store.Load(ctx, uin)
	if err != nil {
		return game.PlayerProfile{}, fmt.Errorf("reload purchased profile for UIN %d: %w", uin, err)
	}
	return profile, nil
}

func (store *PlayerStore) InventoryItem(ctx context.Context, uin uint32, itemID uint16) (game.ItemInfo, bool, error) {
	item, err := readInventoryItem(ctx, store.db, uin, itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return game.ItemInfo{}, false, nil
	}
	return item, err == nil, err
}

func readInventoryItem(ctx context.Context, queryer rowQueryer, uin uint32, itemID uint16) (game.ItemInfo, error) {
	return scanInventoryItem(queryer.QueryRowContext(ctx, `SELECT item_id, quantity, item_status, item_role_id,
		item_effect, item_color, buy_time, available_period FROM player_inventory WHERE uin = ? AND item_id = ?`, uin, itemID))
}

func scanInventoryItem(row interface{ Scan(...any) error }) (game.ItemInfo, error) {
	var item game.ItemInfo
	err := row.Scan(&item.ItemID, &item.NumOfItem, &item.ItemStatus, &item.ItemRoleID,
		&item.ItemEffect, &item.ItemColor, &item.BuyTime, &item.AvailPeriod)
	return item, err
}

// ApplyAvatarForge consumes the requested material and updates both durable
// forge axes in one transaction. A crash can therefore never leave a crystal
// consumed without the color/effect result (or vice versa).
func (store *PlayerStore) ApplyAvatarForge(ctx context.Context, uin uint32, plan craftcatalog.ForgePlan) (game.ItemInfo, uint32, error) {
	if store == nil || store.db == nil || uin == 0 || plan.TargetItemID == 0 || plan.MaterialItemID == 0 || plan.MaterialQuantity == 0 {
		return game.ItemInfo{}, 0, fmt.Errorf("avatar forge requires a player, target, material, and material quantity")
	}
	if plan.TargetItemID == plan.MaterialItemID {
		return game.ItemInfo{}, 0, fmt.Errorf("avatar forge target and material cannot be the same item")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return game.ItemInfo{}, 0, fmt.Errorf("begin avatar forge for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()

	target, err := readInventoryItem(ctx, tx, uin, plan.TargetItemID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return game.ItemInfo{}, 0, fmt.Errorf("load avatar forge target %d: %w", plan.TargetItemID, err)
	}
	if !target.Active() {
		return game.ItemInfo{}, 0, fmt.Errorf("avatar forge target %d is inactive: %w", plan.TargetItemID, ErrInventoryItemMissing)
	}
	if target.ItemEffect != plan.PreviousEffect || target.ItemColor != plan.PreviousColor {
		return target, 0, fmt.Errorf(
			"avatar forge target %d changed concurrently: effect/color is %d/%d, expected %d/%d",
			plan.TargetItemID, target.ItemEffect, target.ItemColor, plan.PreviousEffect, plan.PreviousColor,
		)
	}

	material, err := consumeInventoryItemTx(ctx, tx, uin, plan.MaterialItemID, plan.MaterialQuantity, nil)
	if err != nil {
		return game.ItemInfo{}, 0, fmt.Errorf("avatar forge: %w", err)
	}
	target.ItemEffect = plan.Effect
	target.ItemColor = plan.Color
	if _, err = tx.ExecContext(ctx, `UPDATE player_inventory SET item_effect = ?, item_color = ? WHERE uin = ? AND item_id = ?`,
		target.ItemEffect, target.ItemColor, uin, target.ItemID); err != nil {
		return game.ItemInfo{}, 0, fmt.Errorf("update avatar forge target %d: %w", target.ItemID, err)
	}
	if err = tx.Commit(); err != nil {
		return game.ItemInfo{}, 0, fmt.Errorf("commit avatar forge for UIN %d: %w", uin, err)
	}
	return target, material.NumOfItem, nil
}

// ApplyCombineRecipe checks the owned book and consumes materials in the same transaction.
// Both learning commands persist the learned state directly in player_inventory.
func (store *PlayerStore) ApplyCombineRecipe(ctx context.Context, uin uint32, recipe craftcatalog.CombineRecipe) ([]game.ItemInfo, error) {
	if store == nil || store.db == nil || uin == 0 || recipe.ProductItemID == 0 || recipe.BookItemID == 0 || len(recipe.Materials) == 0 {
		return nil, fmt.Errorf("combine requires a player and complete recipe")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin combine for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	var learned int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM player_inventory
		WHERE uin = ? AND item_id = ? AND quantity > 0 AND item_status = ?`,
		uin, recipe.BookItemID, game.ItemStatusLearnedRecipe).Scan(&learned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("combine recipe %d requires learned book %d: %w", recipe.ProductItemID, recipe.BookItemID, ErrRecipeNotLearned)
	}
	if err != nil {
		return nil, fmt.Errorf("load combine book %d: %w", recipe.BookItemID, err)
	}

	changes := make([]game.ItemInfo, 0, len(recipe.Materials)+1)
	for _, material := range recipe.Materials {
		item, err := consumeInventoryItemTx(ctx, tx, uin, material.ItemID, uint32(material.Quantity), nil)
		if err != nil {
			return nil, fmt.Errorf("combine material: %w", err)
		}
		changes = append(changes, item)
	}
	if err = validateInventoryKindLimitTx(ctx, tx, uin, []uint16{recipe.ProductItemID}); err != nil {
		return nil, err
	}

	product, err := scanInventoryItem(tx.QueryRowContext(ctx, `INSERT INTO player_inventory(
		uin, item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period
	) VALUES(?, ?, 1, 0, 0, 0, 0, 0, ?)
	ON CONFLICT(uin, item_id) DO UPDATE SET quantity = player_inventory.quantity + 1
	RETURNING item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period`,
		uin, recipe.ProductItemID, game.LocalPermanentAvailablePeriod))
	if err != nil {
		return nil, fmt.Errorf("grant combine product %d: %w", recipe.ProductItemID, err)
	}
	changes = append(changes, product)
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit combine for UIN %d: %w", uin, err)
	}
	return changes, nil
}

func loadInventory(ctx context.Context, tx *sql.Tx, uin uint32) ([]game.ItemInfo, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period
		FROM player_inventory WHERE uin = ? ORDER BY item_id`, uin)
	if err != nil {
		return nil, fmt.Errorf("load inventory for UIN %d: %w", uin, err)
	}
	defer rows.Close()
	items := make([]game.ItemInfo, 0)
	for rows.Next() {
		item, err := scanInventoryItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan inventory for UIN %d: %w", uin, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate inventory for UIN %d: %w", uin, err)
	}
	return items, nil
}
