package sirus

import (
	"LazyCatBot/internal/models"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrUnauthorized means Sirus rejected the request (HTTP 401/403). Some
// endpoints (e.g. challenge runlogs) require a logged-in session cookie, so
// callers should degrade gracefully instead of retrying.
var ErrUnauthorized = errors.New("sirus: unauthorized")

// ErrRateLimited means Sirus returned HTTP 429. The client applies a shared
// cooldown, so callers should skip the current item and try again later.
var ErrRateLimited = errors.New("sirus: rate limited")

// IsUnauthorized reports whether err is an auth rejection from Sirus.
func IsUnauthorized(err error) bool {
	return errors.Is(err, ErrUnauthorized)
}

// IsRateLimited reports whether err is a HTTP 429 from Sirus.
func IsRateLimited(err error) bool {
	return errors.Is(err, ErrRateLimited)
}

type Client struct {
	logger        *slog.Logger
	sirusBaseURLs []string
	cookie        string
	httpClient    *http.Client

	cooldownMu    sync.Mutex
	cooldownUntil time.Time

	requestMu   sync.Mutex
	lastRequest time.Time
	minInterval time.Duration
}

// NewClient builds a Sirus API client. cookie is the raw Cookie header value
// (e.g. from a logged-in browser session); pass "" to send no cookie.
func NewClient(logger *slog.Logger, sirusBaseURLs []string, cookie string) *Client {
	var cleaned []string
	for _, u := range sirusBaseURLs {
		trimmed := strings.TrimRight(strings.TrimSpace(u), "/")
		if trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		cleaned = []string{"https://sirus.su"}
	}

	return &Client{
		logger:        logger,
		sirusBaseURLs: cleaned,
		cookie:        strings.TrimSpace(cookie),
		httpClient:    &http.Client{Timeout: 30 * time.Second},
	}
}

func normalizeRealm(realm string) string {
	if realm == "" {
		return "x3"
	}
	return realm
}

// maxCooldownWait is how long a single request is willing to sleep waiting for
// a 429 cooldown. Longer cooldowns fail fast so background workers skip their
// item and interactive commands can tell the user to retry later.
const maxCooldownWait = 5 * time.Second

// SetMinInterval enforces a minimum spacing between requests across all
// goroutines, smoothing bursts (each worker also has its own limiter).
func (c *Client) SetMinInterval(d time.Duration) {
	c.requestMu.Lock()
	c.minInterval = d
	c.requestMu.Unlock()
}

func (c *Client) cooldownRemaining() time.Duration {
	c.cooldownMu.Lock()
	until := c.cooldownUntil
	c.cooldownMu.Unlock()
	return time.Until(until)
}

// CooldownRemaining reports how long the current 429 cooldown has left. Zero
// means requests are allowed again. Workers use it to pause whole poll cycles.
func (c *Client) CooldownRemaining() time.Duration {
	if d := c.cooldownRemaining(); d > 0 {
		return d
	}
	return 0
}

func (c *Client) setCooldown(d time.Duration) {
	if d <= 0 {
		return
	}
	until := time.Now().Add(d)
	c.cooldownMu.Lock()
	if until.After(c.cooldownUntil) {
		c.cooldownUntil = until
	}
	c.cooldownMu.Unlock()
}

// acquire spaces request starts by minInterval across all callers.
func (c *Client) acquire() {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	if c.minInterval > 0 && !c.lastRequest.IsZero() {
		if wait := time.Until(c.lastRequest.Add(c.minInterval)); wait > 0 {
			time.Sleep(wait)
		}
	}
	c.lastRequest = time.Now()
}

// retryAfter reads the Retry-After header (seconds or HTTP date), falling back
// to def when it is absent or invalid.
func retryAfter(resp *http.Response, def time.Duration) time.Duration {
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return def
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return def
}

func (c *Client) GetPage(realm string, raidID, bossID, classID, specID int, role string, page int) (*models.Leaderboard, error) {
	realm = normalizeRealm(realm)
	weekFrom, weekTo := c.GetSirusDates()
	endpoint := fmt.Sprintf("/api/base/%s/leaderboard/pve?ladder=players&type=%s&aggregation=max&week_from=%s&week_to=%s&page=%d&i=%d&boss=%d&specs=%d:%d",
		realm, role, weekFrom, weekTo, page, raidID, bossID, classID, specID)

	var res models.Leaderboard
	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return &res, nil
}

func (c *Client) FetchLeaderboard(realm string, raidID, bossID, classID, specID int, role string) ([]models.LeaderboardPlayer, bool, error) {
	var allPlayers []models.LeaderboardPlayer

	firstPage, err := c.GetPage(realm, raidID, bossID, classID, specID, role, 1)
	if err != nil {
		time.Sleep(15 * time.Second)
		return nil, false, err
	}
	time.Sleep(2 * time.Second)
	allPlayers = append(allPlayers, firstPage.Data...)
	totalPages := firstPage.Meta.LastPage
	complete := true

	for p := 2; p <= totalPages; p++ {
		nextPage, err := c.fetchPageWithRetry(realm, raidID, bossID, classID, specID, role, p)
		if err != nil {
			c.logger.Error("Error fetch leaderboard", "error", err, "page", p)
			complete = false
			time.Sleep(5 * time.Second)
			continue
		}
		allPlayers = append(allPlayers, nextPage.Data...)
		time.Sleep(2 * time.Second)
	}

	return allPlayers, complete, nil
}

// fetchPageWithRetry re-attempts a leaderboard page a few times so a transient
// API hiccup does not truncate the parse; the last error is returned if all
// attempts fail.
func (c *Client) fetchPageWithRetry(realm string, raidID, bossID, classID, specID int, role string, page int) (*models.Leaderboard, error) {
	backoff := 5 * time.Second
	var err error
	for try := 1; try <= 3; try++ {
		var p *models.Leaderboard
		p, err = c.GetPage(realm, raidID, bossID, classID, specID, role, page)
		if err == nil {
			return p, nil
		}
		c.logger.Error("Leaderboard page retry", "error", err, "page", page, "try", try)
		time.Sleep(backoff)
		backoff *= 2
	}
	return nil, err
}

func (c *Client) FetchActualRaids(realm string) (models.ActualSirusRaids, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/progression/pve/realm-progress", realm)
	var res models.ActualSirusRaids

	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return res, nil
}

func (c *Client) GetLatestMythicRuns(realm string) (*models.MythicRuns, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/leaderboard/challenge/latest-runs", realm)

	var res models.MythicRuns

	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return &res, nil
}

func (c *Client) FetchMythicRunDetails(realm string, runID int) (*models.MythicRun, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/details/challenge/%d/runlog", realm, runID)

	var res models.MythicRun

	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return &res, nil
}

// FetchChallengeScoresPage returns a single page of the mythic challenge scores
// leaderboard. Pass weekID <= 0 to fetch the whole-season aggregate board.
func (c *Client) FetchChallengeScoresPage(realm string, season, weekID, page int) (*models.MythicScoreboard, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/leaderboard/challenge/scores?page=%d&season=%d", realm, page, season)
	if weekID > 0 {
		endpoint += fmt.Sprintf("&weekId=%d", weekID)
	}

	var res models.MythicScoreboard
	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}
	for i := range res.Data {
		res.Data[i].Season = season
		res.Data[i].WeekID = weekID
	}
	return &res, nil
}

// FetchCurrentMythicSeason detects the current challenge season from the most
// recent runs. The scores endpoint needs an explicit season number, and the
// API exposes no dedicated "current season" field, but every run carries its
// seasonId. Returns 0 when a realm has no recent runs.
func (c *Client) FetchCurrentMythicSeason(realm string) (int, error) {
	realm = normalizeRealm(realm)
	var res models.MythicRuns
	if err := c.makeRequest(fmt.Sprintf("/api/base/%s/leaderboard/challenge/latest-runs", realm), &res); err != nil {
		return 0, err
	}
	season := 0
	for _, run := range res.Data {
		if run.SeasonID > season {
			season = run.SeasonID
		}
	}
	return season, nil
}

// FetchChallengeScores fetches the whole challenge scores leaderboard by paging
// through meta.last_page. Pass season <= 0 to auto-detect the current season;
// the resolved season is returned alongside the players.
func (c *Client) FetchChallengeScores(realm string, season, weekID int) ([]models.MythicScorePlayer, int, error) {
	realm = normalizeRealm(realm)

	if season <= 0 {
		detected, err := c.FetchCurrentMythicSeason(realm)
		if err != nil {
			return nil, 0, err
		}
		if detected == 0 {
			return nil, 0, nil
		}
		season = detected
	}

	var all []models.MythicScorePlayer

	first, err := c.FetchChallengeScoresPage(realm, season, weekID, 1)
	if err != nil {
		time.Sleep(15 * time.Second)
		return nil, season, err
	}
	all = append(all, first.Data...)
	totalPages := first.Meta.LastPage

	for p := 2; p <= totalPages; p++ {
		page, err := c.FetchChallengeScoresPage(realm, season, weekID, p)
		if err != nil {
			c.logger.Error("Error fetch challenge scores page", "error", err, "page", p)
			time.Sleep(5 * time.Second)
			continue
		}
		all = append(all, page.Data...)
		time.Sleep(2 * time.Second)
	}

	return all, season, nil
}

func (c *Client) FetchGuildLatestBossKills(realm string, guildID int) (*models.LatestBossKills, error) {
	realm = normalizeRealm(realm)
	page := 1
	endpoint := fmt.Sprintf("/api/base/%s/progression/pve/latest-boss-kills?page=%d&guild=%d", realm, page, guildID)
	var res models.LatestBossKills

	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return &res, nil
}

func (c *Client) FetchPlayerLatestBossKills(realm string, playerID int) (*models.LatestPlayerBossKills, error) {
	realm = normalizeRealm(realm)
	page := 1
	weekFrom, weekTo := c.GetLastWeek()
	endpoint := fmt.Sprintf("/api/base/%s/statistics/%d/pve/latest-boss-kills?page=%d&week_from=%s&week_to=%s", realm, playerID, page, weekFrom, weekTo)
	var res models.LatestPlayerBossKills

	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return &res, nil
}

func (c *Client) FetchPlayerLastActions(realm string, pID int) (*models.PlayerLastActions, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/statistics/%d/latest-actions", realm, pID)

	var res models.PlayerLastActions

	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return &res, nil
}

func (c *Client) FetchBossFightDetails(realm string, fightID int) (*models.BossFight, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/details/bossfight/%v", realm, fightID)
	var fight models.BossFight

	if err := c.makeRequest(endpoint, &fight); err != nil {
		return nil, err
	}

	return &fight, nil
}

func (c *Client) FetchPlayerID(realm string, name string) (int, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/character/%s", realm, url.QueryEscape(name))
	var res models.PlayerProfile

	err := c.makeRequest(endpoint, &res)
	if err != nil {
		return 0, err
	}

	return res.Player.ID, nil
}

func (c *Client) GetSirusDates() (string, string) {
	loc := time.FixedZone("MSK", 3*3600)
	return c.calculateSirusDates(time.Now().In(loc))
}

func (c *Client) calculateSirusDates(now time.Time) (string, string) {
	daysSinceThursday := int(now.Weekday()) - int(time.Thursday)
	if daysSinceThursday < 0 {
		daysSinceThursday += 7
	}
	lastThursday := now.AddDate(0, 0, -daysSinceThursday-14)

	weekFrom := lastThursday.Format("2006-01-02")

	weekTo := now.Format("2006-01-02")
	return weekFrom, weekTo
}

func (c *Client) GetLastWeek() (string, string) {
	loc := time.FixedZone("MSK", 3*3600)
	return c.calculateWeek(time.Now().In(loc))
}

func (c *Client) calculateWeek(now time.Time) (string, string) {
	daysSinceThursday := int(now.Weekday()) - int(time.Thursday)
	if daysSinceThursday < 0 {
		daysSinceThursday += 7
	}
	lastThursday := now.AddDate(0, 0, -daysSinceThursday)

	weekFrom := lastThursday.Format("2006-01-02")

	weekTo := now.Format("2006-01-02")
	return weekFrom, weekTo
}

func (c *Client) makeRequest(endpoint string, target any) error {
	var lastErr error
	for _, baseURL := range c.sirusBaseURLs {
		fullURL := fmt.Sprintf("%s%s", baseURL, endpoint)
		req, err := http.NewRequest("GET", fullURL, nil)
		if err != nil {
			return err
		}

		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) LazyCatBot/1.0")
		req.Header.Set("Accept", "application/json")
		if c.cookie != "" {
			req.Header.Set("Cookie", c.cookie)
		}

		backoff := time.Second
		for try := 1; try <= 3; try++ {
			if d := c.cooldownRemaining(); d > maxCooldownWait {
				return fmt.Errorf("%w: cooldown %s remaining (%s)", ErrRateLimited, d.Round(time.Second), fullURL)
			} else if d > 0 {
				time.Sleep(d)
			}
			c.acquire()
			resp, err := c.httpClient.Do(req)
			if err != nil {
				lastErr = err
				c.logger.Error("Http request failed", "url", fullURL, "error", err, "attempt", try)
				time.Sleep(backoff)
				backoff *= 2
				continue
			}
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				resp.Body.Close()
				// Auth failures are not transient; retrying only adds latency
				// and log noise. Let the caller decide how to degrade.
				return fmt.Errorf("%w: status %d (%s)", ErrUnauthorized, resp.StatusCode, fullURL)
			}
			if resp.StatusCode == http.StatusTooManyRequests {
				wait := retryAfter(resp, 10*time.Second)
				if wait < time.Second {
					wait = time.Second
				}
				resp.Body.Close()
				// Share the cooldown across every request on this client and
				// fail fast: retrying immediately only makes the limit worse.
				c.setCooldown(wait)
				c.logger.Warn("Http request rate limited", "url", fullURL, "retry_after", wait.String())
				return fmt.Errorf("%w: retry after %s (%s)", ErrRateLimited, wait, fullURL)
			}
			if resp.StatusCode != http.StatusOK {
				lastErr = fmt.Errorf("API returned status: %d", resp.StatusCode)
				resp.Body.Close()
				c.logger.Error("Http request failed", "url", fullURL, "error", lastErr, "status_code", resp.StatusCode, "attempt", try)
				time.Sleep(backoff)
				backoff *= 2
				continue
			}
			err = json.NewDecoder(resp.Body).Decode(target)
			resp.Body.Close()
			if err != nil {
				return err
			}
			return nil
		}
	}

	return fmt.Errorf("all request attempts across all base URLs failed: %w", lastErr)
}

func (c *Client) FetchGuildMembers(realm string, guild_id int) (*[]models.GuildMembers, string, error) {
	realm = normalizeRealm(realm)
	var gms models.Guild

	endpoint := fmt.Sprintf("/api/base/%s/guild/%d", realm, guild_id)
	if err := c.makeRequest(endpoint, &gms); err != nil {
		return nil, "", err
	}

	return &gms.Members, gms.Guild.Name, nil
}

func (c *Client) FetchCharacter(realm string, id int) (*models.CharacterData, error) {
	realm = normalizeRealm(realm)
	endpoint := fmt.Sprintf("/api/base/%s/character/%d", realm, id)

	var res models.CharacterData
	if err := c.makeRequest(endpoint, &res); err != nil {
		return nil, err
	}

	return &res, nil
}
