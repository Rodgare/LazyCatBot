package worker

import (
	"LazyCatBot/internal/models"
	"fmt"
	"time"
)

type raidNamesEntry struct {
	fetchedAt time.Time
	byMap     map[int]raidNameInfo
}

type raidNameInfo struct {
	mapName    string
	encounters []string
}

const raidNamesTTL = 6 * time.Hour

// raidNameFor resolves the map and encounter names for a kill-feed entry. The
// public actual-raids endpoint is cached in memory, so fallback reports do not
// add meaningful request volume while the Sirus session is unavailable.
func (w *Worker) raidNameFor(realm string, mapID, encounterID int) (string, string) {
	w.raidNamesMu.Lock()
	entry, ok := w.raidNames[realm]
	w.raidNamesMu.Unlock()

	if !ok || time.Since(entry.fetchedAt) > raidNamesTTL {
		raids, err := w.sirusClient.FetchActualRaids(realm)
		if err != nil {
			return "", ""
		}
		entry = raidNamesEntry{fetchedAt: time.Now(), byMap: make(map[int]raidNameInfo)}
		for _, r := range raids {
			encounters := make([]string, len(r.Encounters))
			for i, e := range r.Encounters {
				encounters[i] = e.Name
			}
			info := raidNameInfo{mapName: r.MapName, encounters: encounters}
			entry.byMap[r.MapID] = info
			entry.byMap[r.Order] = info
		}
		w.raidNamesMu.Lock()
		w.raidNames[realm] = entry
		w.raidNamesMu.Unlock()
	}

	info, ok := entry.byMap[mapID]
	if !ok {
		return "", ""
	}
	boss := ""
	if encounterID >= 0 && encounterID < len(info.encounters) {
		boss = info.encounters[encounterID]
	}
	return info.mapName, boss
}

// buildFallbackReport builds a minimal kill report from the public feed entry.
// It returns nil when there is no feed metadata (e.g. player subscriptions).
func (w *Worker) buildFallbackReport(job KillJob) *models.BossKillReport {
	if job.Meta == nil {
		return nil
	}

	mapName, bossName := w.raidNameFor(job.Realm, job.Meta.MapID, job.Meta.EncounterID)
	if mapName == "" {
		mapName = fmt.Sprintf("Карта #%d", job.Meta.MapID)
	}
	if bossName == "" {
		bossName = fmt.Sprintf("Босс #%d", job.Meta.EncounterID)
	}

	guildName := ""
	if job.Meta.Guild != nil {
		guildName = job.Meta.Guild.Name
	}
	if guildName == "" && job.Meta.GuildId != 0 {
		if n, err := w.subStore.GetGuildName(job.Meta.GuildId, job.Realm); err == nil {
			guildName = n
		}
	}

	killedAt := job.KillTime
	if killedAt == "" {
		killedAt = job.Meta.TimeEnd
	}

	return &models.BossKillReport{
		MapName:     mapName,
		BossName:    bossName,
		KillID:      job.KillID,
		Realm:       job.Realm,
		GuildID:     job.Meta.GuildId,
		GuildName:   guildName,
		KilledAt:    killedAt,
		PlayerCount: job.Meta.PlayerCount,
		Healers:     job.Meta.Healers,
		Tanks:       job.Meta.Tanks,
		Fallback:    true,
	}
}
