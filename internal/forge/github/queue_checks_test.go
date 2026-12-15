package github

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/CanadaApollo6/openmerge/internal/executor"
	"github.com/CanadaApollo6/openmerge/internal/forge"
	"github.com/CanadaApollo6/openmerge/internal/forge/fake"
	"github.com/CanadaApollo6/openmerge/internal/queue"
	gh "github.com/google/go-github/v93/github"
)

func newRunningQueueAPI(t *testing.T) *rerunAPI {
	t.Helper()
	a := newRerunAPI(t, 700)
	run := a.api.runs[a.sha][0]
	run.Name, run.Conclusion = new("Frontend"), new("success")
	a.api.suites[a.sha][0].Status = new("in_progress")
	workflow := a.workflows[700]
	workflow.Status, workflow.Event, workflow.CheckSuiteID = new("in_progress"), new("push"), new(int64(9))
	return a
}

func (a *rerunAPI) addJob(id int64, name, status, conclusion string) {
	job := *a.api.runs[a.sha][0]
	job.ID, job.Name, job.Status, job.Conclusion = &id, &name, &status, &conclusion
	job.DetailsURL = new(fmt.Sprintf("https://github.test/acme/project/actions/runs/700/job/%d", id))
	a.api.runs[a.sha] = append(a.api.runs[a.sha], &job)
}

func TestQueueChecksWhileAdvisoryJobsRun(t *testing.T) {
	a := newRunningQueueAPI(t)
	a.addJob(702, "Lint", "completed", "success")
	old := a.api.override
	a.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/700/jobs") {
			a.api.json(w, &gh.Jobs{Jobs: []*gh.WorkflowJob{
				{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/701"), RunAttempt: new(int64(1))},
				{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/702"), RunAttempt: new(int64(1))},
			}})
			return true
		}
		return old(w, r)
	}
	a.addJob(703, "Frontend e2e (1/5)", "in_progress", "")
	f := a.api
	for _, retry := range []bool{false, true} {
		var checks []forge.CheckRun
		var err error
		if retry {
			checks, err = f.driver.CheckRunsForRetry(t.Context(), testRepo, a.sha, nil)
		} else {
			checks, err = f.driver.CheckRuns(t.Context(), testRepo, a.sha)
		}
		must(t, err)
		if len(checks) != 3 || checks[0].State != forge.Success || checks[1].State != forge.Success || checks[2].State != forge.Pending {
			t.Errorf("retry=%t: completed jobs should not wait on e2e: %+v", retry, checks)
		}
	}
	const workflow = "GET repos/acme/project/actions/runs/700"
	if f.calls[workflow] != 2 || f.calls[workflow+"/jobs"] != 2 {
		t.Fatalf("want one workflow GET and one jobs GET per read: %v", f.calls)
	}
}

func TestQueueChecksNeedCurrentPush(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*rerunAPI)
	}{
		{"missing suite", func(a *rerunAPI) { a.api.suites[a.sha] = nil }},
		{"queued suite", func(a *rerunAPI) { a.api.suites[a.sha][0].Status = new("queued") }},
		{"unknown suite", func(a *rerunAPI) { a.api.suites[a.sha][0].Status = new("unknown") }},
		{"suite app", func(a *rerunAPI) { a.api.suites[a.sha][0].App.ID = new(int64(99)) }},
		{"suite SHA", func(a *rerunAPI) { a.api.suites[a.sha][0].HeadSHA = new("other") }},
		{"check app", func(a *rerunAPI) { a.api.runs[a.sha][0].App.ID = new(int64(99)) }},
		{"check SHA", func(a *rerunAPI) { a.api.runs[a.sha][0].HeadSHA = new("other") }},
		{"check ID", func(a *rerunAPI) { a.api.runs[a.sha][0].ID = nil }},
		{"check URL", func(a *rerunAPI) { a.api.runs[a.sha][0].DetailsURL = nil }},
		{"check attempt", func(a *rerunAPI) {
			a.api.runs[a.sha][0].DetailsURL = new("https://github.test/acme/project/actions/runs/700/attempts/2/job/701")
		}},
		{"nonqueue branch", func(a *rerunAPI) { a.ref = "feature" }},
		{"workflow branch", func(a *rerunAPI) { a.workflows[700].HeadBranch = new("openmerge/queue/main/other") }},
		{"workflow SHA", func(a *rerunAPI) { a.workflows[700].HeadSHA = new("other") }},
		{"workflow ID", func(a *rerunAPI) { a.workflows[700].ID = new(int64(800)) }},
		{"workflow suite", func(a *rerunAPI) { a.workflows[700].CheckSuiteID = new(int64(10)) }},
		{"workflow event", func(a *rerunAPI) { a.workflows[700].Event = new("pull_request") }},
		{"workflow status", func(a *rerunAPI) { a.workflows[700].Status = new("queued") }},
		{"unknown attempt", func(a *rerunAPI) { a.workflows[700].RunAttempt = nil }},
		{"retained job", func(a *rerunAPI) { a.workflows[700].RunAttempt = new(2) }},
		{"unmatched rerun", func(a *rerunAPI) {
			a.workflows[700].RunAttempt = new(2)
			a.api.runs[a.sha][0].ID = new(int64(702))
			a.api.runs[a.sha][0].DetailsURL = new("https://github.test/acme/project/actions/runs/700/attempts/2/job/702")
		}},
		{"no Actions permission", func(a *rerunAPI) {
			old := a.api.override
			a.api.override = func(w http.ResponseWriter, r *http.Request) bool {
				if strings.Contains(r.URL.Path, "/actions/") {
					a.api.apiError(w, http.StatusForbidden, "Resource not accessible by integration")
					return true
				}
				return old(w, r)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newRunningQueueAPI(t)
			tc.change(a)
			plain, err := a.api.driver.CheckRuns(t.Context(), testRepo, a.sha)
			must(t, err)
			retry, err := a.api.driver.CheckRunsForRetry(t.Context(), testRepo, a.sha, nil)
			must(t, err)
			if len(plain) != 1 || len(retry) != 1 || plain[0].State != forge.Pending || retry[0].State != forge.Pending {
				t.Fatalf("unproven check must remain pending: plain=%+v retry=%+v", plain, retry)
			}
		})
	}
}

func TestQueueChecksRevalidateAttemptAtLanding(t *testing.T) {
	for _, retries := range []int{0, 1} {
		t.Run(fmt.Sprint(retries), func(t *testing.T) {
			a := newRunningQueueAPI(t)
			a.addJob(702, "Frontend e2e (1/5)", "in_progress", "")
			git := fake.New()
			base, fence := git.Init(testRepo, "main", "openmerge/fence/main")
			pr, err := git.OpenPR(testRepo, 1, base, true)
			must(t, err)
			prs := []queue.BatchPR{{PR: 1, HeadSHA: pr.HeadSHA}}
			x := executor.Executor{Driver: retryPermissionDriver{Driver: git, retry: a.api.driver}, Git: git, Repo: testRepo, Base: "main", RequiredChecks: []string{"Frontend"}, ChecksRetryFailed: retries}
			var passed bool
			emit := func(event queue.Event) error {
				switch e := event.(type) {
				case queue.TestRefBuilt:
					a.api.runs[e.TestedSHA], a.api.suites[e.TestedSHA] = a.api.runs[a.sha], a.api.suites[a.sha]
					a.sha = e.TestedSHA
				case queue.ChecksCompleted:
					passed = e.Success
				case queue.ChecksObserved:
					passed = e.Terminal && e.Success
				}
				return nil
			}
			must(t, x.Execute(t.Context(), queue.BuildTestRef{BatchID: "retry", BaseSHA: base, PRs: prs, Ref: a.ref, Method: queue.Merge}, emit))
			must(t, x.Execute(t.Context(), queue.RefreshChecks{BatchID: "retry", TestedSHA: a.sha}, emit))
			if !passed {
				t.Fatal("required job blocked by advisory job")
			}
			land := queue.Land{BatchID: "retry", ExpectedBaseSHA: base, TestedSHA: a.sha, FenceToken: fence, Ref: a.ref, PRs: prs, Method: queue.Merge}
			a.workflows[700].RunAttempt = new(2)
			if err := x.Execute(t.Context(), land, emit); !errors.Is(err, executor.ErrChecksNotSuccessful) {
				t.Fatalf("retained pass authorized landing: %v", err)
			}
			a.addJob(703, "Frontend", "completed", "success")
			jobStatus := "in_progress"
			old := a.api.override
			a.api.override = func(w http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/700/jobs") {
					if r.URL.Query().Get("page") == "2" {
						a.api.json(w, &gh.Jobs{Jobs: []*gh.WorkflowJob{
							{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/704"), RunAttempt: new(int64(3)), Status: &jobStatus},
						}})
						return true
					}
					w.Header().Set("Link", fmt.Sprintf("<%s?page=2>; rel=\"next\"", r.URL.Path))
					a.api.json(w, &gh.Jobs{Jobs: []*gh.WorkflowJob{
						{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/701"), RunAttempt: new(int64(1))},
						{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/703"), RunAttempt: new(int64(2))},
					}})
					return true
				}
				return old(w, r)
			}
			passed = false
			must(t, x.Execute(t.Context(), queue.RefreshChecks{BatchID: "retry", TestedSHA: a.sha}, emit))
			if passed {
				t.Error("refresh accepted attempt 2 while jobs show attempt 3")
			}
			if err := x.Execute(t.Context(), land, emit); !errors.Is(err, executor.ErrChecksNotSuccessful) {
				t.Fatalf("landing accepted attempt 2 while jobs show attempt 3: %v", err)
			}
			jobStatus = "completed"
			a.workflows[700].RunAttempt = new(3)
			a.addJob(704, "Frontend", "completed", "success")
			must(t, x.Execute(t.Context(), land, emit))
			tip, err := git.ReadRef(t.Context(), testRepo, "main")
			must(t, err)
			if tip != a.sha {
				t.Fatalf("current job did not land tested SHA: %s", tip)
			}
		})
	}
}

func TestQueueChecksRejectContradictoryRerunJob(t *testing.T) {
	a := newRunningQueueAPI(t)
	a.workflows[700].RunAttempt = new(2)
	job := &gh.WorkflowJob{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/701"), RunAttempt: new(int64(2))}
	old := a.api.override
	a.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/700/jobs") {
			a.api.json(w, &gh.Jobs{Jobs: []*gh.WorkflowJob{job}})
			return true
		}
		return old(w, r)
	}
	for _, change := range []func(*gh.WorkflowJob){
		func(j *gh.WorkflowJob) { j.RunID = new(int64(800)) },
		func(j *gh.WorkflowJob) { j.HeadSHA = new("other") },
		func(j *gh.WorkflowJob) { j.HeadBranch = new("other") },
		func(j *gh.WorkflowJob) { j.Status = new("in_progress") },
		func(j *gh.WorkflowJob) { j.Conclusion = new("failure") },
		func(j *gh.WorkflowJob) { j.CheckRunURL = new("https://github.test/repos/other/project/check-runs/701") },
	} {
		original := *job
		change(job)
		checks, err := a.api.driver.CheckRunsForRetry(t.Context(), testRepo, a.sha, nil)
		must(t, err)
		if len(checks) != 1 || checks[0].State != forge.Pending {
			t.Errorf("contradictory job %+v authorized %+v", job, checks)
		}
		*job = original
	}
}

func TestQueueChecksDeferFailedJobRetry(t *testing.T) {
	a := newRunningQueueAPI(t)
	a.api.runs[a.sha][0].Conclusion = new("failure")
	checks, err := a.api.driver.CheckRunsForRetry(t.Context(), testRepo, a.sha, nil)
	must(t, err)
	if len(checks) != 1 || checks[0].State != forge.Pending {
		t.Fatalf("running workflow must not consume the retry: %+v", checks)
	}
	a.workflows[700].Status, a.api.suites[a.sha][0].Status = new("completed"), new("completed")
	checks, err = a.api.driver.CheckRunsForRetry(t.Context(), testRepo, a.sha, nil)
	must(t, err)
	if len(checks) != 1 || checks[0].State != forge.Failure {
		t.Fatalf("completed failure missing: %+v", checks)
	}
	req := a.request(t)
	req.Runs = checks
	_, err = a.api.driver.RerunFailedChecks(t.Context(), testRepo, req)
	must(t, err)
	if a.posts[700] != 1 {
		t.Fatalf("retry dispatches: %v", a.posts)
	}
}

func TestQueueChecksRejectFirstAttemptWithoutCurrentJob(t *testing.T) {
	for _, jobs := range [][]*gh.WorkflowJob{nil, {
		{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/701"), RunAttempt: new(int64(1))},
		{CheckRunURL: new("https://github.test/api/v3/repos/acme/project/check-runs/704"), RunAttempt: new(int64(2)), Status: new("in_progress")},
	}} {
		a := newRunningQueueAPI(t)
		old := a.api.override
		a.api.override = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/700/jobs") {
				a.api.json(w, &gh.Jobs{Jobs: jobs})
				return true
			}
			return old(w, r)
		}
		checks, err := a.api.driver.CheckRuns(t.Context(), testRepo, a.sha)
		must(t, err)
		if checks[0].State != forge.Pending {
			t.Errorf("accepted attempt 1 with missing or newer job: %+v", checks)
		}
	}
}
