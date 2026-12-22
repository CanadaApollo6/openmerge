package github

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	gh "github.com/google/go-github/v93/github"
)

// go-github reports an empty 200 as a nil result with no error. The driver must
// fail such a read: some callers dereference the result, and others would take
// the missing list as "no objections".
func TestDriverRejectsEmptyResponse(t *testing.T) {
	const sha = "0000000000000000000000000000000000000002"
	pullRequest := func(d *Driver) error { _, err := d.PullRequest(t.Context(), testRepo, 2); return err }
	checks := func(d *Driver) error {
		_, err := d.CheckRunsForRetry(t.Context(), testRepo, sha, []uint64{77})
		return err
	}
	for _, tc := range []struct {
		name, path string
		skip       int
		read       func(*Driver) error
	}{
		{"pull request", "/pulls/2", 0, pullRequest},
		{"pull request reread after files", "/pulls/2", 1, pullRequest},
		{"reviews", "/pulls/2/reviews", 0, pullRequest},
		{"check runs", "/check-runs", 0, checks},
		{"check suites", "/check-suites", 0, checks},
		{"workflow jobs", "/actions/runs/77/jobs", 0, checks},
		{"repositories", "/installation/repositories", 0, func(d *Driver) error { _, err := d.ListRepositories(t.Context()); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic: %v", r)
				}
			}()
			f := newAPI(t)
			f.runs[sha] = []*gh.CheckRun{{ID: new(int64(5)), Name: new("ci"), Status: new("completed"), Conclusion: new("success"), DetailsURL: new("https://github.test/" + testRepo.Path + "/actions/runs/77/job/5"), App: &gh.App{ID: new(int64(15368))}, CheckSuite: &gh.CheckSuite{ID: new(int64(9))}}}
			f.suites[sha] = []*gh.CheckSuite{{ID: new(int64(9)), Status: new("completed")}}
			skip, hit := tc.skip, false
			f.driver.client.Client().Transport.(*transport).base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, tc.path) {
					if skip == 0 {
						hit = true
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
					}
					skip--
				}
				return http.DefaultTransport.RoundTrip(r)
			})
			err := tc.read(f.driver)
			if !hit {
				t.Fatal("no request reached the empty response")
			}
			if !errors.Is(err, errEmptyResponse) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

// A dropped body must not outlive its own request: caching it would let every
// later 304 replay the empty representation.
func TestTransportDoesNotCacheEmptyResponse(t *testing.T) {
	// The split U+00A0 is whitespace to go-github, but not when read bytewise.
	bodies := []string{"", " \n", strings.Repeat(" ", 511) + "\u00a0", `{"ok":true}`}
	requests := 0
	tr := cacheTransport(t, 4, 4096, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("If-None-Match") != "" {
			t.Error("empty response was cached")
		}
		header := make(http.Header)
		header.Set("ETag", `"same"`)
		body := bodies[requests]
		requests++
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}))
	for _, want := range bodies {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/items", nil)
		must(t, err)
		res, err := tr.RoundTrip(req)
		must(t, err)
		_, err = io.ReadAll(res.Body)
		must(t, res.Body.Close())
		if empty := strings.TrimSpace(want) == ""; empty != errors.Is(err, errEmptyResponse) {
			t.Fatalf("body %q: error=%v", want, err)
		}
	}
}

// A streaming decoder stops at the end of the document, so it must not see the
// bytes that arrived before a read failed.
func TestTransportFailsTruncatedCacheableResponse(t *testing.T) {
	tr := cacheTransport(t, 4, 4096, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("ETag", `"same"`)
		body := io.MultiReader(strings.NewReader("{}"), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(body), Request: r}, nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/items", nil)
	must(t, err)
	res, err := tr.RoundTrip(req)
	must(t, err)
	var document struct{}
	if err := json.NewDecoder(res.Body).Decode(&document); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error=%v", err)
	}
	must(t, res.Body.Close())
}

func TestTransportHonorsQuotaOnEmptyResponse(t *testing.T) {
	requests := 0
	tr := cacheTransport(t, 4, 4096, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		header := make(http.Header)
		header.Set("ETag", `"same"`)
		header.Set("X-RateLimit-Remaining", "0")
		header.Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: r}, nil
	}))
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/items", nil)
		must(t, err)
		if res, err := tr.RoundTrip(req); err == nil {
			must(t, res.Body.Close())
		}
	}
	if requests != 1 {
		t.Fatalf("sent %d requests with no quota left", requests)
	}
}
