package storage

import (
	"LazyCatBot/internal/models"
	"database/sql"
	"io"
	"log/slog"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

const leaderboardRangeTestSchema = `
CREATE TABLE guild_members (
    id INTEGER,
    name TEXT,
    ilvl INTEGER,
    guild_id INTEGER,
    realm TEXT DEFAULT 'x3',
    PRIMARY KEY (name, guild_id)
);
CREATE TABLE character_cache (
    realm TEXT NOT NULL,
    name TEXT NOT NULL,
    title TEXT DEFAULT '',
    mythic_rating REAL DEFAULT 0,
    black_diamonds INTEGER DEFAULT 0,
    updated_at INTEGER DEFAULT 0,
    PRIMARY KEY (realm, name)
);
CREATE TABLE leaderboard_history (
    realm TEXT NOT NULL,
    raid_id INTEGER NOT NULL,
    boss_id INTEGER NOT NULL,
    class_id INTEGER NOT NULL,
    spec_id INTEGER NOT NULL,
    player_name TEXT NOT NULL,
    ilvl INTEGER NOT NULL DEFAULT 0,
    guild_id INTEGER NOT NULL DEFAULT 0,
    zodiac INTEGER NOT NULL DEFAULT 0,
    category INTEGER NOT NULL DEFAULT 0,
    t4 INTEGER NOT NULL DEFAULT 0,
    set_pieces TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL DEFAULT '',
    dps INTEGER NOT NULL DEFAULT 0,
    hps INTEGER NOT NULL DEFAULT 0,
    snapshot_week TEXT NOT NULL,
    captured_at INTEGER NOT NULL,
    PRIMARY KEY (realm, raid_id, boss_id, class_id, spec_id, player_name, snapshot_week)
);
CREATE TABLE leaderboard (
    raid_id INTEGER,
    boss_id INTEGER,
    class_id INTEGER,
    spec_id INTEGER,
    player_name TEXT,
    ilvl INTEGER,
    guild_id INTEGER,
    zodiac INTEGER,
    category INTEGER,
    t4 INTEGER,
    set_pieces TEXT,
    role TEXT,
    dps INTEGER,
    hps INTEGER,
    realm TEXT
);`

func newLeaderboardTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(leaderboardRangeTestSchema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return db
}

func TestGetBossTopRangeAggregatesHistory(t *testing.T) {
	db := newLeaderboardTestDB(t)
	store := NewLeaderboardStorage(db, testLogger())

	for _, gm := range []struct {
		name    string
		guildID int
	}{
		{"Alice", 100},
		{"Bob", 100},
		{"Carol", 200},
	} {
		if _, err := db.Exec(`INSERT INTO guild_members (name, guild_id, realm) VALUES (?, ?, 'x3')`,
			gm.name, gm.guildID); err != nil {
			t.Fatalf("insert guild member: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO character_cache (realm, name, title, black_diamonds) VALUES ('x3', 'Alice', 'Test', 3)`); err != nil {
		t.Fatalf("insert cache: %v", err)
	}

	now := time.Now().Unix()
	insert := func(player string, dps int, week string, capturedAt int64) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO leaderboard_history
			(realm, raid_id, boss_id, class_id, spec_id, player_name, ilvl, guild_id, role, dps, snapshot_week, captured_at)
			VALUES ('x3', 1, 2, 1, 1, ?, 250, 0, 'dps', ?, ?, ?)`,
			player, dps, week, capturedAt)
		if err != nil {
			t.Fatalf("insert history: %v", err)
		}
	}

	insert("Alice", 100, "2026-10-01", now-24*3600)
	insert("Alice", 300, "2026-09-24", now-10*24*3600)
	insert("Alice", 900, "2026-09-10", now-40*24*3600)
	insert("Bob", 200, "2026-10-01", now-24*3600)
	insert("Carol", 5000, "2026-10-01", now-24*3600)

	players, err := store.GetBossTopRange("x3", 1, 2, 100, "dps", Range4W)
	if err != nil {
		t.Fatalf("4w query: %v", err)
	}
	if len(players) != 2 {
		t.Fatalf("4w players = %d, want 2: %+v", len(players), players)
	}
	if players[0].Name != "Alice" || players[0].Dps != 300 {
		t.Fatalf("4w top = %+v, want Alice 300", players[0])
	}
	if players[0].BlackDiamonds != 3 || players[0].Title != "Test" {
		t.Fatalf("character cache not joined: %+v", players[0])
	}

	players, err = store.GetBossTopRange("x3", 1, 2, 100, "dps", RangeAll)
	if err != nil {
		t.Fatalf("all query: %v", err)
	}
	if len(players) != 2 || players[0].Name != "Alice" || players[0].Dps != 900 {
		t.Fatalf("all-time top = %+v, want Alice 900", players)
	}
}

func TestGetPlayerRankFiltersRealm(t *testing.T) {
	db := newLeaderboardTestDB(t)
	store := NewLeaderboardStorage(db, testLogger())

	rows := []struct {
		name  string
		realm string
		ilvl  int
		dps   int
	}{
		{"Димапотняк", "x3", 263, 27029},
		{"Азай", "x5", 300, 28414},
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO leaderboard
			(raid_id, boss_id, class_id, spec_id, player_name, ilvl, guild_id, zodiac, category, t4, set_pieces, role, dps, hps, realm)
			VALUES (30, 11, 2, 2, ?, ?, 0, 0, 0, 0, '', 'dps', ?, 0, ?)`,
			r.name, r.ilvl, r.dps, r.realm); err != nil {
			t.Fatalf("insert leaderboard: %v", err)
		}
	}

	// Same class/spec exists on both realms; ranking must only count the
	// player's own realm, so the x3 player is first despite a higher x5 parse.
	p, err := store.GetPlayerRank("x3", 30, 11, models.PlayerReport{
		Name: "Димапотняк", ClassID: 2, SpecID: 2, Ilvl: 263, Dps: 27029,
	}, "dps")
	if err != nil {
		t.Fatalf("GetPlayerRank x3: %v", err)
	}
	if p.SpecRank != 1 || p.ClassRank != 1 || p.OverallRank != 1 || p.IlvlRank != 1 {
		t.Fatalf("x3 rank = spec %d class %d overall %d ilvl %d, want all 1",
			p.SpecRank, p.ClassRank, p.OverallRank, p.IlvlRank)
	}

	p, err = store.GetPlayerRank("x5", 30, 11, models.PlayerReport{
		Name: "Димапотняк", ClassID: 2, SpecID: 2, Ilvl: 263, Dps: 27029,
	}, "dps")
	if err != nil {
		t.Fatalf("GetPlayerRank x5: %v", err)
	}
	if p.SpecRank != 2 {
		t.Fatalf("x5 spec rank = %d, want 2", p.SpecRank)
	}
}

func TestGetBossTopHandlesNullSetPieces(t *testing.T) {
	db := newLeaderboardTestDB(t)
	store := NewLeaderboardStorage(db, testLogger())

	if _, err := db.Exec(`INSERT INTO guild_members (name, guild_id, realm) VALUES ('Alice', 100, 'x3')`); err != nil {
		t.Fatalf("insert guild member: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO leaderboard
		(raid_id, boss_id, class_id, spec_id, player_name, ilvl, guild_id, role, hps, realm, set_pieces)
		VALUES (45, 0, 5, 1, 'Alice', 250, 100, 'hps', 5000, 'x3', NULL)`); err != nil {
		t.Fatalf("insert leaderboard: %v", err)
	}

	players, err := store.GetBossTop("x3", 45, 0, 100, "hps")
	if err != nil {
		t.Fatalf("GetBossTop with NULL set_pieces: %v", err)
	}
	if len(players) != 1 {
		t.Fatalf("players = %d, want 1", len(players))
	}
	if players[0].SetPieces != "" {
		t.Fatalf("NULL set_pieces should scan as empty, got %q", players[0].SetPieces)
	}
}
