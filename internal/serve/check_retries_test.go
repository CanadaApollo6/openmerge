package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/CanadaApollo6/openmerge/internal/forge"
	"github.com/CanadaApollo6/openmerge/internal/queue"
)

func TestCheckRetryStatusIncludesPassedFlakyIdentity(t *testing.T) {
	got := checkRetryStatus(&queue.CheckRetryState{
		Dispatched: true,
		RerunState: "passed",
		FailedRuns: []queue.CheckRun{{WorkflowRunID: 700, WorkflowRunURL: "https://github.test/acme/project/actions/runs/700", URL: "https://github.test/acme/project/actions/runs/700/job/701", ID: 7, Attempt: 1, Name: "ci", Source: "app:ci", State: "failure"}},
	})
	for _, want := range []string{"check retry passed", "1 flaky original", "ci/app:ci#7.1", "workflow=700", "https://github.test/acme/project/actions/runs/700", "/job/701"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status=%q missing %q", got, want)
		}
	}
}

func TestChainSummaryRootAndMixedWorkerFailure(t *testing.T) {
	testSynctest(t, func(t *testing.T) {
		s, w, f, _ := fixture(t, repositoryConfig+"    speculation:\n      max_depth: 4\n")
		f.AddComment(repo, 1, "writer", "@openmerge queue")
		must(t, s.cycle(t.Context(), w))
		assertSummary := func(want string) {
			t.Helper()
			statuses := f.Statuses(repo, 1)
			if len(statuses) == 0 {
				t.Fatal("missing PR status")
			}
			for _, status := range statuses {
				if status.State != forge.Testing || !strings.HasPrefix(status.Summary, want+"\n\nCurrent state: Waiting for CI on batch b1") || !strings.Contains(status.Summary, "\n\nQueue: window: 4; batch size: 1; p̂: n/a (0 samples); chain: b1(testing); gate: checks") {
					t.Fatalf("status=%+v, want testing with summary %q", status, want)
				}
			}
		}
		assertSummary("Batch b1; chain position 1; 0 batches ahead")
		state, _, err := s.store.Load(t.Context(), w.id)
		must(t, err)
		b := state.Active
		_, err = s.store.Append(t.Context(), w.id, []queue.Event{
			queue.ChecksObserved{BatchID: b.ID, TestedSHA: b.TestedSHA, Terminal: true, Timeout: b.CheckRetry.Timeout, OriginalDeadline: b.CheckRetry.OriginalDeadline, Runs: []queue.CheckRun{{ID: 1, Attempt: 1, Name: "ci", Source: "app:ci", State: "failure"}}},
			queue.ChecksCompleted{TestedSHA: b.TestedSHA, Success: false},
		}, "")
		must(t, err)
		must(t, s.report(t.Context(), w))
		assertSummary("Batch b1; chain position 1; 0 batches ahead; provisional failure: checks-failed")
		for _, summary := range f.Statuses(repo, 1) {
			for _, want := range []string{"CI run ledger:", "ci/app:ci#1.1=failure"} {
				if !strings.Contains(summary.Summary, want) {
					t.Fatalf("missing %q in %s", want, summary.Summary)
				}
			}
		}
	})
}

func TestCheckDequeueCommentsIdentifyTheFailedAdmission(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			config := repositoryConfig
			if retry {
				config += "    checks: {retry_failed: 1}\n"
			}
			s, w, f, _ := fixture(t, config)
			const job = "https://github.test/owner/repo/actions/runs/100/job/101"
			f.OnTestRef(func(sha string, _ []int) {
				f.SetCheckRuns(repo, sha, []forge.CheckRun{
					{ID: 100, Name: "advisory", State: forge.Failure},
					{ID: 101, Name: "ci", State: forge.Failure, URL: job},
				})
			})
			for i := 1; i <= 2; i++ {
				f.AddComment(repo, 1, "writer", "@openmerge queue")
				must(t, s.cycle(t.Context(), w))
				state, _, err := s.store.Load(t.Context(), w.id)
				must(t, err)
				if len(state.Entries) != 0 {
					t.Fatalf("failed PR still queued: %+v", state.Entries)
				}
				s, err = New(t.Context(), s.store, []Target{w.Target}, s.options)
				must(t, err)
				w = s.queues[0]
				must(t, s.cycle(t.Context(), w))
				var notices []string
				for _, c := range f.CommentRecords(repo, 1) {
					if strings.HasPrefix(c.Body, "Dequeued") {
						notices = append(notices, c.Body)
					}
				}
				if len(notices) != i {
					t.Fatalf("after %d failures got comments %v", i, f.Comments(repo, 1))
				}
				body := notices[i-1]
				if !strings.Contains(body, fmt.Sprintf("batch b%d", i)) || !strings.Contains(body, "ci") || strings.Contains(body, "advisory") || !strings.Contains(body, job) {
					t.Fatalf("wrong failure evidence: %s", body)
				}
			}
		})
	}
}

type lostDequeueResponse struct {
	forge.Driver
	calls int
}

func (d *lostDequeueResponse) Comment(ctx context.Context, r forge.RepoRef, pr int, key, body string) error {
	if err := d.Driver.Comment(ctx, r, pr, key, body); err != nil {
		return err
	}
	if strings.HasPrefix(body, "Dequeued") {
		d.calls++
		if d.calls == 1 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func TestDequeueCommentRetriesAfterLostResponse(t *testing.T) {
	s, w, f, _ := fixture(t, repositoryConfig)
	d := &lostDequeueResponse{Driver: w.Driver}
	w.Driver = d
	f.OnTestRef(func(sha string, _ []int) {
		f.SetCheckRuns(repo, sha, []forge.CheckRun{{ID: 99, Name: "ci", State: forge.Failure}})
	})
	f.AddComment(repo, 1, "writer", "@openmerge queue")
	must(t, s.cycle(t.Context(), w))
	if d.calls != 1 {
		t.Fatalf("want one delivery before restart, got %d", d.calls)
	}
	s, err := New(t.Context(), s.store, []Target{w.Target}, s.options)
	must(t, err)
	must(t, s.cycle(t.Context(), s.queues[0]))
	notices := 0
	for _, c := range f.CommentRecords(repo, 1) {
		if strings.HasPrefix(c.Body, "Dequeued") {
			notices++
		}
	}
	if d.calls != 2 || notices != 1 {
		t.Fatalf("%d attempts produced %d notices", d.calls, notices)
	}
}

func TestDequeueCommentWaitsForRetryResult(t *testing.T) {
	for _, outcome := range []forge.CheckState{forge.Failure, forge.Success} {
		t.Run(string(outcome), func(t *testing.T) {
			s, w, f, _ := fixture(t, repositoryConfig+"    speculation: {max_depth: 2}\n")
			w.Driver = f
			f.OnTestRef(func(sha string, _ []int) {
				f.SetCheckRuns(repo, sha, []forge.CheckRun{{ID: 20, Name: "ci", State: forge.Failure, URL: "https://github.test/owner/repo/actions/runs/1/job/20"}})
			})
			f.AddComment(repo, 1, "writer", "@openmerge queue")
			must(t, s.cycle(t.Context(), w))
			state, _, err := s.store.Load(t.Context(), w.id)
			must(t, err)
			if state.Active == nil {
				t.Fatal("failure should be provisional")
			}
			sha := state.Active.TestedSHA
			runs, err := f.CheckRuns(t.Context(), repo, sha)
			must(t, err)
			if len(runs) != 2 || runs[1].Attempt != 2 || runs[1].State != forge.Pending {
				t.Fatalf("no rerun: %+v", runs)
			}
			for _, c := range f.CommentRecords(repo, 1) {
				if strings.HasPrefix(c.Body, "Dequeued") {
					t.Fatal("premature notice")
				}
			}
			runs[1].State = outcome
			runs[1].URL = "https://github.test/owner/repo/actions/runs/1/job/21"
			f.SetCheckRuns(repo, sha, runs)
			must(t, s.cycle(t.Context(), w))
			final, _, err := s.store.Load(t.Context(), w.id)
			must(t, err)
			if len(final.Entries) != 0 {
				t.Fatalf("unsettled rerun: %+v", final.Active)
			}
			var notices []string
			for _, c := range f.CommentRecords(repo, 1) {
				if strings.HasPrefix(c.Body, "Dequeued") {
					notices = append(notices, c.Body)
				}
			}
			if outcome == forge.Failure {
				if len(notices) != 1 || !strings.Contains(notices[0], runs[1].URL) || strings.Contains(notices[0], runs[0].URL) {
					t.Fatalf("wrong attempt in notices: %v", notices)
				}
			} else if len(notices) != 0 || final.BaseSHA != sha {
				t.Fatalf("recovered flake: notices %v, landed %s, expected %s", notices, final.BaseSHA, sha)
			}
		})
	}
}

type refusedDequeueComment struct {
	forge.Driver
	calls int
}

func (d *refusedDequeueComment) Comment(ctx context.Context, r forge.RepoRef, pr int, key, body string) error {
	if strings.HasPrefix(body, "Dequeued") {
		d.calls++
		return errors.New("comments disabled")
	}
	return d.Driver.Comment(ctx, r, pr, key, body)
}

func TestDequeueCommentRefusalDoesNotStallQueue(t *testing.T) {
	s, w, f, _ := fixture(t, repositoryConfig)
	d := &refusedDequeueComment{Driver: w.Driver}
	w.Driver = d
	base, err := f.ReadRef(t.Context(), repo, "main")
	must(t, err)
	_, err = f.OpenPR(repo, 2, base, true)
	must(t, err)
	f.OnTestRef(func(sha string, prs []int) {
		state := forge.Success
		if prs[0] == 1 {
			state = forge.Failure
		}
		f.SetCheckRuns(repo, sha, []forge.CheckRun{{ID: 99, Name: "ci", State: state}})
	})
	f.AddComment(repo, 1, "writer", "@openmerge queue")
	f.AddComment(repo, 2, "writer", "@openmerge queue")
	must(t, s.cycle(t.Context(), w))
	must(t, s.cycle(t.Context(), w))
	tip, err := f.ReadRef(t.Context(), repo, "main")
	must(t, err)
	if d.calls != 1 || tip == base {
		t.Fatalf("comment attempts=%d, next PR landed=%v", d.calls, tip != base)
	}
}

func TestDequeueCommentLinksTimedOutJob(t *testing.T) {
	testSynctest(t, func(t *testing.T) {
		s, w, f, _ := fixture(t, repositoryConfig)
		const job = "https://github.test/owner/repo/actions/runs/100/job/101"
		f.OnTestRef(func(sha string, _ []int) {
			f.SetCheckRuns(repo, sha, []forge.CheckRun{
				{ID: 100, Name: "advisory", State: forge.Pending, URL: "https://github.test/owner/repo/actions/runs/100/job/100"},
				{ID: 101, Name: "ci", State: forge.Pending, URL: job},
			})
		})
		f.AddComment(repo, 1, "writer", "@openmerge queue")
		must(t, s.cycle(t.Context(), w))
		w.cfg.CheckTimeout = time.Nanosecond
		time.Sleep(2 * time.Millisecond)
		must(t, s.cycle(t.Context(), w))
		for _, c := range f.CommentRecords(repo, 1) {
			if strings.HasPrefix(c.Body, "Dequeued") && strings.Contains(c.Body, "`ci` timed out. "+job) {
				return
			}
		}
		t.Fatalf("no timeout link in %v", f.Comments(repo, 1))
	})
}

func TestDeferredDequeueDoesNotCancelNewAdmission(t *testing.T) {
	s, w, f, _ := fixture(t, repositoryConfig)
	d := &lostDequeueResponse{Driver: w.Driver}
	w.Driver = d
	f.OnTestRef(func(sha string, _ []int) {
		f.SetCheckRuns(repo, sha, []forge.CheckRun{{ID: 99, Name: "ci", State: forge.Failure}})
	})
	f.AddComment(repo, 1, "writer", "@openmerge queue")
	w.notificationPending.Store(true)
	must(t, s.cycle(t.Context(), w))
	if d.calls != 1 {
		t.Fatal("dequeue comment was not attempted")
	}
	f.OnTestRef(func(sha string, _ []int) {
		f.SetCheckRuns(repo, sha, []forge.CheckRun{{ID: 100, Name: "ci", State: forge.Success}})
	})
	f.AddComment(repo, 1, "writer", "@openmerge queue")
	w.notificationPending.Store(true)
	must(t, s.cycle(t.Context(), w))
	pr, err := f.PullRequest(t.Context(), repo, 1)
	must(t, err)
	if got := f.Statuses(repo, 1)[pr.HeadSHA].State; got != forge.Merged {
		t.Fatalf("requeued PR state %s", got)
	}
	restarted, err := New(t.Context(), s.store, []Target{w.Target}, s.options)
	must(t, err)
	must(t, restarted.cycle(t.Context(), restarted.queues[0]))
	if got := f.Statuses(repo, 1)[pr.HeadSHA].State; got != forge.Merged || d.calls != 2 {
		t.Fatalf("after retry, got state %s, calls %d", got, d.calls)
	}
}

func TestDeferredDequeueRetainsBothAdmissions(t *testing.T) {
	s, w, f, _ := fixture(t, repositoryConfig)
	driver := w.Driver
	refused := &refusedDequeueComment{Driver: driver}
	w.Driver = refused
	f.OnTestRef(func(sha string, _ []int) {
		f.SetCheckRuns(repo, sha, []forge.CheckRun{{ID: 99, Name: "ci", State: forge.Failure}})
	})
	for range 2 {
		f.AddComment(repo, 1, "writer", "@openmerge queue")
		w.notificationPending.Store(true)
		must(t, s.cycle(t.Context(), w))
		w.Driver = driver
	}
	restarted, err := New(t.Context(), s.store, []Target{w.Target}, s.options)
	must(t, err)
	must(t, restarted.cycle(t.Context(), restarted.queues[0]))
	var notices []string
	for _, c := range f.CommentRecords(repo, 1) {
		if strings.HasPrefix(c.Body, "Dequeued") {
			notices = append(notices, c.Body)
		}
	}
	if len(notices) != 2 || !strings.Contains(notices[0], "batch b2.") || !strings.Contains(notices[1], "batch b1.") {
		t.Fatalf("want one notice per admission, got %v", notices)
	}
}
