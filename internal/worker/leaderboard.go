package worker

import (
	"LazyCatBot/internal/models"
	"LazyCatBot/internal/sirus"
	"time"

	"github.com/robfig/cron/v3"
)

func (w *Worker) StartLeaderboardSync() {
	w.logger.Info("Starting leaderboard sync system...")
	w.syncRealms(w.cfg.Realms, false)
	w.logger.Info("All actual data updated. Sleeping to next 3:00 a.m...")
}

// StartLeaderboardSyncOnStart runs the raid leaderboard sync once at startup for
// the realms selected by config (defaults to all configured realms). With
// force=true it ignores the per-day "already synced" gate so data can be
// re-parsed after code changes.
func (w *Worker) StartLeaderboardSyncOnStart() {
	realms := w.cfg.SyncRealms
	if len(realms) == 0 {
		realms = w.cfg.Realms
	}
	w.logger.Info("Startup leaderboard sync requested", "realms", realms, "force", w.cfg.SyncForce)
	w.syncRealms(realms, w.cfg.SyncForce)
	w.logger.Info("Startup leaderboard sync finished")
}

// syncRealms refreshes the small actual-raids menu for every target realm
// before starting the heavy leaderboard parsing. The refresh does not depend
// on any realm's parse state, so one realm hitting a 429 later cannot leave
// another realm's /top menu stale.
func (w *Worker) syncRealms(realms []string, force bool) {
	feeds := w.refreshActualRaids(realms)
	for _, r := range realms {
		actualRaids, ok := feeds[r]
		if !ok {
			continue
		}
		w.syncRealmParsing(r, actualRaids, force)
	}
}

// refreshActualRaids fetches and stores the "actual" raid list for each realm.
// All fetches happen up front so every realm is refreshed while no 429 cooldown
// exists; parsing starts only after the whole menu set is persisted.
func (w *Worker) refreshActualRaids(realms []string) map[string]models.ActualSirusRaids {
	feeds := make(map[string]models.ActualSirusRaids, len(realms))
	for _, r := range realms {
		actualRaids, err := w.sirusClient.FetchActualRaids(r)
		if err != nil {
			w.logger.Error("Error fetching actual raids", "realm", r, "error", err)
			continue
		}

		rows := make([]models.ActualRaid, 0, len(actualRaids))
		for _, raid := range actualRaids {
			if !raid.Actual || sirus.IsRaidBannedForDpsMeter(raid.Order) {
				continue
			}
			for bossID := range raid.Encounters {
				rows = append(rows, models.ActualRaid{RaidID: raid.Order, BossID: bossID})
			}
		}

		if err := w.arStore.ReplaceActualRaids(r, rows); err != nil {
			w.logger.Error("Error saving actual raids", "realm", r, "error", err)
			// Keep parsing with the fetched data even if the menu write failed.
			feeds[r] = actualRaids
			continue
		}
		feeds[r] = actualRaids
		w.logger.Info("Actual raids refreshed", "realm", r, "entries", len(rows))
	}
	return feeds
}

// syncRealmParsing parses the leaderboard for one realm. Raids banned from the
// DPS meter are excluded entirely and never hit the Sirus API.
func (w *Worker) syncRealmParsing(r string, actualRaids models.ActualSirusRaids, force bool) {
	if d := w.sirusCooldown(); d > 0 {
		w.logger.Warn("Leaderboard sync skipped, Sirus rate limited", "realm", r, "remaining", d.Round(time.Second).String())
		return
	}
	syncDate := time.Now().In(time.FixedZone("MSK", 3*3600)).Format("2006-01-02")
	weekFrom, _ := w.sirusClient.GetSirusDates()

	onlyActual := w.cfg.IsSecondaryRealm(r)

	for _, raid := range actualRaids {
		if sirus.IsRaidBannedForDpsMeter(raid.Order) {
			w.logger.Info("Skipping DPS-meter banned raid", "realm", r, "raid_id", raid.Order, "raid_name", raid.MapName)
			continue
		}
		if onlyActual && !raid.Actual {
			w.logger.Info("Skipping non-actual raid on secondary realm",
				"realm", r, "raid_id", raid.Order, "raid_name", raid.MapName)
			continue
		}

		for bossID, encounter := range raid.Encounters {
			classes := sirus.GetSpecs()

			for classID, specs := range classes {
				for specID := range specs {
					l := w.logger.With(
						"realm", r,
						"raid_name", encounter.Name,
						"raid_id", raid.Order,
						"boss_id", bossID,
						"class_id", classID,
						"spec_id", specID,
					)

					if !force {
						done, err := w.lbStore.IsLeaderboardSyncDone(r, syncDate, raid.Order, bossID, classID, specID)
						if err != nil {
							l.Error("Check leaderboard sync state err", "error", err)
							continue
						}
						if done {
							continue
						}
					}

					l.Info("Start parsing boss leaderboard")

					role := sirus.GetRoleString(classID, specID)
					players, complete, err := w.sirusClient.FetchLeaderboard(r, raid.Order, bossID, classID, specID, role)
					if err != nil {
						if sirus.IsRateLimited(err) {
							l.Warn("Leaderboard sync paused, Sirus rate limited", "error", err)
							return
						}
						l.Error("Fetch leaderboard error", "error", err)
						time.Sleep(2 * time.Second)
						continue
					}

					if len(players) == 0 {
						l.Error("No player data")
						time.Sleep(1 * time.Second)
						continue
					}

					err = w.lbStore.UpdateLeaderboardStorage(r, raid.Order, bossID, classID, specID, weekFrom, players)
					if err != nil {
						l.Error("Error saving to database", "error", err)
						time.Sleep(5 * time.Second)
						continue
					}

					if !complete {
						l.Warn("Leaderboard parse incomplete, leaving combo unsynced for retry")
						continue
					}

					err = w.lbStore.MarkLeaderboardSyncDone(r, syncDate, raid.Order, bossID, classID, specID)
					if err != nil {
						l.Error("Mark leaderboard sync state err", "error", err)
					}

					time.Sleep(5 * time.Second)

				}
			}

		}
	}
}

// RequestLeaderboardSync starts a leaderboard resync in the background, targeting
// a single realm (empty = all configured realms). With force=true it re-parses
// even combos already marked synced for today. Admin command entry point.
func (w *Worker) RequestLeaderboardSync(realm string, force bool) {
	go func() {
		w.resyncMu.Lock()
		defer w.resyncMu.Unlock()
		realms := w.cfg.Realms
		if realm != "" {
			realms = []string{realm}
		}
		w.logger.Info("Leaderboard resync via admin command", "realms", realms, "force", force)
		w.syncRealms(realms, force)
		w.logger.Info("Leaderboard resync finished")
	}()
}

func (w *Worker) StartCronScheduler() {
	msk := time.FixedZone("MSK", 3*3600)

	c := cron.New(cron.WithLocation(msk))

	_, err := c.AddFunc("0 3 * * *", func() {
		w.logger.Info("[Cron] 03:00: raid leaderboard sync started")
		w.StartLeaderboardSync()
	})

	if err != nil {
		w.logger.Error("Cron error", "error", err)
		return
	}

	_, err = c.AddFunc("0 18 * * *", func() {
		w.logger.Info("[Cron] 18:00: mythic leaderboard sync started")
		w.StartMythicLeaderboardSync()
	})

	if err != nil {
		w.logger.Error("Cron error", "error", err)
		return
	}

	_, err = c.AddFunc("0 10 * * 4", func() {
		w.logger.Info("[Cron] Thursday 10:00: weekly digest started")
		w.SendWeeklyDigests()
	})

	if err != nil {
		w.logger.Error("Cron error", "error", err)
		return
	}

	c.Start()
	w.logger.Info("Cron task started successfully")
}
