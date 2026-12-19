package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"qqtang/internal/game/equipment"
	"qqtang/internal/protocol/game"
)

// ApplyEquipmentSeed applies a versioned bootstrap exactly once. It grants
// account-owned items and creates role-specific loadout rows without replacing
// later shop changes on every restart.
func (store *PlayerStore) ApplyEquipmentSeed(ctx context.Context, seed equipment.Seed) (bool, error) {
	if store == nil || store.db == nil {
		return false, fmt.Errorf("player store is nil")
	}
	if seed.UIN == 0 || seed.Key == "" {
		return false, fmt.Errorf("equipment seed requires a non-zero UIN and key")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin equipment seed %q: %w", seed.Key, err)
	}
	defer tx.Rollback()
	var alreadyApplied int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM player_seed_history WHERE uin = ? AND seed_key = ?`, seed.UIN, seed.Key).Scan(&alreadyApplied)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read equipment seed history %q: %w", seed.Key, err)
	}
	var playerExists int
	if err = tx.QueryRowContext(ctx, `SELECT 1 FROM local_players WHERE uin = ?`, seed.UIN).Scan(&playerExists); err != nil {
		return false, fmt.Errorf("equipment seed %q player %d is unavailable: %w", seed.Key, seed.UIN, err)
	}
	ids := make([]uint16, len(seed.Inventory))
	for index, granted := range seed.Inventory {
		ids[index] = granted.ItemID
	}
	if err := validateInventoryKindLimitTx(ctx, tx, seed.UIN, ids); err != nil {
		return false, err
	}
	for _, granted := range seed.Inventory {
		item := game.NewPermanentItemInfo(granted.ItemID, granted.Quantity)
		if _, err = tx.ExecContext(ctx, `INSERT INTO player_inventory(
			uin, item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uin, item_id) DO UPDATE SET
			quantity = max(player_inventory.quantity, excluded.quantity),
			available_period = max(player_inventory.available_period, excluded.available_period)`,
			seed.UIN, item.ItemID, item.NumOfItem, item.ItemStatus, item.ItemRoleID,
			item.ItemEffect, item.ItemColor, item.BuyTime, item.AvailPeriod); err != nil {
			return false, fmt.Errorf("grant equipment seed %q item %d: %w", seed.Key, granted.ItemID, err)
		}
	}
	for _, assignment := range seed.Assignments {
		change := equipment.Change{RoleID: assignment.RoleID, Slot: assignment.Slot, ItemID: assignment.ItemID, Equipped: true}
		if err := applyEquipmentChangeTx(ctx, tx, seed.UIN, change); err != nil {
			return false, fmt.Errorf("apply equipment seed %q: %w", seed.Key, err)
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO player_seed_history(uin, seed_key, applied_utc) VALUES(?, ?, ?)`,
		seed.UIN, seed.Key, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return false, fmt.Errorf("record equipment seed %q: %w", seed.Key, err)
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("commit equipment seed %q: %w", seed.Key, err)
	}
	return true, nil
}

func (store *PlayerStore) LoadEquipment(ctx context.Context, uin uint32) ([]equipment.Assignment, error) {
	if uin == 0 {
		return nil, fmt.Errorf("player UIN must be non-zero")
	}
	rows, err := store.db.QueryContext(ctx, `SELECT role_id, slot, item_id FROM player_loadouts WHERE uin = ?`, uin)
	if err != nil {
		return nil, fmt.Errorf("load equipment for UIN %d: %w", uin, err)
	}
	defer rows.Close()
	var assignments []equipment.Assignment
	for rows.Next() {
		var roleID, itemID int64
		var slot string
		if err := rows.Scan(&roleID, &slot, &itemID); err != nil {
			return nil, fmt.Errorf("scan equipment for UIN %d: %w", uin, err)
		}
		assignments = append(assignments, equipment.Assignment{RoleID: byte(roleID), Slot: equipment.Slot(slot), ItemID: uint16(itemID)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate equipment for UIN %d: %w", uin, err)
	}
	equipment.SortAssignments(assignments)
	return assignments, nil
}

func (store *PlayerStore) ApplyEquipmentChanges(ctx context.Context, uin uint32, changes []equipment.Change) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, change := range changes {
		if err := applyEquipmentChangeTx(ctx, tx, uin, change); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ItemStatusUpdate carries the resolved slot only for cosmetic items.
type ItemStatusUpdate struct {
	ItemID         uint16
	Status, RoleID byte
	Slot           equipment.Slot
}

// Apply each status and its slot change together in request order. A single
// shop save can replace a slot and then collect the replacement.
func (store *PlayerStore) SaveItemStatusChanges(ctx context.Context, uin uint32, updates []ItemStatusUpdate) error {
	if uin == 0 {
		return fmt.Errorf("player UIN must be non-zero")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin item-status changes for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	for _, item := range updates {
		status, roleID := item.Status, item.RoleID
		if item.Slot != "" {
			// Equipped cosmetics derive status 1 from the role slot. Collection
			// remains an inventory flag, independent of the selected role.
			roleID = 0
			if status == game.ItemStatusActive {
				status = game.ItemStatusAvailable
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE player_inventory SET item_status = ?, item_role_id = ?
			WHERE uin = ? AND item_id = ? AND quantity > 0`, status, roleID, uin, item.ItemID)
		if err != nil {
			return fmt.Errorf("update item %d status: %w", item.ItemID, err)
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("item %d: %w", item.ItemID, ErrInventoryItemMissing)
		}
		if item.Slot != "" {
			change := equipment.Change{RoleID: item.RoleID, Slot: item.Slot, ItemID: item.ItemID, Equipped: item.Status == game.ItemStatusActive}
			if err := applyEquipmentChangeTx(ctx, tx, uin, change); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func applyEquipmentChangeTx(ctx context.Context, tx *sql.Tx, uin uint32, change equipment.Change) error {
	if uin == 0 || change.RoleID == 0 || change.Slot == "" || change.ItemID == 0 {
		return fmt.Errorf("invalid equipment change %+v", change)
	}
	if change.Equipped {
		var owned int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM player_inventory
				WHERE uin = ? AND item_id = ? AND quantity > 0 AND item_status <> ?`,
			uin, change.ItemID, game.ItemStatusCollected).Scan(&owned)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("equip item %d for UIN %d: %w", change.ItemID, uin, ErrInventoryItemMissing)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM player_loadouts WHERE uin = ? AND item_id = ?`, uin, change.ItemID); err != nil {
			return fmt.Errorf("transfer equipped item %d: %w", change.ItemID, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO player_loadouts(uin, role_id, slot, item_id)
				VALUES(?, ?, ?, ?)
				ON CONFLICT(uin, role_id, slot) DO UPDATE SET item_id = excluded.item_id`,
			uin, change.RoleID, string(change.Slot), change.ItemID); err != nil {
			return fmt.Errorf("equip item %d: %w", change.ItemID, err)
		}
	} else if _, err := tx.ExecContext(ctx, `DELETE FROM player_loadouts WHERE uin = ? AND item_id = ?`,
		uin, change.ItemID); err != nil {
		return fmt.Errorf("unequip item %d: %w", change.ItemID, err)
	}
	return nil
}

func insertInventoryItem(ctx context.Context, tx *sql.Tx, uin uint32, item game.ItemInfo) error {
	if item.NumOfItem > 0 {
		item.BuyTime = 0
		item.AvailPeriod = game.LocalPermanentAvailablePeriod
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO player_inventory(
		uin, item_id, quantity, item_status, item_role_id, item_effect, item_color, buy_time, available_period
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uin, item.ItemID, item.NumOfItem, item.ItemStatus, item.ItemRoleID, item.ItemEffect, item.ItemColor, item.BuyTime, item.AvailPeriod)
	return err
}
