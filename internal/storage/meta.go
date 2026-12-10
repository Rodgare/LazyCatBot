package storage

import "database/sql"

// GetAnnounceChannels returns the channels the bot already proves it can post
// to: active guild-report channels plus the welcome channel of every server as
// a fallback. Welcome/system channels lose bot permissions over time, so the
// live report channels are preferred; results are de-duplicated.
func (s *SubscribeStorage) GetAnnounceChannels() ([]string, error) {
	rows, err := s.db.Query(`
		SELECT DISTINCT channel_id FROM subscribe WHERE channel_id != ''
		UNION
		SELECT DISTINCT channel_id FROM player_subscribe WHERE channel_id != ''
		UNION
		SELECT DISTINCT channel_id FROM welcome_channels WHERE channel_id != ''`)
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
	return channels, rows.Err()
}

// MetaGet returns a stored key/value pair, or an empty string when missing.
func (s *SubscribeStorage) MetaGet(key string) (string, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM bot_meta WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// MetaSet stores a key/value pair.
func (s *SubscribeStorage) MetaSet(key, value string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO bot_meta (key, value) VALUES (?, ?)`, key, value)
	return err
}
