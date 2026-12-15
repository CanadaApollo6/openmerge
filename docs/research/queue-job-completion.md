# Queue job completion and PR feedback

**Hold for deployment.** This change can advance a landing while advisory
jobs are running. Follow the [deployment gates](../operating.md#deploying-outside-a-trial)
before installing it. No live deployment or production replay was part of
this comparison.

## What changed

A completed job in a running Actions suite used to stay pending until every
job finished. The GitHub driver now checks the queue push, SHA, branch,
suite and workflow attempt. It matches the check-run ID to the current job
even on the first attempt. A pass from a previous attempt cannot authorize an
early landing. The executor reads the checks again before landing. With
retries enabled, failed jobs still wait for workflow completion.

The queue keeps its existing admission policy, per-batch refs and exact
commit checks. A queue with the default maximum depth of one cannot start
a second batch. Raising the ceiling requires a [configuration change](../operating.md#speculative-testing-with-an-adaptive-window).

## Local comparison

The first comparison used the same test files and HTTP fixtures on an
archive of `d7d205d` and the initial patch, with PostgreSQL enabled. Nine of
the eleven tests failed on the base. All eleven passed on the branch.

| Scenario | Base | Branch |
| --- | --- | --- |
| Required job passes while an advisory shard runs | Pending | Success |
| Refresh, start a rerun, then try to land | Initial pass blocked | Old pass blocked at landing, new pass lands |
| Requeue a cancelled head | Reuses the terminal run | One fresh active run |
| Serial queue with a waiting PR | Window full | Names the depth setting |
| Retry tracking with no retry | Reports a retry | Omits the retry label |
| Final CI failure with retries enabled or disabled | No PR comment | One per admission |
| Lose the comment response and restart | No PR comment | Two writes attempted, one visible comment |
| Second attempt fails or recovers | No comment on failure | Links the failed attempt, stays quiet on recovery |
| Restore a rolled-back landing before closure | Commit link only | Base, commit link and batch ID |
| Four failed admissions followed by a recovered flake | Window returns to two | Same |
| Actual flaky pass | Names the original run | Same |

## Review regressions

Further tests exposed cases where later evidence changed the outcome.

- The workflow reported attempt 2 while the second page of jobs already
  showed attempt 3. The driver now checks all pages. Neither refresh nor
  landing accepted attempt 2, and a verified pass on attempt 3 landed.
- A delayed dequeue report could cancel a new admission on the same head.
  Removing the guard in a test overlay changed a merged PR back to dequeued
  after restart. With the guard, the earlier comment retried once and the
  merged check stayed green. A separate refusal test showed that another PR
  can land while the comment waits. A newer queue request owns the status
  even if it never passes entry checks.
- A linked job passed while another required check never appeared. The
  queue now records the success so the timeout notice omits the passed job.
  A successful landing also replaces the pending result in the CI run ledger.

The GitHub tests use an HTTP fixture. The worker tests use the fake forge
and a real database. They measure state changes. Production latency and
runner savings remain unmeasured. The required simulator exits and efficiency lab passed
without changing their expected results.

Serial queues without retries can now record `BatchRunsObserved` for a
final failure or a pending check with an execution link, and update it as
the job completes. The event supplies diagnostic evidence only. Pending
`MarkLanded` actions can carry an optional `batch_id`. The existing v1
fixture without this field still round-trips. The closure key still pins
the PR, original head and landed SHA. Check for pending actions before
rolling back to an older reader.
