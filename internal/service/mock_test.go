package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Deadsquirrel93/quickmock.dev/internal/model"
	"github.com/Deadsquirrel93/quickmock.dev/internal/repository"
)

// testService returns a MockService good enough for validate(): only
// maxBody is read there.
func testService() *MockService {
	return NewMockService(nil, nil, nil, 1024, 10, time.Hour, 720*time.Hour, nil, nil)
}

func baseInput() model.MockInput {
	return model.MockInput{Method: model.MethodGET}
}

func TestValidateErrorRate(t *testing.T) {
	s := testService()

	t.Run("out of range", func(t *testing.T) {
		for _, pct := range []int{-1, 101} {
			in := baseInput()
			in.ErrorRatePct = pct
			in.ErrorResponse = &model.ResponseStep{Status: 503}
			if err := s.validate(&in); err == nil {
				t.Fatalf("pct=%d: want error, got nil", pct)
			}
		}
	})

	t.Run("error response required when rate set", func(t *testing.T) {
		in := baseInput()
		in.ErrorRatePct = 50
		if err := s.validate(&in); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("error response dropped when rate is 0", func(t *testing.T) {
		in := baseInput()
		in.ErrorResponse = &model.ResponseStep{Status: 503, Body: "oops"}
		if err := s.validate(&in); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if in.ErrorResponse != nil {
			t.Fatal("ErrorResponse must be normalised away when rate is 0")
		}
	})

	t.Run("error status defaults to 500", func(t *testing.T) {
		in := baseInput()
		in.ErrorRatePct = 10
		in.ErrorResponse = &model.ResponseStep{Body: "boom"}
		if err := s.validate(&in); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if in.ErrorResponse.Status != 500 {
			t.Fatalf("status = %d, want 500", in.ErrorResponse.Status)
		}
	})

	t.Run("error status out of range", func(t *testing.T) {
		in := baseInput()
		in.ErrorRatePct = 10
		in.ErrorResponse = &model.ResponseStep{Status: 99}
		if err := s.validate(&in); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("error body too large", func(t *testing.T) {
		in := baseInput()
		in.ErrorRatePct = 10
		in.ErrorResponse = &model.ResponseStep{Status: 503, Body: strings.Repeat("a", 1025)}
		if err := s.validate(&in); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("error headers ignored", func(t *testing.T) {
		in := baseInput()
		in.ErrorRatePct = 10
		in.ErrorResponse = &model.ResponseStep{
			Status:  503,
			Headers: map[string]string{"X-Ignored": "1"},
		}
		if err := s.validate(&in); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if in.ErrorResponse.Headers != nil {
			t.Fatal("error-response headers must be dropped (inherited from mock)")
		}
	})
}

func TestValidateSequence(t *testing.T) {
	s := testService()

	t.Run("too many steps", func(t *testing.T) {
		in := baseInput()
		in.SequenceSteps = make([]model.ResponseStep, MaxSequenceSteps+1)
		for i := range in.SequenceSteps {
			in.SequenceSteps[i] = model.ResponseStep{Status: 200}
		}
		if err := s.validate(&in); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("step status defaults to 200", func(t *testing.T) {
		in := baseInput()
		in.SequenceSteps = []model.ResponseStep{{Body: "x"}}
		if err := s.validate(&in); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if in.SequenceSteps[0].Status != 200 {
			t.Fatalf("status = %d, want 200", in.SequenceSteps[0].Status)
		}
	})

	t.Run("step status out of range", func(t *testing.T) {
		in := baseInput()
		in.SequenceSteps = []model.ResponseStep{{Status: 999}}
		if err := s.validate(&in); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("step body too large", func(t *testing.T) {
		in := baseInput()
		in.SequenceSteps = []model.ResponseStep{{Status: 200, Body: strings.Repeat("a", 1025)}}
		if err := s.validate(&in); err == nil {
			t.Fatal("want error, got nil")
		}
	})

	t.Run("step reserved headers stripped, custom kept", func(t *testing.T) {
		in := baseInput()
		in.SequenceSteps = []model.ResponseStep{{
			Status:  200,
			Headers: map[string]string{"Set-Cookie": "x=1", "X-Step": "two"},
		}}
		if err := s.validate(&in); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		h := in.SequenceSteps[0].Headers
		if _, ok := h["Set-Cookie"]; ok {
			t.Fatal("reserved header must be stripped from step")
		}
		if h["X-Step"] != "two" {
			t.Fatalf("custom header lost: %v", h)
		}
	})

	t.Run("step invalid header name rejected", func(t *testing.T) {
		in := baseInput()
		in.SequenceSteps = []model.ResponseStep{{
			Status:  200,
			Headers: map[string]string{"bad name": "x"},
		}}
		if err := s.validate(&in); err == nil {
			t.Fatal("want error, got nil")
		}
	})
}

func TestValidateDelayJitter(t *testing.T) {
	s := testService()

	cases := []struct {
		name    string
		min, mx int
		wantErr bool
	}{
		{"max unset is fine", 1000, 0, false},
		{"valid range", 100, 2000, false},
		{"max equals min", 100, 100, false},
		{"max below min", 1000, 500, true},
		{"max above cap", 0, 31000, true},
		{"negative max", 0, -5, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := baseInput()
			in.ResponseDelayMS = c.min
			in.ResponseDelayMaxMS = c.mx
			err := s.validate(&in)
			if c.wantErr && err == nil {
				t.Fatal("want error, got nil")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// TestAuthorizeAdminToken exercises the private Authorize() helper that
// Update/Delete/ClearLogs all delegate to right after fetching the mock.
// It is the single place the token business rule lives, so this is the
// load-bearing test for the mutation-guard behavior.
func TestAuthorizeAdminToken(t *testing.T) {
	plain, hash, err := GenerateAdminToken()
	if err != nil {
		t.Fatalf("GenerateAdminToken: %v", err)
	}

	cases := []struct {
		name  string
		mock  *model.Mock
		token string
		want  error
	}{
		{"hashless mock, empty token rejected", &model.Mock{}, "", ErrTokenRequired},
		{"hashless mock, any token rejected", &model.Mock{}, "qm_whatever", ErrTokenInvalid},
		{"hashed mock, correct token authorized", &model.Mock{AdminTokenHash: hash}, plain, nil},
		{"hashed mock, empty token rejected", &model.Mock{AdminTokenHash: hash}, "", ErrTokenRequired},
		{"hashed mock, wrong token rejected", &model.Mock{AdminTokenHash: hash}, "qm_" + strings.Repeat("a", 64), ErrTokenInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Authorize(c.mock, c.token); !errors.Is(got, c.want) {
				t.Fatalf("Authorize() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestValidateTTLCap exercises the ttl_seconds ceiling enforced in
// validate(). It is shared by Create and Update, so a single check here
// covers both callers.
func TestValidateTTLCap(t *testing.T) {
	s := NewMockService(nil, nil, nil, 1024, 10, time.Hour, 24*time.Hour, nil, nil)

	t.Run("above cap rejected", func(t *testing.T) {
		in := baseInput()
		in.TTL = 25 * time.Hour
		err := s.validate(&in)
		var verr *ValidationError
		if !errors.As(err, &verr) {
			t.Fatalf("validate() = %v, want *ValidationError", err)
		}
		if verr.Field != "ttl_seconds" {
			t.Fatalf("Field = %q, want %q", verr.Field, "ttl_seconds")
		}
	})

	t.Run("exactly at cap accepted", func(t *testing.T) {
		in := baseInput()
		in.TTL = 24 * time.Hour
		if err := s.validate(&in); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("zero TTL accepted (default applies later)", func(t *testing.T) {
		in := baseInput()
		in.TTL = 0
		if err := s.validate(&in); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// fakeMockStore is a minimal in-memory stand-in for *repository.MockRepo,
// satisfying the MockStore interface so Extend's Get -> authorize -> Update
// flow can be exercised without a live Postgres connection.
type fakeMockStore struct {
	mocks       map[string]*model.Mock
	updateCalls int
}

func newFakeMockStore(mocks ...*model.Mock) *fakeMockStore {
	m := make(map[string]*model.Mock, len(mocks))
	for _, mk := range mocks {
		m[mk.Slug] = mk
	}
	return &fakeMockStore{mocks: m}
}

func (f *fakeMockStore) Create(_ context.Context, m *model.Mock, _ int) error {
	if _, ok := f.mocks[m.Slug]; ok {
		return repository.ErrSlugConflict
	}
	f.mocks[m.Slug] = m
	return nil
}

func (f *fakeMockStore) BySlug(_ context.Context, slug string) (*model.Mock, error) {
	m, ok := f.mocks[slug]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := *m
	return &cp, nil
}

func (f *fakeMockStore) Update(_ context.Context, m *model.Mock) error {
	f.updateCalls++
	if _, ok := f.mocks[m.Slug]; !ok {
		return repository.ErrNotFound
	}
	cp := *m
	f.mocks[m.Slug] = &cp
	return nil
}

func (f *fakeMockStore) DeleteBySlug(_ context.Context, slug string) error {
	if _, ok := f.mocks[slug]; !ok {
		return repository.ErrNotFound
	}
	delete(f.mocks, slug)
	return nil
}

func (f *fakeMockStore) SlugExists(_ context.Context, slug string) (bool, error) {
	_, ok := f.mocks[slug]
	return ok, nil
}

// TestExtend covers the five branches of MockService.Extend: success,
// missing/wrong token, hitting the TTL cap, and the hashless mock.
func TestExtend(t *testing.T) {
	const defaultTTL = time.Hour
	const maxTTL = 24 * time.Hour

	plain, hash, err := GenerateAdminToken()
	if err != nil {
		t.Fatalf("GenerateAdminToken: %v", err)
	}

	t.Run("success shifts expires_at by defaultTTL", func(t *testing.T) {
		created := time.Now().Add(-time.Hour)
		expires := time.Now().Add(30 * time.Minute)
		store := newFakeMockStore(&model.Mock{
			Slug:           "abc123",
			CreatedAt:      created,
			ExpiresAt:      &expires,
			AdminTokenHash: hash,
		})
		s := &MockService{repo: store, defaultTTL: defaultTTL, maxTTL: maxTTL}

		before := time.Now()
		m, err := s.Extend(context.Background(), "abc123", plain)
		if err != nil {
			t.Fatalf("Extend() error = %v", err)
		}
		wantNotBefore := before.Add(defaultTTL)
		if m.ExpiresAt == nil || m.ExpiresAt.Before(wantNotBefore) {
			t.Fatalf("ExpiresAt = %v, want >= %v", m.ExpiresAt, wantNotBefore)
		}
		if store.updateCalls != 1 {
			t.Fatalf("updateCalls = %d, want 1", store.updateCalls)
		}
	})

	t.Run("no token on hashed mock", func(t *testing.T) {
		expires := time.Now().Add(time.Hour)
		store := newFakeMockStore(&model.Mock{
			Slug:           "abc123",
			CreatedAt:      time.Now(),
			ExpiresAt:      &expires,
			AdminTokenHash: hash,
		})
		s := &MockService{repo: store, defaultTTL: defaultTTL, maxTTL: maxTTL}

		if _, err := s.Extend(context.Background(), "abc123", ""); !errors.Is(err, ErrTokenRequired) {
			t.Fatalf("err = %v, want ErrTokenRequired", err)
		}
		if store.updateCalls != 0 {
			t.Fatalf("updateCalls = %d, want 0", store.updateCalls)
		}
	})

	t.Run("wrong token on hashed mock", func(t *testing.T) {
		expires := time.Now().Add(time.Hour)
		store := newFakeMockStore(&model.Mock{
			Slug:           "abc123",
			CreatedAt:      time.Now(),
			ExpiresAt:      &expires,
			AdminTokenHash: hash,
		})
		s := &MockService{repo: store, defaultTTL: defaultTTL, maxTTL: maxTTL}

		if _, err := s.Extend(context.Background(), "abc123", "qm_"+strings.Repeat("a", 64)); !errors.Is(err, ErrTokenInvalid) {
			t.Fatalf("err = %v, want ErrTokenInvalid", err)
		}
		if store.updateCalls != 0 {
			t.Fatalf("updateCalls = %d, want 0", store.updateCalls)
		}
	})

	t.Run("mock at the TTL cap", func(t *testing.T) {
		created := time.Now().Add(-maxTTL)
		expires := created.Add(maxTTL) // exactly at the cap already
		store := newFakeMockStore(&model.Mock{
			Slug:           "capped",
			CreatedAt:      created,
			ExpiresAt:      &expires,
			AdminTokenHash: hash,
		})
		s := &MockService{repo: store, defaultTTL: defaultTTL, maxTTL: maxTTL}

		_, err := s.Extend(context.Background(), "capped", plain)
		if !errors.Is(err, ErrTTLCapReached) {
			t.Fatalf("err = %v, want ErrTTLCapReached", err)
		}
		if store.updateCalls != 0 {
			t.Fatalf("updateCalls = %d, want 0 (no write at the cap)", store.updateCalls)
		}
		got, _ := store.BySlug(context.Background(), "capped")
		if !got.ExpiresAt.Equal(expires) {
			t.Fatalf("ExpiresAt changed: got %v, want %v", got.ExpiresAt, expires)
		}
	})

	t.Run("hashless mock is not extendable", func(t *testing.T) {
		expires := time.Now().Add(time.Minute)
		store := newFakeMockStore(&model.Mock{
			Slug:      "hashless",
			CreatedAt: time.Now(),
			ExpiresAt: &expires,
			// AdminTokenHash left empty: no longer a free pass.
		})
		s := &MockService{repo: store, defaultTTL: defaultTTL, maxTTL: maxTTL}

		if _, err := s.Extend(context.Background(), "hashless", ""); !errors.Is(err, ErrTokenRequired) {
			t.Fatalf("Extend() error = %v, want %v", err, ErrTokenRequired)
		}
	})
}

// TestAuthorizeSlug exercises the Get+authorize combo that read-only paths
// outside the CRUD mutations (like the log export handler) use to reach the
// same token rule as Update/Extend/Delete/ClearLogs without duplicating it.
func TestAuthorizeSlug(t *testing.T) {
	plain, hash, err := GenerateAdminToken()
	if err != nil {
		t.Fatalf("GenerateAdminToken: %v", err)
	}

	t.Run("unknown slug", func(t *testing.T) {
		s := &MockService{repo: newFakeMockStore()}
		if _, err := s.AuthorizeSlug(context.Background(), "missing", ""); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("no token on hashed mock", func(t *testing.T) {
		store := newFakeMockStore(&model.Mock{Slug: "abc123", AdminTokenHash: hash})
		s := &MockService{repo: store}
		if _, err := s.AuthorizeSlug(context.Background(), "abc123", ""); !errors.Is(err, ErrTokenRequired) {
			t.Fatalf("err = %v, want ErrTokenRequired", err)
		}
	})

	t.Run("wrong token on hashed mock", func(t *testing.T) {
		store := newFakeMockStore(&model.Mock{Slug: "abc123", AdminTokenHash: hash})
		s := &MockService{repo: store}
		if _, err := s.AuthorizeSlug(context.Background(), "abc123", "qm_"+strings.Repeat("a", 64)); !errors.Is(err, ErrTokenInvalid) {
			t.Fatalf("err = %v, want ErrTokenInvalid", err)
		}
	})

	t.Run("correct token on hashed mock", func(t *testing.T) {
		store := newFakeMockStore(&model.Mock{Slug: "abc123", AdminTokenHash: hash})
		s := &MockService{repo: store}
		m, err := s.AuthorizeSlug(context.Background(), "abc123", plain)
		if err != nil {
			t.Fatalf("AuthorizeSlug() error = %v", err)
		}
		if m.Slug != "abc123" {
			t.Fatalf("Slug = %q, want abc123", m.Slug)
		}
	})

	t.Run("hashless mock, empty token rejected", func(t *testing.T) {
		store := newFakeMockStore(&model.Mock{Slug: "hashless"})
		s := &MockService{repo: store}
		_, err := s.AuthorizeSlug(context.Background(), "hashless", "")
		if !errors.Is(err, ErrTokenRequired) {
			t.Fatalf("AuthorizeSlug() error = %v, want %v", err, ErrTokenRequired)
		}
	})
}

func TestCORSHeadersStayReserved(t *testing.T) {
	// The cors_enabled toggle must NOT loosen the blacklist on user-supplied
	// CORS headers — those stay server-owned only.
	for _, h := range []string{
		"Access-Control-Allow-Origin",
		"access-control-allow-credentials",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
	} {
		if !IsReservedResponseHeader(h) {
			t.Fatalf("%s must stay reserved for user input", h)
		}
	}
}

func TestOriginAffectingHeadersStayReserved(t *testing.T) {
	for _, h := range []string{"Service-Worker-Allowed", "service-worker-allowed",
		"X-Accel-Redirect", "x-accel-limit-rate", " X-ACCEL-Expires "} {
		if !IsReservedResponseHeader(h) {
			t.Fatalf("%s must stay reserved for user input", h)
		}
	}
}

func TestSafeRedirectLocation(t *testing.T) {
	for _, value := range []string{"/m/abc123", "/a/b?x=1", "/"} {
		if !SafeRedirectLocation(value) {
			t.Errorf("relative Location %q rejected", value)
		}
	}
	for _, value := range []string{
		"//evil.com",
		`/\evil.com`,
		"http://evil.com",
		"https://evil.com",
		"HTTP://EVIL.COM",
		"gopher://x",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"/x\r\nSet-Cookie: a=b",
		"/" + strings.Repeat("a", 2048),
	} {
		if SafeRedirectLocation(value) {
			t.Errorf("unsafe Location %q accepted", value)
		}
	}
}

func TestValidateLocationScheme(t *testing.T) {
	s := testService()
	in := baseInput()
	in.ResponseHeaders = map[string]string{"Location": "/relative/path"}
	if err := s.validate(&in); err != nil {
		t.Errorf("relative Location rejected: %v", err)
	}
	for _, value := range []string{"https://example.com/next", "HTTP://example.com", "//evil.com"} {
		in := baseInput()
		in.ResponseHeaders = map[string]string{"Location": value}
		if err := s.validate(&in); err == nil {
			t.Errorf("absolute Location %q accepted", value)
		}
	}
}

// A Refresh header redirects like Location does, so it was a way around the
// relative-only rule (used on prod for internal addresses, 2026-12-25).
func TestValidateRefreshTarget(t *testing.T) {
	s := testService()
	for _, value := range []string{"30", "0; url=/m/abc123", "5;URL=/next?x=1", "1.5, url=/a"} {
		in := baseInput()
		in.ResponseHeaders = map[string]string{"Refresh": value}
		if err := s.validate(&in); err != nil {
			t.Errorf("Refresh %q rejected: %v", value, err)
		}
	}
	for _, value := range []string{
		"0; url=http://2852039166/latest/",
		"0;url=https://example.com/",
		"0; URL='https://example.com/'",
		"0, url=//evil.com",
		"0 url=https://example.com/",
		"0; https://example.com/",
		"0; url = https://example.com/",
		"https://example.com/",
	} {
		in := baseInput()
		in.Variants = []model.NamedVariant{{Name: "v1", Status: 200, Headers: map[string]string{"refresh": value}}}
		if err := s.validate(&in); err == nil {
			t.Errorf("Refresh %q accepted", value)
		}
	}
}

// TestValidateLocationRejectedAtEveryHeaderSite is the regression test for
// the actual vulnerability: Location was only checked in in.ResponseHeaders,
// so the same absolute value placed on a named variant, a route, a route's
// nested variant, a sequence step, or the error response sailed through
// unvalidated. All five must reject it the same way.
func TestValidateLocationRejectedAtEveryHeaderSite(t *testing.T) {
	s := testService()
	const unsafe = "https://evil.com"

	sites := []struct {
		name  string
		setup func(in *model.MockInput)
	}{
		{
			name: "response headers",
			setup: func(in *model.MockInput) {
				in.ResponseHeaders = map[string]string{"Location": unsafe}
			},
		},
		{
			name: "named variant",
			setup: func(in *model.MockInput) {
				in.Variants = []model.NamedVariant{{
					Name:    "v1",
					Status:  200,
					Headers: map[string]string{"Location": unsafe},
				}}
			},
		},
		{
			name: "route",
			setup: func(in *model.MockInput) {
				in.Routes = []model.MockRoute{{
					Method:          model.MethodGET,
					Path:            "/x",
					ResponseHeaders: map[string]string{"Location": unsafe},
				}}
			},
		},
		{
			name: "nested route variant",
			setup: func(in *model.MockInput) {
				in.Routes = []model.MockRoute{{
					Method: model.MethodGET,
					Path:   "/x",
					Variants: []model.NamedVariant{{
						Name:    "v1",
						Status:  200,
						Headers: map[string]string{"Location": unsafe},
					}},
				}}
			},
		},
		{
			name: "sequence step",
			setup: func(in *model.MockInput) {
				in.SequenceSteps = []model.ResponseStep{{
					Status:  200,
					Headers: map[string]string{"Location": unsafe},
				}}
			},
		},
		{
			name: "error response",
			setup: func(in *model.MockInput) {
				in.ErrorRatePct = 10
				in.ErrorResponse = &model.ResponseStep{
					Status:  503,
					Headers: map[string]string{"Location": unsafe},
				}
			},
		},
	}

	for _, site := range sites {
		t.Run(site.name, func(t *testing.T) {
			in := baseInput()
			site.setup(&in)
			if err := s.validate(&in); err == nil {
				t.Fatalf("absolute Location accepted at %s", site.name)
			}
		})
	}
}

// TestValidateHeaderValueControlChars is the regression test for header
// smuggling: a CR/LF in a header value ("ok\r\nLocation: http://...") was
// stored as-is. net/http folds it to spaces on the wire, but the value must be
// rejected at create time, at every header site, like an absolute Location.
func TestValidateHeaderValueControlChars(t *testing.T) {
	s := testService()

	sites := map[string]func(in *model.MockInput, h map[string]string){
		"response headers": func(in *model.MockInput, h map[string]string) { in.ResponseHeaders = h },
		"named variant": func(in *model.MockInput, h map[string]string) {
			in.Variants = []model.NamedVariant{{Name: "v1", Status: 200, Headers: h}}
		},
		"route": func(in *model.MockInput, h map[string]string) {
			in.Routes = []model.MockRoute{{Method: model.MethodGET, Path: "/x", ResponseHeaders: h}}
		},
		"nested route variant": func(in *model.MockInput, h map[string]string) {
			in.Routes = []model.MockRoute{{Method: model.MethodGET, Path: "/x",
				Variants: []model.NamedVariant{{Name: "v1", Status: 200, Headers: h}}}}
		},
		"sequence step": func(in *model.MockInput, h map[string]string) {
			in.SequenceSteps = []model.ResponseStep{{Status: 200, Headers: h}}
		},
		"error response": func(in *model.MockInput, h map[string]string) {
			in.ErrorRatePct = 10
			in.ErrorResponse = &model.ResponseStep{Status: 503, Headers: h}
		},
	}
	bad := []string{"ok\r\nLocation: http://127.0.0.1/", "a\nb", "a\rb", "a\x00b", "a\x1bb", "a\x7fb"}
	good := []string{"plain", "a\tb", "Привет, 世界", "text/x-component"}

	for name, set := range sites {
		for _, v := range bad {
			t.Run(name+"/reject "+strconv.Quote(v), func(t *testing.T) {
				in := baseInput()
				set(&in, map[string]string{"X-Test": v})
				if err := s.validate(&in); err == nil {
					t.Fatalf("control character accepted: %q", v)
				}
			})
		}
		for _, v := range good {
			t.Run(name+"/accept "+strconv.Quote(v), func(t *testing.T) {
				in := baseInput()
				set(&in, map[string]string{"X-Test": v})
				if err := s.validate(&in); err != nil {
					t.Fatalf("valid value %q rejected: %v", v, err)
				}
			})
		}
	}
}

func customSlugService(store MockStore, blocked ...string) *MockService {
	return NewMockService(store, nil, nil, 1024, 10, time.Hour, 720*time.Hour, nil, blocked)
}

func TestCreateCustomSlug(t *testing.T) {
	ctx := context.Background()

	t.Run("used verbatim", func(t *testing.T) {
		store := newFakeMockStore()
		m, err := customSlugService(store).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: "my-api"}, "")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		if m.Slug != "my-api" {
			t.Fatalf("Slug = %q, want my-api", m.Slug)
		}
		if _, err := store.BySlug(ctx, "my-api"); err != nil {
			t.Fatalf("mock not stored under custom slug: %v", err)
		}
	})

	for _, c := range []struct{ name, in, want string }{
		{"uppercase lowered", "My-API", "my-api"},
		{"whitespace trimmed", "  my-api\t", "my-api"},
		{"double dash inside is valid", "a--b", "a--b"},
		{"min length 4", "ab12", "ab12"},
		{"max length 48", strings.Repeat("a", 48), strings.Repeat("a", 48)},
		{"digits only", "1234", "1234"},
	} {
		t.Run("normalized/"+c.name, func(t *testing.T) {
			m, err := customSlugService(newFakeMockStore()).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: c.in}, "")
			if err != nil {
				t.Fatalf("Create(%q) error = %v", c.in, err)
			}
			if m.Slug != c.want {
				t.Fatalf("Slug = %q, want %q", m.Slug, c.want)
			}
		})
	}

	for _, c := range []struct{ name, in string }{
		{"too short", "abc"},
		{"too long", strings.Repeat("a", 49)},
		{"leading dash", "-abcd"},
		{"trailing dash", "abcd-"},
		{"underscore", "my_api"},
		{"dot", "my.api"},
		{"slash", "my/api"},
		{"non-ascii", "моки-api"},
		{"space inside", "my api"},
		{"dashes only", "----"},
	} {
		t.Run("invalid/"+c.name, func(t *testing.T) {
			store := newFakeMockStore()
			_, err := customSlugService(store).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: c.in}, "")
			var verr *ValidationError
			if !errors.As(err, &verr) || verr.Field != "slug" {
				t.Fatalf("Create(%q) error = %v, want *ValidationError on slug", c.in, err)
			}
			if len(store.mocks) != 0 {
				t.Fatalf("invalid slug must not reach the store")
			}
		})
	}

	t.Run("reserved", func(t *testing.T) {
		for _, in := range []string{"by-slugs", "BY-SLUGS"} {
			store := newFakeMockStore()
			if _, err := customSlugService(store).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: in}, ""); !errors.Is(err, ErrSlugTaken) {
				t.Fatalf("Create(%q) error = %v, want ErrSlugTaken", in, err)
			}
			if len(store.mocks) != 0 {
				t.Fatalf("reserved slug must not reach the store")
			}
		}
	})

	t.Run("operator-blocked", func(t *testing.T) {
		s := customSlugService(newFakeMockStore(), "bad-mock", "other-one")
		for _, in := range []string{"bad-mock", "BAD-MOCK", " other-one "} {
			if _, err := s.Create(ctx, model.MockInput{Method: model.MethodGET, Slug: in}, ""); !errors.Is(err, ErrSlugTaken) {
				t.Fatalf("Create(%q) error = %v, want ErrSlugTaken", in, err)
			}
		}
		if _, err := s.Create(ctx, model.MockInput{Method: model.MethodGET, Slug: "fine-slug"}, ""); err != nil {
			t.Fatalf("unblocked slug rejected: %v", err)
		}
	})

	t.Run("operator-blocked prefix", func(t *testing.T) {
		s := customSlugService(newFakeMockStore(), "Recessive-*")
		for _, in := range []string{"recessive-kura-js-d256f1a0", "RECESSIVE-pipo-cors"} {
			if _, err := s.Create(ctx, model.MockInput{Method: model.MethodGET, Slug: in}, ""); !errors.Is(err, ErrSlugTaken) {
				t.Fatalf("Create(%q) error = %v, want ErrSlugTaken", in, err)
			}
		}
		for _, in := range []string{"recessive", "my-recessive-mock", "recessivex"} {
			if _, err := s.Create(ctx, model.MockInput{Method: model.MethodGET, Slug: in}, ""); err != nil {
				t.Fatalf("Create(%q) rejected: %v", in, err)
			}
		}
	})

	t.Run("held by a live mock", func(t *testing.T) {
		store := newFakeMockStore(&model.Mock{Slug: "taken-slug"})
		_, err := customSlugService(store).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: "taken-slug"}, "")
		if !errors.Is(err, ErrSlugTaken) {
			t.Fatalf("error = %v, want ErrSlugTaken", err)
		}
	})

	t.Run("repo conflict wrapped still maps", func(t *testing.T) {
		store := &conflictStore{fakeMockStore: newFakeMockStore(), err: fmt.Errorf("tx: %w", repository.ErrSlugConflict)}
		_, err := customSlugService(store).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: "racy-slug"}, "")
		if !errors.Is(err, ErrSlugTaken) {
			t.Fatalf("error = %v, want ErrSlugTaken", err)
		}
	})

	t.Run("other repo errors are not slug_taken", func(t *testing.T) {
		boom := errors.New("db down")
		store := &conflictStore{fakeMockStore: newFakeMockStore(), err: boom}
		_, err := customSlugService(store).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: "some-slug"}, "")
		if errors.Is(err, ErrSlugTaken) || !errors.Is(err, boom) {
			t.Fatalf("error = %v, want wrapped db error", err)
		}
	})

	t.Run("empty slug generates one", func(t *testing.T) {
		for _, in := range []string{"", "   "} {
			m, err := customSlugService(newFakeMockStore()).Create(ctx, model.MockInput{Method: model.MethodGET, Slug: in}, "")
			if err != nil {
				t.Fatalf("Create(%q) error = %v", in, err)
			}
			if len(m.Slug) != 12 {
				t.Fatalf("generated slug %q, want 12 chars", m.Slug)
			}
		}
	})
}

// conflictStore makes Create fail with err, as the repo would on a lost race.
type conflictStore struct {
	*fakeMockStore
	err error
}

func (c *conflictStore) Create(context.Context, *model.Mock, int) error { return c.err }

func TestUpdateIgnoresSlug(t *testing.T) {
	plain, hash, err := GenerateAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	store := newFakeMockStore(&model.Mock{Slug: "orig-slug", AdminTokenHash: hash})
	s := customSlugService(store)
	m, err := s.Update(context.Background(), "orig-slug", model.MockInput{Method: model.MethodGET, Slug: "new-slug"}, "", plain)
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if m.Slug != "orig-slug" {
		t.Fatalf("Slug = %q, want orig-slug", m.Slug)
	}
	if _, ok := store.mocks["new-slug"]; ok {
		t.Fatal("Update must not create a mock under the new slug")
	}
}

// The slug is create-only, so Update must not even validate it: a client
// that echoes back whatever it holds in the slug field still updates.
func TestUpdateIgnoresMalformedSlug(t *testing.T) {
	plain, hash, err := GenerateAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	store := newFakeMockStore(&model.Mock{Slug: "orig-slug", AdminTokenHash: hash})
	s := customSlugService(store)
	for _, bad := range []string{"no_good", "x", "Has Spaces", "by-slugs"} {
		m, err := s.Update(context.Background(), "orig-slug", model.MockInput{Method: model.MethodGET, Slug: bad}, "", plain)
		if err != nil {
			t.Fatalf("Update(slug=%q) error = %v, want nil", bad, err)
		}
		if m.Slug != "orig-slug" {
			t.Fatalf("Update(slug=%q): Slug = %q, want orig-slug", bad, m.Slug)
		}
	}
}

func (f *fakeMockStore) ListBySlugs(_ context.Context, slugs []string) ([]*model.Mock, error) {
	var out []*model.Mock
	for _, s := range slugs {
		if m, ok := f.mocks[s]; ok {
			cp := *m
			out = append(out, &cp)
		}
	}
	return out, nil
}

// PUT with ttl_seconds must respect the same created_at + maxTTL ceiling
// Extend does, or re-saving a mock every month keeps it alive forever.
func TestUpdateTTLRespectsLifetimeCap(t *testing.T) {
	const maxTTL = 30 * 24 * time.Hour
	plain, hash, err := GenerateAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		age     time.Duration
		ttl     time.Duration
		wantExp func(created time.Time) time.Time
	}{
		{"within the cap uses now+ttl", time.Hour, 24 * time.Hour,
			func(time.Time) time.Time { return time.Now().Add(24 * time.Hour) }},
		{"past the cap is clamped", 20 * 24 * time.Hour, maxTTL,
			func(created time.Time) time.Time { return created.Add(maxTTL) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := time.Now().Add(-tc.age)
			expires := time.Now().Add(time.Hour)
			store := newFakeMockStore(&model.Mock{Slug: "abc123", CreatedAt: created, ExpiresAt: &expires, AdminTokenHash: hash})
			s := &MockService{repo: store, defaultTTL: time.Hour, maxTTL: maxTTL, maxBody: 1024}
			m, err := s.Update(context.Background(), "abc123", model.MockInput{Method: model.MethodGET, TTL: tc.ttl}, "", plain)
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.wantExp(created); m.ExpiresAt == nil || m.ExpiresAt.Sub(want).Abs() > time.Minute {
				t.Fatalf("ExpiresAt = %v, want ~%v", m.ExpiresAt, want)
			}
		})
	}
}

// invalidTextStore fails writes the way MockRepo does when Postgres cannot
// store the text (a NUL byte, invalid UTF-8).
type invalidTextStore struct{ *fakeMockStore }

func (invalidTextStore) Create(context.Context, *model.Mock, int) error {
	return repository.ErrInvalidText
}
func (invalidTextStore) Update(context.Context, *model.Mock) error { return repository.ErrInvalidText }

func TestUnstorableTextIsAValidationError(t *testing.T) {
	plain, hash, err := GenerateAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	s := customSlugService(invalidTextStore{newFakeMockStore(&model.Mock{Slug: "orig-slug", AdminTokenHash: hash})})
	in := model.MockInput{Method: model.MethodGET, ResponseBody: "\x89PNG\x00"}

	_, createErr := s.Create(context.Background(), in, "")
	_, updateErr := s.Update(context.Background(), "orig-slug", in, "", plain)
	for op, err := range map[string]error{"Create": createErr, "Update": updateErr} {
		var v *ValidationError
		if !errors.As(err, &v) {
			t.Errorf("%s error = %v, want *ValidationError", op, err)
		}
	}
}

func TestLongNameIsCutOnARuneBoundary(t *testing.T) {
	m, err := customSlugService(newFakeMockStore()).Create(context.Background(),
		model.MockInput{Method: model.MethodGET, Name: "a" + strings.Repeat("я", 60)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "a" + strings.Repeat("я", 49); m.Name != want {
		t.Errorf("Name = %q, want %q", m.Name, want)
	}
}
