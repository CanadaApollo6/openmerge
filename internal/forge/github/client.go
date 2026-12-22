package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/CanadaApollo6/openmerge/internal/forge"

	gh "github.com/google/go-github/v93/github"
)

// RateLimitError tells the caller when another request may be attempted. No
// request is sent during the cooldown; uncertain writes are never auto-retried.
type RateLimitError struct {
	RetryAt   time.Time
	Secondary bool
}

func (e *RateLimitError) Error() string {
	return "github rate limited until " + e.RetryAt.UTC().Format(time.RFC3339)
}

// APIError deliberately excludes response bodies, URLs, and wrapped transport
// diagnostics: GitHub or a proxy could echo credentials in any of those.
type APIError struct{ StatusCode int }

// HTTPStatusCode supports sanitized failure classification across packages.
func (e *APIError) HTTPStatusCode() int { return e.StatusCode }

func (e *APIError) Error() string {
	return fmt.Sprintf("github API request failed (HTTP %d)", e.StatusCode)
}

// requestNotSentError preserves proof that a write never reached the transport.
type requestNotSentError struct{ error }

func (e *requestNotSentError) Unwrap() error { return e.error }

var errEmptyResponse = errors.New("github returned an empty response")

func safeError(err error) error {
	if err == nil {
		return nil
	}
	var notSent *requestNotSentError
	if errors.As(err, &notSent) {
		return notSent
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, errEmptyResponse} {
		if errors.Is(err, cause) {
			return cause
		}
	}
	var rate *RateLimitError
	if errors.As(err, &rate) {
		return rate
	}
	var primary *gh.RateLimitError
	if errors.As(err, &primary) {
		return &RateLimitError{RetryAt: primary.Rate.Reset.Time}
	}
	var response *gh.ErrorResponse
	if errors.As(err, &response) && response.Response != nil {
		return &APIError{StatusCode: response.Response.StatusCode}
	}
	return errors.New("github API transport or response failed")
}

type transport struct {
	base        http.RoundTripper
	token       func(context.Context) (string, error)
	origin      *url.URL
	now         func() time.Time
	mu          sync.Mutex
	until       time.Time
	secondary   bool
	remaining   int
	reset       time.Time
	budgetKnown bool
	limit       int
	inflight    int
	spent       [6]int
	strikes     uint
	cache       *responseCache
	appIdentity bool
}

func preSendError(req *http.Request, err error) error {
	// Preserve the legacy error path for every request except opt-in reruns.
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/rerun-failed-jobs") {
		return &requestNotSentError{err}
	}
	return err
}

// Normalize contract-violating transports before cache or rate-limit body reads,
// and fail empty reads here so that the cache never stores one.
func (t *transport) roundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return res, err
	}
	if res.Body == nil {
		res.Body = http.NoBody
	}
	if req.Method == http.MethodGet && res.StatusCode == http.StatusOK {
		res.Body = &nonEmptyBody{ReadCloser: res.Body}
	}
	return res, nil
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.origin.Scheme || req.URL.Host != t.origin.Host || !strings.HasPrefix(req.URL.Path, t.origin.Path) {
		return nil, preSendError(req, errors.New("github refused credentials outside API origin"))
	}
	ticket, err := t.reserve(req.Context())
	if err != nil {
		return nil, err
	}
	defer func() { t.mu.Lock(); t.inflight--; t.mu.Unlock() }()
	token, err := t.token(req.Context())
	if err != nil {
		return nil, preSendError(req, safeError(err))
	}
	copyReq := req.Clone(req.Context())
	copyReq.Header.Set("Authorization", "Bearer "+token)
	notModified := false
	res, err := t.conditionalGET(copyReq, token, func() { notModified = true })
	if err != nil {
		return nil, safeError(err)
	}
	if notModified && ticket.charged {
		t.mu.Lock()
		if ticket.window.Equal(t.reset) {
			t.remaining++
			t.spent[ticket.class] = max(0, t.spent[ticket.class]-1)
		}
		t.mu.Unlock()
	}
	if remaining, err := strconv.Atoi(res.Header.Get("X-RateLimit-Remaining")); err == nil {
		if reset, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			t.mu.Lock()
			resetAt := time.Unix(reset, 0)
			if !t.budgetKnown || resetAt.After(t.reset) {
				t.remaining, t.reset, t.budgetKnown = max(0, remaining-t.inflight+1), resetAt, true
				t.spent = [6]int{}
			} else if resetAt.Equal(t.reset) {
				t.remaining = min(t.remaining, max(0, remaining-t.inflight+1))
			}
			if limit, err := strconv.Atoi(res.Header.Get("X-RateLimit-Limit")); err == nil && limit > 0 {
				t.limit = limit
			}
			t.mu.Unlock()
		}
	}
	exhausted := res.Header.Get("X-RateLimit-Remaining") == "0"
	limited := res.StatusCode == 429
	secondary := limited && !exhausted
	if res.StatusCode == 403 || res.StatusCode == 429 {
		prefix, readErr := io.ReadAll(io.LimitReader(res.Body, 8192))
		res.Body = &prefixBody{Reader: io.MultiReader(bytes.NewReader(prefix), res.Body), Closer: res.Body}
		if readErr != nil {
			_ = res.Body.Close()
			return nil, errors.New("github rate-limit response unreadable")
		}
		message := strings.ToLower(string(prefix))
		secondary = secondary || res.Header.Get("Retry-After") != "" && !exhausted || strings.Contains(message, "secondary rate limit") || strings.Contains(message, "abuse detection")
		limited = limited || secondary || exhausted
	}
	if limited || exhausted {
		t.mu.Lock()
		now := t.now()
		until := now.Add(time.Minute)
		if secondary {
			shift := min(t.strikes, 6)
			until = now.Add(time.Minute * time.Duration(1<<shift))
			t.strikes++
		}
		if raw := res.Header.Get("X-RateLimit-Reset"); exhausted {
			if unix, e := strconv.ParseInt(raw, 10, 64); e == nil {
				until = maxTime(until, time.Unix(unix, 0))
			}
		}
		if raw := res.Header.Get("Retry-After"); raw != "" {
			if seconds, e := strconv.ParseInt(raw, 10, 64); e == nil && seconds >= 0 && seconds <= 86400 {
				until = maxTime(until, now.Add(time.Duration(seconds)*time.Second))
			} else if date, e := http.ParseTime(raw); e == nil {
				until = maxTime(until, date)
			}
		}
		t.until = maxTime(t.until, until)
		t.secondary = secondary
		rate := &RateLimitError{RetryAt: t.until, Secondary: secondary}
		t.mu.Unlock()
		if limited {
			_ = res.Body.Close()
			return nil, rate
		}
	} else if res.StatusCode < 400 {
		t.mu.Lock()
		t.strikes = 0
		t.mu.Unlock()
	}
	// This deliberately runs after cache revalidation: a validated wire 304
	// served as a cached 200 is a successful round trip and earns progress at EOF.
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if res.Body == http.NoBody {
			forge.NotifyProgress(req.Context())
		} else {
			res.Body = &progressBody{ReadCloser: res.Body, ctx: req.Context()}
		}
	}
	return res, nil
}

// EOF, rather than headers or Close, proves that the entire response arrived.
// An early Close or any read error must never turn a hung/failed page into progress.
type progressBody struct {
	io.ReadCloser
	ctx      context.Context
	finished sync.Once
}

func (b *progressBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.finished.Do(func() {
			if err == io.EOF {
				forge.NotifyProgress(b.ctx)
			}
		})
	}
	return n, err
}

func (b *progressBody) Close() error {
	b.finished.Do(func() {})
	return b.ReadCloser.Close()
}

// nonEmptyBody turns EOF into errEmptyResponse when no JSON document arrived.
// Every GET here expects JSON, and go-github decodes a blank body as a nil result
// with no error, which reads as "no reviews" or panics.
type nonEmptyBody struct {
	io.ReadCloser
	seen bool
}

func (b *nonEmptyBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	// Printable ASCII starts every JSON document. go-github also calls Unicode
	// spaces blank, and a read can split one.
	b.seen = b.seen || bytes.ContainsFunc(p[:n], func(r rune) bool { return r > ' ' && r < utf8.RuneSelf })
	if err == io.EOF && !b.seen {
		err = errEmptyResponse
	}
	return n, err
}

type failedRead struct{ error }

func (r failedRead) Read([]byte) (int, error) { return 0, r.error }

type prefixBody struct {
	io.Reader
	io.Closer
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// BackoffUntil reserves settlement capacity for legacy callers and honors
// transport cooldowns. Missing rate headers never invent a budget.
func (d *Driver) BackoffUntil() time.Time {
	t, ok := d.client.Client().Transport.(*transport)
	if !ok {
		return time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	until := t.until
	if t.budgetKnown && t.remaining < max(100, t.settlementReserve()) && t.reset.After(t.now()) {
		until = maxTime(until, t.reset)
	}
	return until
}

// RetryAfter exposes quota deadlines without coupling workers to the adapter.
func (e *RateLimitError) RetryAfter() time.Time { return e.RetryAt }
