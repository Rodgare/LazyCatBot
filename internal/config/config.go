package config

import (
	"fmt"
	"os"
	"strings"
)

type Config struct {
	DiscordToken              string
	DebugChannelID            string
	IsDebug                   bool
	AdminUserID               string
	SirusBaseURLs             []string
	SirusCookie               string
	SirusCookieFile           string
	SirusMinIntervalMs        int
	SirusRateReserve          int
	DefaultRealm              string
	KillFeedPollSecs          int
	KillFeedMaxAgeMins        int
	KillFeedMaxPages          int
	KillPlayerPollSecs        int
	MythicPollSecs            int
	KillPremiumPlayerPollSecs int
	MythicPremiumPollSecs     int
	Realms                    []string
	SecondaryRealms           []string
	SyncOnStart               bool
	SyncRealms                []string
	SyncForce                 bool
	MythicSeason              int
	MythicWeekID              int

	PremiumURL string

	PremiumMonthlyUSD int
	FreeGuildLimit    int
	FreePlayerLimit   int

	TributeAPIKey      string
	TributeWebhookAddr string
	TributeWebhookPath string
}

func LoadConfig() *Config {
	debugStr := os.Getenv("DEBUG")
	isDebug := debugStr == "true"

	sirusURLsStr := os.Getenv("SIRUS_BASE_URLS")
	var sirusURLs []string
	if sirusURLsStr != "" {
		sirusURLs = strings.Split(sirusURLsStr, ",")
	} else {
		sirusURLs = []string{"https://sirus.su"}
	}

	cleanedURLs := cleanURLs(sirusURLs)

	return &Config{
		DiscordToken:              os.Getenv("DISCORD_TOKEN"),
		DebugChannelID:            os.Getenv("DEBUG_CHANNEL_ID"),
		IsDebug:                   isDebug,
		AdminUserID:               os.Getenv("ADMIN_USER_ID"),
		SirusBaseURLs:             cleanedURLs,
		SirusCookie:               os.Getenv("SIRUS_COOKIE"),
		SirusCookieFile:           os.Getenv("SIRUS_COOKIE_FILE"),
		SirusMinIntervalMs:        getIntEnv("SIRUS_MIN_INTERVAL_MS", 2000),
		SirusRateReserve:          getIntEnv("SIRUS_RATE_RESERVE", 1000),
		DefaultRealm:              getDefaultRealm(),
		KillFeedPollSecs:          getIntEnv("KILL_FEED_POLL_SECONDS", 60),
		KillFeedMaxAgeMins:        getIntEnv("KILL_FEED_MAX_AGE_MINUTES", 60),
		KillFeedMaxPages:          getIntEnv("KILL_FEED_MAX_PAGES", 20),
		KillPlayerPollSecs:        getIntEnv("KILL_PLAYER_POLL_SECONDS", 600),
		MythicPollSecs:            getIntEnv("MYTHIC_POLL_SECONDS", 300),
		KillPremiumPlayerPollSecs: getIntEnv("KILL_PREMIUM_PLAYER_POLL_SECONDS", 60),
		MythicPremiumPollSecs:     getIntEnv("MYTHIC_PREMIUM_POLL_SECONDS", 60),
		Realms:                    getStringListEnv("SIRUS_REALMS", []string{"x3", "x5"}),
		SecondaryRealms:           getStringListEnv("SIRUS_SECONDARY_REALMS", []string{"x5", "x3"}),
		SyncOnStart:               os.Getenv("SYNC_LEADERBOARD_ON_START") == "true",
		SyncRealms:                getStringListEnv("SYNC_LEADERBOARD_REALMS", nil),
		SyncForce:                 os.Getenv("SYNC_LEADERBOARD_FORCE") == "true",
		MythicSeason:              getIntEnv("SIRUS_MYTHIC_SEASON", 0),
		MythicWeekID:              getIntEnv("SIRUS_MYTHIC_WEEK_ID", 0),

		PremiumURL:        getStringEnv("PREMIUM_URL", os.Getenv("DONATE_URL")),
		PremiumMonthlyUSD: getIntEnv("PREMIUM_MONTHLY_USD", 1),
		FreeGuildLimit:    getIntEnv("FREE_GUILD_LIMIT", 1),
		FreePlayerLimit:   getIntEnv("FREE_PLAYER_LIMIT", 5),

		TributeAPIKey:      os.Getenv("TRIBUTE_API_KEY"),
		TributeWebhookAddr: os.Getenv("TRIBUTE_WEBHOOK_ADDR"),
		TributeWebhookPath: getStringEnv("TRIBUTE_WEBHOOK_PATH", "/tribute/webhook"),
	}
}

func getStringEnv(key string, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getStringListEnv(key string, def []string) []string {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	var parts []string
	for _, s := range strings.Split(v, ",") {
		t := strings.TrimSpace(s)
		if t != "" {
			parts = append(parts, t)
		}
	}
	return parts
}

func getIntEnv(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
		return def
	}
	return n
}

func getDefaultRealm() string {
	realm := os.Getenv("SIRUS_REALM")
	if realm == "" {
		return "x3"
	}
	return realm
}

func (c *Config) GetSirusURLs() []string {
	return c.SirusBaseURLs
}

// IsSecondaryRealm reports whether realm is a secondary server that must only
// parse actual (current) raids instead of the full history.
func (c *Config) IsSecondaryRealm(realm string) bool {
	for _, r := range c.SecondaryRealms {
		if r == realm {
			return true
		}
	}
	return false
}

func cleanURLs(urls []string) []string {
	var cleaned []string
	seen := make(map[string]bool)
	for _, u := range urls {
		trimmed := strings.TrimRight(strings.TrimSpace(u), "/")
		if trimmed != "" && !seen[trimmed] {
			cleaned = append(cleaned, trimmed)
			seen[trimmed] = true
		}
	}
	return cleaned
}
