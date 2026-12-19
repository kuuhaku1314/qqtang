package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	_ "modernc.org/sqlite"

	"qqtang/internal/accountauth"
	"qqtang/internal/protocol/game"
)

var (
	ErrAccountExists               = errors.New("player account already exists")
	ErrInsufficientGameMoney       = errors.New("insufficient game money")
	ErrInventoryItemOwned          = errors.New("non-stackable inventory item is already owned")
	ErrInventoryItemMissing        = errors.New("inventory item is missing or exhausted")
	ErrInventoryKindLimitReached   = errors.New("inventory kind limit is reached")
	ErrPetAlreadyOwned             = errors.New("pet type is already owned")
	ErrPetCapacityReached          = errors.New("pet capacity is reached")
	ErrPetCapacityReduction        = errors.New("pet capacity cannot be reduced below the owned pet count")
	ErrPetNotFound                 = errors.New("pet is not owned by the player")
	ErrPetSkillKnown               = errors.New("pet already knows this skill")
	ErrPetSkillLevelOccupied       = errors.New("pet already knows a skill of this level")
	ErrRecipeNotLearned            = errors.New("combine recipe is not learned")
	ErrKinAlreadyMember            = errors.New("player already belongs to a kin")
	ErrKinNotMember                = errors.New("player does not belong to this kin")
	ErrKinNotFound                 = errors.New("kin is not found")
	ErrKinNameOwned                = errors.New("kin name is already in use")
	ErrKinPermissionDenied         = errors.New("kin permission denied")
	ErrKinApplicationMissing       = errors.New("kin application is missing")
	ErrKinInvitationMissing        = errors.New("kin invitation is missing")
	ErrKinMemberLimitReached       = errors.New("kin member limit is reached")
	ErrKinCreationItemMissing      = errors.New("kin creation qualification item is missing")
	ErrMarriageNotFound            = errors.New("marriage is not found")
	ErrMarriageAlreadyExists       = errors.New("player is already married")
	ErrMarriageProposalBusy        = errors.New("player already has a pending marriage proposal")
	ErrMarriageProposalMissing     = errors.New("marriage proposal is missing")
	ErrMarriageProposalItemMissing = errors.New("marriage proposal qualification item is missing")
	ErrFriendNotFound              = errors.New("friend relation is not found")
	ErrFriendAlreadyExists         = errors.New("friend relation already exists")
	ErrFriendRequestMissing        = errors.New("friend request is missing")
	ErrFriendLimitReached          = errors.New("friend limit is reached")
)

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type PlayerStore struct {
	db *sql.DB
}

func OpenPlayerStore(path string) (*PlayerStore, error) {
	if path == "" {
		return nil, fmt.Errorf("SQLite database path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create SQLite directory: %w", err)
	}
	// Both pragmas are connection-local. A replacement connection must enforce
	// the same cascades and busy timeout as the one that initialized the schema.
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open SQLite player store: %w", err)
	}
	db.SetMaxOpenConns(1)
	store := &PlayerStore{db: db}
	if err := store.initSchema(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

// LoadOrCreate seeds a missing account. An existing account is read-only here.
func (store *PlayerStore) LoadOrCreate(ctx context.Context, uin uint32, seed game.PlayerProfile) (game.PlayerProfile, error) {
	profile, err := store.Load(ctx, uin)
	if !errors.Is(err, sql.ErrNoRows) {
		return profile, err
	}
	if err := store.CreateAccount(ctx, uin, seed, accountauth.DefaultPassword); err != nil && !errors.Is(err, ErrAccountExists) {
		return game.PlayerProfile{}, err
	}
	return store.Load(ctx, uin)
}

// CreateAccount is the only writer that inserts an account and assigns its native ID.
func (store *PlayerStore) CreateAccount(ctx context.Context, uin uint32, profile game.PlayerProfile, password string) error {
	if uin == 0 {
		return fmt.Errorf("player UIN must be non-zero")
	}
	// New accounts use the chosen 16-byte display limit, below the native
	// 19-byte NUL-terminated maximum. This is not a wire-format restriction
	// and must not reject existing profiles when they are loaded or saved.
	nickname, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(profile.Nickname))
	if err != nil {
		return fmt.Errorf("昵称无法编码为 GBK: %w", err)
	}
	if maximum := 16; len(nickname) > maximum {
		return fmt.Errorf("昵称最多 %d 个 GBK 字节（汉字通常占 2 字节），当前为 %d 字节", maximum, len(nickname))
	}
	if err := profile.Validate(); err != nil {
		return err
	}
	verifier, err := accountauth.NewVerifier(password)
	if err != nil {
		return err
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin account creation for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	profile.PlayerID, err = availablePlayerIDTx(ctx, tx, uin, profile.PlayerID)
	if err != nil {
		return err
	}
	encoded, err := encodeProfileRecord(profile)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `INSERT INTO local_players(uin, profile_json, created_utc, updated_utc)
		VALUES(?, ?, ?, ?) ON CONFLICT(uin) DO NOTHING`, uin, encoded, now, now)
	if err != nil {
		return fmt.Errorf("create account UIN %d: %w", uin, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		return ErrAccountExists
	}
	if err := replaceInventoryTx(ctx, tx, uin, profile.Inventory); err != nil {
		return err
	}
	if err := saveCredential(ctx, tx, uin, verifier); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit account creation for UIN %d: %w", uin, err)
	}
	return nil
}

func (store *PlayerStore) Load(ctx context.Context, uin uint32) (game.PlayerProfile, error) {
	if uin == 0 {
		return game.PlayerProfile{}, fmt.Errorf("player UIN must be non-zero")
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return game.PlayerProfile{}, fmt.Errorf("begin profile read for UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	profile, err := readProfileRecordTx(ctx, tx, uin)
	if err != nil {
		return game.PlayerProfile{}, err
	}
	if err := projectKinMembership(ctx, tx, uin, &profile); err != nil {
		return game.PlayerProfile{}, err
	}
	if err := projectMarriage(ctx, tx, uin, &profile); err != nil {
		return game.PlayerProfile{}, err
	}
	items, err := loadInventory(ctx, tx, uin)
	if err != nil {
		return game.PlayerProfile{}, err
	}
	profile.Inventory = items
	if err := profile.Validate(); err != nil {
		return game.PlayerProfile{}, fmt.Errorf("validate persisted profile for UIN %d: %w", uin, err)
	}
	return profile, nil
}

// ListUINs returns every locally managed account in stable numeric order.
// Profiles are loaded separately so callers choose how much detail to expose.
func (store *PlayerStore) ListUINs(ctx context.Context) ([]uint32, error) {
	if store == nil || store.db == nil {
		return nil, fmt.Errorf("player store is nil")
	}
	rows, err := store.db.QueryContext(ctx, `SELECT uin FROM local_players ORDER BY uin`)
	if err != nil {
		return nil, fmt.Errorf("list player UINs: %w", err)
	}
	defer rows.Close()
	var result []uint32
	for rows.Next() {
		var uin uint32
		if err := rows.Scan(&uin); err != nil {
			return nil, fmt.Errorf("scan player UIN: %w", err)
		}
		result = append(result, uin)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate player UINs: %w", err)
	}
	return result, nil
}

// Delete removes one local account and all inventory/loadout rows through the
// schema's cascading foreign keys. It never touches editable JSON seeds.
func (store *PlayerStore) Delete(ctx context.Context, uin uint32) (bool, error) {
	if store == nil || store.db == nil {
		return false, fmt.Errorf("player store is nil")
	}
	if uin == 0 {
		return false, fmt.Errorf("player UIN must be non-zero")
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin delete player UIN %d: %w", uin, err)
	}
	defer tx.Rollback()
	// Dismissing an owned kin cascades to its members. For a regular member,
	// advance only the surviving family's list revision before deleting the UIN.
	if _, err := tx.ExecContext(ctx, `DELETE FROM kin_families WHERE owner_uin = ?`, uin); err != nil {
		return false, fmt.Errorf("dismiss kin before deleting owner %d: %w", uin, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE kin_families SET list_update = list_update + 1, updated_utc = ?
		WHERE kin_index = (SELECT kin_index FROM kin_members WHERE uin = ?)`, time.Now().UTC().Format(time.RFC3339Nano), uin); err != nil {
		return false, fmt.Errorf("advance member list before deleting UIN %d: %w", uin, err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM local_players WHERE uin = ?`, uin)
	if err != nil {
		return false, fmt.Errorf("delete player UIN %d: %w", uin, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read deleted player count for UIN %d: %w", uin, err)
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("commit delete player UIN %d: %w", uin, err)
	}
	return count != 0, nil
}

func readProfileRecordTx(ctx context.Context, tx *sql.Tx, uin uint32) (game.PlayerProfile, error) {
	var encoded string
	if err := tx.QueryRowContext(ctx, `SELECT profile_json FROM local_players WHERE uin = ?`, uin).Scan(&encoded); err != nil {
		return game.PlayerProfile{}, fmt.Errorf("load profile for UIN %d: %w", uin, err)
	}
	var profile game.PlayerProfile
	if err := json.Unmarshal([]byte(encoded), &profile); err != nil {
		return game.PlayerProfile{}, fmt.Errorf("decode profile for UIN %d: %w", uin, err)
	}
	profile.GameInfo.RoleID = 0
	return profile, nil
}

// Session, inventory and social projections have their own authoritative sources.
func encodeProfileRecord(profile game.PlayerProfile) (string, error) {
	profile.GameInfo.RoleID = 0
	profile.Inventory = nil
	profile.KinIndex, profile.KinName, profile.KinFlagID = 0, "", game.KinFlagID{}
	profile.SpouseUIN = 0
	encoded, err := json.Marshal(profile)
	return string(encoded), err
}

func writeProfileRecordTx(ctx context.Context, tx *sql.Tx, uin uint32, profile game.PlayerProfile) error {
	encoded, err := encodeProfileRecord(profile)
	if err != nil {
		return fmt.Errorf("encode profile for UIN %d: %w", uin, err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE local_players SET profile_json = ?, updated_utc = ?
		WHERE uin = ? AND json_extract(profile_json, '$.player_id') = ?`,
		encoded, time.Now().UTC().Format(time.RFC3339Nano), uin, profile.PlayerID)
	if err != nil {
		return fmt.Errorf("persist profile for UIN %d: %w", uin, err)
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return fmt.Errorf("no matching account for UIN %d and player ID %d: %w", uin, profile.PlayerID, sql.ErrNoRows)
	}
	return nil
}

// Save only updates an existing account. A late save must not recreate a deleted UIN.
func (store *PlayerStore) Save(ctx context.Context, uin uint32, profile game.PlayerProfile) error {
	return store.SaveProfiles(ctx, map[uint32]game.PlayerProfile{uin: profile})
}

// SaveProfiles persists a room-sized profile set in one SQLite transaction.
// This is intentionally the only multi-account profile write primitive: match
// settlement must never leave earlier participants committed when a later
// participant fails validation or persistence.
func (store *PlayerStore) SaveProfiles(ctx context.Context, profiles map[uint32]game.PlayerProfile) error {
	if store == nil || store.db == nil {
		return fmt.Errorf("player store is nil")
	}
	if len(profiles) == 0 {
		return fmt.Errorf("profile batch is empty")
	}
	uins := make([]uint32, 0, len(profiles))
	for uin, profile := range profiles {
		if uin == 0 {
			return fmt.Errorf("profile batch contains zero UIN")
		}
		if err := profile.Validate(); err != nil {
			return fmt.Errorf("validate profile batch UIN %d: %w", uin, err)
		}
		uins = append(uins, uin)
	}
	sort.Slice(uins, func(i, j int) bool { return uins[i] < uins[j] })
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin profile batch save: %w", err)
	}
	defer tx.Rollback()
	for _, uin := range uins {
		if err = saveProfileTx(ctx, tx, uin, profiles[uin]); err != nil {
			return fmt.Errorf("save profile batch UIN %d: %w", uin, err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit profile batch save: %w", err)
	}
	return nil
}

func saveProfileTx(ctx context.Context, tx *sql.Tx, uin uint32, profile game.PlayerProfile) error {
	if err := writeProfileRecordTx(ctx, tx, uin, profile); err != nil {
		return err
	}
	return replaceInventoryTx(ctx, tx, uin, profile.Inventory)
}

func replaceInventoryTx(ctx context.Context, tx *sql.Tx, uin uint32, inventory []game.ItemInfo) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM player_inventory WHERE uin = ?`, uin); err != nil {
		return fmt.Errorf("replace inventory for UIN %d: %w", uin, err)
	}
	for _, item := range inventory {
		if err := insertInventoryItem(ctx, tx, uin, item); err != nil {
			return fmt.Errorf("save inventory for UIN %d: %w", uin, err)
		}
	}
	// Removing ownership must not reactivate a previous loadout on a later grant.
	if _, err := tx.ExecContext(ctx, `DELETE FROM player_loadouts
		WHERE uin = ? AND NOT EXISTS (
			SELECT 1 FROM player_inventory i WHERE i.uin = player_loadouts.uin
			AND i.item_id = player_loadouts.item_id AND i.quantity > 0 AND i.item_status <> ?
		)`, uin, game.ItemStatusCollected); err != nil {
		return fmt.Errorf("clear unavailable equipment for UIN %d: %w", uin, err)
	}
	return validatePlayerPetCapacityTx(ctx, tx, uin)
}

func (store *PlayerStore) Close() error {
	if store == nil || store.db == nil {
		return nil
	}
	var busy, logFrames, checkpointedFrames int
	checkpointErr := store.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointedFrames)
	if checkpointErr == nil && busy != 0 {
		checkpointErr = fmt.Errorf("SQLite WAL checkpoint remained busy (%d of %d frames checkpointed)", checkpointedFrames, logFrames)
	}
	closeErr := store.db.Close()
	if checkpointErr != nil {
		return checkpointErr
	}
	return closeErr
}
