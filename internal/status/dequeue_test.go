package status

import (
	"strings"
	"testing"

	"github.com/CanadaApollo6/openmerge/internal/diagnostic"
	"github.com/CanadaApollo6/openmerge/internal/queue"
)

func TestCheckDequeueNoticeUsesFinalEvidence(t *testing.T) {
	failure := queue.Dequeued{PR: 572, AdmissionID: 2, Reason: queue.ChecksFailed}
	previous := queue.CheckRun{Name: "ci", State: "failure", URL: "https://github.test/acme/project/actions/runs/100/job/200"}
	current := queue.CheckRun{Name: "Dependency audit", State: "failure", URL: "https://github.test/acme/project/actions/runs/100/job/201"}
	retry := &queue.CheckRetryState{
		FailedRuns:   []queue.CheckRun{previous},
		ObservedRuns: []queue.CheckRun{{Name: "lint", State: "failure", RetryIgnored: true}, current},
	}
	batch := &queue.Batch{ID: "b9", LastObservedRuns: []queue.CheckRun{previous}, CheckRetry: retry}
	notice := checkDequeueNotice(failure, batch, nil)
	if notice.body != "Dequeued from batch b9. `Dependency audit` failed. "+current.URL {
		t.Fatalf("wrong job: %s", notice.body)
	}
	retry.ObservedRuns[1].Name = "ci\n`sensitive @owner"
	retry.ObservedRuns[1].URL = current.URL + "?token=sensitive"
	notice = checkDequeueNotice(failure, batch, diagnostic.NewSanitizer("sensitive"))
	if strings.ContainsAny(notice.body, "\n\r") || strings.Contains(notice.body, "sensitive") || strings.Contains(notice.body, "https:") || strings.Count(notice.body, "`") != 2 {
		t.Fatalf("invalid public notice: %s", notice.body)
	}
	retry.OutcomeUnknown = true
	if !strings.Contains(checkDequeueNotice(failure, batch, nil).body, "could not verify") {
		t.Fatal("unverified retry blamed a job")
	}
	failure.Reason = queue.ChecksTimeout
	if !strings.Contains(checkDequeueNotice(failure, batch, nil).body, "timed out") {
		t.Fatal("timeout misidentified")
	}
	failure.Reason = queue.Requested
	if checkDequeueNotice(failure, batch, nil) != nil {
		t.Fatal("manual dequeue reported as a CI failure")
	}
}

func TestDequeueCommentPrefersLinkedFailure(t *testing.T) {
	const workflow = "https://github.test/owner/repo/actions/runs/100"
	const job = workflow + "/job/101"
	event := queue.Dequeued{Reason: queue.ChecksFailed}
	b := &queue.Batch{LastObservedRuns: []queue.CheckRun{
		{Name: "no link", State: "failure"},
		{Name: "workflow", State: "failure", WorkflowRunURL: workflow},
		{Name: "job", State: "failure", URL: job},
	}}
	for _, want := range []string{"`job` failed. " + job, "`workflow` failed. " + workflow, "`no link` failed."} {
		if got := checkDequeueNotice(event, b, nil).body; !strings.HasSuffix(got, want) {
			t.Errorf("want %q, got %q", want, got)
		}
		b.LastObservedRuns = b.LastObservedRuns[:len(b.LastObservedRuns)-1]
	}
}
