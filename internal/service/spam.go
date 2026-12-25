package service

import (
	_ "embed"
	"encoding/hex"
	"fmt"
	"html"
	"log/slog"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Deadsquirrel93/quickmock.dev/internal/model"
)

//go:embed spam_defaults.txt
var spamDefaults string

// SpamPatternsOff is the QUICKMOCK_SPAM_PATTERNS_FILE value that disables
// the filter entirely.
const SpamPatternsOff = "off"

// SpamFilter blocks mock create/update when user-controlled content matches
// a known spam pattern (M4.4). Patterns are RE2 — linear-time matching, so
// user input can never ReDoS the service. A nil *SpamFilter is a no-op.
type SpamFilter struct {
	patterns []*regexp.Regexp
	allow    []netip.Prefix
	logger   *slog.Logger
}

// LoadSpamPatterns resolves the pattern list for a
// QUICKMOCK_SPAM_PATTERNS_FILE value: "off" → nil (disabled), "" → embedded
// defaults, anything else → that file (one regex per line, # comments).
func LoadSpamPatterns(path string) ([]string, error) {
	switch path {
	case SpamPatternsOff:
		return nil, nil
	case "":
		return parseSpamPatterns(spamDefaults), nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("spam patterns file: %w", err)
	}
	return parseSpamPatterns(string(b)), nil
}

func parseSpamPatterns(raw string) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// NewSpamFilter compiles patterns; an invalid one is a hard error — fail
// fast at startup. allowIPs is parsed by config.
func NewSpamFilter(patterns []string, allowIPs []netip.Prefix, logger *slog.Logger) (*SpamFilter, error) {
	f := &SpamFilter{allow: allowIPs, logger: logger}
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("spam pattern %q: %w", p, err)
		}
		f.patterns = append(f.patterns, re)
	}
	return f, nil
}

func (f *SpamFilter) allowed(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && slices.ContainsFunc(f.allow, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// contentFields collects every user-controlled text field the spam filter
// (and the payment-request rule) scan: name, body, path suffix, header
// values, the error response's body and header values, sequence steps, named
// variants, and routes — including each route's nested variants.
func contentFields(in *model.MockInput) []string {
	fields := make([]string, 0, 8)
	fields = append(fields, in.Name, in.ResponseBody, in.PathSuffix)
	for _, v := range in.ResponseHeaders {
		fields = append(fields, v)
	}
	if in.ErrorResponse != nil {
		fields = append(fields, in.ErrorResponse.Body)
		for _, v := range in.ErrorResponse.Headers {
			fields = append(fields, v)
		}
	}
	for _, st := range in.SequenceSteps {
		fields = append(fields, st.Body)
		for _, v := range st.Headers {
			fields = append(fields, v)
		}
	}
	var appendConfig func([]model.NamedVariant, []model.MockRoute)
	appendConfig = func(variants []model.NamedVariant, routes []model.MockRoute) {
		for _, variant := range variants {
			fields = append(fields, variant.Body)
			for _, value := range variant.Headers {
				fields = append(fields, value)
			}
		}
		for _, route := range routes {
			fields = append(fields, route.Name, route.Path, route.ResponseBody)
			for _, value := range route.ResponseHeaders {
				fields = append(fields, value)
			}
			appendConfig(route.Variants, nil)
		}
	}
	appendConfig(in.Variants, in.Routes)
	return fields
}

// Blocked reports whether any user-controlled field of in matches a spam
// pattern. Allowlisted creator IPs always pass (the false-positive escape
// hatch from the backlog AC).
func (f *SpamFilter) Blocked(in *model.MockInput, creatorIP string) bool {
	if f == nil || len(f.patterns) == 0 {
		return false
	}
	if creatorIP != "" && f.allowed(creatorIP) {
		return false
	}
	fields := contentFields(in)
	for _, s := range fields {
		if d := decodeEscapes(s); d != s {
			fields = append(fields, d)
		}
	}
	for i, re := range f.patterns {
		for _, s := range fields {
			if s != "" && re.MatchString(s) {
				f.logger.Warn("spam filter blocked mock",
					slog.Int("pattern", i),
					slog.String("ip", creatorIP))
				return true
			}
		}
	}
	return false
}

var escapeSeq = regexp.MustCompile(`%[0-9A-Fa-f]{2}|\\u[0-9A-Fa-f]{4}|\\/`)

// decodeEscapes undoes percent-encoding, JSON string escapes (\/, \uXXXX) and
// HTML entities, up to three layers, so an encoded payload such as "%2f%2f169.254.169.254"
// or "https:\/\/" meets the same patterns as the plain one. Invalid escapes
// are skipped rather than aborting the whole string (unlike url.PathUnescape).
func decodeEscapes(s string) string {
	for range 3 {
		d := escapeSeq.ReplaceAllStringFunc(s, func(e string) string {
			switch {
			case e == `\/`:
				return "/"
			case e[0] == '%':
				b, _ := hex.DecodeString(e[1:]) // the regexp guarantees hex digits
				return string(b)
			default:
				r, _ := strconv.ParseUint(e[2:], 16, 32)
				return string(rune(r))
			}
		})
		d = html.UnescapeString(d)
		if d == s {
			break
		}
		s = d
	}
	return s
}
