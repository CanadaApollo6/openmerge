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
	pr, err := f.PullRequest(t.Context(), repo, 1)
	must(t, err)
	if status := f.Statuses(repo, 1)[pr.HeadSHA]; status.State != forge.Dequeued || status.Reason != string(queue.ChecksFailed) {
		t.Fatalf("refused comment left check in %+v", status)
	}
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

func TestDeferredDequeueAfterNewEntryRequest(t *testing.T) {
	for _, entry := range []forge.CheckState{forge.Failure, forge.Pending} {
		t.Run(string(entry), func(t *testing.T) {
			s, w, f, _ := fixture(t, repositoryConfig+"    enter_when: [check-success = sign-off]\n")
			pr, err := f.PullRequest(t.Context(), repo, 1)
			must(t, err)
			d := &lostDequeueResponse{Driver: w.Driver}
			w.Driver = d
			f.OnTestRef(func(sha string, _ []int) {
				f.SetCheckRuns(repo, sha, []forge.CheckRun{{ID: 99, Name: "ci", State: forge.Failure}})
			})
			for _, check := range []forge.CheckState{forge.Success, entry} {
				f.SetCheckRuns(repo, pr.HeadSHA, []forge.CheckRun{{Name: "sign-off", State: check}})
				f.AddComment(repo, 1, "writer", "@openmerge queue")
				w.notificationPending.Store(true)
				must(t, s.cycle(t.Context(), w))
			}
			want, reason := forge.Blocked, string(queue.NotEligible)
			if entry == forge.Pending {
				if _, held := lifecycleState(t, s, w).HeldRequest(1); !held {
					t.Fatal("missing held request")
				}
				f.AddComment(repo, 1, "writer", "@openmerge dequeue")
				w.notificationPending.Store(true)
				must(t, s.cycle(t.Context(), w))
				want, reason = forge.Dequeued, string(queue.Requested)
			}
			assertLatest := func() {
				t.Helper()
				if got := f.Statuses(repo, 1)[pr.HeadSHA]; got.State != want || got.Reason != reason {
					t.Fatalf("want %s/%s, got %s/%s", want, reason, got.State, got.Reason)
				}
			}
			assertLatest()
			restarted, err := New(t.Context(), s.store, []Target{w.Target}, s.options)
			must(t, err)
			must(t, restarted.cycle(t.Context(), restarted.queues[0]))
			assertLatest()
			if d.calls != 2 {
				t.Fatalf("pending comment attempted %d times", d.calls)
			}
		})
	}
}

func TestDequeueCommentDoesNotBlamePassedCheck(t *testing.T) {
	testSynctest(t, func(t *testing.T) {
		s, w, f, _ := fixture(t, repositoryConfig+"      - check-success = lint\n")
		lint := forge.CheckRun{ID: 100, Name: "lint", State: forge.Pending, URL: "https://github.test/owner/repo/actions/runs/100/job/100"}
		f.OnTestRef(func(sha string, _ []int) {
			f.SetCheckRuns(repo, sha, []forge.CheckRun{lint})
		})
		f.AddComment(repo, 1, "writer", "@openmerge queue")
		must(t, s.cycle(t.Context(), w))
		b := lifecycleState(t, s, w).Active
		if len(b.LastObservedRuns) != 1 || b.LastObservedRuns[0].State != "pending" {
			t.Fatal("missing initial pending evidence")
		}
		lint.State = forge.Success
		f.SetCheckRuns(repo, b.TestedSHA, []forge.CheckRun{lint})
		time.Sleep(2 * time.Millisecond)
		must(t, s.cycle(t.Context(), w))
		w.cfg.CheckTimeout = time.Nanosecond
		time.Sleep(2 * time.Millisecond)
		must(t, s.cycle(t.Context(), w))
		for _, c := range f.CommentRecords(repo, 1) {
			if strings.HasPrefix(c.Body, "Dequeued") && strings.Contains(c.Body, "timed out") && !strings.Contains(c.Body, "lint") && !strings.Contains(c.Body, lint.URL) {
				return
			}
		}
		t.Fatalf("wrong timeout notice in %v", f.Comments(repo, 1))
	})
}

func TestSerialLedgerCompletesPendingCheck(t *testing.T) {
	testSynctest(t, func(t *testing.T) {
		s, w, f, _ := fixture(t, repositoryConfig)
		pr, err := f.PullRequest(t.Context(), repo, 1)
		must(t, err)
		ci := forge.CheckRun{ID: 101, Name: "ci", State: forge.Pending, URL: "https://github.test/owner/repo/actions/runs/100/job/101"}
		f.OnTestRef(func(sha string, _ []int) {
			f.SetCheckRuns(repo, sha, []forge.CheckRun{ci})
		})
		f.AddComment(repo, 1, "writer", "@openmerge queue")
		must(t, s.cycle(t.Context(), w))
		b := lifecycleState(t, s, w).Active
		ci.State = forge.Success
		f.SetCheckRuns(repo, b.TestedSHA, []forge.CheckRun{ci})
		time.Sleep(2 * time.Millisecond)
		must(t, s.cycle(t.Context(), w))
		got := f.Statuses(repo, 1)[pr.HeadSHA]
		if got.State != forge.Merged || !strings.Contains(got.Summary, "ci/fake:ci#101.1=success") {
			t.Fatalf("expected a successful job after landing, got %+v", got)
		}
	})
}

const alternativeChecks = `      - or:
          - check-success = a-lint
          - check-success = fallback
`

func TestDequeueTimeoutOmitsSatisfiedAlternative(t *testing.T) {
	const job = "https://github.test/owner/repo/actions/runs/100/job/"
	for _, tt := range []struct {
		name               string
		retry              int
		required, fallback forge.CheckState
		want               string
	}{
		{"serial", 0, forge.Pending, forge.Success, "`ci` timed out. " + job + "102"},
		{"retry", 1, forge.Pending, forge.Success, "`ci` timed out. " + job + "102"},
		{"either alternative can pass", 0, forge.Success, forge.Pending, "Required checks timed out."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testSynctest(t, func(t *testing.T) {
				cfg := repositoryConfig + alternativeChecks + fmt.Sprintf("    check_timeout: 1s\n    checks: {retry_failed: %d}\n", tt.retry)
				s, w, f, _ := fixture(t, cfg)
				f.OnTestRef(func(sha string, _ []int) {
					f.SetCheckRuns(repo, sha, []forge.CheckRun{
						{ID: 100, Name: "a-lint", State: forge.Pending, URL: job + "100"},
						{ID: 101, Name: "fallback", State: tt.fallback, URL: job + "101"},
						{ID: 102, Name: "ci", State: tt.required, URL: job + "102"},
					})
				})
				f.AddComment(repo, 1, "writer", "@openmerge queue")
				must(t, s.cycle(t.Context(), w))
				time.Sleep(2 * time.Second)
				must(t, s.cycle(t.Context(), w))
				for _, c := range f.CommentRecords(repo, 1) {
					if strings.HasPrefix(c.Body, "Dequeued from batch b1. "+tt.want+"\n") {
						return
					}
				}
				t.Fatalf("wrong blocking job in %v", f.Comments(repo, 1))
			})
		})
	}
}

func TestSerialLedgerUpdatesSatisfiedAlternative(t *testing.T) {
	testSynctest(t, func(t *testing.T) {
		s, w, f, _ := fixture(t, repositoryConfig+alternativeChecks)
		pr, err := f.PullRequest(t.Context(), repo, 1)
		must(t, err)
		lint := forge.CheckRun{ID: 101, Name: "a-lint", State: forge.Pending, URL: "https://github.test/owner/repo/actions/runs/100/job/101"}
		f.OnTestRef(func(sha string, _ []int) {
			f.SetCheckRuns(repo, sha, []forge.CheckRun{lint})
		})
		f.AddComment(repo, 1, "writer", "@openmerge queue")
		must(t, s.cycle(t.Context(), w))
		b := lifecycleState(t, s, w).Active
		if len(b.LastObservedRuns) != 1 || b.LastObservedRuns[0].Name != lint.Name {
			t.Fatal("missing initial job observation")
		}
		lint.State = forge.Failure
		f.SetCheckRuns(repo, b.TestedSHA, []forge.CheckRun{
			lint,
			{ID: 102, Name: "ci", State: forge.Success},
			{ID: 103, Name: "fallback", State: forge.Success},
		})
		time.Sleep(2 * time.Millisecond)
		must(t, s.cycle(t.Context(), w))
		got := f.Statuses(repo, 1)[pr.HeadSHA]
		if got.State != forge.Merged || !strings.Contains(got.Summary, "a-lint/fake:ci#101.1=failure") {
			t.Fatalf("expected completed job on merged PR, got %+v", got)
		}
	})
}
