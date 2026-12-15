package serve

import (
	"fmt"
	"strings"
	"testing"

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
		assertSummary("Batch b1; chain position 1; 0 batches ahead; check retry failed; provisional failure: checks-failed")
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
