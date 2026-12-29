package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return NewClient(srv.URL, "secret-token")
}

func never[T any](T) bool { return false }

func TestAnUnchangedFeedIsConditional(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer secret-token" {
			t.Errorf("Authorization = %q", got)
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		fmt.Fprint(w, `{"workflow_runs":[{"id":7,"run_attempt":2,"name":"CI","head_sha":"abc","status":"in_progress","conclusion":null}]}`)
	})

	first, err := c.Runs(context.Background(), "o/r", "", never[Run])
	if err != nil || len(first.Items) != 1 || first.ETag != `"v1"` {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if r := first.Items[0]; r.ID != 7 || r.Attempt != 2 || r.Conclusion != "" {
		t.Errorf("run = %+v", r)
	}

	second, err := c.Runs(context.Background(), "o/r", first.ETag, never[Run])
	if err != nil || !second.Unchanged || second.ETag != `"v1"` {
		t.Fatalf("second = %+v, %v", second, err)
	}
}

// After downtime a read goes back until it meets something it knows, and no further.
func TestReadingStopsAtTheFirstSeenItem(t *testing.T) {
	pages := 0
	var c *Client
	c = serve(t, func(w http.ResponseWriter, r *http.Request) {
		pages++
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/activity?after=p%d>; rel="next"`, c.base, pages+1))
		fmt.Fprintf(w, `[{"id":%d}]`, 100-pages)
	})

	got, err := c.Pushes(context.Background(), "o/r", "", func(p Push) bool { return p.ID <= 97 })
	if err != nil || len(got.Items) != 3 || pages != 3 || got.Truncated {
		t.Fatalf("items %d, pages %d, truncated %v, %v", len(got.Items), pages, got.Truncated, err)
	}

	pages = 0
	got, err = c.Pushes(context.Background(), "o/r", "", never[Push])
	if err != nil || pages != maxPages || !got.Truncated {
		t.Fatalf("pages %d, truncated %v, %v", pages, got.Truncated, err)
	}
}

func TestRateLimitsSayWhenToComeBack(t *testing.T) {
	reset := time.Now().Add(10 * time.Minute).Unix()
	for name, h := range map[string]http.HandlerFunc{
		"reset": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset))
			w.WriteHeader(http.StatusForbidden)
		},
		"retry-after": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := serve(t, h).Commits(context.Background(), "o/r", "", never[Commit])
			var rl *RateLimited
			if !errors.As(err, &rl) {
				t.Fatalf("err = %v, want RateLimited", err)
			}
			if d := time.Until(rl.Until); d < 9*time.Minute || d > 11*time.Minute {
				t.Errorf("wait = %s, want about 10m", d)
			}
		})
	}
}

// A refusal is an ordinary error, and neither the token nor the body reaches the message.
func TestARefusalNamesOnlyThePath(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"private detail"}`)
	})

	_, err := c.Pulls(context.Background(), "o/r", "", never[Pull])
	var rl *RateLimited
	if err == nil || errors.As(err, &rl) {
		t.Fatalf("err = %v", err)
	}
	if s := err.Error(); strings.Contains(s, "secret-token") || strings.Contains(s, "private detail") || !strings.Contains(s, "/repos/o/r/pulls") {
		t.Errorf("message = %q", s)
	}
}

func TestTheTokenIsNotSentToAnotherHost(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<https://elsewhere.test/next>; rel="next"`)
		fmt.Fprint(w, `[{"number":1}]`)
	})

	if _, err := c.Pulls(context.Background(), "o/r", "", never[Pull]); !errors.Is(err, errForeignPage) {
		t.Fatalf("err = %v, want errForeignPage", err)
	}
}
