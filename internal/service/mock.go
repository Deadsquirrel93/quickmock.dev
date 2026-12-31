// Package service holds the business logic between handlers and storage.
package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Deadsquirrel93/quickmock.dev/internal/model"
	"github.com/Deadsquirrel93/quickmock.dev/internal/repository"
)

// Errors returned by the service layer. Handlers map these to HTTP status
// codes + i18n message keys; nothing else should switch on them.
var (
	ErrBodyTooLarge     = errors.New("body too large")
	ErrMockLimitReached = errors.New("mock limit reached")
	ErrNotFound         = errors.New("not found")
	ErrSpamBlocked      = errors.New("content blocked by spam filter")
	ErrPaymentBlocked   = errors.New("payment request blocked")
	ErrTokenRequired    = errors.New("admin token required")
	ErrTokenInvalid     = errors.New("admin token invalid")
	ErrTTLCapReached    = errors.New("ttl cap reached")
	ErrSlugTaken        = errors.New("slug is not available")
)

// ValidationError carries the offending field name. Handlers translate the
// field into a localized message.
type ValidationError struct {
	Field   string
	Message string // human-readable English fallback; not shown to users
}

func (e *ValidationError) Error() string { return e.Message }

// MockStore is the subset of *repository.MockRepo the service needs. It is
// the same DI seam GenerateSlug already uses via SlugChecker above, and it
// is exported because NewMockService accepts it: tests in other packages —
// handler's, in particular — need to build a MockService over an in-memory
// fake, and without that the success path of creating a mock (POST / and
// POST /templates/:slug/create) could only be exercised against a live
// Postgres, which is to say never in CI.
//
// *repository.MockRepo satisfies it, so production wiring is unchanged.
type MockStore interface {
	Create(ctx context.Context, m *model.Mock, maxPerIP int) error
	BySlug(ctx context.Context, slug string) (*model.Mock, error)
	Update(ctx context.Context, m *model.Mock) error
	DeleteBySlug(ctx context.Context, slug string) error
	SlugExists(ctx context.Context, slug string) (bool, error)
	ListBySlugs(ctx context.Context, slugs []string) ([]*model.Mock, error)
}

// MockService is the only object handlers should call to manipulate mocks.
type MockService struct {
	repo       MockStore
	logs       *repository.LogRepo
	stats      *StatsCache
	maxBody    int
	maxMocks   int
	defaultTTL time.Duration
	maxTTL     time.Duration
	spam       *SpamFilter
	// blockedSlugs are operator-blocked custom slugs (normalized).
	blockedSlugs []string
}

func NewMockService(repo MockStore, logs *repository.LogRepo, stats *StatsCache, maxBody, maxMocks int, defaultTTL, maxTTL time.Duration, spam *SpamFilter, blockedSlugs []string) *MockService {
	blocked := make([]string, len(blockedSlugs))
	for i, b := range blockedSlugs {
		blocked[i] = normalizeSlug(b)
	}
	return &MockService{
		repo:         repo,
		logs:         logs,
		stats:        stats,
		maxBody:      maxBody,
		maxMocks:     maxMocks,
		defaultTTL:   defaultTTL,
		maxTTL:       maxTTL,
		spam:         spam,
		blockedSlugs: blocked,
	}
}

// Reserved response headers we will silently drop. Two categories:
//
//  1. Transport headers — setting them confuses the HTTP stack and gains
//     nothing for the user.
//  2. Origin-affecting security headers — these only ever apply to the
//     quickmock.dev origin, never to the system the mock is mimicking, so
//     letting a mock author set them turns a mock into an attack on our
//     own users (cookie fixation, CORS abuse, weakened CSP, etc.).
var reservedHeaders = map[string]struct{}{
	// Transport
	"content-length":    {},
	"transfer-encoding": {},
	"connection":        {},
	// Cookies under quickmock.dev origin
	"set-cookie":  {},
	"set-cookie2": {},
	// Security headers we own ourselves on /m/*
	"strict-transport-security":           {},
	"public-key-pins":                     {},
	"public-key-pins-report-only":         {},
	"content-security-policy":             {},
	"content-security-policy-report-only": {},
	"x-frame-options":                     {},
	"x-content-type-options":              {},
	"referrer-policy":                     {},
	"permissions-policy":                  {},
	"clear-site-data":                     {},
	"service-worker-allowed":              {},
	// CORS — granting cross-origin reads of a mock attacker controls
	"access-control-allow-origin":      {},
	"access-control-allow-credentials": {},
	"access-control-allow-methods":     {},
	"access-control-allow-headers":     {},
	"access-control-expose-headers":    {},
	"access-control-max-age":           {},
	"cross-origin-opener-policy":       {},
	"cross-origin-embedder-policy":     {},
	"cross-origin-resource-policy":     {},
}

// IsReservedResponseHeader reports whether name is in reservedHeaders.
// Exposed so the mock router can apply the same filter on the serve path
// as defence in depth against legacy DB rows written before the filter
// was tightened.
func IsReservedResponseHeader(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	_, bad := reservedHeaders[name]
	// nginx acts on X-Accel-* from upstream (X-Accel-Redirect = internal redirect).
	return bad || strings.HasPrefix(name, "x-accel-")
}

var headerNameRegexp = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)

// pathSuffixRegexp validates the user-supplied URL label. Allowed chars are
// RFC 3986 unreserved (letters, digits, `-`, `.`, `_`, `~`) split by `/`.
// We reject leading/trailing slashes and empty segments before applying it
// — those are normalized away by normalizePathSuffix.
var pathSuffixRegexp = regexp.MustCompile(`^[A-Za-z0-9._~-]+(/[A-Za-z0-9._~-]+)*$`)

// customSlugRegexp validates a caller-chosen slug (4-48 chars) after
// normalizeSlug.
var customSlugRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,46}[a-z0-9]$`)

// reservedSlug collides with the static GET /api/mocks/by-slugs route, so a
// mock under it could never be read through /api/mocks/{id}.
const reservedSlug = "by-slugs"

func normalizeSlug(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// PathSuffixMaxLen is the documented hard limit. 255 fits practical REST
// paths with plenty of headroom (a real `/api/v2/orgs/.../users/...` is
// usually < 100 chars).
const PathSuffixMaxLen = 255

// MaxSequenceSteps caps the EXTRA sequence steps per mock (the main
// response is step 1 on top of these). The create-form UI mirrors this cap.
const MaxSequenceSteps = 10

const (
	MaxNamedVariants  = 20
	MaxResponseRules  = 20
	MaxRuleConditions = 8
	MaxMockRoutes     = 50
)

// normalizePathSuffix strips leading/trailing slashes and collapses runs.
// Returns the cleaned value plus whether anything was left.
func normalizePathSuffix(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "/")
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	return s
}

// Create validates input, applies defaults, generates a slug, and inserts.
//
// creatorIP is required so we can enforce per-IP limits and rate-limit
// future requests. It is never shown in the UI.
func (s *MockService) Create(ctx context.Context, in model.MockInput, creatorIP string) (*model.Mock, error) {
	if err := s.validate(&in); err != nil {
		return nil, err
	}

	if s.spam.Blocked(&in, creatorIP) {
		return nil, ErrSpamBlocked
	}
	if paymentRequestBlocked(&in) {
		return nil, ErrPaymentBlocked
	}

	slug := in.Slug // normalized by validate
	if slug == "" {
		var err error
		if slug, err = GenerateSlug(ctx, s.repo); err != nil {
			return nil, err
		}
	} else if slug == reservedSlug || slices.ContainsFunc(s.blockedSlugs, func(b string) bool {
		if p, ok := strings.CutSuffix(b, "*"); ok { // "prefix-*" blocks a whole slug family
			return strings.HasPrefix(slug, p)
		}
		return slug == b
	}) {
		return nil, ErrSlugTaken
	}

	ttl := in.TTL
	if ttl <= 0 {
		ttl = s.defaultTTL
	}
	expires := time.Now().Add(ttl)

	tokenPlain, tokenHash, err := GenerateAdminToken()
	if err != nil {
		return nil, fmt.Errorf("generate admin token: %w", err)
	}

	m := &model.Mock{
		Slug:               slug,
		Name:               strings.TrimSpace(in.Name),
		Method:             in.Method,
		ResponseBody:       in.ResponseBody,
		ResponseStatus:     in.ResponseStatus,
		ResponseHeaders:    cleanHeaders(in.ResponseHeaders),
		ResponseDelayMS:    in.ResponseDelayMS,
		ResponseDelayMaxMS: in.ResponseDelayMaxMS,
		ErrorRatePct:       in.ErrorRatePct,
		ErrorResponse:      in.ErrorResponse,
		SequenceSteps:      in.SequenceSteps,
		Variants:           in.Variants,
		Rules:              in.Rules,
		Routes:             in.Routes,
		ContentType:        in.ContentType,
		PathSuffix:         in.PathSuffix,
		CORSEnabled:        in.CORSEnabled,
		LogsPublic:         in.LogsPublic,
		CaptureBody:        in.CaptureBody,
		CaptureIP:          in.CaptureIP,
		ExpiresAt:          &expires,
		CreatorIP:          creatorIP,
		AdminTokenHash:     tokenHash,
	}
	if err := s.repo.Create(ctx, m, s.maxMocks); err != nil {
		if errors.Is(err, repository.ErrSlugConflict) {
			return nil, ErrSlugTaken
		}
		if errors.Is(err, repository.ErrMockLimit) {
			return nil, ErrMockLimitReached
		}
		if errors.Is(err, repository.ErrInvalidText) {
			return nil, errUnstorableText
		}
		return nil, fmt.Errorf("insert mock: %w", err)
	}
	m.AdminToken = tokenPlain
	if s.stats != nil {
		s.stats.BumpAsync(StatMocksCreated, 1)
	}
	return m, nil
}

// List returns the live mocks among slugs (card fields only, see
// repository.MockRepo.ListBySlugs) in one store round trip.
func (s *MockService) List(ctx context.Context, slugs []string) ([]*model.Mock, error) {
	return s.repo.ListBySlugs(ctx, slugs)
}

// Get returns a mock by slug. ErrNotFound for unknown or expired.
// SpamBlockedBody runs the spam filter over a rendered response body, which
// template tokens can turn into content the stored template did not contain.
func (s *MockService) SpamBlockedBody(body, creatorIP string) bool {
	return s.spam.Blocked(&model.MockInput{ResponseBody: body}, creatorIP)
}

func (s *MockService) Get(ctx context.Context, slug string) (*model.Mock, error) {
	m, err := s.repo.BySlug(ctx, slug)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, ErrNotFound
	}
	return m, err
}

// Authorize checks adminToken against m's stored hash. Every mock has one:
// the pre-token grandfather branch was dropped on 2026-09-05, after a prod
// check confirmed the last token-less mock had expired.
func Authorize(m *model.Mock, adminToken string) error {
	if adminToken == "" {
		return ErrTokenRequired
	}
	if !VerifyAdminToken(adminToken, m.AdminTokenHash) {
		return ErrTokenInvalid
	}
	return nil
}

var errUnstorableText = &ValidationError{Field: "body", Message: "text must be valid UTF-8 without NUL bytes"}

// Update applies the input to an existing mock, replacing every field.
func (s *MockService) Update(ctx context.Context, slug string, in model.MockInput, creatorIP, adminToken string) (*model.Mock, error) {
	in.Slug = "" // create-only: never validated or stored on update
	existing, err := s.Get(ctx, slug)
	if err != nil {
		return nil, err
	}
	if err := Authorize(existing, adminToken); err != nil {
		return nil, err
	}
	if err := s.validate(&in); err != nil {
		return nil, err
	}
	if s.spam.Blocked(&in, creatorIP) {
		return nil, ErrSpamBlocked
	}
	if paymentRequestBlocked(&in) {
		return nil, ErrPaymentBlocked
	}
	existing.Name = strings.TrimSpace(in.Name)
	existing.Method = in.Method
	existing.ResponseBody = in.ResponseBody
	existing.ResponseStatus = in.ResponseStatus
	existing.ResponseHeaders = cleanHeaders(in.ResponseHeaders)
	existing.ResponseDelayMS = in.ResponseDelayMS
	existing.ResponseDelayMaxMS = in.ResponseDelayMaxMS
	existing.ErrorRatePct = in.ErrorRatePct
	existing.ErrorResponse = in.ErrorResponse
	existing.SequenceSteps = in.SequenceSteps
	existing.Variants = in.Variants
	existing.Rules = in.Rules
	existing.Routes = in.Routes
	existing.ContentType = in.ContentType
	existing.PathSuffix = in.PathSuffix
	existing.CORSEnabled = in.CORSEnabled
	existing.LogsPublic = in.LogsPublic
	existing.CaptureBody = in.CaptureBody
	existing.CaptureIP = in.CaptureIP
	if in.TTL > 0 {
		t := s.capLifetime(existing, time.Now().Add(in.TTL))
		existing.ExpiresAt = &t
	}
	if err := s.repo.Update(ctx, existing); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrNotFound
		}
		if errors.Is(err, repository.ErrInvalidText) {
			return nil, errUnstorableText
		}
		return nil, err
	}
	return existing, nil
}

// capLifetime clamps a new expiry to created_at + maxTTL, the one lifetime
// ceiling both Update and Extend enforce.
func (s *MockService) capLifetime(m *model.Mock, expiry time.Time) time.Time {
	if ceiling := m.CreatedAt.Add(s.maxTTL); s.maxTTL > 0 && expiry.After(ceiling) {
		return ceiling
	}
	return expiry
}

// Extend pushes a mock's expiry one more defaultTTL into the future,
// capped at created_at + maxTTL. Returns ErrTTLCapReached without writing
// to storage if the mock is already at (or past) that cap — the caller
// keeps whatever expires_at the mock already has.
func (s *MockService) Extend(ctx context.Context, slug, adminToken string) (*model.Mock, error) {
	existing, err := s.Get(ctx, slug)
	if err != nil {
		return nil, err
	}
	if err := Authorize(existing, adminToken); err != nil {
		return nil, err
	}

	now := time.Now()
	newExpiry := s.capLifetime(existing, now.Add(s.defaultTTL))

	// A nil ExpiresAt (ancient row predating the expiry column) is treated
	// as "expires now" rather than dereferenced.
	current := now
	if existing.ExpiresAt != nil {
		current = *existing.ExpiresAt
	}
	if !newExpiry.After(current) {
		return nil, ErrTTLCapReached
	}

	existing.ExpiresAt = &newExpiry
	if err := s.repo.Update(ctx, existing); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return existing, nil
}

// Delete removes a mock and its logs.
func (s *MockService) Delete(ctx context.Context, slug, adminToken string) error {
	m, err := s.Get(ctx, slug)
	if err != nil {
		return err
	}
	if err := Authorize(m, adminToken); err != nil {
		return err
	}
	if err := s.repo.DeleteBySlug(ctx, slug); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// ClearLogs purges the request_logs for a mock and resets the counter.
func (s *MockService) ClearLogs(ctx context.Context, slug, adminToken string) error {
	m, err := s.Get(ctx, slug)
	if err != nil {
		return err
	}
	if err := Authorize(m, adminToken); err != nil {
		return err
	}
	return s.logs.Clear(ctx, m.ID)
}

// AuthorizeSlug fetches a mock by slug and checks adminToken against it,
// without mutating anything. It's the same Get-then-authorize sequence
// ClearLogs uses right above, exposed for read-only paths outside this
// file's own mutations — namely the log export handler, which needs the
// exact same token rule but isn't itself a MockService method.
func (s *MockService) AuthorizeSlug(ctx context.Context, slug, adminToken string) (*model.Mock, error) {
	m, err := s.Get(ctx, slug)
	if err != nil {
		return nil, err
	}
	if err := Authorize(m, adminToken); err != nil {
		return nil, err
	}
	return m, nil
}

func (s *MockService) validate(in *model.MockInput) error {
	in.Slug = normalizeSlug(in.Slug)
	if in.Slug != "" && !customSlugRegexp.MatchString(in.Slug) {
		return &ValidationError{Field: "slug", Message: "slug must be 4-48 characters: lowercase letters, digits and dashes, starting and ending with a letter or digit"}
	}
	if in.Method == "" {
		return &ValidationError{Field: "method", Message: "method is required"}
	}
	if !model.ValidMethod(string(in.Method)) {
		return &ValidationError{Field: "method", Message: "unknown method"}
	}
	if in.ResponseStatus == 0 {
		in.ResponseStatus = 200
	}
	if in.ResponseStatus < 100 || in.ResponseStatus > 599 {
		return &ValidationError{Field: "response_status", Message: "status out of range"}
	}
	if in.ResponseDelayMS < 0 || in.ResponseDelayMS > 30000 {
		return &ValidationError{Field: "response_delay_ms", Message: "delay out of range"}
	}
	if s.maxTTL > 0 && in.TTL > s.maxTTL {
		return &ValidationError{Field: "ttl_seconds", Message: "ttl exceeds maximum allowed"}
	}
	if len(in.ResponseBody) > s.maxBody {
		return ErrBodyTooLarge
	}
	if err := validateHeaderMap(in.ResponseHeaders, "response_headers"); err != nil {
		return err
	}
	if in.ContentType == "" {
		in.ContentType = "text/plain; charset=utf-8"
	}
	if len(in.Name) > 100 {
		in.Name = strings.ToValidUTF8(in.Name[:100], "") // the cut may split a rune
	}
	if in.PathSuffix != "" {
		in.PathSuffix = normalizePathSuffix(in.PathSuffix)
		if in.PathSuffix == "" {
			// User typed only slashes/whitespace — treat as unset.
		} else if len(in.PathSuffix) > PathSuffixMaxLen {
			return &ValidationError{Field: "path_suffix", Message: "path is too long"}
		} else if !pathSuffixRegexp.MatchString(in.PathSuffix) {
			return &ValidationError{Field: "path_suffix", Message: "path contains invalid characters"}
		}
	}
	if in.ResponseDelayMaxMS != 0 &&
		(in.ResponseDelayMaxMS < 0 || in.ResponseDelayMaxMS < in.ResponseDelayMS || in.ResponseDelayMaxMS > 30000) {
		return &ValidationError{Field: "response_delay_max_ms", Message: "delay max out of range"}
	}
	if in.ErrorRatePct < 0 || in.ErrorRatePct > 100 {
		return &ValidationError{Field: "error_rate_pct", Message: "error rate out of range"}
	}
	if in.ErrorRatePct == 0 {
		// Normalise: an alternate response without a rate is dead config.
		in.ErrorResponse = nil
	} else {
		if in.ErrorResponse == nil {
			return &ValidationError{Field: "error_response", Message: "error response required when error rate is set"}
		}
		if err := s.validateStep(in.ErrorResponse, "error_response", 500); err != nil {
			return err
		}
		if err := validateHeaderMap(in.ErrorResponse.Headers, "error_response"); err != nil {
			return err
		}
		// The error response inherits the mock's headers and content-type.
		in.ErrorResponse.Headers = nil
	}
	if len(in.SequenceSteps) > MaxSequenceSteps {
		return &ValidationError{Field: "response_sequence", Message: "too many sequence steps"}
	}
	for i := range in.SequenceSteps {
		st := &in.SequenceSteps[i]
		if err := s.validateStep(st, "response_sequence", 200); err != nil {
			return err
		}
		st.Headers = cleanHeaders(st.Headers)
		if len(st.Headers) == 0 {
			st.Headers = nil
		}
		if err := validateHeaderMap(st.Headers, "response_sequence"); err != nil {
			return err
		}
	}
	if err := s.validateResponseConfig(&in.Variants, &in.Rules, "response"); err != nil {
		return err
	}
	if len(in.Routes) > MaxMockRoutes {
		return &ValidationError{Field: "routes", Message: "too many routes"}
	}
	if len(in.Routes) > 0 {
		// A workspace route already owns the suffix below /m/<slug>. Keeping
		// the cosmetic single-mock suffix as well would produce a management
		// URL that does not correspond to any workspace route.
		in.PathSuffix = ""
	}
	seenRoutes := make(map[string]struct{}, len(in.Routes))
	for i := range in.Routes {
		route := &in.Routes[i]
		route.Method = model.Method(strings.ToUpper(string(route.Method)))
		if !model.ValidMethod(string(route.Method)) {
			return &ValidationError{Field: "routes", Message: "route has an invalid method"}
		}
		route.Path = normalizeRoutePath(route.Path)
		if !validRoutePath(route.Path) {
			return &ValidationError{Field: "routes", Message: "route has an invalid path"}
		}
		key := string(route.Method) + " " + route.Path
		if _, exists := seenRoutes[key]; exists {
			return &ValidationError{Field: "routes", Message: "duplicate route: " + key}
		}
		seenRoutes[key] = struct{}{}
		if route.ResponseStatus == 0 {
			route.ResponseStatus = 200
		}
		if route.ResponseStatus < 100 || route.ResponseStatus > 599 {
			return &ValidationError{Field: "routes", Message: "route status out of range"}
		}
		if len(route.ResponseBody) > s.maxBody {
			return ErrBodyTooLarge
		}
		if route.ContentType == "" {
			route.ContentType = "application/json"
		}
		route.ResponseHeaders = cleanHeaders(route.ResponseHeaders)
		if err := validateHeaderMap(route.ResponseHeaders, "routes"); err != nil {
			return err
		}
		if err := s.validateResponseConfig(&route.Variants, &route.Rules, "routes"); err != nil {
			return err
		}
	}
	return nil
}

var routePathRegexp = regexp.MustCompile(`^/(?:[A-Za-z0-9._~-]+|\{[A-Za-z][A-Za-z0-9_]*\})(?:/(?:[A-Za-z0-9._~-]+|\{[A-Za-z][A-Za-z0-9_]*\}))*$|^/$`)

func normalizeRoutePath(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "/"
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	if len(s) > 1 {
		s = strings.TrimSuffix(s, "/")
	}
	return s
}

func validRoutePath(path string) bool {
	return len(path) <= PathSuffixMaxLen+1 && routePathRegexp.MatchString(path)
}

func (s *MockService) validateResponseConfig(variants *[]model.NamedVariant, rules *[]model.ResponseRule, field string) error {
	if len(*variants) > MaxNamedVariants {
		return &ValidationError{Field: field, Message: "too many named variants"}
	}
	names := make(map[string]struct{}, len(*variants))
	for i := range *variants {
		v := &(*variants)[i]
		v.Name = strings.TrimSpace(v.Name)
		if !variantNameRegexp.MatchString(v.Name) {
			return &ValidationError{Field: field, Message: "invalid variant name"}
		}
		if _, exists := names[v.Name]; exists {
			return &ValidationError{Field: field, Message: "duplicate variant name"}
		}
		names[v.Name] = struct{}{}
		if v.Status == 0 {
			v.Status = 200
		}
		if v.Status < 100 || v.Status > 599 || len(v.Body) > s.maxBody {
			return &ValidationError{Field: field, Message: "invalid variant response"}
		}
		v.Headers = cleanHeaders(v.Headers)
		if err := validateHeaderMap(v.Headers, field); err != nil {
			return err
		}
	}
	if len(*rules) > MaxResponseRules {
		return &ValidationError{Field: field, Message: "too many response rules"}
	}
	for i := range *rules {
		rule := &(*rules)[i]
		rule.Name = strings.TrimSpace(rule.Name)
		if _, ok := names[rule.Variant]; !ok {
			return &ValidationError{Field: field, Message: "rule references an unknown variant"}
		}
		if len(rule.Conditions) == 0 || len(rule.Conditions) > MaxRuleConditions {
			return &ValidationError{Field: field, Message: "invalid rule condition count"}
		}
		for j := range rule.Conditions {
			c := &rule.Conditions[j]
			c.Source = strings.ToLower(strings.TrimSpace(c.Source))
			c.Operator = strings.ToLower(strings.TrimSpace(c.Operator))
			c.Key = strings.TrimSpace(c.Key)
			if !oneOf(c.Source, "method", "path", "query", "header", "body") ||
				!oneOf(c.Operator, "equals", "not_equals", "contains", "exists") {
				return &ValidationError{Field: field, Message: "invalid rule condition"}
			}
			if (c.Source == "query" || c.Source == "header" || c.Source == "body") && c.Key == "" {
				return &ValidationError{Field: field, Message: "rule condition key is required"}
			}
		}
	}
	return nil
}

var variantNameRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func oneOf(value string, allowed ...string) bool { return slices.Contains(allowed, value) }

func validateHeaderMap(headers map[string]string, field string) error {
	for name, value := range headers {
		if !headerNameRegexp.MatchString(name) {
			return &ValidationError{Field: field, Message: "invalid header name: " + name}
		}
		// RFC 9110 field-value: no CTLs except HTAB — CR/LF would smuggle headers.
		if strings.ContainsFunc(value, func(r rune) bool { return (r < ' ' && r != '\t') || r == 0x7f }) {
			return &ValidationError{Field: field, Message: "header value contains control characters: " + name}
		}
		if !SafeRedirectHeader(name, value) {
			return &ValidationError{Field: field, Message: name + " must point to a relative path (e.g. /m/abc123)"}
		}
	}
	return nil
}

// refreshRegexp accepts "30" and "0; url=/path"; clients read looser forms as
// redirects too, so anything else is rejected.
var refreshRegexp = regexp.MustCompile(`(?i)^\s*\d+(?:\.\d+)?\s*(?:[;,]\s*url\s*=\s*(\S+)\s*)?$`)

// SafeRedirectHeader applies the SafeRedirectLocation rule to the two response
// headers that redirect a client, Location and Refresh. Other headers pass.
func SafeRedirectHeader(name, value string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "location":
		return SafeRedirectLocation(value)
	case "refresh":
		m := refreshRegexp.FindStringSubmatch(value)
		return m != nil && (m[1] == "" || SafeRedirectLocation(m[1]))
	}
	return true
}

// SafeRedirectLocation reports whether raw is safe to serve as a mock's
// Location header. A mock is a trusted quickmock.dev URL to third-party
// fetchers (AI agents, CI jobs, webhook validators); an absolute Location
// turns that trust into an open redirect to any host, internal or external.
// Only a plain relative path is accepted:
//
//   - exactly one leading '/' — "//host/path" and "/\host/path" are
//     protocol-relative and backslash variants that browsers resolve to a
//     host, so they are rejected even though url.Parse alone would not
//     flag them;
//   - no scheme and no host once parsed;
//   - no control characters, DEL, or spaces, which would let the value
//     smuggle extra response headers;
//   - bounded length, to keep it a path rather than an encoded payload.
//
// Exported so the mock router can re-run the same check on the serve path
// against rows written before this validation existed (see
// IsReservedResponseHeader for the same defence-in-depth pattern).
func SafeRedirectLocation(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if b := raw[i]; b < 0x20 || b == 0x7f || b == ' ' {
			return false
		}
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, `/\`) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return u.Scheme == "" && u.Host == ""
}

// validateStep applies the shared rules for one alternate response. A zero
// status gets the variant's default (500 for the error response, 200 for a
// sequence step).
func (s *MockService) validateStep(st *model.ResponseStep, field string, defaultStatus int) error {
	if st.Status == 0 {
		st.Status = defaultStatus
	}
	if st.Status < 100 || st.Status > 599 {
		return &ValidationError{Field: field, Message: "step status out of range"}
	}
	if len(st.Body) > s.maxBody {
		return ErrBodyTooLarge
	}
	return nil
}

func cleanHeaders(h map[string]string) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if IsReservedResponseHeader(k) {
			continue
		}
		out[k] = v
	}
	return out
}
