package storage

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

type PlayerSubscribeStorage struct {
	db *sql.DB
}

func NewPlayerSubscribeStorage(db *sql.DB) *PlayerSubscribeStorage {
	return &PlayerSubscribeStorage{db: db}
}

type TrackedPlayerKey struct {
	PlayerID int
	Realm    string
}

func (s *PlayerSubscribeStorage) Subscribe(id int, name string, channelID, discordID, realm string) error {
	if realm == "" {
		realm = "x3"
	}
	query := `INSERT OR REPLACE INTO player_subscribe (id, name, channel_id, discord_id, realm) VALUES (?, ?, ?, ?, ?)`
	_, err := s.db.Exec(query, id, name, channelID, discordID, realm)
	return err
}

func (s *PlayerSubscribeStorage) Unsubscribe(player int, channelID, discordID string) error {
	query := `DELETE FROM player_subscribe WHERE id = ? AND channel_id = ? AND discord_id = ?`
	_, err := s.db.Exec(query, player, channelID, discordID)
	return err
}

func (s *PlayerSubscribeStorage) GetTrackedPlayers() (map[TrackedPlayerKey][]string, error) {
	query := `SELECT id, channel_id, COALESCE(realm, 'x3') FROM player_subscribe`
	rows, err := s.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make(map[TrackedPlayerKey][]string)
	for rows.Next() {
		var player int
		var channel string
		var realm string
		if err := rows.Scan(&player, &channel, &realm); err != nil {
			return nil, err
		}
		key := TrackedPlayerKey{PlayerID: player, Realm: realm}
		res[key] = append(res[key], channel)
	}

	return res, nil
}

func (s *PlayerSubscribeStorage) GetPlayersByChannel(channelID string) (map[int]string, error) {
	query := `SELECT id, name FROM player_subscribe WHERE channel_id = ?`
	rows, err := s.db.Query(query, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	players := make(map[int]string)

	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		players[id] = name
	}
	return players, nil
}

type PlayerSub struct {
	PlayerID int
	Name     string
	Realm    string
}

func (s *PlayerSubscribeStorage) GetPlayerSubsByChannel(channelID string) ([]PlayerSub, error) {
	rows, err := s.db.Query(`SELECT id, name, COALESCE(realm, 'x3')
		FROM player_subscribe WHERE channel_id = ?`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var subs []PlayerSub
	for rows.Next() {
		var p PlayerSub
		if err := rows.Scan(&p.PlayerID, &p.Name, &p.Realm); err != nil {
			return nil, err
		}
		subs = append(subs, p)
	}
	return subs, rows.Err()
}

// HasPlayer reports whether the channel already tracks the player.
func (s *PlayerSubscribeStorage) HasPlayer(playerID int, channelID string) bool {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM player_subscribe WHERE id = ? AND channel_id = ? LIMIT 1`,
		playerID, channelID).Scan(&one)
	return err == nil
}

type TrackedPlayerName struct {
	ID       int
	Name     string
	Realm    string
	Channels []string
}

// GetAllPlayersWithChannels returns every tracked player together with the
// channels tracking them, so callers can filter by premium entitlement.
func (s *PlayerSubscribeStorage) GetAllPlayersWithChannels() ([]TrackedPlayerName, error) {
	rows, err := s.db.Query(`SELECT id, name, COALESCE(realm, 'x3'), channel_id FROM player_subscribe`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byKey := make(map[string]*TrackedPlayerName)
	var order []string
	for rows.Next() {
		var id int
		var name, realm, channel string
		if err := rows.Scan(&id, &name, &realm, &channel); err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%d|%s", id, realm)
		p, ok := byKey[key]
		if !ok {
			p = &TrackedPlayerName{ID: id, Name: name, Realm: realm}
			byKey[key] = p
			order = append(order, key)
		}
		p.Channels = append(p.Channels, channel)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	players := make([]TrackedPlayerName, 0, len(order))
	for _, key := range order {
		players = append(players, *byKey[key])
	}
	return players, nil
}
