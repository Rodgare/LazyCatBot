package worker

import (
	"context"
	"time"

	"LazyCatBot/internal/news"
)

// AnnounceOnce posts the current news.md to every server that has a channel the
// bot already posts reports to (falling back to the welcome channel) exactly
// once per content version. Idempotency lives in bot_meta keyed by the content
// hash, so no command, cron or per-guild delivery table is needed.
//
// Report channels are preferred over the system/welcome channel because the
// welcome channel loses bot permissions over time, which produced a flood of
// 403 "Missing Access" errors with no one to read the message.
func (w *Worker) AnnounceOnce(ctx context.Context) {
	text := news.Content()
	if text == "" {
		return
	}

	key := "announce:" + news.Version()
	if seen, err := w.subStore.MetaGet(key); err != nil {
		w.logger.Error("[Announce] Read meta err", "error", err)
	} else if seen != "" {
		return
	}

	channels, err := w.subStore.GetAnnounceChannels()
	if err != nil {
		w.logger.Error("[Announce] Load announce channels err", "error", err)
		return
	}
	// On a fresh database channels are populated by GuildCreate events right
	// after the session opens; give them a moment before giving up.
	if len(channels) == 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
		channels, err = w.subStore.GetAnnounceChannels()
		if err != nil {
			w.logger.Error("[Announce] Load announce channels err", "error", err)
			return
		}
	}

	sent := 0
	for _, ch := range channels {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if err := w.reporter.SendAnnouncement(ch, text); err != nil {
			// Missing access/permissions and deleted channels are expected as
			// guilds change; log once and move on instead of retrying.
			w.logger.Info("[Announce] Send skipped", "channel", ch, "error", err)
			continue
		}
		sent++
		time.Sleep(750 * time.Millisecond)
	}

	if sent == 0 {
		w.logger.Warn("[Announce] No channel accepted the announcement, will retry on next start",
			"version", news.Version())
		return
	}
	if err := w.subStore.MetaSet(key, time.Now().UTC().Format(time.RFC3339)); err != nil {
		w.logger.Error("[Announce] Save meta err", "error", err)
	}
	w.logger.Info("[Announce] Sent", "channels", sent, "version", news.Version())
}
