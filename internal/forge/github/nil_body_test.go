package github

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTransportNilBody(t *testing.T) {
	for _, cached := range []bool{false, true} {
		for _, code := range []int{http.StatusOK, http.StatusNotModified, http.StatusForbidden, http.StatusTooManyRequests} {
			t.Run(fmt.Sprintf("cache=%t/status=%d", cached, code), func(t *testing.T) {
				tr := cacheTransport(t, 4, 4096, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					header := make(http.Header)
					header.Set("ETag", `"empty"`)
					// Deliberately violate RoundTripper's non-nil Body contract.
					return &http.Response{StatusCode: code, Header: header, Request: r}, nil
				}))
				if !cached {
					tr.cache = nil
				}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/items", nil)
				must(t, err)
				res, err := tr.RoundTrip(req)
				if cached && code == http.StatusOK {
					// The cache reads the body, so the request itself fails.
					if !errors.Is(err, errEmptyResponse) || res != nil {
						t.Fatalf("empty 200: response=%v error=%v", res, err)
					}
					return
				}
				if cached && code == http.StatusNotModified {
					if err == nil || res != nil {
						t.Fatalf("uncached 304: response=%v error=%v", res, err)
					}
					return
				}
				if code == http.StatusTooManyRequests {
					var rate *RateLimitError
					if !errors.As(err, &rate) || !rate.Secondary || res != nil {
						t.Fatalf("429: response=%v error=%v", res, err)
					}
					return
				}
				must(t, err)
				if res.StatusCode != code || res.Body == nil {
					t.Fatalf("response: status=%d body=%v", res.StatusCode, res.Body)
				}
				body, err := io.ReadAll(res.Body)
				if code == http.StatusOK {
					if !errors.Is(err, errEmptyResponse) {
						t.Fatalf("empty 200: read error=%v", err)
					}
				} else {
					must(t, err)
				}
				must(t, res.Body.Close())
				if len(body) != 0 {
					t.Fatalf("body=%q", body)
				}
			})
		}
	}
}

func TestTransportNilBodyRevalidatesCachedResponse(t *testing.T) {
	tr := cacheTransport(t, 4, 4096, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("ETag", `"list"`)
		if r.Header.Get("If-None-Match") == `"list"` {
			// Deliberately violate RoundTripper's non-nil Body contract.
			return &http.Response{StatusCode: http.StatusNotModified, Header: header, Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
	}))
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/items", nil)
		must(t, err)
		res, err := tr.RoundTrip(req)
		must(t, err)
		body, err := io.ReadAll(res.Body)
		must(t, err)
		must(t, res.Body.Close())
		if res.StatusCode != http.StatusOK || string(body) != "[]" {
			t.Fatalf("status=%d body=%q", res.StatusCode, body)
		}
	}
}
