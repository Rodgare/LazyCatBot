package worker

import (
	"LazyCatBot/internal/config"
	"LazyCatBot/internal/models"
	"LazyCatBot/internal/sirus"
	"LazyCatBot/internal/storage"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Reporter interface {
	SendKillReport(channelID string, report models.BossKillReport) error
	SendFallbackKillReport(channelID string, report models.BossKillReport) error
	EditKillReport(channelID, messageID string, report models.BossKillReport) error
	SendMythicReport(channelID string, report *models.MythicReport) error
	EditMythicReport(channelID, messageID string, report *models.MythicReport) error
	SendMythicTopMock(channelID string) error
	GetChannelName(channelID string) string
	SendChannelNotice(channelID, text string) error
	SendQueueNotice(channelID, text string) (string, error)
	EditQueueNotice(channelID, messageID, text string) error
	DeleteNotice(channelID, messageID string) error
	SendAnnouncement(channelID, text string) error
	SendWeeklyDigest(channelID string, digest models.WeeklyDigest) error
}

// PremiumGate reports whether a Discord server has an active premium
// entitlement. Premium is guild-wide, so the channel is resolved to its server.
// A nil gate means every server is free.
type PremiumGate interface {
	IsPremium(guildID string) bool
}

// ChannelGuildResolver maps a Discord channel to its server id so the worker can
// apply the guild-wide premium check. An empty string means "unknown".
type ChannelGuildResolver interface {
	GetChannelGuildID(channelID string) string
}

type SubscribeStore interface {
	IsKillProcessed(id int, ch string) bool
	MarkKillProcessed(id int, ch string) error
	CleanupProcessedKills(olderThan time.Duration) error
	DisableReportsForChannel(ch string) error
	SetGuildName(guildID int, realm, name string) error
	GetGuildName(guildID int, realm string) (string, error)
	IsReportsEnabled(guild int, channelID string) bool
	GetTrackedGuilds() (map[storage.TrackedGuildKey][]string, error)
	IsMythicReportsEnabled(ch string) bool
	GetWelcomeChannel(discordID string) (string, error)
	GetDiscordIDByChannel(channelID string) (string, error)
	RemoveChannelSubscriptions(channelID string) error
	GetAnnounceChannels() ([]string, error)
	MetaGet(key string) (string, error)
	MetaSet(key, value string) error
}

func isMissingAccess(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Missing Access") || strings.Contains(msg, "50001")
}

const missingAccessSuppressInterval = 1800 // seconds (30 min)

func (w *Worker) isAccessSuppressed(channelID string) bool {
	now := int(time.Now().Unix())
	if last, ok := w.missingAccessSuppressed[channelID]; ok && now-last < missingAccessSuppressInterval {
		return true
	}
	return false
}

func (w *Worker) suppressAccess(channelID string) {
	w.missingAccessSuppressed[channelID] = int(time.Now().Unix())
}

func (w *Worker) notifyMissingAccess(channelID string) {
	discordID, _ := w.subStore.GetDiscordIDByChannel(channelID)
	welcomeID := ""
	if discordID != "" {
		welcomeID, _ = w.subStore.GetWelcomeChannel(discordID)
	}
	if welcomeID == "" {
		w.logger.Warn("[Processor] No welcome channel to report missing access", "channel", channelID)
		return
	}

	channelName := w.reporter.GetChannelName(channelID)
	text := fmt.Sprintf("⚠️ Не удалось отправить отчёт в канал **«%s»** (`%s`).\n"+
		"Похоже, у бота нет прав писать в этот канал. "+
		"Выдайте роли бота права **Просмотр канала** и **Отправка сообщений** в этом канале — "+
		"отчёты отправятся автоматически, ничего включать заново не нужно.", channelName, channelID)

	if err := w.reporter.SendChannelNotice(welcomeID, text); err != nil {
		w.logger.Error("[Processor] Send missing-access notice err", "error", err, "channel", channelID, "welcome_channel", welcomeID)
		return
	}
	w.logger.Warn("[Processor] Missing-access notice sent", "channel", channelID, "channel_name", channelName, "welcome_channel", welcomeID)
}

type SirusAPI interface {
	FetchBossFightDetails(realm string, fightID int) (*models.BossFight, error)
	FetchGuildLatestBossKills(realm string, guildID int) (*models.LatestBossKills, error)
	FetchRealmLatestBossKills(realm string, page int) (*models.LatestBossKills, error)
	FetchPlayerLastActions(realm string, playerID int) (*models.PlayerLastActions, error)
	FetchGuildMembers(realm string, guildID int) (*[]models.GuildMembers, string, error)
	FetchCharacter(realm string, id int) (*models.CharacterData, error)
	FetchActualRaids(realm string) (models.ActualSirusRaids, error)
	FetchLeaderboard(realm string, raidID, bossID, classID, specID int, role string) ([]models.LeaderboardPlayer, bool, error)
	GetLatestMythicRuns(realm string) (*models.MythicRuns, error)
	FetchMythicRunDetails(realm string, runID int) (*models.MythicRun, error)
	FetchChallengeScores(realm string, season, weekID int) ([]models.MythicScorePlayer, int, error)
	GetSirusDates() (string, string)
}

type KillJob struct {
	KillID       int
	Realm        string
	Channels     map[string]bool
	Type         string
	MythicReport *models.MythicReport
	// JobID deduplicates repeated detections of the same kill.
	JobID string
	// Title and KillTime are surfaced in the queue notice when known.
	Title    string
	KillTime string
	// Meta carries the public kill-feed entry so a minimal report can still be
	// built when detailed fight data requires an unavailable Sirus session.
	Meta *models.BossKill
}

type queueNotice struct {
	ChannelID string
	MessageID string
	JobID     string
	Position  int
	Title     string
	KillTime  string
	CreatedAt time.Time
}

type Worker struct {
	sirusClient             SirusAPI
	lbStore                 *storage.LeaderboardStorage
	mythLbStore             *storage.MythicLeaderboardStorage
	killHistory             *storage.KillHistoryStorage
	subStore                SubscribeStore
	pSubStore               *storage.PlayerSubscribeStorage
	gmStore                 *storage.GuildMembersStorage
	charStore               *storage.CharacterCacheStorage
	arStore                 *storage.ActualRaidsStorage
	reporter                Reporter
	scheduler               *jobScheduler
	premiumGate             PremiumGate
	guildResolver           ChannelGuildResolver
	charPriority            chan PriorityChar
	apiLimiter              *RateLimiter
	killApiLimiter          *RateLimiter
	logger                  *slog.Logger
	cfg                     *config.Config
	missingAccessSuppressed map[string]int
	resyncMu                sync.Mutex
	noticeMu                sync.Mutex
	activeNotices           map[string][]queueNotice
	pendingJobs             map[string]struct{}
	deliveryMu              sync.Mutex
	delivered               map[string]struct{}
	raidNamesMu             sync.Mutex
	raidNames               map[string]raidNamesEntry
}

func NewWorker(
	sc SirusAPI,
	lb *storage.LeaderboardStorage,
	sub SubscribeStore,
	gm *storage.GuildMembersStorage,
	ps *storage.PlayerSubscribeStorage,
	cc *storage.CharacterCacheStorage,
	ar *storage.ActualRaidsStorage,
	reporter Reporter,
	logger *slog.Logger,
	cfg *config.Config,
) *Worker {
	return &Worker{
		sirusClient:             sc,
		lbStore:                 lb,
		subStore:                sub,
		pSubStore:               ps,
		gmStore:                 gm,
		charStore:               cc,
		arStore:                 ar,
		reporter:                reporter,
		scheduler:               newJobScheduler(),
		charPriority:            make(chan PriorityChar, 1000),
		apiLimiter:              NewRateLimiter(1, 1),
		killApiLimiter:          NewRateLimiter(2, 1),
		logger:                  logger,
		cfg:                     cfg,
		missingAccessSuppressed: make(map[string]int),
		activeNotices:           make(map[string][]queueNotice),
		pendingJobs:             make(map[string]struct{}),
		delivered:               make(map[string]struct{}),
		raidNames:               make(map[string]raidNamesEntry),
	}
}

func (w *Worker) SetMythicLeaderboardStore(ml *storage.MythicLeaderboardStorage) {
	w.mythLbStore = ml
}

// SetKillHistoryStore wires persistence for attendance, digests and profiles.
func (w *Worker) SetKillHistoryStore(kh *storage.KillHistoryStorage) {
	w.killHistory = kh
}

// SetPremiumGate wires the premium entitlement lookup used to prioritize report
// delivery. Without it every channel is treated as free.
func (w *Worker) SetPremiumGate(g PremiumGate) {
	w.premiumGate = g
}

// SetGuildResolver wires channel-to-server resolution required by the
// guild-wide premium check.
func (w *Worker) SetGuildResolver(r ChannelGuildResolver) {
	w.guildResolver = r
}

// channelPremium reports whether the channel belongs to a premium server.
func (w *Worker) channelPremium(channelID string) bool {
	if w.premiumGate == nil || w.guildResolver == nil {
		return false
	}
	guildID := w.guildResolver.GetChannelGuildID(channelID)
	if guildID == "" {
		return false
	}
	return w.premiumGate.IsPremium(guildID)
}

// enqueueJob classifies a job by the channels it targets and pushes it into the
// priority scheduler. Free channels receive one queue notice per report; the
// same message is edited as the queue advances and removed when the report is
// generated. Repeated detections of the same kill are ignored while a job for
// it is still pending. Premium servers get their report without a placeholder
// because they never wait in the queue.
func (w *Worker) enqueueJob(job KillJob) {
	if job.JobID == "" {
		job.JobID = fmt.Sprintf("%s:%s:%d", job.Type, job.Realm, job.KillID)
	}

	w.noticeMu.Lock()
	if _, exists := w.pendingJobs[job.JobID]; exists {
		w.noticeMu.Unlock()
		return
	}
	w.pendingJobs[job.JobID] = struct{}{}
	w.noticeMu.Unlock()

	channels := make(map[string]bool, len(job.Channels))
	for ch := range job.Channels {
		if !w.isDelivered(job.JobID, ch) {
			channels[ch] = true
		}
	}
	if len(channels) == 0 {
		w.noticeMu.Lock()
		delete(w.pendingJobs, job.JobID)
		w.noticeMu.Unlock()
		return
	}
	job.Channels = channels

	freeChannels := make([]string, 0, len(job.Channels))
	hasPremium := false
	for ch := range job.Channels {
		if w.channelPremium(ch) {
			hasPremium = true
			continue
		}
		freeChannels = append(freeChannels, ch)
	}

	position := w.scheduler.freeLen() + 1
	if !hasPremium {
		for _, ch := range freeChannels {
			notice := queueNotice{
				ChannelID: ch,
				JobID:     job.JobID,
				Position:  position,
				Title:     job.Title,
				KillTime:  job.KillTime,
				CreatedAt: time.Now(),
			}
			msgID, err := w.reporter.SendQueueNotice(ch, notice.queuedText())
			if err != nil {
				w.logger.Warn("[Processor] Send queue notice err", "error", err, "channel", ch)
				continue
			}
			notice.MessageID = msgID
			w.noticeMu.Lock()
			w.activeNotices[job.JobID] = append(w.activeNotices[job.JobID], notice)
			w.noticeMu.Unlock()
		}
	}

	w.scheduler.push(job, hasPremium)
}

func (n queueNotice) queuedText() string {
	var b strings.Builder
	b.WriteString("⏳ Отчёт поставлен в очередь на генерацию.")
	if n.Title != "" {
		b.WriteString("\n**" + n.Title + "**")
	}
	if n.KillTime != "" {
		b.WriteString("\nКил: " + n.KillTime)
	}
	fmt.Fprintf(&b, "\nПозиция в очереди: **%d**.", n.Position)
	b.WriteString("\nСервер с **премиумом** получает отчёты без очереди. Подробнее — кнопка ниже.")
	return b.String()
}

func (n queueNotice) processingText() string {
	var b strings.Builder
	b.WriteString("⚙️ Генерирую отчёт…")
	if n.Title != "" {
		b.WriteString("\n**" + n.Title + "**")
	}
	if n.KillTime != "" {
		b.WriteString("\nКил: " + n.KillTime)
	}
	return b.String()
}

// markJobProcessing updates the job's notices to the "generating" state.
func (w *Worker) markJobProcessing(job KillJob) {
	w.noticeMu.Lock()
	notices := append([]queueNotice(nil), w.activeNotices[job.JobID]...)
	w.noticeMu.Unlock()

	for _, n := range notices {
		if err := w.reporter.EditQueueNotice(n.ChannelID, n.MessageID, n.processingText()); err != nil {
			w.logger.Debug("[Processor] Edit queue notice err", "error", err, "channel", n.ChannelID)
		}
	}
}

// editJobNotices replaces the text of every active notice for a job.
func (w *Worker) editJobNotices(jobID, text string) {
	w.noticeMu.Lock()
	notices := append([]queueNotice(nil), w.activeNotices[jobID]...)
	w.noticeMu.Unlock()

	for _, n := range notices {
		if err := w.reporter.EditQueueNotice(n.ChannelID, n.MessageID, text); err != nil {
			w.logger.Debug("[Processor] Edit queue notice err", "error", err, "channel", n.ChannelID)
		}
	}
}

// refreshNoticePositions rewrites the queue position on every waiting notice.
func (w *Worker) refreshNoticePositions() {
	ids := w.scheduler.freeJobIDs()
	positions := make(map[string]int, len(ids))
	for i, id := range ids {
		positions[id] = i + 1
	}

	w.noticeMu.Lock()
	var updates []queueNotice
	for jobID, notices := range w.activeNotices {
		position, ok := positions[jobID]
		if !ok {
			continue
		}
		for i := range notices {
			if notices[i].Position == position {
				continue
			}
			notices[i].Position = position
			updates = append(updates, notices[i])
		}
	}
	w.noticeMu.Unlock()

	for _, n := range updates {
		if err := w.reporter.EditQueueNotice(n.ChannelID, n.MessageID, n.queuedText()); err != nil {
			w.logger.Debug("[Processor] Edit queue position err", "error", err, "channel", n.ChannelID)
		}
	}
}

// finishJob deletes the job's queue notices and lets a future poll retry the
// kill if it was not marked as processed.
func (w *Worker) finishJob(job KillJob) {
	w.noticeMu.Lock()
	notices := w.activeNotices[job.JobID]
	delete(w.activeNotices, job.JobID)
	delete(w.pendingJobs, job.JobID)
	w.noticeMu.Unlock()

	for _, n := range notices {
		if n.MessageID == "" {
			continue
		}
		if err := w.reporter.DeleteNotice(n.ChannelID, n.MessageID); err != nil {
			w.logger.Debug("[Processor] Delete queue notice err", "error", err, "channel", n.ChannelID)
		}
	}
	w.refreshNoticePositions()
}

func deliveryKey(jobID, channelID string) string {
	return jobID + ":" + channelID
}

func (w *Worker) isDelivered(jobID, channelID string) bool {
	w.deliveryMu.Lock()
	defer w.deliveryMu.Unlock()
	_, ok := w.delivered[deliveryKey(jobID, channelID)]
	return ok
}

func (w *Worker) markDelivered(jobID, channelID string) {
	w.deliveryMu.Lock()
	w.delivered[deliveryKey(jobID, channelID)] = struct{}{}
	w.deliveryMu.Unlock()
}

// takeNotice removes and returns the notice for a channel so finishJob will not
// delete a message that is about to be edited into the report.
func (w *Worker) takeNotice(jobID, channelID string) (queueNotice, bool) {
	w.noticeMu.Lock()
	defer w.noticeMu.Unlock()

	notices := w.activeNotices[jobID]
	for i, n := range notices {
		if n.ChannelID != channelID {
			continue
		}
		w.activeNotices[jobID] = append(notices[:i], notices[i+1:]...)
		if len(w.activeNotices[jobID]) == 0 {
			delete(w.activeNotices, jobID)
		}
		return n, true
	}
	return queueNotice{}, false
}

// The realm-wide kill feed is polled at a single interval: one request covers
// every guild on the realm, so there is no per-server premium frequency.
func (w *Worker) feedPollWindow() time.Duration {
	s := w.cfg.KillFeedPollSecs
	if s <= 0 {
		s = 60
	}
	return time.Duration(s) * time.Second
}

// Player tracking polls a per-player endpoint that neither the realm feed nor
// guild tracking touches, so it is premium-only: the request budget cannot
// sustain continuous personal polling for free servers.
func (w *Worker) playerPollWindow() time.Duration {
	s := w.cfg.KillPremiumPlayerPollSecs
	if s <= 0 {
		s = 60
	}
	return time.Duration(s) * time.Second
}

func (w *Worker) mythicPollWindow() time.Duration {
	s := w.cfg.MythicPollSecs
	if s <= 0 {
		s = 300
	}
	return time.Duration(s) * time.Second
}

func (w *Worker) premiumMythicPollWindow() time.Duration {
	s := w.cfg.MythicPremiumPollSecs
	if s <= 0 {
		s = 60
	}
	return time.Duration(s) * time.Second
}

func (w *Worker) anyPremiumChannel(channels []string) bool {
	for _, ch := range channels {
		if w.channelPremium(ch) {
			return true
		}
	}
	return false
}

func (w *Worker) anyPremiumChannels(channels map[string]bool) bool {
	for ch := range channels {
		if w.channelPremium(ch) {
			return true
		}
	}
	return false
}

// sirusCooldown reports the remaining Sirus 429 cooldown, if the client
// exposes one (it does in production; test doubles may not).
func (w *Worker) sirusCooldown() time.Duration {
	if c, ok := w.sirusClient.(interface{ CooldownRemaining() time.Duration }); ok {
		return c.CooldownRemaining()
	}
	return 0
}

// waitSirusCooldown pauses the calling worker until the shared 429 cooldown
// expires. It returns false if ctx is cancelled first so loops can exit.
func (w *Worker) waitSirusCooldown(ctx context.Context) bool {
	d := w.sirusCooldown()
	if d <= 0 {
		return true
	}
	w.logger.Warn("Sirus rate limit cooldown active, pausing worker", "remaining", d.Round(time.Second).String())
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// prepareGuildPollLimiter keeps feed requests at a modest rate. The feed is
// realm-wide, so the cost no longer scales with the number of guilds.
func (w *Worker) prepareGuildPollLimiter(_ int) {
	w.killApiLimiter = NewRateLimiter(1, 1)
}

func (w *Worker) GuildKillMonitor(ctx context.Context) {
	if w.cfg.IsDebug {
		w.logger.Info("[DEBUG] Sending mock raid report...")
		mockReport := w.makeMockReport()
		if err := w.reporter.SendKillReport(w.cfg.DebugChannelID, mockReport); err != nil {
			w.logger.Error("[DEBUG] Send mock raid report err", "error", err)
		}
	}
	nextPoll := make(map[string]time.Time)
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("[KillMonitor] Guild monitor stopped")
			return
		default:
		}

		if !w.waitSirusCooldown(ctx) {
			w.logger.Info("[KillMonitor] Guild monitor stopped")
			return
		}

		started := time.Now()

		guilds, err := w.subStore.GetTrackedGuilds()
		if err != nil {
			w.logger.Error("[KillMonitor] Getting tracked guilds err", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(1 * time.Minute):
			}
			continue
		}

		// One realm-wide kill feed request covers every tracked guild on that
		// realm, so request volume stays flat as the number of guilds grows.
		realmGuilds := make(map[string]map[int][]string)
		for key, channels := range guilds {
			if realmGuilds[key.Realm] == nil {
				realmGuilds[key.Realm] = make(map[int][]string)
			}
			realmGuilds[key.Realm][key.GuildID] = append(realmGuilds[key.Realm][key.GuildID], channels...)
		}

		now := time.Now()
		due := make(map[string]map[int][]string)
		for realm, tracked := range realmGuilds {
			if t, ok := nextPoll[realm]; ok && now.Before(t) {
				continue
			}
			due[realm] = tracked
			nextPoll[realm] = now.Add(w.feedPollWindow())
		}
		for realm := range nextPoll {
			if _, ok := realmGuilds[realm]; !ok {
				delete(nextPoll, realm)
			}
		}

		if len(due) > 0 {
			w.prepareGuildPollLimiter(len(due))
			kills, killRealms, killMeta := w.getGuildKillsFromFeed(due)
			sortedKillsIDs := w.sortKills(kills)

			for _, killID := range sortedKillsIDs {
				select {
				case <-ctx.Done():
					return
				default:
				}
				meta := killMeta[killID]
				metaCopy := meta
				w.enqueueJob(KillJob{
					KillID:   killID,
					Realm:    killRealms[killID],
					Channels: kills[killID],
					Type:     "raid",
					KillTime: meta.TimeEnd,
					Meta:     &metaCopy,
				})
			}
		}

		tick := w.feedPollWindow()
		if tick < 15*time.Second {
			tick = 15 * time.Second
		}
		remain := tick - time.Since(started)
		if remain > 0 {
			select {
			case <-ctx.Done():
				w.logger.Info("[KillMonitor] Guild monitor stopped")
				return
			case <-time.After(remain):
			}
		}
	}
}

func (w *Worker) PlayerKillMonitor(ctx context.Context) {
	nextPoll := make(map[storage.TrackedPlayerKey]time.Time)
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("[KillMonitor] Player monitor stopped")
			return
		default:
		}

		if !w.waitSirusCooldown(ctx) {
			w.logger.Info("[KillMonitor] Player monitor stopped")
			return
		}

		started := time.Now()

		players, err := w.pSubStore.GetTrackedPlayers()
		if err != nil {
			w.logger.Error("[KillMonitor] Getting tracked players err", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(1 * time.Minute):
			}
			continue
		}

		now := time.Now()
		due := make(map[storage.TrackedPlayerKey][]string)
		for key, channels := range players {
			// Only premium servers poll personal subscriptions; stale
			// rows left over from lapsed premium are skipped without a request.
			if !w.anyPremiumChannel(channels) {
				continue
			}
			if t, ok := nextPoll[key]; ok && now.Before(t) {
				continue
			}
			due[key] = channels
			nextPoll[key] = now.Add(w.playerPollWindow())
		}
		for key := range nextPoll {
			if _, ok := players[key]; !ok {
				delete(nextPoll, key)
			}
		}

		if len(due) > 0 {
			kills, killRealms, killTimes := w.getPlayerKills(due)
			sortedKillsIDs := w.sortKills(kills)

			for _, killID := range sortedKillsIDs {
				select {
				case <-ctx.Done():
					return
				default:
				}
				w.enqueueJob(KillJob{
					KillID:   killID,
					Realm:    killRealms[killID],
					Channels: kills[killID],
					Type:     "raid",
					KillTime: killTimes[killID],
				})
			}
		}

		tick := w.playerPollWindow()
		if tick < 15*time.Second {
			tick = 15 * time.Second
		}
		remain := tick - time.Since(started)
		if remain > 0 {
			select {
			case <-ctx.Done():
				w.logger.Info("[KillMonitor] Player monitor stopped")
				return
			case <-time.After(remain):
			}
		}
	}
}

func (w *Worker) MythicRunsMonitor(ctx context.Context) {
	monitorStartTime := int(time.Now().Unix())

	if w.cfg.IsDebug {
		w.logger.Info("[DEBUG] Pushing mock mythic run to killQueue...")
		mockReport := w.makeMockMythicReport()
		if err := w.reporter.SendMythicReport(w.cfg.DebugChannelID, mockReport); err != nil {
			w.logger.Error("[DEBUG] Send mock mythic report err", "error", err)
		}
		if err := w.reporter.SendMythicTopMock(w.cfg.DebugChannelID); err != nil {
			w.logger.Error("[DEBUG] Send mock mythic top err", "error", err)
		}
	}
	nextPoll := make(map[string]time.Time)
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("[KillMonitor] Mythic Runs Monitor stopped")
			return
		default:
		}

		if !w.waitSirusCooldown(ctx) {
			w.logger.Info("[KillMonitor] Mythic Runs Monitor stopped")
			return
		}

		started := time.Now()
		allTrackedPlayers := make(map[storage.TrackedPlayerKey]map[string]bool)

		trackedPlayers, err := w.pSubStore.GetTrackedPlayers()
		if err != nil {
			w.logger.Error("[KillMonitor] GetTrackedPlayers err", "error", err)
			continue
		}

		for key, channels := range trackedPlayers {
			if _, exists := allTrackedPlayers[key]; !exists {
				allTrackedPlayers[key] = make(map[string]bool)
			}
			for _, channelID := range channels {
				allTrackedPlayers[key][channelID] = true
			}
		}

		guilds, err := w.subStore.GetTrackedGuilds()
		if err != nil {
			w.logger.Error("[KillMonitor] GetTrackedGuilds err", "error", err)
			continue
		}

		for key, channels := range guilds {
			guildPlayers, err := w.gmStore.GetPlayersByGuildID(key.Realm, key.GuildID)
			if err != nil {
				w.logger.Error("[KillMonitor] GetPlayersByGuildID err", "error", err)
				continue
			}
			for _, playerID := range guildPlayers {
				playerKey := storage.TrackedPlayerKey{
					PlayerID: playerID,
					Realm:    key.Realm,
				}

				if _, exists := allTrackedPlayers[playerKey]; !exists {
					allTrackedPlayers[playerKey] = make(map[string]bool)
				}
				for _, channel := range channels {
					allTrackedPlayers[playerKey][channel] = true
				}
			}
		}

		// Poll every realm that currently has tracked players/guilds, so realms
		// with mythic+ (e.g. x5) report runs just like the default realm.
		realms := make([]string, 0, len(w.cfg.Realms))
		seenRealms := make(map[string]bool)
		for key := range allTrackedPlayers {
			if key.Realm != "" && !seenRealms[key.Realm] {
				seenRealms[key.Realm] = true
				realms = append(realms, key.Realm)
			}
		}
		if len(realms) == 0 {
			realms = []string{w.cfg.DefaultRealm}
		}
		sort.Strings(realms)

		premiumRealm := make(map[string]bool)
		for key, channels := range allTrackedPlayers {
			if !premiumRealm[key.Realm] && w.anyPremiumChannels(channels) {
				premiumRealm[key.Realm] = true
			}
		}
		now := time.Now()
		dueRealms := make([]string, 0, len(realms))
		for _, realm := range realms {
			interval := w.mythicPollWindow()
			if premiumRealm[realm] {
				interval = w.premiumMythicPollWindow()
			}
			if t, ok := nextPoll[realm]; ok && now.Before(t) {
				continue
			}
			nextPoll[realm] = now.Add(interval)
			dueRealms = append(dueRealms, realm)
		}
		for realm := range nextPoll {
			if !seenRealms[realm] {
				delete(nextPoll, realm)
			}
		}

		for _, realm := range dueRealms {
			w.killApiLimiter.Wait()
			latestRuns, err := w.sirusClient.GetLatestMythicRuns(realm)
			if err != nil {
				w.logger.Error("[KillMonitor] GetLatestMythicRuns err", "error", err, "realm", realm)
				continue
			}

			//[runID][channelID] = MythicReport
			matchedRuns := make(map[int]map[string]models.MythicReport)

			for _, run := range latestRuns.Data {
				if run.DateTime < monitorStartTime {
					continue
				}

				var (
					report models.MythicReport
					mapped bool
				)
				for _, player := range run.Members {
					playerKey := storage.TrackedPlayerKey{
						PlayerID: player.MemberGUID,
						Realm:    realm,
					}
					channels, ok := allTrackedPlayers[playerKey]
					if !ok {
						continue
					}
					if !mapped {
						report = run.ToReport()
						report.Realm = realm
						mapped = true
					}
					if matchedRuns[run.ID] == nil {
						matchedRuns[run.ID] = make(map[string]models.MythicReport)
					}
					for channel := range channels {
						matchedRuns[run.ID][channel] = report
					}
				}
			}

			for runID, channelReports := range matchedRuns {
				channels := make(map[string]bool, len(channelReports))
				var report models.MythicReport

				for chID, rep := range channelReports {
					channels[chID] = true
					report = rep
				}

				select {
				case <-ctx.Done():
					return
				default:
				}
				title := report.Name
				if title != "" && report.KeystoneLevel > 0 {
					title = fmt.Sprintf("%s +%d", title, report.KeystoneLevel)
				}
				killTime := ""
				if report.DateTime > 0 {
					killTime = time.Unix(int64(report.DateTime), 0).In(time.FixedZone("MSK", 3*3600)).Format("02.01 15:04")
				}
				w.enqueueJob(KillJob{
					KillID:       runID,
					Realm:        realm,
					Channels:     channels,
					MythicReport: &report,
					Type:         "myth",
					Title:        title,
					KillTime:     killTime,
				})
			}
		}

		tick := w.premiumMythicPollWindow()
		if tick < 15*time.Second {
			tick = 15 * time.Second
		}
		remain := tick - time.Since(started)
		if remain < 0 {
			remain = 0
		}
		select {
		case <-ctx.Done():
			w.logger.Info("[KillMonitor] Mythic Runs Monitor stopped")
			return
		case <-time.After(remain):
		}
	}
}

const killQueueOverloadThreshold = 10

func (w *Worker) StartProcessor(ctx context.Context) {
	queueOverloaded := false
	for {
		job, ok := w.scheduler.pop(ctx)
		if !ok {
			w.logger.Info("[KillMonitor] Processor stopped")
			return
		}

		w.markJobProcessing(job)
		w.refreshNoticePositions()

		queued := w.scheduler.total()
		if queued >= killQueueOverloadThreshold {
			if !queueOverloaded {
				queueOverloaded = true
				w.logger.Warn("[KillMonitor] Kill queue is accumulating",
					"queued", queued, "threshold", killQueueOverloadThreshold,
				)
			}
		} else {
			if queueOverloaded {
				queueOverloaded = false
				w.logger.Info("[KillMonitor] Kill queue drained", "queued", queued)
			}
		}

		switch job.Type {
		case "myth":
			w.processMythicRuns(job)
		default:
			w.processRaids(job)
		}

		select {
		case <-ctx.Done():
			w.logger.Info("[KillMonitor] Processor stopped")
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (w *Worker) processRaids(job KillJob) {
	defer w.finishJob(job)
	var report *models.BossKillReport
	var fallback *models.BossKillReport
	detailsTried := false
	retryLater := false

	for ch := range job.Channels {
		if w.isDelivered(job.JobID, ch) || w.subStore.IsKillProcessed(job.KillID, ch) {
			continue
		}

		if !detailsTried {
			detailsTried = true
			w.apiLimiter.Wait()
			enrichedKill, err := w.sirusClient.FetchBossFightDetails(job.Realm, job.KillID)
			if err != nil {
				switch {
				case sirus.IsUnauthorized(err):
					// Sirus session is not authorized: no HTTP request was made
					// (the client circuit-breaker pauses auth endpoints). Deliver
					// a minimal report from the public feed when possible.
					fallback = w.buildFallbackReport(job)
				case sirus.IsRateLimited(err):
					// The monitor loop already pauses polling during a cooldown;
					// leave the kill unprocessed so it is retried afterwards.
					w.logger.Warn("[Processor] Boss fight details rate limited (report deferred)",
						"realm", job.Realm, "kill_id", job.KillID)
					retryLater = true
				default:
					w.logger.Error("[Processor] Fetch Boss Fight Details err", "error", err)
					retryLater = true
				}
			} else {
				rep := w.createReport(enrichedKill, job.KillID, job.Realm)
				w.enrichRaidCharacters(&rep, job.Realm)
				report = &rep

				notice := "⚙️ Генерирую отчёт…"
				if rep.BossName != "" {
					notice += "\n**" + rep.BossName + "**"
				}
				if rep.MapName != "" {
					notice += " · " + rep.MapName
				}
				if job.KillTime != "" {
					notice += "\nКил: " + job.KillTime
				}
				w.editJobNotices(job.JobID, notice)

				if w.killHistory != nil {
					if err := w.killHistory.RecordKill(rep); err != nil {
						w.logger.Error("[Processor] Record kill history err", "error", err, "kill_id", job.KillID)
					}
				}

				for _, p := range enrichedKill.Data.Players {
					w.enqueueCharRefreshIfStale(job.Realm, p.Name, p.GUID)
				}
			}
		}

		if retryLater {
			continue
		}

		if fallback != nil {
			if !w.subStore.IsReportsEnabled(fallback.GuildID, ch) {
				w.markDelivered(job.JobID, ch)
				w.markProcessed(job.KillID, ch)
				continue
			}
			if w.isAccessSuppressed(ch) {
				continue
			}
			if notice, hasNotice := w.takeNotice(job.JobID, ch); hasNotice && notice.MessageID != "" {
				_ = w.reporter.DeleteNotice(ch, notice.MessageID)
			}
			w.markDelivered(job.JobID, ch)
			w.markProcessed(job.KillID, ch)
			if err := w.reporter.SendFallbackKillReport(ch, *fallback); err != nil {
				w.handleReportDeliveryError(job.KillID, ch, err)
			}
			continue
		}

		if report == nil {
			// Unauthorized and no public feed metadata (e.g. player-driven
			// kill): mark handled so the kill is not retried on every poll.
			w.markDelivered(job.JobID, ch)
			w.markProcessed(job.KillID, ch)
			continue
		}

		if !w.subStore.IsReportsEnabled(report.GuildID, ch) {
			w.markDelivered(job.JobID, ch)
			w.markProcessed(job.KillID, ch)
			continue
		}
		if w.isAccessSuppressed(ch) {
			continue
		}

		notice, hasNotice := w.takeNotice(job.JobID, ch)
		w.markDelivered(job.JobID, ch)
		w.markProcessed(job.KillID, ch)
		w.scheduleKillReport(job, ch, notice, hasNotice, *report)
	}
}

func (w *Worker) markProcessed(killID int, ch string) {
	if err := w.subStore.MarkKillProcessed(killID, ch); err != nil {
		w.logger.Error("[Processor] Mark kill processed err", "error", err, "kill_id", killID, "channel", ch)
	}
}

// queueNoticeMinVisible keeps the queue message on screen long enough that a
// free-channel report never looks like a flicker.
const queueNoticeMinVisible = 12 * time.Second

func (w *Worker) scheduleKillReport(job KillJob, ch string, notice queueNotice, hasNotice bool, report models.BossKillReport) {
	if !hasNotice {
		w.deliverKillReport(job, ch, "", false, report)
		return
	}
	go func() {
		if wait := time.Until(notice.CreatedAt.Add(queueNoticeMinVisible)); wait > 0 {
			time.Sleep(wait)
		}
		w.deliverKillReport(job, ch, notice.MessageID, true, report)
	}()
}

func (w *Worker) deliverKillReport(job KillJob, ch, messageID string, edit bool, report models.BossKillReport) {
	var err error
	if edit {
		err = w.reporter.EditKillReport(ch, messageID, report)
		if err != nil {
			w.logger.Warn("[Processor] Edit kill report err, sending a new message",
				"error", err, "kill_id", job.KillID, "channel", ch)
			_ = w.reporter.DeleteNotice(ch, messageID)
			err = w.reporter.SendKillReport(ch, report)
		}
	} else {
		err = w.reporter.SendKillReport(ch, report)
	}
	if err != nil {
		w.handleReportDeliveryError(job.KillID, ch, err)
	}
}

func (w *Worker) handleReportDeliveryError(killID int, ch string, err error) {
	if isMissingAccess(err) {
		w.suppressAccess(ch)
		w.notifyMissingAccess(ch)
		if rmErr := w.subStore.RemoveChannelSubscriptions(ch); rmErr != nil {
			w.logger.Error("[Processor] Remove inaccessible channel subscriptions err", "error", rmErr, "channel", ch)
		} else {
			w.logger.Warn("[Processor] Removed subscriptions for inaccessible channel", "channel", ch)
		}
		w.logger.Warn("[Processor] Missing access for channel (subscriptions removed)", "error", err, "kill_id", killID, "channel", ch)
		return
	}
	w.logger.Error("[Processor] Send kill report err", "error", err, "kill_id", killID, "channel", ch)
}

func (w *Worker) processMythicRuns(job KillJob) {
	defer w.finishJob(job)
	if job.MythicReport.HasRunLog {
		w.apiLimiter.Wait()
		runDetails, err := w.sirusClient.FetchMythicRunDetails(job.Realm, job.KillID)
		if err != nil {
			if sirus.IsUnauthorized(err) {
				// Runlog needs a logged-in Sirus session (SIRUS_COOKIE). Post the
				// latest-runs summary without combat details. The client already
				// logs a single warning when the session becomes invalid.
				w.logger.Debug("[Processor] Run log unavailable (session not authorized), posting without combat details",
					"realm", job.Realm, "run_id", job.KillID)
			} else if sirus.IsRateLimited(err) {
				w.logger.Warn("[Processor] Run details rate limited, posting without combat details",
					"realm", job.Realm, "run_id", job.KillID)
			} else {
				w.logger.Error("[Processor] Fetch Mythic Run Details err", "error", err,
					"realm", job.Realm, "run_id", job.KillID)
			}
		} else {
			job.MythicReport.Enrich(runDetails)

			if job.MythicReport.HasCombatDetails() {
				job.MythicReport.ApplyCombat(runDetails)
			}
		}
	}
	w.enrichMythicCharacters(job)
	for _, m := range job.MythicReport.Members {
		w.enqueueCharRefreshIfStale(job.Realm, m.Name, m.MemberGUID)
	}
	for ch := range job.Channels {
		if w.isDelivered(job.JobID, ch) || w.subStore.IsKillProcessed(job.KillID, ch) {
			continue
		}

		if !w.subStore.IsMythicReportsEnabled(ch) {
			w.markDelivered(job.JobID, ch)
			w.markProcessed(job.KillID, ch)
			continue
		}
		if w.isAccessSuppressed(ch) {
			continue
		}

		notice, hasNotice := w.takeNotice(job.JobID, ch)
		w.markDelivered(job.JobID, ch)
		w.markProcessed(job.KillID, ch)
		w.scheduleMythicReport(job, ch, notice, hasNotice, job.MythicReport)
	}

}

func (w *Worker) scheduleMythicReport(job KillJob, ch string, notice queueNotice, hasNotice bool, report *models.MythicReport) {
	if !hasNotice {
		w.deliverMythicReport(job, ch, "", false, report)
		return
	}
	go func() {
		if wait := time.Until(notice.CreatedAt.Add(queueNoticeMinVisible)); wait > 0 {
			time.Sleep(wait)
		}
		w.deliverMythicReport(job, ch, notice.MessageID, true, report)
	}()
}

func (w *Worker) deliverMythicReport(job KillJob, ch, messageID string, edit bool, report *models.MythicReport) {
	var err error
	if edit {
		err = w.reporter.EditMythicReport(ch, messageID, report)
		if err != nil {
			w.logger.Warn("[Processor] Edit mythic report err, sending a new message",
				"error", err, "run_id", job.KillID, "channel", ch)
			_ = w.reporter.DeleteNotice(ch, messageID)
			err = w.reporter.SendMythicReport(ch, report)
		}
	} else {
		err = w.reporter.SendMythicReport(ch, report)
	}
	if err != nil {
		w.handleReportDeliveryError(job.KillID, ch, err)
	}
}

func (w *Worker) enrichMythicCharacters(job KillJob) {
	if job.MythicReport == nil {
		return
	}
	for i := range job.MythicReport.Members {
		m := &job.MythicReport.Members[i]
		c, err := w.charStore.Get(job.Realm, m.Name)
		if err != nil {
			continue
		}
		m.MythicRating = c.MythicRating
		m.BlackDiamonds = c.BlackDiamonds
		m.Title = c.Title

		if w.mythLbStore != nil {
			if _, _, percentile, err := w.mythLbStore.GetPlayerMythicRank(
				job.Realm, m.ClassID, m.SpecID, m.MythicRating,
			); err == nil {
				m.MythicRatingPercentile = percentile
			}
		}
	}
}

func (w *Worker) enrichRaidCharacters(report *models.BossKillReport, realm string) {
	if report == nil {
		return
	}
	for i := range report.Players {
		p := &report.Players[i]
		c, err := w.charStore.Get(realm, p.Name)
		if err != nil {
			continue
		}
		p.MythicRating = c.MythicRating
		p.BlackDiamonds = c.BlackDiamonds
		p.Title = c.Title
	}
}

// getGuildKillsFromFeed polls the realm-wide recent kill feed and maps kills to
// the channels of tracked guilds. One request per page covers the whole realm,
// so cost does not grow with the number of guilds. It paginates while entries
// are fresh enough (KILL_FEED_MAX_AGE_MINUTES), capped by KILL_FEED_MAX_PAGES,
// which handles prime-time bursts where new kills spill onto later pages.
func (w *Worker) getGuildKillsFromFeed(byRealm map[string]map[int][]string) (map[int]map[string]bool, map[int]string, map[int]models.BossKill) {
	kills := make(map[int]map[string]bool)
	killRealms := make(map[int]string)
	killMeta := make(map[int]models.BossKill)

	realms := make([]string, 0, len(byRealm))
	for realm := range byRealm {
		realms = append(realms, realm)
	}
	sort.Strings(realms)

	maxAge := time.Duration(w.cfg.KillFeedMaxAgeMins) * time.Minute
	if maxAge <= 0 {
		maxAge = 60 * time.Minute
	}
	maxPages := w.cfg.KillFeedMaxPages
	if maxPages <= 0 {
		maxPages = 20
	}
	cutoff := time.Now().Add(-maxAge)

	for _, realm := range realms {
		guildChannels := byRealm[realm]
		for page := 1; page <= maxPages; page++ {
			w.killApiLimiter.Wait()
			feed, err := w.sirusClient.FetchRealmLatestBossKills(realm, page)
			if err != nil {
				if sirus.IsRateLimited(err) {
					w.logger.Warn("[KillMonitor] Realm kill feed paused, Sirus rate limited", "realm", realm)
					return kills, killRealms, killMeta
				}
				w.logger.Error("[KillMonitor] Fetch Realm Latest BossKills err", "error", err, "realm", realm, "page", page)
				break
			}
			if len(feed.Data) == 0 {
				break
			}

			reachedOld := false
			for _, kill := range feed.Data {
				if t, ok := parseFeedTime(kill.TimeEnd); ok && t.Before(cutoff) {
					reachedOld = true
					break
				}
				if kill.GuildId == 0 {
					continue
				}
				channels, ok := guildChannels[kill.GuildId]
				if !ok {
					continue
				}
				for _, ch := range channels {
					if w.subStore.IsKillProcessed(kill.KillID, ch) {
						continue
					}
					if _, ok := kills[kill.KillID]; !ok {
						kills[kill.KillID] = make(map[string]bool)
					}
					kills[kill.KillID][ch] = true
					killRealms[kill.KillID] = realm
					killMeta[kill.KillID] = kill
				}
			}

			if reachedOld || len(feed.Data) < 50 {
				break
			}
			if page == maxPages {
				w.logger.Warn("[KillMonitor] Kill feed page cap reached, some kills may be skipped",
					"realm", realm, "pages", maxPages, "max_age", maxAge.String())
			}
		}
	}

	return kills, killRealms, killMeta
}

func parseFeedTime(s string) (time.Time, bool) {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.FixedZone("MSK", 3*3600))
	return t, err == nil
}

func (w *Worker) getPlayerKills(data map[storage.TrackedPlayerKey][]string) (map[int]map[string]bool, map[int]string, map[int]string) {
	kills := make(map[int]map[string]bool)
	killRealms := make(map[int]string)
	killTimes := make(map[int]string)

	var mu sync.Mutex
	keys := make([]storage.TrackedPlayerKey, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}

	const workers = 6
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var rateLimited atomic.Bool

	for _, key := range keys {
		if rateLimited.Load() {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(key storage.TrackedPlayerKey) {
			defer wg.Done()
			defer func() { <-sem }()

			if rateLimited.Load() {
				return
			}
			channels := data[key]
			w.apiLimiter.Wait()
			pKills, err := w.sirusClient.FetchPlayerLastActions(key.Realm, key.PlayerID)
			if err != nil || pKills == nil {
				if sirus.IsRateLimited(err) {
					if rateLimited.CompareAndSwap(false, true) {
						w.logger.Warn("[KillMonitor] Player poll paused, Sirus rate limited", "player_id", key.PlayerID, "realm", key.Realm)
					}
					return
				}
				w.logger.Error("[KillMonitor] pKills is nil or Fetch Player Latest BossKills err", "error", err, "player_id", key.PlayerID, "realm", key.Realm)
				return
			}
			lastKills := *pKills

			if len(lastKills) >= 10 {
				lastKills = lastKills[:10]
			}

			for _, kill := range lastKills {
				if kill.Type != "bosskill" || !sirus.IsPlayerKillToday(kill.Date) {
					continue
				}
				for _, ch := range channels {
					id := kill.FightIDValue()
					if w.subStore.IsKillProcessed(id, ch) {
						continue
					}

					mu.Lock()
					if _, ok := kills[id]; !ok {
						kills[id] = make(map[string]bool)
					}
					kills[id][ch] = true
					killRealms[id] = key.Realm
					killTimes[id] = kill.Date
					mu.Unlock()
				}
			}
		}(key)
	}

	wg.Wait()
	return kills, killRealms, killTimes
}

func (w *Worker) createReport(fight *models.BossFight, killID int, realm string) models.BossKillReport {
	if realm == "" {
		realm = "x3"
	}
	totalDps := 0
	totalHps := 0
	for _, p := range fight.Data.Players {
		totalDps += p.Dps
		totalHps += p.Hps
	}

	report := models.BossKillReport{
		MapName:   fight.Data.MapName,
		BossName:  sirus.GetBossName(fight.Order, fight.Encounter),
		RaidOrder: fight.Order,
		BossID:    fight.Encounter,
		KillID:    killID,
		Duration:  fight.Data.FightLength,
		Attempts:  fight.Data.Attempts,
		KilledAt:  fight.Data.KilledAt,
		GuildID:   fight.Data.Guild.ID,
		GuildName: fight.Data.Guild.Name,
		TotalDps:  totalDps,
		TotalHps:  totalHps,
		Realm:     realm,
	}

	for _, loot := range fight.Data.Loots {
		lootReport := models.LootReport{
			ID:    loot.Entry,
			Name:  loot.Item.Name,
			Count: loot.Count,
			Icon:  loot.Item.Icon,
		}
		report.Loots = append(report.Loots, lootReport)
	}

	for _, p := range fight.Data.Players {
		specName := sirus.GetSpecName(p.ClassID, p.Spec)
		t4Count := sirus.GetT4Count(p.Itemset)
		setPieces := sirus.GetSetPieces(p.Itemset)
		role := sirus.GetRoleString(p.ClassID, p.Spec)

		err := w.lbStore.UpsertPlayer(realm, fight.Order, fight.Encounter, p)
		if err != nil {
			w.logger.Error("Upsert player in db error", "error", err)
		}

		playerReport := models.PlayerReport{
			Name:      p.Name,
			GUID:      p.GUID,
			Dps:       p.Dps,
			Hps:       p.Hps,
			Ilvl:      p.Ilvl,
			SpecID:    p.Spec,
			ClassID:   p.ClassID,
			SpecName:  specName,
			T4:        t4Count,
			SetPieces: setPieces,
			Role:      sirus.GetRole(p.ClassID, p.Spec),
			Zodiac:    p.Zodiac.ID,
			Category:  p.Category,
		}

		pRole := "dps"
		if role == "hps" {
			pRole = "hps"
		}

		playerReport, err = w.lbStore.GetPlayerRank(realm, fight.Order, fight.Encounter, playerReport, pRole)
		if err != nil {
			w.logger.Error("Getting player rank error", "error", err)
		}
		report.Players = append(report.Players, playerReport)
	}

	return report
}

func (w *Worker) makeMockReport() models.BossKillReport {
	var report models.BossKillReport

	data, err := os.ReadFile("mock/raid_run.json")
	if err != nil {
		w.logger.Error("Mock json read error", "error", err)
	}
	json.Unmarshal(data, &report)

	return report
}

func (w *Worker) makeMockMythicReport() *models.MythicReport {
	var report models.MythicReport

	data, err := os.ReadFile("mock/mythic_run.json")
	if err != nil {
		w.logger.Error("Mock json read error", "error", err)
	}
	json.Unmarshal(data, &report)

	return &report
}

func (w *Worker) sortKills(kills map[int]map[string]bool) []int {
	ids := make([]int, 0, len(kills))

	for id := range kills {
		ids = append(ids, id)
	}

	sort.Ints(ids)

	return ids
}
