// Package forge defines the forge API and git transport needed by the queue.
package forge

import (
	"context"
	"errors"
	"time"
)

// RepoRef identifies a repository by its opaque forge-relative path, including
// nested groups (for example, group/subgroup/name). Forge-neutral code must
// not split it; concrete drivers interpret the path for their forge.
type RepoRef struct{ Path string }

// PullRequest is an exact-head observation used to evaluate queue admission.
type PullRequest struct {
	Number         int
	HeadSHA        string
	Base           string
	Draft          bool
	Author         string
	AuthorID       int64
	AuthorEmail    string // forge-provided commit email (GitHub numeric no-reply)
	Title, Body    string
	HeadBranch     string
	HeadInBaseRepo bool
	Approvals      []Approval
	Closed         bool
	Labels, Files  []string
	// Known flags distinguish an observed empty list/false from missing data.
	LabelsKnown, FilesKnown, ConflictKnown bool
	Conflict                               bool
}

// MaxChangedFiles bounds complete PR file observations across drivers. Larger
// changes have unknown Files, never a partially observed list.
const MaxChangedFiles = 1000

// PullRequestMetadataReader can omit file-list reads when no condition uses files.
// Drivers without this optimization still supply complete PullRequest observations.
type PullRequestMetadataReader interface {
	PullRequestMetadata(context.Context, RepoRef, int) (PullRequest, error)
}

// PullRequestSummary is the lightweight reconciliation view of an open PR.
type PullRequestSummary struct {
	Number    int
	HeadSHA   string
	UpdatedAt time.Time
}

// CommitAuthor associates an immutable commit with its linked forge user.
// Empty Login and zero ID mean no linked user; git email is then the fallback.
type CommitAuthor struct {
	SHA, Login string
	ID         int64
}

// Comment is an issue-thread comment available for command discovery.
type Comment struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt time.Time
}

// Approval pins a reviewer's approval and write access to the reviewed SHA.
// A driver that cannot attribute an approval to a commit may report it at the
// current head only when the forge is configured to reset approvals on push.
// Without that guarantee it must report no approvals (fail closed). Each driver
// must document whether it uses commit attribution or requires approval resets.
type Approval struct {
	User     string
	SHA      string
	CanWrite bool
}

// CheckState normalizes forge check outcomes.
type CheckState string

// Normalized check states.
const (
	Pending   CheckState = "pending"
	Success   CheckState = "success"
	Failure   CheckState = "failure"
	Cancelled CheckState = "cancelled"
	Skipped   CheckState = "skipped"
	Neutral   CheckState = "neutral"
)

// CheckRun is a named check on a particular commit. ID increases monotonically
// for each new run of a name from one Source; updates retain their ID. Attempt
// is a one-based execution attempt when the forge supplies it; zero means
// unknown for a legacy observation. Providers such as GitHub Actions may
// expose the same native check ID for more than one attempt, so callers use
// Attempt together with ID to identify a run when Attempt is known.
// Sources identify independent producers whose IDs cannot be compared.
type CheckRun struct {
	// AttemptInferred distinguishes the legacy default of one from a provider
	// observation. It preserves retry behavior but must export as unavailable.
	AttemptInferred bool
	// RetryPermissionDenied marks an un-enriched read that cannot verify a requested rerun.
	RetryPermissionDenied bool
	RetryUnsupported      string
	WorkflowRunID         uint64
	WorkflowRunURL        string
	URL                   string
	ID                    uint64
	Attempt               uint64
	Name                  string
	Source                string
	State                 CheckState
	// HeadBranch is the check suite's triggering branch, without refs/heads/.
	// Empty means unknown; commit statuses (Source "status:...") lack provenance.
	HeadBranch string
}

// RerunChecksRequest identifies the exact failed checks to execute again. The
// tested SHA, queue test ref, producer source, native ID, and attempt are all
// part of the identity; a driver must not broaden a request to another SHA,
// ref, or producer.
type RerunChecksRequest struct {
	TestedSHA, TestRef string
	Runs               []CheckRun
	Key                string
	// Progress must commit durably before returning nil. Intent precedes POST;
	// accepted follows it. Only a recorded definite non-dispatch permits a new intent.
	Progress func(RerunTarget) error
	Targets  []RerunTarget
}

// RerunTarget is the durable state of one remote workflow dispatch.
type RerunTarget struct {
	WorkflowRunID uint64 `json:"workflow_run_id"`
	Attempt       uint64 `json:"attempt"`
	Accepted      bool   `json:"accepted"`
	// NotDispatched proves the last intent was refused without acceptance.
	NotDispatched bool `json:"not_dispatched,omitempty"`
}

// RetryCheckReader enriches opt-in observations with Actions job attempts.
// Workflow IDs identify recorded failed observations or pending dispatch targets.
type RetryCheckReader interface {
	CheckRunsForRetry(context.Context, RepoRef, string, []uint64) ([]CheckRun, error)
}

// RerunChecksResult describes a provider that cannot rerun the requested
// checks. A successful request does not mean that CI passed or even stopped;
// the caller must observe CheckRuns again.
type RerunChecksResult struct {
	// OutcomeUnknown means Actions read permission was lost after a dispatch intent.
	OutcomeUnknown bool
	Unsupported    bool
	Detail         string
}

// CheckRerunner is an optional forge capability. Drivers that do not support
// same-commit reruns simply do not implement it; the planner then treats a
// failed check as confirmed on its first observation.
type CheckRerunner interface {
	RerunFailedChecks(context.Context, RepoRef, RerunChecksRequest) (RerunChecksResult, error)
}

// LinearHistoryReader reports base policy independently of landing permission.
// An error means unknown; a readable requirement from either protection source
// wins even when the other source is unreadable.
type LinearHistoryReader interface {
	LinearHistoryRequired(context.Context, RepoRef, string) (bool, error)
}

// StatusState is the normalized queue lifecycle, independent of forge terminology.
type StatusState string

// Normalized queue lifecycle states.
const (
	Queued   StatusState = "queued"
	Testing  StatusState = "testing"
	Landing  StatusState = "landing"
	Merged   StatusState = "merged"
	Dequeued StatusState = "dequeued"
	Blocked  StatusState = "blocked"
	Paused   StatusState = "paused"
)

// Status is upserted as the driver's OpenMerge check on one PR head commit.
// Drivers map queued/testing/landing to pending, merged to success, dequeued to
// cancelled, blocked to failure, and paused to action-required. Commit-status
// APIs without cancelled/action-required use failure and describe the state. Reason is a stable machine-readable dequeue/block reason;
// Summary is human-readable. Neither is used as a forge check conclusion.
type Status struct {
	State   StatusState
	Reason  string
	Summary string
}

// ErrFileNotFound identifies an absent repository configuration file.
var ErrFileNotFound = errors.New("file does not exist at ref")

// Driver exposes forge API operations. Mutations must converge when retried.
type Driver interface {
	// DefaultBranch freshly observes repository configuration authority. An
	// unreadable or missing default must fail, never fall back to a queue's base.
	DefaultBranch(ctx context.Context, repo RepoRef) (string, error)
	// ReadFile reads a file at an explicit branch or commit; missing is an error.
	ReadFile(ctx context.Context, repo RepoRef, ref, path string) ([]byte, error)
	PullRequest(ctx context.Context, repo RepoRef, number int) (PullRequest, error)
	CommitAuthors(ctx context.Context, repo RepoRef, number int) ([]CommitAuthor, error)
	// HeadBranchForDeletion freshly checks a closed PR's pinned same-repository
	// head. Empty means keep it (base/default/protected, changed, or used as
	// an open PR's base or head). Errors fail closed. The caller must lease
	// HeadSHA on deletion.
	HeadBranchForDeletion(ctx context.Context, repo RepoRef, number int, headSHA, base string) (string, error)
	// ListOpenPullRequests filters by target branch; an empty base lists all.
	ListOpenPullRequests(ctx context.Context, repo RepoRef, base string) ([]PullRequestSummary, error)
	// ListComments returns comments created at or after since; zero means all comments.
	ListComments(ctx context.Context, repo RepoRef, pr int, since time.Time) ([]Comment, error)
	// CanWrite freshly authorizes a user. Conditional revalidation is allowed;
	// cached grants without a round trip to the forge are not.
	CanWrite(ctx context.Context, repo RepoRef, user string) (bool, error)
	CheckRuns(ctx context.Context, repo RepoRef, sha string) ([]CheckRun, error)
	// DeleteRef succeeds even when ref is already missing.
	DeleteRef(ctx context.Context, repo RepoRef, ref string) error
	ReportStatus(ctx context.Context, repo RepoRef, pr int, headSHA string, s Status) error
	// MarkLanded idempotently closes a PR with a link to the landed commit, or uses a
	// native mark-merged operation. It must not synthesize another git merge.
	MarkLanded(ctx context.Context, repo RepoRef, pr int, receipt LandingReceipt) error
	// Comment embeds key in a hidden marker and skips an existing keyed comment
	// only when that comment was authored by this driver's own identity.
	Comment(ctx context.Context, repo RepoRef, pr int, key, body string) error
}

// MergeMethod describes the git shape of a tested commit.
type MergeMethod string

// Supported tested-commit shapes.
const (
	Merge       MergeMethod = "merge"
	Squash      MergeMethod = "squash"
	Rebase      MergeMethod = "rebase"
	FastForward MergeMethod = "fast-forward"
)

// BuildPR pins an admitted PR head. A build rejects a head that no longer
// matches that PR rather than substituting a different commit.
type BuildPR struct {
	Number  int
	HeadSHA string
	// Metadata is internal build input; nil preserves legacy commit bytes.
	Metadata *ChangeMetadata
}

// BuildRequest prepares pinned heads on BaseSHA and pushes Ref. Generated top
// commits carry BatchID, making those SHAs unique across batches. Fast-forward
// requires a strict ancestry chain and adds one empty marker above the final head.
type BuildRequest struct {
	Ref, BaseSHA string
	PRs          []BuildPR
	Method       MergeMethod
	BatchID      string
}

// ErrRulesUnavailable marks a rules read the installation is not permitted to
// make, such as classic protection without Administration read. It is not a
// transient failure: callers warn and keep the source's previous state.
var ErrRulesUnavailable = errors.New("repository rules unavailable to this installation")

// ErrConflict distinguishes a content conflict from an infrastructure failure.
var ErrConflict = errors.New("merge conflict")

// ErrNotFastForward means the pinned heads do not extend the base in order.
var ErrNotFastForward = errors.New("head must be updated to fast-forward onto the current base")

// ErrLeaseRejected reports an atomic lease refusal. A rejected git push provides
// no actual ref values; callers must read the fence to settle the attempt.
var ErrLeaseRejected = errors.New("git lease rejected")

// LandRequest leases both refs in one atomic push. NextFenceID is land/<attempt>
// where the attempt ID is random and durably recorded before this call. The new
// fence's parent is ExpectedFence and its message is
// "openmerge fence land/<attempt> tested=<TestedSHA> nonce=<random-hex>".
// Each push mints a fresh nonce of at least 128 bits, even for the same attempt.
// PRs pin the landed heads;
// Land must reject the request without changing refs if any pin differs from
// that PR's actual head.
type LandRequest struct {
	Base, ExpectedBaseSHA, TestedSHA  string
	Fence, ExpectedFence, NextFenceID string
	PRs                               []BuildPR
	// FastForwardHeadSHA lands this pinned head instead of the tested marker.
	FastForwardHeadSHA string
}

// Git builds exact tested commits and performs forge-enforced fenced writes.
type Git interface {
	BuildTestRef(ctx context.Context, repo RepoRef, req BuildRequest, opts PushOptions) (testedSHA string, err error)
	Land(ctx context.Context, repo RepoRef, req LandRequest, opts PushOptions) (newFenceSHA string, err error)
	// VerifyFastForward requires a single-parent, identical-tree marker above
	// head, with head strictly descending from base. It never changes refs.
	VerifyFastForward(ctx context.Context, repo RepoRef, base, tested, head string) error
	// EnsureFence creates the initial fence only if absent, safely under
	// concurrency, otherwise returning the existing SHA without changing it.
	EnsureFence(ctx context.Context, repo RepoRef, fenceRef string, opts PushOptions) (sha string, err error)
	// AdvanceFence leases expectedSHA and mints a child with nextID and a fresh nonce.
	AdvanceFence(ctx context.Context, repo RepoRef, fenceRef, expectedSHA, nextID string, opts PushOptions) (newSHA string, err error)
	// ReadFence reads identity and tested SHA from an exact single-line land or
	// abandon message, validating the 32-hex nonce and 40/64-hex tested SHA.
	// Unrecognized messages have empty identity fields; a missing ref is an error.
	ReadFence(ctx context.Context, repo RepoRef, fenceRef string) (sha, id, testedSHA string, err error)
	ReadRef(ctx context.Context, repo RepoRef, ref string) (sha string, err error)
	IsAncestor(ctx context.Context, repo RepoRef, ancestor, descendant string) (bool, error)
	// HasMergeCommits inspects all commits reachable from head but not base.
	HasMergeCommits(ctx context.Context, repo RepoRef, base, head string) (bool, error)
	// DeleteBranch deletes only expectedSHA; missing or changed refs are no-ops.
	DeleteBranch(ctx context.Context, repo RepoRef, branch, expectedSHA string, opts PushOptions) error
}

// MaxCommitHistoryCommits bounds general graph enumeration independently of
// the larger streaming ancestry-verification budget used by RevisionDiff.
const MaxCommitHistoryCommits = 10_000

// MaxFirstParentCommits bounds immutable queue composition reads. Merge/squash
// need one entry per member; rebase needs one per replayed source commit.
const MaxFirstParentCommits = 10_000

// CommitHistoryReader optionally enumerates commits reachable from head but not
// base, newest first in topological order. The result contains at most limit
// entries; truncated means more exist. An unreadable/incomplete graph is an error.
// This read-only capability does not attribute commits to a pusher.
// Limit must be in [1, MaxCommitHistoryCommits].
type CommitHistoryReader interface {
	CommitsBetween(ctx context.Context, repo RepoRef, base, head string, limit int) (commits []string, truncated bool, err error)
}

// FirstParentCommitReader enumerates immutable commits on the exact
// first-parent path from head back to, but excluding, base. Results are newest
// first. It is intentionally separate from CommitHistoryReader: callers that
// need queue-generated composition structure must not walk contributor merge
// parents or resolve a moving ref. Limit must be in [1, MaxFirstParentCommits].
type FirstParentCommitReader interface {
	FirstParentCommits(ctx context.Context, repo RepoRef, base, head string, limit int) (commits []string, truncated bool, err error)
}

// OutsidePushHistory enriches journal transitions without reading live refs.
// Production instances must have separate caches and credentials from workers.
type OutsidePushHistory interface {
	CommitHistoryReader
	IsAncestor(ctx context.Context, repo RepoRef, ancestor, descendant string) (bool, error)
}
