// Package config reads all server configuration from environment variables.
//
// There is no config file by design: env-only config plays well with systemd
// EnvironmentFile, docker compose `env_file`, and 12-factor expectations.
package config

import (
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Config holds the resolved runtime configuration.
type Config struct {
	Addr             string
	BaseURL          string
	PGDSN            string
	RedisAddr        string
	RedisDB          int
	RateIP           int
	RateWindow       time.Duration
	RateUIWrite      int
	RateUIWindow     time.Duration
	RateUIRead       int
	RateUIReadWindow time.Duration
	MaxBody          int
	MaxMocks         int
	DefaultTTL       time.Duration
	MaxTTL           time.Duration
	DefaultLang      string
	SSEMaxConns      int
	SSEMaxPerIP      int
	RealIPHeader     string

	SpamPatternsFile string
	SpamAllowIPs     []netip.Prefix
	BlockedIPs       []netip.Prefix
	BlockedSlugs     []string
	BlockedCountries []string
}

// Load reads configuration from the environment.
//
// It returns an error if a required variable is missing or any value cannot
// be parsed. Defaults match .env.example and the documentation in
// ARCHITECTURE.md — keep the three in sync.
func Load() (Config, error) {
	c := Config{
		Addr:        getEnv("QUICKMOCK_ADDR", ":8080"),
		BaseURL:     getEnv("QUICKMOCK_BASE_URL", "http://localhost:8080"),
		PGDSN:       os.Getenv("QUICKMOCK_PG_DSN"),
		RedisAddr:   getEnv("QUICKMOCK_REDIS_ADDR", "127.0.0.1:6379"),
		DefaultLang: getEnv("QUICKMOCK_DEFAULT_LANG", "en"),
	}
	// Canonicalized so RealIP's r.Header.Get lookup (which canonicalizes its
	// argument internally) matches regardless of the case the operator used.
	if h := strings.TrimSpace(os.Getenv("QUICKMOCK_REAL_IP_HEADER")); h != "" {
		c.RealIPHeader = http.CanonicalHeaderKey(h)
	}

	if c.PGDSN == "" {
		return c, fmt.Errorf("QUICKMOCK_PG_DSN is required")
	}

	var err error
	if c.RedisDB, err = getInt("QUICKMOCK_REDIS_DB", 0); err != nil {
		return c, err
	}
	if c.RateIP, err = getInt("QUICKMOCK_RATE_IP", 5000); err != nil {
		return c, err
	}
	if c.RateWindow, err = getDuration("QUICKMOCK_RATE_WINDOW", 8*time.Hour); err != nil {
		return c, err
	}
	// State-changing UI POSTs get their own, much tighter bucket: creating a
	// mock is already capped at MaxMocks active per IP, so a human never
	// approaches this, while an automated loop hits it immediately.
	if c.RateUIWrite, err = getInt("QUICKMOCK_RATE_UI_WRITE", 60); err != nil {
		return c, err
	}
	if c.RateUIWindow, err = getDuration("QUICKMOCK_RATE_UI_WINDOW", time.Hour); err != nil {
		return c, err
	}
	if c.RateUIRead, err = getInt("QUICKMOCK_RATE_UI_READ", 300); err != nil {
		return c, err
	}
	if c.RateUIReadWindow, err = getDuration("QUICKMOCK_RATE_UI_READ_WINDOW", time.Minute); err != nil {
		return c, err
	}
	if c.MaxBody, err = getInt("QUICKMOCK_MAX_BODY", 524288); err != nil {
		return c, err
	}
	if c.MaxMocks, err = getInt("QUICKMOCK_MAX_MOCKS", 50); err != nil {
		return c, err
	}
	if c.DefaultTTL, err = getDuration("QUICKMOCK_DEFAULT_TTL", 168*time.Hour); err != nil {
		return c, err
	}
	if c.MaxTTL, err = getDuration("QUICKMOCK_MAX_TTL", 720*time.Hour); err != nil {
		return c, err
	}
	if c.SSEMaxConns, err = getInt("QUICKMOCK_SSE_MAX_CONNS", 500); err != nil {
		return c, err
	}
	if c.SSEMaxPerIP, err = getInt("QUICKMOCK_SSE_MAX_PER_IP", 4); err != nil {
		return c, err
	}

	c.SpamPatternsFile = os.Getenv("QUICKMOCK_SPAM_PATTERNS_FILE")
	if c.SpamAllowIPs, err = getPrefixes("QUICKMOCK_SPAM_ALLOW_IPS"); err != nil {
		return c, err
	}
	if c.BlockedIPs, err = getPrefixes("QUICKMOCK_BLOCK_IPS"); err != nil {
		return c, err
	}
	c.BlockedSlugs = getSlugs("QUICKMOCK_BLOCK_SLUGS")
	c.BlockedCountries = getSlugs("QUICKMOCK_BLOCK_COUNTRIES")

	return c, nil
}

// legacyPrefix is the environment-variable prefix this service used before it
// was renamed to Quickmock. Nothing reads it any more.
const legacyPrefix = "MOCKAPI_"

// LegacyEnv reports environment variables that still carry the pre-rename
// MOCKAPI_ prefix, as "MOCKAPI_X -> QUICKMOCK_X" rename hints, sorted.
//
// Load ignores these completely, which is exactly the problem: a stale key
// produces no error and no log line, so the server quietly runs on defaults
// while the operator reads the value they think they set — e.g. a stale
// MOCKAPI_BASE_URL leaves every generated mock URL, canonical link and
// sitemap entry pointing at the localhost default.
//
// environ is os.Environ()-shaped ("KEY=VALUE"); values are never returned or
// logged, only names.
func LegacyEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, legacyPrefix) {
			continue
		}
		out = append(out, k+" -> QUICKMOCK_"+strings.TrimPrefix(k, legacyPrefix))
	}
	sort.Strings(out)
	return out
}

func getEnv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func getInt(k string, def int) (int, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid int for %s: %w", k, err)
	}
	return n, nil
}

// getPrefixes parses a comma-separated list of exact IPs and CIDR prefixes.
// An exact IP becomes a single-address prefix; CIDRs are masked.
func getPrefixes(k string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range strings.Split(os.Getenv(k), ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if !strings.Contains(s, "/") {
			var addr netip.Addr
			addr, err = netip.ParseAddr(s)
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		if err != nil {
			return nil, fmt.Errorf("invalid IP or CIDR %q in %s: %w", s, k, err)
		}
		// Clients are keyed by their IPv6 /64 (middleware.RealIP), so a
		// narrower IPv6 entry is widened to the /64 it could ever match.
		if p.Addr().Is6() && p.Bits() > 64 {
			p = netip.PrefixFrom(p.Addr(), 64)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// getSlugs parses a comma-separated list of slugs: trimmed, lower-cased,
// empties dropped.
func getSlugs(k string) []string {
	var out []string
	for _, s := range strings.Split(os.Getenv(k), ",") {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func getDuration(k string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid duration for %s: %w", k, err)
	}
	return d, nil
}
