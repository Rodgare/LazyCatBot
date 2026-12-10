package worker

import (
	"LazyCatBot/internal/sirus"
	"context"
	"time"
)

func (w *Worker) GuildMembersUpdater(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("[GuildMembersUpdater] Processor stopped")
			return
		default:
		}

		if !w.waitSirusCooldown(ctx) {
			w.logger.Info("[GuildMembersUpdater] Processor stopped")
			return
		}

		guildsToUpdate, err := w.subStore.GetTrackedGuilds()
		if err != nil {
			w.logger.Error("Getting tracked guilds err", "error", err)
		}

		for key := range guildsToUpdate {
			w.apiLimiter.Wait()
			gms, guildName, err := w.sirusClient.FetchGuildMembers(key.Realm, key.GuildID)
			if err != nil {
				if sirus.IsRateLimited(err) {
					w.logger.Warn("FetchGuildMembers rate limited, backing off", "guild_id", key.GuildID, "realm", key.Realm)
				} else {
					w.logger.Error("FetchGuildMembers error", "error", err, "guild_id", key.GuildID, "realm", key.Realm)
				}
				select {
				case <-ctx.Done():
					w.logger.Info("[GuildMembersUpdater] Processor stopped")
					return
				case <-time.After(1 * time.Minute):
				}
				continue
			}

			if gms != nil {
				err = w.gmStore.UpdateGuildMembers(key.Realm, key.GuildID, *gms)
				if err != nil {
					w.logger.Error("Update Guild Members error", "error", err, "guild_id", key.GuildID, "realm", key.Realm)
				}
			}

			if guildName != "" {
				if err := w.subStore.SetGuildName(key.GuildID, key.Realm, guildName); err != nil {
					w.logger.Error("Set guild name error", "error", err, "guild_id", key.GuildID, "realm", key.Realm)
				}
			}

			select {
			case <-ctx.Done():
				w.logger.Info("[GuildMembersUpdater] Processor stopped")
				return
			case <-time.After(5 * time.Second):
			}
		}

		select {
		case <-ctx.Done():
			w.logger.Info("[GuildMembersUpdater] Processor stopped")
			return
		case <-time.After(1 * time.Hour):
		}
	}
}
