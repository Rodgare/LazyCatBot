package sirus

import (
	"LazyCatBot/internal/models"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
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
	httpClient    *http.Client

	cookieMu   sync.Mutex
	cookies    map[string]string
	cookieFile string

	cooldownMu    sync.Mutex
	cooldownUntil time.Time

	requestMu   sync.Mutex
	lastRequest time.Time
	minInterval time.Duration

	rateMu        sync.Mutex
	rateLimit     int64
	rateRemaining int64
	rateReserve   int
	budgetLow     bool

	sessionMu     sync.Mutex
	sessionState  int // 0 unknown, 1 valid, -1 invalid
	sessionSince  time.Time
	cookieRawFile string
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
		cookies:       parseCookieHeader(cookie),
		httpClient:    &http.Client{Timeout: 30 * time.Second},
	}
}

func normalizeRealm(realm string) string {
	if realm == "" {
		return "x3"
	}
	return realm
}

func parseCookieHeader(raw string) map[string]string {
	m := make(map[string]string)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if name = strings.TrimSpace(name); name != "" {
			m[name] = value
		}
	}
	return m
}

func formatCookieHeader(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, "; ")
}

// maxCooldownWait is how long a single request is willing to sleep waiting for
// a 429 cooldown. Longer cooldowns fail fast so background workers skip their
// item and interactive commands can tell the user to retry later.
const maxCooldownWait = 5 * time.Second

// lowBudgetPause is how long workers pause when the Sirus request budget is
// nearly exhausted. After it lapses one request probes the budget again.
const lowBudgetPause = 10 * time.Minute

// sessionRecheckInterval throttles how often the client retries endpoints that
// need an authenticated Sirus session after it has been rejected. Without this
// every new kill kept hitting the protected endpoint, producing 401 floods and
// eventually a long Sirus anti-bot block.
const sessionRecheckInterval = 5 * time.Minute

// SetRateReserve sets the X-RateLimit-Remaining threshold below which the
// client pauses workers to leave headroom before the hard limit.
func (c *Client) SetRateReserve(n int) {
	c.rateMu.Lock()
	c.rateReserve = n
	c.rateMu.Unlock()
}

// observeRateLimit reads Sirus budget headers and pauses workers when the
// remaining budget drops below the configured reserve.
func (c *Client) observeRateLimit(resp *http.Response) {
	remStr := strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining"))
	if remStr == "" {
		return
	}
	rem, err := strconv.ParseInt(remStr, 10, 64)
	if err != nil {
		return
	}
	lim, _ := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Limit")), 10, 64)

	c.rateMu.Lock()
	c.rateRemaining = rem
	if lim > 0 {
		c.rateLimit = lim
	}
	reserve := c.rateReserve
	low := reserve > 0 && rem < int64(reserve)
	newlyLow := low && !c.budgetLow
	c.budgetLow = low
	c.rateMu.Unlock()

	if low {
		if newlyLow {
			c.logger.Warn("Sirus request budget low, pausing workers",
				"remaining", rem, "limit", lim, "reserve", reserve)
		}
		c.setCooldown(lowBudgetPause)
	}
}

// RateRemaining returns the last observed per-window budget (remaining, limit).
func (c *Client) RateRemaining() (int64, int64) {
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	return c.rateRemaining, c.rateLimit
}

// SetMinInterval enforces a minimum spacing between requests across all
// goroutines, smoothing bursts (each worker also has its own limiter).
func (c *Client) SetMinInterval(d time.Duration) {
	c.requestMu.Lock()
	c.minInterval = d
	c.requestMu.Unlock()
}

// SetCookieFile points the client at a file containing the raw Cookie header.
// It is loaded now and re-read before requests, and refreshed cookies are
// written back to it, so an expired session can be replaced without a restart.
func (c *Client) SetCookieFile(path string) {
	path = strings.TrimSpace(path)
	c.cookieMu.Lock()
	c.cookieFile = path
	c.cookieMu.Unlock()
	c.reloadCookieFile()
}

// reloadCookieFile merges the current file contents into the in-memory cookies.
func (c *Client) reloadCookieFile() {
	c.cookieMu.Lock()
	file := c.cookieFile
	c.cookieMu.Unlock()
	if file == "" {
		return
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return
	}
	raw := string(b)
	loaded := parseCookieHeader(raw)
	if len(loaded) == 0 {
		return
	}
	c.cookieMu.Lock()
	changed := c.cookieRawFile != raw
	c.cookieRawFile = raw
	for k, v := range loaded {
		c.cookies[k] = v
	}
	c.cookieMu.Unlock()

	if changed {
		// A freshly dropped cookie should be tried on the next auth request
		// instead of waiting for the recheck interval to lapse.
		c.resetSessionState()
	}
}

func (c *Client) resetSessionState() {
	c.sessionMu.Lock()
	wasInvalid := c.sessionState == -1
	c.sessionState = 0
	c.sessionSince = time.Now()
	c.sessionMu.Unlock()
	if wasInvalid {
		c.logger.Info("Sirus cookie file changed; will re-check session on next request")
	}
}

func (c *Client) markSessionInvalid(reason string) {
	c.sessionMu.Lock()
	prev := c.sessionState
	c.sessionState = -1
	c.sessionSince = time.Now()
	c.sessionMu.Unlock()
	if prev != -1 {
		c.logger.Warn("Sirus session is not authorized; detailed reports are paused until SIRUS_COOKIE is refreshed",
			"reason", reason, "retry_in", sessionRecheckInterval.String())
	}
}

func (c *Client) markSessionValid() {
	c.sessionMu.Lock()
	prev := c.sessionState
	c.sessionState = 1
	c.sessionSince = time.Now()
	c.sessionMu.Unlock()
	if prev == -1 {
		c.logger.Info("Sirus session is authorized again; detailed reports resumed")
	}
}

// sessionAllowed reports whether an auth-required request may be attempted. When
// the session is known invalid, only one probe is allowed every
// sessionRecheckInterval so recovery is automatic but 401 floods are prevented.
func (c *Client) sessionAllowed() bool {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.sessionState >= 0 {
		return true
	}
	if time.Since(c.sessionSince) < sessionRecheckInterval {
		return false
	}
	c.sessionSince = time.Now()
	return true
}

// authRequest performs a request to an endpoint that requires a signed-in Sirus
// session, skipping the HTTP call entirely while the session is known invalid.
func (c *Client) authRequest(endpoint string, target any) error {
	if !c.sessionAllowed() {
		return fmt.Errorf("%w: session not authorized, request skipped (%s)", ErrUnauthorized, endpoint)
	}
	err := c.makeRequest(endpoint, target)
	if err == nil {
		c.markSessionValid()
	} else if IsUnauthorized(err) {
		c.markSessionInvalid(err.Error())
	}
	return err
}

// currentCookie returns the Cookie header value: the file wins when set, so a
// freshly written cookie takes effect immediately.
func (c *Client) currentCookie() string {
	c.reloadCookieFile()
	c.cookieMu.Lock()
	defer c.cookieMu.Unlock()
	return formatCookieHeader(c.cookies)
}

// absorbSetCookies stores refreshed cookies (e.g. a renewed Laravel session
// from the remember_web cookie) and persists them back to the cookie file.
func (c *Client) absorbSetCookies(resp *http.Response) {
	raws := resp.Header.Values("Set-Cookie")
	if len(raws) == 0 {
		return
	}
	changed := false
	c.cookieMu.Lock()
	for _, raw := range raws {
		pair := raw
		if i := strings.IndexByte(pair, ';'); i >= 0 {
			pair = pair[:i]
		}
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		low := strings.ToLower(raw)
		if value == "" || strings.Contains(low, "max-age=0") || strings.Contains(low, "1970 00:00:00") {
			if _, exists := c.cookies[name]; exists {
				delete(c.cookies, name)
				changed = true
			}
			continue
		}
		if c.cookies[name] != value {
			c.cookies[name] = value
			changed = true
		}
	}
	header := formatCookieHeader(c.cookies)
	file := c.cookieFile
	c.cookieMu.Unlock()

	if changed && file != "" {
		// Write-then-rename so a concurrent reader never sees a partial file.
		tmp := file + ".tmp"
		if err := os.WriteFile(tmp, []byte(header), 0o600); err != nil {
			c.logger.Warn("Cannot persist Sirus cookie file", "path", file, "error", err)
			return
		}
		if err := os.Rename(tmp, file); err != nil {
			c.logger.Warn("Cannot replace Sirus cookie file", "path", file, "error", err)
		}
	}
}

// CheckSession verifies that the configured session cookie is valid. Returns
// ErrUnauthorized when the cookie is missing or expired.
func (c *Client) CheckSession() error {
	var payload struct {
		User json.RawMessage `json:"user"`
		Data *struct {
			ID json.RawMessage `json:"id"`
		} `json:"data"`
	}
	if err := c.makeRequest("/api/v2/data", &payload); err != nil {
		if IsUnauthorized(err) {
			c.markSessionInvalid(err.Error())
		}
		return err
	}
	hasUser := len(payload.User) > 0 && string(payload.User) != "null"
	hasDataID := payload.Data != nil &&
		len(payload.Data.ID) > 0 &&
		string(payload.Data.ID) != "null" &&
		string(payload.Data.ID) != "0"
	if !hasUser && !hasDataID {
		err := fmt.Errorf("%w: /api/v2/data returned no user", ErrUnauthorized)
		c.markSessionInvalid("no user in /api/v2/data")
		return err
	}
	c.markSessionValid()
	return nil
}

// SessionInvalid reports whether the last auth attempt showed that the Sirus
// session is not authorized.
func (c *Client) SessionInvalid() bool {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	return c.sessionState == -1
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

// acquire spaces request starts by minInterval across all callers and
// self-throttles when Sirus reports a nearly exhausted per-hour budget.
func (c *Client) acquire() {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	interval := c.minInterval
	if d, ok := c.dynamicMinInterval(); ok {
		interval = d
	}
	if interval > 0 && !c.lastRequest.IsZero() {
		if wait := time.Until(c.lastRequest.Add(interval)); wait > 0 {
			time.Sleep(wait)
		}
	}
	c.lastRequest = time.Now()
}

// dynamicMinInterval adapts request spacing to the remaining per-hour budget so
// the client spreads whatever is left across the rest of the window instead of
// burning it all in minutes and then idling an hour.
func (c *Client) dynamicMinInterval() (time.Duration, bool) {
	c.rateMu.Lock()
	rem, lim, reserve := c.rateRemaining, c.rateLimit, int64(c.rateReserve)
	c.rateMu.Unlock()

	// Need at least one observation and a known window limit.
	if lim <= 0 || rem <= 0 {
		return 0, false
	}
	// Keep a reserve floor; do not slow to a crawl on the last few calls.
	if rem <= reserve {
		return 300 * time.Second, true
	}
	remaining := rem - reserve
	secs := int64(time.Hour / time.Second)
	spacing := time.Duration(secs/remaining+1) * time.Second
	if spacing <= c.minInterval {
		return 0, false
	}
	if spacing > 300*time.Second {
		spacing = 300 * time.Second
	}
	return spacing, true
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

	if err := c.authRequest(endpoint, &res); err != nil {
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

// FetchRealmLatestBossKills returns the realm-wide recent kill feed. One call
// covers every guild on the realm, so guild kill monitoring does not need a
// request per guild.
func (c *Client) FetchRealmLatestBossKills(realm string, page int) (*models.LatestBossKills, error) {
	realm = normalizeRealm(realm)
	if page <= 0 {
		page = 1
	}
	endpoint := fmt.Sprintf("/api/base/%s/progression/pve/latest-boss-kills?page=%d", realm, page)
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

	if err := c.authRequest(endpoint, &fight); err != nil {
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
		if ck := c.currentCookie(); ck != "" {
			req.Header.Set("Cookie", ck)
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
			c.absorbSetCookies(resp)
			c.observeRateLimit(resp)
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
