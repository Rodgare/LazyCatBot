package models

type LatestBossKills struct {
	Data []BossKill `json:"data"`
}

type BossKill struct {
	KillID      int            `json:"id"`
	GuildId     int            `json:"guildId"`
	TimeEnd     string         `json:"timeEnd"`
	EncounterID int            `json:"encounter_id"`
	MapID       int            `json:"mapId"`
	Difficulty  int            `json:"difficulty"`
	PlayerCount int            `json:"player_count"`
	Healers     int            `json:"healers"`
	Tanks       int            `json:"tanks"`
	Guild       *BossKillGuild `json:"guild"`
}

// BossKillGuild is the guild object embedded in kill feed entries. It is null
// for pickup groups.
type BossKillGuild struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}
