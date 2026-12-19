package persistence

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"qqtang/internal/protocol/game"
)

func TestAccountPlayerIDsDoNotCollideAndRemainStable(t *testing.T) {
	store, err := OpenPlayerStore(filepath.Join(t.TempDir(), "players.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// Config.playerProfileForUIN can propose the same uint16 ID for UINs
	// separated by 65535. Persistence must resolve that preference atomically.
	seed := game.DefaultPlayerProfile()
	seed.PlayerID = 2
	first, err := store.LoadOrCreate(t.Context(), 1000002, seed)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.LoadOrCreate(t.Context(), 1065537, seed)
	if err != nil {
		t.Fatal(err)
	}
	if first.PlayerID == second.PlayerID {
		t.Fatalf("distinct accounts share PlayerID %d", first.PlayerID)
	}
	third, err := store.LoadOrCreate(t.Context(), 1131072, seed)
	if err != nil {
		t.Fatal(err)
	}
	if third.PlayerID == first.PlayerID || third.PlayerID == second.PlayerID {
		t.Fatalf("new player IDs collided: %d, %d, %d", first.PlayerID, second.PlayerID, third.PlayerID)
	}
	for uin, want := range map[uint32]uint16{1000002: first.PlayerID, 1065537: second.PlayerID, 1131072: third.PlayerID} {
		profile, err := store.LoadOrCreate(t.Context(), uin, seed)
		if err != nil || profile.PlayerID != want {
			t.Fatalf("UIN %d changed PlayerID: got %d want %d err=%v", uin, profile.PlayerID, want, err)
		}
	}
}

func TestSaveCannotCreateOrReassignAccounts(t *testing.T) {
	store, err := OpenPlayerStore(filepath.Join(t.TempDir(), "players.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	first, err := store.LoadOrCreate(ctx, 1, game.DefaultPlayerProfile())
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.LoadOrCreate(ctx, 2, game.DefaultPlayerProfile())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, 1, second); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("player ID reassignment error = %v", err)
	}
	if ok, err := store.Delete(ctx, 2); err != nil || !ok {
		t.Fatalf("delete = %t, %v", ok, err)
	}
	first.GameInfo.Money = 7
	err = store.SaveProfiles(ctx, map[uint32]game.PlayerProfile{1: first, 2: second})
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settlement on deleted account = %v", err)
	}
	if _, err := store.Load(ctx, 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted account restored: %v", err)
	}
	if got, err := store.Load(ctx, 1); err != nil || got.GameInfo.Money == 7 || got.PlayerID != first.PlayerID {
		t.Fatalf("partial save changed account: %+v, %v", got, err)
	}
}

func TestExistingAccountReadDoesNotBootstrapCredentials(t *testing.T) {
	store, err := OpenPlayerStore(filepath.Join(t.TempDir(), "players.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.LoadOrCreate(ctx, 1, game.DefaultPlayerProfile()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("DELETE FROM player_credentials WHERE uin = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadOrCreate(ctx, 1, game.DefaultPlayerProfile()); err != nil {
		t.Fatal(err)
	}
	if present, err := store.HasPassword(ctx, 1); err != nil || present {
		t.Fatalf("unexpected credential: %v, %v", present, err)
	}
}

func TestReopenedConnectionKeepsForeignKeysAndTimeout(t *testing.T) {
	store, err := OpenPlayerStore(filepath.Join(t.TempDir(), "players.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.db.SetMaxIdleConns(0)
	for query, want := range map[string]int{"PRAGMA foreign_keys": 1, "PRAGMA busy_timeout": 5000} {
		var got int
		if err := store.db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, %v", query, got, err)
		}
	}
}
