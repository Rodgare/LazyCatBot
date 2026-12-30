package storage

import (
	"database/sql"
	"time"

	_ "modernc.org/sqlite"
)

type SubscribeStorage struct {
	db *sql.DB
}

func NewSubscribeStorage(db *sql.DB) *SubscribeStorage {
	return &SubscribeStorage{db: db}
}

type TrackedGuildKey struct {
	GuildID int
	Realm   string
}

func (s *SubscribeStorage) Subscribe(guild int, channelID, discordID, realm string) error {
	if realm == "" {
		realm = "x3"
	}
	query := `INSERT OR REPLACE INTO subscribe (guild_id, channel_id, discord_id, realm) VALUES (?, ?, ?, ?)`
	_, err := s.db.Exec(query, guild, channelID, discordID, realm)
	return err
}

func (s *SubscribeStorage) ToggleReports(guild int, channelID string) (bool, error) {
	var current int
	err := s.db.QueryRow("SELECT is_send FROM subscribe WHERE guild_id = ? AND channel_id = ?", guild, channelID).Scan(&current)
	if err != nil {
		return false, err
	}
	newVal := 0
	if current == 0 {
		newVal = 1
	}
	_, err = s.db.Exec("UPDATE subscribe SET is_send = ? WHERE guild_id = ? AND channel_id = ?", newVal, guild, channelID)
	return newVal == 1, err
}

func (s *SubscribeStorage) IsReportsEnabled(guild int, channelID string) bool {
	var enabled int
	err := s.db.QueryRow("SELECT is_send FROM subscribe WHERE guild_id = ? AND channel_id = ?", guild, channelID).Scan(&enabled)
	if err != nil {
		return true
	}
	return enabled == 1
}

func (s *SubscribeStorage) Unsubscribe(guild int, channelID, discordID string) error {
	query := `DELETE FROM subscribe WHERE guild_id = ? AND channel_id = ? AND discord_id = ?`
	_, err := s.db.Exec(query, guild, channelID, discordID)
	return err
}

func (s *SubscribeStorage) DisableReportsForChannel(channelID string) error {
	_, err := s.db.Exec(`UPDATE subscribe SET is_send = 0, is_myth_reps = 0 WHERE channel_id = ?`, channelID)
	return err
}

func (s *SubscribeStorage) SetGuildName(guildID int, realm, name string) error {
	if realm == "" {
		realm = "x3"
	}
	_, err := s.db.Exec(`UPDATE subscribe SET guild_name = ? WHERE guild_id = ? AND realm = ?`, name, guildID, realm)
	return err
}

func (s *SubscribeStorage) GetGuildName(guildID int, realm string) (string, error) {
	if realm == "" {
		realm = "x3"
	}
	var name string
	err := s.db.QueryRow(`SELECT COALESCE(guild_name, '') FROM subscribe WHERE guild_id = ? AND realm = ? LIMIT 1`, guildID, realm).Scan(&name)
	return name, err
}

func (s *SubscribeStorage) GetChannels(guild int) ([]string, error) {
	query := `SELECT channel_id FROM subscribe WHERE guild_id = ?`
	rows, err := s.db.Query(query, guild)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var channels []string
	for rows.Next() {
		var channelID string
		if err := rows.Scan(&channelID); err != nil {
			return nil, err
		}
		channels = append(channels, channelID)
	}

	return channels, nil
}

type GuildSub struct {
	GuildID int
	Realm   string
}

func (s *SubscribeStorage) GetGuildSubsByChannel(channelID string) ([]GuildSub, error) {
	query := `SELECT guild_id, COALESCE(realm, 'x3') FROM subscribe WHERE channel_id = ? ORDER BY guild_id`
	rows, err := s.db.Query(query, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var subs []GuildSub
	for rows.Next() {
		var sub GuildSub
		if err := rows.Scan(&sub.GuildID, &sub.Realm); err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}

	return subs, nil
}

// HasGuild reports whether the channel already tracks the guild. Used by the
// free-tier limit checks so re-adding an existing guild is always allowed.
func (s *SubscribeStorage) HasGuild(guildID int, channelID string) bool {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM subscribe WHERE guild_id = ? AND channel_id = ? LIMIT 1`,
		guildID, channelID).Scan(&one)
	return err == nil
}

func (s *SubscribeStorage) GetGuildsByChannel(channelID string) ([]int, error) {
	query := `SELECT guild_id FROM subscribe WHERE channel_id = ?`
	rows, err := s.db.Query(query, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var guilds []int
	for rows.Next() {
		var guild int
		if err := rows.Scan(&guild); err != nil {
			return nil, err
		}
		guilds = append(guilds, guild)
	}

	return guilds, nil
}

func (s *SubscribeStorage) GetTrackedGuilds() (map[TrackedGuildKey][]string, error) {
	query := `SELECT guild_id, channel_id, COALESCE(realm, 'x3') FROM subscribe`
	rows, err := s.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make(map[TrackedGuildKey][]string)
	for rows.Next() {
		var guild int
		var channel string
		var realm string
		if err := rows.Scan(&guild, &channel, &realm); err != nil {
			return nil, err
		}
		key := TrackedGuildKey{GuildID: guild, Realm: realm}
		res[key] = append(res[key], channel)
	}

	return res, nil
}

func (s *SubscribeStorage) IsDiscordGuildSubscribed(discordID string) bool {
	var exists bool
	query := `SELECT EXISTS(SELECT 1 FROM subscribe WHERE discord_id = ?)`
	s.db.QueryRow(query, discordID).Scan(&exists)
	return exists
}

func (s *SubscribeStorage) IsKillProcessed(id int, ch string) bool {
	var exists bool
	s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM processed_kills WHERE kill_id=? AND channel_id=?)", id, ch).
		Scan(&exists)
	return exists
}

func (s *SubscribeStorage) MarkKillProcessed(id int, ch string) error {
	_, err := s.db.Exec("INSERT OR IGNORE INTO processed_kills (kill_id, channel_id, created_at) VALUES (?, ?, ?)", id, ch, time.Now().Unix())
	return err
}

func (s *SubscribeStorage) CleanupProcessedKills(olderThan time.Duration) error {
	cutoff := time.Now().Add(-olderThan).Unix()
	_, err := s.db.Exec("DELETE FROM processed_kills WHERE created_at > 0 AND created_at < ?", cutoff)
	return err
}

func (s *SubscribeStorage) SetWelcomeChannel(discordID, channelID string) error {
	if discordID == "" || channelID == "" {
		return nil
	}
	query := `INSERT OR REPLACE INTO welcome_channels (discord_id, channel_id) VALUES (?, ?)`
	_, err := s.db.Exec(query, discordID, channelID)
	return err
}

func (s *SubscribeStorage) GetWelcomeChannel(discordID string) (string, error) {
	if discordID == "" {
		return "", nil
	}
	var channelID string
	err := s.db.QueryRow(`SELECT channel_id FROM welcome_channels WHERE discord_id = ?`, discordID).Scan(&channelID)
	if err != nil {
		return "", err
	}
	return channelID, nil
}

func (s *SubscribeStorage) GetDiscordIDByChannel(channelID string) (string, error) {
	var discordID string
	err := s.db.QueryRow(`SELECT discord_id FROM subscribe WHERE channel_id = ? AND discord_id != '' LIMIT 1`, channelID).Scan(&discordID)
	if err == nil && discordID != "" {
		return discordID, nil
	}
	err = s.db.QueryRow(`SELECT discord_id FROM player_subscribe WHERE channel_id = ? AND discord_id != '' LIMIT 1`, channelID).Scan(&discordID)
	if err != nil {
		return "", err
	}
	return discordID, nil
}

// GetAllDiscordGuildIDs returns every Discord server the bot knows about:
// servers that were welcomed, and servers that have guild or player
// subscriptions. Used for server-wide actions such as trial grants.
func (s *SubscribeStorage) GetAllDiscordGuildIDs() ([]string, error) {
	rows, err := s.db.Query(`
		SELECT discord_id FROM welcome_channels WHERE discord_id != ''
		UNION
		SELECT discord_id FROM subscribe WHERE discord_id != ''
		UNION
		SELECT discord_id FROM player_subscribe WHERE discord_id != ''
		ORDER BY discord_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetChannelDiscordIDs returns the Discord server id recorded for every
// channel that has guild or player subscriptions. Premium is guild-wide, so the
// worker needs this mapping to check premium for channels it knows only by id.
func (s *SubscribeStorage) GetChannelDiscordIDs() (map[string]string, error) {
	rows, err := s.db.Query(`
		SELECT channel_id, discord_id FROM subscribe WHERE discord_id != ''
		UNION
		SELECT channel_id, discord_id FROM player_subscribe WHERE discord_id != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var channelID, discordID string
		if err := rows.Scan(&channelID, &discordID); err != nil {
			return nil, err
		}
		out[channelID] = discordID
	}
	return out, rows.Err()
}

// RemoveChannelData deletes every row tied to a channel: guild/player
// subscriptions, processed-kill dedup markers and the welcome-channel pointer.
// Channel-independent data (leaderboard, guild_members, caches) is left intact.
func (s *SubscribeStorage) RemoveChannelData(channelID string) error {
	if channelID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, stmt := range []string{
		`DELETE FROM subscribe WHERE channel_id = ?`,
		`DELETE FROM player_subscribe WHERE channel_id = ?`,
		`DELETE FROM processed_kills WHERE channel_id = ?`,
		`DELETE FROM welcome_channels WHERE channel_id = ?`,
	} {
		if _, err := tx.Exec(stmt, channelID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RemoveChannelSubscriptions deletes every subscription (guild and player) for
// a channel the bot can no longer write to (Missing Access).
func (s *SubscribeStorage) RemoveChannelSubscriptions(channelID string) error {
	return s.RemoveChannelData(channelID)
}

func (s *SubscribeStorage) IsMythicReportsEnabled(ch string) bool {
	var isEnabled bool
	query := `SELECT COALESCE(MAX(is_myth_reps), 0) FROM subscribe WHERE channel_id = ?`
	s.db.QueryRow(query, ch).Scan(&isEnabled)

	return isEnabled
}

func (s *SubscribeStorage) ToggleMythicReports(ch string) (bool, error) {
	current := s.IsMythicReportsEnabled(ch)

	newState := !current
	val := 0
	if newState {
		val = 1
	}

	res, err := s.db.Exec(`UPDATE subscribe SET is_myth_reps = ? WHERE channel_id = ?`, val, ch)
	if err != nil {
		return false, err
	}

	affected, _ := res.RowsAffected()
	if affected == 0 {
		return current, nil
	}

	return newState, nil
}
