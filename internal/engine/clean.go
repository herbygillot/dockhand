package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/herbygillot/dockhand/internal/buildenv"
	"github.com/herbygillot/dockhand/internal/checks"
	"github.com/herbygillot/dockhand/internal/coord"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/history"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/progress"
	"github.com/herbygillot/dockhand/internal/remotewrite"
	"github.com/herbygillot/dockhand/internal/store"
)

// CleanStep is one thing clean would remove, or keeps and why.
type CleanStep struct {
	// What names it: "worktree ~/…", "branch dockhand/jq-4k2p",
	// "ada/macports-ports:dockhand/jq-4k2p".
	What string
	// Kept says why it stays; empty when it would be removed.
	Kept string
	// Why says why it goes, where that isn't its branch's kind's reason.
	Why string
	// Done is true once it was removed.
	Done bool
	// Unreached is a fork branch not looked at, since the fork couldn't be
	// reached for want of a key or credentials, which clean says in one
	// line where it counted each as kept (the bump batch after a reboot,
	// with no SSH key loaded: "kept 515").
	Unreached bool
	// Kind is what it is: a worktree, a local branch, a fork's branch, or
	// what a check left, which a command reads where it read What's words.
	Kind CleanKind
	// Said is a step clean can never take, a fork branch no remote pushes
	// to, that an earlier clean kept and said (model.Branch.CleanKept): it
	// stays kept, and on status --all's line, but isn't listed again, as
	// pr-34539's was on every clean (field testing).
	Said bool

	path   string
	remote string
	// repository is the fork a fork's or a check's branch is removed from.
	repository string
	name       string
	expected   string
}

// CleanKind is what a step of clean removes.
type CleanKind string

const (
	CleanWorktree  CleanKind = "worktree"
	CleanBranchRef CleanKind = "branch"
	CleanFork      CleanKind = "fork"
	CleanCheck     CleanKind = "check"
)

// CleanBranch is what clean would do for one merged branch.
type CleanBranch struct {
	Branch model.Branch
	// Merged is the commit the pull request was merged at.
	Merged model.ObjectID
	Steps  []CleanStep
	// Superseded says the ports master has at other versions than an
	// unmerged branch with work of its own started from, which a person
	// may look at before removing it.
	Superseded string
	// KeptRefs counts the refs dockhand kept for a merged branch with
	// nothing else left to remove, as an earlier clean that failed past
	// its last step leaves them, which this one removes (#212).
	KeptRefs int
}

// PlanClean previews removing what merged branches leave behind (Design
// v3 §6.13): the worktree, the local branch, and the fork's branch, each
// only while it still holds the merged commit. A dirty worktree, and work
// that went on past the merge, are kept. The branch's record stays, so it
// is still searchable.
//
// Closed branches, when asked for (clean --closed), lose their worktree,
// and what they left on your fork, the pull request's head while it holds
// what dockhand pushed and the checks' branches: their work isn't merged,
// so a Git branch with work of its own and dockhand's checkpoints stay,
// and the worktree is checked out again when it is next needed. An archived branch is cleaned by name, clean
// <name> (PlanCleanBranches).
func (e *Engine) PlanClean(ctx context.Context, states ...model.BranchState) ([]CleanBranch, error) {
	if len(states) == 0 {
		states = []model.BranchState{model.BranchMerged}
	}
	var branches []model.Branch
	if err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		var err error
		branches, err = r.Branches(store.BranchFilter{States: states})
		return err
	}); err != nil {
		return nil, err
	}
	return e.PlanCleanBranches(ctx, branches)
}

// PlanCleanBranches previews cleaning the branches named, each as PlanClean
// would by its state, and no other: the sand-runner session's person asked
// for one merged branch cleaned, and clean would have swept every merged
// branch, so the session did it by hand (batch 31). An open branch has
// nothing to clean, and is refused.
func (e *Engine) PlanCleanBranches(ctx context.Context, branches []model.Branch) ([]CleanBranch, error) {
	for _, branch := range branches {
		if branch.State == model.BranchOpen {
			return nil, fmt.Errorf("%s is open, so there's nothing to clean; clean takes a merged, closed, or archived branch, and dockhand archive sets one aside; %s", branch.ShortName(), ForgetWords(branch))
		}
	}
	var plans []CleanBranch
	for _, branch := range branches {
		planner := e.planCleanBranch
		if branch.State != model.BranchMerged {
			planner = e.planCleanWorktree
		}
		plan, err := planner(ctx, branch)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(plan.Steps, func(step CleanStep) bool { return !step.Said }) || plan.Superseded != "" {
			plans = append(plans, plan)
			continue
		}
		// A merged branch with nothing left to remove but the refs dockhand
		// kept for it, which an earlier clean that failed past its last
		// step left behind, is cleaned of those (the fault sweep, #212).
		if branch.State == model.BranchMerged && len(plan.Steps) == 0 {
			if left, err := e.keptRefs(ctx, branch); err == nil && len(left) > 0 {
				plan.KeptRefs = len(left)
				plans = append(plans, plan)
			}
		}
	}
	return plans, nil
}

// ForgetWords say how a branch set aside is thrown away, where archive
// keeps its Git branch for --undo: "dockhand clean --delete -b am-utils-6.2
// then forgets it for good". clean refused the open branch, archive kept
// the Git branch, and a clean then said "Nothing to remove" with
// dockhand/am-utils-6.2 still there (field testing, the outdated-ports
// session's note 24); archive's undo and delete's forgetting stay two
// steps.
func ForgetWords(branch model.Branch) string {
	return fmt.Sprintf("dockhand clean --delete -b %s then forgets it for good", branch.ShortName())
}

// ArchivedKept are the archived branches whose Git branch is still there,
// as archive keeps it for --undo: a clean removes none of it, and clean
// --delete forgets each.
func (e *Engine) ArchivedKept(ctx context.Context) ([]model.Branch, error) {
	var archived []model.Branch
	if err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		var err error
		archived, err = r.Branches(store.BranchFilter{States: []model.BranchState{model.BranchArchived}})
		return err
	}); err != nil {
		return nil, err
	}
	var kept []model.Branch
	for _, branch := range archived {
		ref, err := e.Repo.ReadRef(ctx, "refs/heads/"+branch.Name)
		if err != nil {
			return nil, err
		}
		if ref.Exists {
			kept = append(kept, branch)
		}
	}
	return kept, nil
}

// changesOnMaster reports whether every path a branch's commits change, from
// its base to head, is at head as the master dockhand last fetched has it,
// so removing the branch loses nothing; false where no master was fetched.
func (e *Engine) changesOnMaster(ctx context.Context, branch model.Branch, head string) (bool, error) {
	master, ok := e.lastMaster(ctx)
	if !ok {
		return false, nil
	}
	return e.changesOn(ctx, branch, head, master)
}

// changesOn reports whether every path a branch's commits change, from its
// base to head, is at head as master has it; false where the branch has no
// base.
func (e *Engine) changesOn(ctx context.Context, branch model.Branch, head string, master model.ObjectID) (bool, error) {
	if branch.Base == "" {
		return false, nil
	}
	trees, err := e.Repo.CommitTrees(ctx, []string{string(branch.Base), head, string(master)})
	if err != nil {
		return false, err
	}
	paths, err := e.Repo.ChangedPaths(ctx, trees[string(branch.Base)], trees[head])
	if err != nil {
		return false, err
	}
	for _, name := range paths {
		ours, _, err := e.Repo.File(ctx, trees[head], name)
		if err != nil {
			return false, err
		}
		theirs, _, err := e.Repo.File(ctx, trees[string(master)], name)
		if err != nil {
			return false, err
		}
		if ours != theirs {
			return false, nil
		}
	}
	return true, nil
}

func (e *Engine) planCleanBranch(ctx context.Context, branch model.Branch) (CleanBranch, error) {
	plan := CleanBranch{Branch: branch, Merged: pushedHead(branch)}
	head, _, err := e.Repo.Branch(ctx, branch.Name)
	hasBranch := err == nil
	if err != nil && !errors.Is(err, git.ErrBranchMissing) {
		return plan, err
	}
	beyond, why := "", ""
	if hasBranch && string(plan.Merged) != head {
		beyond = "it has commits beyond what was merged"
		if plan.Merged == "" {
			beyond = "the merged commit is not known"
		}
		// A branch retidied after its submit, whose tip isn't the merged
		// commit, loses nothing where master has every file its commits
		// change as its tip has it: xapian-core-dsq3, net-snmp-5.9.5.2,
		// and wasmedge-0.18.1 were kept on every clean (field testing).
		onMaster, err := e.changesOnMaster(ctx, branch, head)
		if err != nil {
			return plan, err
		}
		if onMaster {
			beyond, why = "", "its changes are on master"
		}
	}

	worktreeKept := false
	gone, err := e.goneWorktree(ctx, branch)
	if err != nil {
		return plan, err
	}
	if gone {
		// Its directory is gone and Git still records it: the record goes,
		// with nothing in it to keep (#403).
		plan.Steps = append(plan.Steps, CleanStep{What: "worktree " + branch.Worktree, Why: "its directory is already gone", Kind: CleanWorktree, path: branch.Worktree})
	} else if branch.Managed && exists(branch.Worktree) {
		step := CleanStep{What: "worktree " + branch.Worktree, Why: why, Kind: CleanWorktree, path: branch.Worktree}
		if beyond != "" {
			step.Kept = beyond
		} else if dirty, err := e.dirty(ctx, branch.Worktree); err != nil {
			return plan, err
		} else if dirty != "" {
			step.Kept = dirty
		}
		worktreeKept = step.Kept != ""
		plan.Steps = append(plan.Steps, step)
	}
	if hasBranch {
		step := CleanStep{What: "branch " + branch.Name, Why: why, Kind: CleanBranchRef, expected: head}
		switch {
		case beyond != "":
			step.Kept = beyond
		case worktreeKept:
			step.Kept = "the worktree it is checked out in is kept"
		default:
			removing := ""
			if branch.Managed {
				removing = branch.Worktree
			}
			if step.Kept, err = e.checkedOut(ctx, branch.Name, removing); err != nil {
				return plan, err
			}
		}
		plan.Steps = append(plan.Steps, step)
	}
	if plan.Merged != "" {
		remote, err := e.planCleanFork(ctx, branch, plan.Merged, "it has moved since the merge")
		if err != nil {
			return plan, err
		}
		plan.Steps = append(plan.Steps, remote...)
	}
	return plan, nil
}

// pushedHead is the commit dockhand last pushed to a branch's pull
// request, or the head it was last seen at; empty with no pull request.
func pushedHead(branch model.Branch) model.ObjectID {
	pr := branch.PullRequest
	if pr == nil {
		return ""
	}
	if pr.Observed != nil && pr.Observed.Head != "" {
		return pr.Observed.Head
	}
	return pr.Pushed
}

// planCleanFork plans removing what a branch left on your fork: its pull
// request's head, while it still holds pushed, the commit dockhand pushed
// (moved says why one that doesn't is kept), and the dockhand-check
// branches its GitHub checks left. A merged branch's, and a closed,
// archived, or forgotten one's alike: only the merged path reached them,
// so a pull request closed unmerged and a canceled check left theirs for
// good (the dig's I31). An adopted pull request's head is its author's,
// and MacPorts' repository is never yours to push to, so neither is
// removed: a committer who adopted a merged pull request had its
// author's branch in macports/macports-ports deleted (#112).
func (e *Engine) planCleanFork(ctx context.Context, branch model.Branch, pushed model.ObjectID, moved string) ([]CleanStep, error) {
	var steps []CleanStep
	repositories := []string{}
	if pr := branch.PullRequest; ownedHead(pr) {
		repository, name := pr.HeadParts()
		repositories = append(repositories, repository)
		step := CleanStep{What: pr.Head, Kind: CleanFork, expected: string(pushed), repository: repository}
		remote, err := e.remoteFor(ctx, repository)
		switch {
		case pushed == "":
		case err != nil:
			step.Kept = err.Error()
			step.Said = errors.Is(err, errNoRemote) && strings.Contains(branch.CleanKept, cleanKindWords[CleanFork]+" kept: "+step.Kept)
		case e.unreached(remote) != nil:
			// The fork refused this Mac once: asked again for each branch,
			// it was hundreds of refusals.
			step.Kept, step.Unreached = "it could not be read: "+e.unreached(remote).Error(), true
		default:
			step.remote = remote
			value, err := e.Repo.RemoteHead(ctx, remote, name)
			switch {
			case err != nil && (errors.Is(err, git.ErrSSHRefused) || errors.Is(err, git.ErrNoHTTPSCredentials)):
				e.unreachable(remote, err)
				step.Kept, step.Unreached = "it could not be read: "+err.Error(), true
			case err != nil:
				step.Kept = "it could not be read: " + err.Error()
			case !value.Exists:
				step = CleanStep{}
			case value.Object != string(pushed):
				step.Kept = moved
			}
		}
		if step.What != "" && pushed != "" {
			steps = append(steps, step)
		}
	} else {
		// With no pull request, its checks pushed to a fork of yours: each
		// remote's that pushes to one is looked at.
		forks, err := e.forkRepositories(ctx)
		if err != nil {
			return nil, err
		}
		repositories = forks
	}
	for _, repository := range repositories {
		checks, err := e.planCleanChecks(ctx, branch, repository, len(repositories) > 1)
		if err != nil {
			return nil, err
		}
		steps = append(steps, checks...)
	}
	return steps, nil
}

// forkRepositories are the GitHub repositories, other than MacPorts' own,
// the checkout's remotes push to, as hasForkRemote reads them.
func (e *Engine) forkRepositories(ctx context.Context) ([]string, error) {
	remotes, err := e.Repo.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	var repositories []string
	for _, remote := range remotes {
		name, err := e.forge().NameFromRemote(remote.PushURL)
		if err == nil && !strings.EqualFold(name, UpstreamRepository) && !slices.ContainsFunc(repositories, func(seen string) bool { return strings.EqualFold(seen, name) }) {
			repositories = append(repositories, name)
		}
	}
	return repositories, nil
}

// ownedHead reports whether a pull request's head branch is one dockhand
// pushed to a fork of yours: not an adopted pull request's, its author's,
// and never one in MacPorts' repository.
func ownedHead(pr *model.PullRequest) bool {
	if pr == nil || pr.Head == "" || pr.Adopted {
		return false
	}
	repository, _ := pr.HeadParts()
	return !strings.EqualFold(repository, UpstreamRepository)
}

// planCleanChecks finds the branches the github provider pushed to your
// fork for the branch's checks from before launch notes, each check's own (buildenv.CheckBranch),
// and one for each commit checked by a check from before branches were
// the check's (buildenv.LegacyCheckBranch), each removed only while it
// still holds that commit. The provider removes each once its check is
// done with the run, so these are the ones it left: one it couldn't
// remove, or a canceled check's. Where it may be one of several forks,
// absent says nothing of a remote that can't be read.
func (e *Engine) planCleanChecks(ctx context.Context, branch model.Branch, repository string, maybe bool) ([]CleanStep, error) {
	type checked struct {
		run      model.Run
		revision model.Revision
	}
	var checks []checked
	if err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		runs, err := r.Runs(store.RunFilter{Branch: branch.ID})
		if err != nil {
			return err
		}
		for _, run := range runs {
			plan, err := r.Plan(run.Plan)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(plan.Environments, func(e model.Environment) bool { return e.Provider == buildenv.GitHub }) {
				continue
			}
			// Launch notes give the provider the branch and expected commit.
			// AttemptLeftovers owns those branches, including after a merge,
			// so clean reports each once. This older path owns only checks
			// from before launch notes, whose names it must derive (#241).
			executions, err := r.Executions(run.ID)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(executions, func(x model.GuestExecution) bool {
				return x.Environment.Provider == buildenv.GitHub && x.Launch != "" && x.Launch != model.LaunchUnrecorded
			}) {
				continue
			}
			revision, err := r.Revision(run.Revision)
			if err != nil {
				return err
			}
			checks = append(checks, checked{run, revision})
		}
		return nil
	}); err != nil || len(checks) == 0 {
		return nil, err
	}
	remote, remoteErr := e.remoteFor(ctx, repository)
	var steps []CleanStep
	seen := map[string]bool{}
	for _, check := range checks {
		revision := check.revision
		commit := string(revision.Source.Commit)
		if revision.Kind == model.RevisionSnapshot {
			// A snapshot's commit is kept under refs/dockhand/revisions
			// while checks use it; without it, nothing was pushed.
			value, err := e.Repo.ReadRef(ctx, "refs/dockhand/revisions/"+string(revision.ID))
			if err != nil {
				return nil, err
			}
			if !value.Exists {
				continue
			}
			commit = value.Object
		}
		if len(commit) < 12 {
			continue
		}
		names := []string{buildenv.CheckBranch(commit, check.run.ID)}
		if remoteErr == nil {
			// One a check pushed before is looked for only where the fork
			// can be read, so a fork that can't isn't said twice.
			names = append(names, buildenv.LegacyCheckBranch(commit))
		}
		for _, name := range names {
			if seen[name] {
				continue
			}
			seen[name] = true
			step := CleanStep{What: repository + ":" + name, Kind: CleanCheck, name: name, expected: commit, repository: repository}
			if remoteErr != nil {
				step.Kept = remoteErr.Error()
				steps = append(steps, step)
				continue
			}
			step.remote = remote
			value, err := e.Repo.RemoteHead(ctx, remote, name)
			switch {
			case err != nil && maybe:
				continue
			case err != nil:
				step.Kept = "it could not be read: " + err.Error()
			case !value.Exists:
				continue
			case value.Object != commit:
				step.Kept = "it has moved since the check"
			}
			steps = append(steps, step)
		}
	}
	return steps, nil
}

// goneWorktree reports whether a branch's worktree of dockhand's has no
// directory and Git still records it (#403).
func (e *Engine) goneWorktree(ctx context.Context, branch model.Branch) (bool, error) {
	if !branch.Managed || branch.Worktree == "" || exists(branch.Worktree) {
		return false, nil
	}
	return e.Repo.Registered(ctx, branch.Worktree)
}

// checkedOut says where a branch is checked out, other than in the
// worktree clean is removing: your checkout, or a worktree dockhand didn't
// make or keeps. Deleting the branch would leave that checkout on a branch
// that's gone, as git branch -d refuses to, so it's kept.
func (e *Engine) checkedOut(ctx context.Context, branch, removing string) (string, error) {
	checkouts, err := e.Repo.Checkouts(ctx, branch)
	if err != nil {
		return "", err
	}
	for _, checkout := range checkouts {
		switch {
		case removing != "" && samePath(checkout, removing):
		case samePath(checkout, e.Repo.Root):
			return "it is checked out in your checkout; switch away first", nil
		default:
			return "it is checked out in " + checkout + "; switch away there first", nil
		}
	}
	return "", nil
}

// planCleanWorktree plans removing an unmerged branch's worktree, and its
// Git branch unless it holds work of its own, and what it left on your
// fork, its pull request's head while that holds the commit dockhand
// pushed and its checks' branches (planCleanFork): the Git branch keeps
// its commits either way.
func (e *Engine) planCleanWorktree(ctx context.Context, branch model.Branch) (CleanBranch, error) {
	plan, err := e.planCleanLocal(ctx, branch)
	if err != nil {
		return plan, err
	}
	remote, err := e.planCleanFork(ctx, branch, pushedHead(branch), "it has moved since dockhand pushed it")
	if err != nil {
		return plan, err
	}
	plan.Steps = append(plan.Steps, remote...)
	return plan, nil
}

// planCleanLocal plans removing an unmerged branch's worktree, and its Git
// branch, unless it holds work of its own. A branch with no worktree of
// dockhand's, as an adopted one may have none, is read all the same:
// clean --archived skipped the adopted pre-v3 zola branch before asking
// whether master supersedes it (the dogfood run with bf711891).
func (e *Engine) planCleanLocal(ctx context.Context, branch model.Branch) (CleanBranch, error) {
	plan := CleanBranch{Branch: branch}
	removing := ""
	gone, err := e.goneWorktree(ctx, branch)
	if err != nil {
		return plan, err
	}
	if gone {
		plan.Steps = append(plan.Steps, CleanStep{What: "worktree " + branch.Worktree, Why: "its directory is already gone", Kind: CleanWorktree, path: branch.Worktree})
		removing = branch.Worktree
	} else if branch.Managed && exists(branch.Worktree) {
		step := CleanStep{What: "worktree " + branch.Worktree, Kind: CleanWorktree, path: branch.Worktree}
		dirty, err := e.dirty(ctx, branch.Worktree)
		if err != nil {
			return plan, err
		}
		step.Kept = dirty
		plan.Steps = append(plan.Steps, step)
		if dirty != "" {
			return plan, nil
		}
		removing = branch.Worktree
	}
	// A Git branch with nothing master lacks holds no work, so it goes
	// with its worktree: clean --archived kept duckdb-cxx14's, which had no
	// commit beyond master (cleaning up duckdb-cxx14, finding 2). One with
	// work of its own stays, for path to check it out again.
	head, _, err := e.Repo.Branch(ctx, branch.Name)
	if err != nil {
		return plan, nil
	}
	master, ok := e.lastMaster(ctx)
	if !ok {
		master = branch.Base
	}
	if beyond, err := e.Repo.CountCommits(ctx, string(master), head); err != nil || beyond > 0 {
		// Work of its own stays; but one master supersedes, as the
		// adopted and archived pre-v3 zola branch was by 0.23.6, is said,
		// for a look (the dogfood run with fb2d195f).
		if err == nil {
			if moves, err := e.portMoves(ctx, string(master), head); err == nil {
				plan.Superseded = superseded(moves)
			}
		}
		return plan, nil
	}
	kept, err := e.checkedOut(ctx, branch.Name, removing)
	if err != nil {
		return plan, err
	}
	plan.Steps = append(plan.Steps, CleanStep{What: "branch " + branch.Name, Kind: CleanBranchRef, expected: head, Kept: kept, Why: "it has nothing master lacks"})
	return plan, nil
}

// dirty says why a worktree holds work of its own: uncommitted edits to
// tracked files, or untracked files.
func (e *Engine) dirty(ctx context.Context, directory string) (string, error) {
	worktree, err := git.Open(ctx, directory, e.options.git())
	if err != nil {
		return "", err
	}
	edited, err := worktree.TrackedChanges(ctx)
	if err != nil {
		return "", err
	}
	if len(edited) > 0 {
		return "it has uncommitted edits to " + listPaths(edited), nil
	}
	untracked, err := worktree.Untracked(ctx)
	if err != nil {
		return "", err
	}
	if len(untracked) > 0 {
		return "it has untracked files: " + listPaths(untracked), nil
	}
	return "", nil
}

// remoteFor is the push URL of the Git remote for a GitHub repository.
func (e *Engine) remoteFor(ctx context.Context, repository string) (string, error) {
	remotes, err := e.Repo.Remotes(ctx)
	if err != nil {
		return "", err
	}
	for _, remote := range remotes {
		if name, err := e.forge().NameFromRemote(remote.PushURL); err == nil && strings.EqualFold(name, repository) {
			return remote.PushURL, nil
		}
	}
	return "", fmt.Errorf("%w %s", errNoRemote, repository)
}

// errNoRemote is no Git remote of the checkout's pushing to a repository,
// which no clean can change.
var errNoRemote = errors.New("no Git remote pushes to")

// ApplyClean removes what the plans would, checking each again as it goes,
// and marks each step done. Steps that are kept are left alone.
func (e *Engine) ApplyClean(ctx context.Context, plans []CleanBranch) ([]CleanBranch, error) {
	for _, plan := range plans {
		if !slices.ContainsFunc(plan.Steps, func(step CleanStep) bool {
			return step.Kept == "" && (step.Kind == "check" || step.Kind == "fork" && ownedHead(plan.Branch.PullRequest))
		}) {
			continue
		}
		login, err := e.forge().Login(ctx)
		if err != nil {
			return plans, err
		}
		ctx = e.writeAccount(ctx, login.Account)
		break
	}
	var failed []error
branches:
	for i := range plans {
		plan := &plans[i]
		for j := range plan.Steps {
			step := &plan.Steps[j]
			if step.Kept != "" {
				continue
			}
			var err error
			switch step.Kind {
			case "worktree":
				// One whose directory is already gone counts as removed,
				// Git's record of it removed, this one's alone, as git
				// worktree remove does for a directory that's missing and
				// refuses for a locked one; clean stopped on reading it
				// (field testing's note 100, #403).
				if !exists(step.path) {
					err = e.removeMissingWorktree(ctx, step.path)
					break
				}
				if dirty, dirtyErr := e.dirty(ctx, step.path); dirtyErr != nil || dirty != "" {
					step.Kept = dirty
					err = dirtyErr
					break
				}
				err = e.Repo.RemoveWorktree(ctx, step.path)
				if err == nil {
					_ = os.Remove(step.path)
				}
			case "branch":
				// A worktree found dirty while clean ran keeps its branch.
				if slices.ContainsFunc(plan.Steps, func(s CleanStep) bool { return s.Kind == CleanWorktree && s.Kept != "" }) {
					step.Kept = "the worktree it is checked out in is kept"
					continue
				}
				// So does one checked out anywhere, now its worktree is gone.
				if step.Kept, err = e.checkedOut(ctx, plan.Branch.Name, ""); err != nil || step.Kept != "" {
					break
				}
				// One already gone counts as removed, as its worktree does.
				var ref git.RefValue
				if ref, err = e.Repo.ReadRef(ctx, "refs/heads/"+plan.Branch.Name); err != nil || !ref.Exists {
					break
				}
				err = e.Repo.DeleteBranch(ctx, plan.Branch.Name, step.expected)
			case "fork":
				// Asked again as it's removed, whatever planned it (#112).
				if !ownedHead(plan.Branch.PullRequest) {
					step.Kept = "it is the pull request's author's, not yours"
					continue
				}
				repository, name := plan.Branch.PullRequest.HeadParts()
				err = remotewrite.Delete(ctx, e.Repo, remotewrite.Made, repository, step.remote, name, git.RefValue{Exists: true, Object: step.expected})
			case "check":
				err = remotewrite.Delete(ctx, e.Repo, remotewrite.Made, step.repository, step.remote, step.name, git.RefValue{Exists: true, Object: step.expected})
			}
			if err != nil {
				var conflict *git.RefConflict
				if errors.As(err, &conflict) {
					step.Kept = "it moved while clean ran"
					continue
				}
				// What was removed before it is said, where the timeline
				// lost it (#211), and clean goes on to the other branches,
				// whose removals are said with the failure (#403).
				failed = append(failed, fmt.Errorf("removing %s: %w", step.What, err))
				// A record that can't be kept stops it: nothing more is
				// removed that the timeline wouldn't say.
				if err := e.cleanEvent(ctx, *plan); err != nil {
					return plans, errors.Join(append(failed, err)...)
				}
				continue branches
			}
			step.Done = step.Kept == ""
		}
		var removed []string
		everything := true
		for _, step := range plan.Steps {
			if step.Done {
				removed = append(removed, step.What)
			}
			everything = everything && step.Done
		}
		// Checkpoints and snapshots go only with everything else, and only
		// for merged work: kept work may still want a restore.
		if everything && plan.Branch.State == model.BranchMerged {
			if err := e.dropRefs(ctx, plan.Branch); err != nil {
				failed = append(failed, err)
				if err := e.cleanEvent(ctx, *plan); err != nil {
					return plans, errors.Join(append(failed, err)...)
				}
				continue branches
			}
		}
		if len(removed) > 0 {
			if err := e.cleanEvent(ctx, *plan); err != nil {
				return plans, errors.Join(append(failed, err)...)
			}
		}
		// What it kept is said where status --all lists the branch, as
		// "fork branch kept: it moved while clean ran".
		if err := e.keepCleanWords(ctx, plan); err != nil {
			return plans, errors.Join(append(failed, err)...)
		}
	}
	return plans, errors.Join(failed...)
}

// removeMissingWorktree removes Git's record of a worktree whose directory
// is gone, this one's alone: git worktree prune would take any other's whose
// volume is away. One Git doesn't record is removed already.
func (e *Engine) removeMissingWorktree(ctx context.Context, directory string) error {
	registered, err := e.Repo.Registered(ctx, directory)
	if err != nil || !registered {
		return err
	}
	return e.Repo.RemoveWorktree(ctx, directory)
}

// cleanEvent records what clean removed of a branch, where it removed
// anything.
func (e *Engine) cleanEvent(ctx context.Context, plan CleanBranch) error {
	var removed []string
	for _, step := range plan.Steps {
		if step.Done {
			removed = append(removed, step.What)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	return e.Store.Update(ctx, e.Repository, func(tx store.Tx) error {
		_, err := tx.AppendEvent(model.Event{At: e.now(), Branch: plan.Branch.ID, Kind: model.EventBranchClean, Level: model.LevelInfo,
			Message: "removed " + strings.Join(removed, ", ")})
		return err
	})
}

// cleanKindWords say what a step of clean is, for what clean kept.
var cleanKindWords = map[CleanKind]string{CleanWorktree: "worktree", CleanBranchRef: "Git branch", CleanFork: "fork branch", CleanCheck: "check branch"}

// Words are what a step of the kind removes or keeps: "worktree", "Git
// branch", "fork branch", or "check branch".
func (k CleanKind) Words() string { return cleanKindWords[k] }

// keepCleanWords records on the branch what clean kept of it, and why
// (model.Branch.CleanKept), or nothing where it kept nothing.
func (e *Engine) keepCleanWords(ctx context.Context, plan *CleanBranch) error {
	var kept []string
	for _, step := range plan.Steps {
		if step.Kept != "" {
			kept = append(kept, cleanKindWords[step.Kind]+" kept: "+step.Kept)
		}
	}
	words := strings.Join(kept, "; ")
	return e.Store.Update(ctx, e.Repository, func(tx store.Tx) error {
		branch, err := tx.Branch(plan.Branch.ID)
		if err != nil || branch.CleanKept == words {
			return err
		}
		branch.CleanKept = words
		plan.Branch.CleanKept = words
		return tx.UpdateBranch(branch)
	})
}

// dropRefs removes the refs dockhand kept for a merged branch: its
// checkpoints, with the indexes they kept, where they hold what each
// kept, and its snapshots' commits.
func (e *Engine) dropRefs(ctx context.Context, branch model.Branch) error {
	changes, err := e.keptRefs(ctx, branch)
	if err != nil || len(changes) == 0 {
		return err
	}
	return e.Repo.UpdateRefs(ctx, changes)
}

// keptRefs are the deletions of the refs dockhand kept for a branch, its
// checkpoints' and its snapshots', that are still there.
func (e *Engine) keptRefs(ctx context.Context, branch model.Branch) ([]git.RefChange, error) {
	var names []string
	var checkpoints []model.Checkpoint
	if err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		var err error
		if checkpoints, err = r.Checkpoints(branch.ID); err != nil {
			return err
		}
		revisions, err := r.Revisions(branch.ID)
		for _, revision := range revisions {
			names = append(names, "refs/dockhand/revisions/"+string(revision.ID))
		}
		return err
	}); err != nil {
		return nil, err
	}
	var changes []git.RefChange
	for _, checkpoint := range checkpoints {
		kept, err := history.KeptRefs(ctx, e.Repo, checkpoint)
		if err != nil {
			return nil, err
		}
		changes = append(changes, kept...)
	}
	for _, name := range names {
		value, err := e.Repo.ReadRef(ctx, name)
		if err != nil {
			return nil, err
		}
		if value.Exists {
			changes = append(changes, git.RefChange{Name: name, Expected: value})
		}
	}
	return changes, nil
}

// Leftover is an environment a provider made for a check that is still
// there, such as a Tart clone, and what clean does with it.
type Leftover struct {
	buildenv.Leftover
	// Run is the check it was made for, when one of this checkout's, and
	// Execution the attempt that made it.
	Run       *model.Run
	Execution *model.GuestExecution
	// Kept says why it stays; empty when it would be removed.
	Kept string
	// Spared is retention policy, separate from Kept's live judgment.
	// SparedUntil is zero for an asked clone and its expiry for a failure clone.
	Spared      bool
	SparedUntil time.Time
	// Done is true once it was removed.
	Done bool
}

// SparedReason describes retention applied by clean, not a provider or
// process judgment in Kept.
func (l Leftover) SparedReason() string {
	if !l.Spared {
		return ""
	}
	if l.Failed {
		return "kept for dockhand shell until " + l.SparedUntil.Local().Format("Jan 2 15:04")
	}
	return "kept for dockhand shell"
}

// Changes are what checks have changed of the person's own, as the local
// provider does a prefix on this Mac: each building there now, and each a
// check left changed when its process ended first, with how to put it
// back (buildenv.ChangingProvider). A provider that can't say is passed
// over: status still says the rest.
func (e *Engine) Changes(ctx context.Context) []buildenv.Change {
	var changes []buildenv.Change
	for _, name := range slices.Sorted(maps.Keys(e.Providers)) {
		if provider, ok := e.Providers[name].(buildenv.ChangingProvider); ok {
			found, err := provider.Changes(ctx)
			if err == nil {
				changes = append(changes, found...)
			}
		}
	}
	return changes
}

// PutBack puts back what a check changed of the person's own and left,
// kept or stopped before it could put it back, by its provider's own
// put-back (buildenv.PuttingBackProvider), as dockhand undo check-N asks,
// saying how it goes: the places it put back. One that left nothing to
// put back is said so.
func (e *Engine) PutBack(ctx context.Context, run model.Run, progress func(string)) ([]string, error) {
	var places []string
	for _, name := range slices.Sorted(maps.Keys(e.Providers)) {
		provider, ok := e.Providers[name].(buildenv.PuttingBackProvider)
		if !ok {
			continue
		}
		place, found, err := provider.PutBack(ctx, run.Name(), progress)
		if err != nil {
			return places, err
		}
		if found {
			places = append(places, place)
		}
	}
	if len(places) == 0 {
		return nil, fmt.Errorf("%s has no recorded changes to put back", run.Name())
	}
	return places, nil
}

// forgetKept removes the clones the branch's checks kept for dockhand
// shell (model.Plan.Keep).
func (e *Engine) forgetKept(ctx context.Context, branch model.BranchID, plan model.Plan) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(e.Providers)), func(provider buildenv.Provider) bool {
		_, ok := provider.(buildenv.LeftoverProvider)
		return ok
	}) {
		return nil
	}
	session, err := e.Session(ctx, model.SessionForeground)
	if err != nil {
		return err
	}
	defer session.End(context.WithoutCancel(ctx))
	leftovers, err := e.planLeftovers(ctx, session, true)
	if err != nil {
		return err
	}
	var replacing []Leftover
	for _, leftover := range leftovers {
		if leftover.KeptAt.IsZero() || leftover.Run == nil || leftover.Kept != "" {
			continue
		}
		remove := leftover.Failed && (leftover.Run.Branch == branch || !leftover.Spared)
		if !leftover.Failed && leftover.Run.Branch == branch && plan.Keep && leftover.Execution != nil {
			remove = slices.ContainsFunc(plan.Environments, func(environment model.Environment) bool {
				return sameTartRelease(leftover.Execution.Environment, environment)
			})
		}
		if remove {
			leftover.Spared = false
			replacing = append(replacing, leftover)
		}
	}
	removed, err := e.RemoveLeftovers(ctx, session, replacing)
	// The plan said these go; one the provider left, as a clone dockhand
	// shell is in, is said as not removed (field testing's kept-clone
	// pass, #291).
	for _, leftover := range removed {
		if !leftover.Done && leftover.Kept != "" {
			progress.Report(ctx, "%s, kept by %s, was not removed: %s", leftover.What, leftover.Run.Name(), leftover.Kept)
		}
	}
	return err
}

func sameTartRelease(a, b model.Environment) bool {
	return a.Provider == b.Provider && a.Platform == b.Platform
}

func (e *Engine) keptCloneReplacements(ctx context.Context, branch model.BranchID, plan model.Plan) ([]model.KeptCloneReplacement, error) {
	session, err := e.Session(ctx, model.SessionForeground)
	if err != nil {
		return nil, err
	}
	defer session.End(context.WithoutCancel(ctx))
	leftovers, err := e.PlanLeftovers(ctx, session)
	if err != nil {
		return nil, err
	}
	var replacements []model.KeptCloneReplacement
	for _, leftover := range leftovers {
		if !leftover.Spared || leftover.Failed || leftover.Kept != "" || leftover.Run == nil || leftover.Execution == nil || leftover.Run.Branch != branch {
			continue
		}
		if slices.ContainsFunc(plan.Environments, func(environment model.Environment) bool {
			return sameTartRelease(leftover.Execution.Environment, environment)
		}) {
			replacements = append(replacements, model.KeptCloneReplacement{Check: leftover.Run.Name(), Release: checks.DescribeEnvironment(leftover.Execution.Environment)})
		}
	}
	return replacements, nil
}

// PlanLeftovers finds what providers left of checks, and which plain clean may
// remove. A provider removes its environment when the attempt using it
// ends, and a run's next attempt removes an earlier one's, so what is left
// was either in use or made by a process that died with no later attempt
// to follow. An environment is removed only when a check of this checkout
// made it and no live process drives that check: any later attempt makes
// its own. One whose check is running is kept, and so is one no check of
// this checkout made, since another checkout's database may be using it.
//
// Asked clones and unexpired, in-cap failure clones are spared. Failure
// clones past their age or provider's cap are removable.
func (e *Engine) PlanLeftovers(ctx context.Context, session *coord.Session) ([]Leftover, error) {
	return e.planLeftoversWithAsked(ctx, session, true, true)
}

// planLeftovers is PlanLeftovers, sparing asked clones and unexpired failure
// clones where spareKept, as automatic cleanup does.
func (e *Engine) planLeftovers(ctx context.Context, session *coord.Session, spareKept bool) ([]Leftover, error) {
	return e.planLeftoversWithAsked(ctx, session, spareKept, false)
}

func (e *Engine) planLeftoversWithAsked(ctx context.Context, session *coord.Session, spareKept, preserveAsked bool) ([]Leftover, error) {
	var all []Leftover
	for _, name := range slices.Sorted(maps.Keys(e.Providers)) {
		provider, ok := e.Providers[name].(buildenv.LeftoverProvider)
		if !ok {
			continue
		}
		found, err := e.providerLeftovers(ctx, provider)
		if err != nil {
			return all, fmt.Errorf("listing what %s checks left: %w", name, err)
		}
		for _, reported := range found {
			reported.Provider = name
			leftover := Leftover{Leftover: reported, Kept: reported.Kept}
			if !reported.ListingProblem() {
				if err := e.judgeLeftover(ctx, session, &leftover); err != nil {
					return all, err
				}
			}
			if !reported.KeptAt.IsZero() && leftover.Kept == "" {
				if !reported.Failed && (spareKept || preserveAsked) {
					leftover.Spared = true
				} else if reported.Failed {
					until := reported.KeptAt.Add(KeptFailedFor)
					if spareKept && e.now().Before(until) {
						leftover.Spared, leftover.SparedUntil = true, until
					}
				}
			}
			all = append(all, leftover)
		}
	}
	if spareKept {
		all = capFailureClones(all, 4)
	}
	return all, nil
}

// capFailureClones leaves at most newest failure clones per provider in
// automatic cleanup's plan. A running clone remains protected by Kept.
func capFailureClones(leftovers []Leftover, limit int) []Leftover {
	byProvider := map[string][]int{}
	for i, leftover := range leftovers {
		if leftover.Failed && !leftover.KeptAt.IsZero() {
			byProvider[leftover.Provider] = append(byProvider[leftover.Provider], i)
		}
	}
	for _, indexes := range byProvider {
		slices.SortFunc(indexes, func(a, b int) int {
			return leftovers[b].KeptAt.Compare(leftovers[a].KeptAt)
		})
		for _, i := range indexes[min(limit, len(indexes)):] {
			leftovers[i].Spared = false
			leftovers[i].SparedUntil = time.Time{}
		}
	}
	return leftovers
}

func (e *Engine) judgeLeftover(ctx context.Context, session *coord.Session, leftover *Leftover) error {
	if err := e.leftoverRun(ctx, leftover); err != nil {
		return err
	}
	if leftover.Run == nil {
		leftover.Kept = "no check of this checkout made it"
		return nil
	}
	if leftover.SettledOnly && !leftover.Run.State.Terminal() {
		leftover.Kept = leftover.Run.Name() + " can still be resumed"
		return nil
	}
	holder, err := session.Holder(ctx, checks.RunResource(leftover.Run.ID))
	if holder != nil {
		leftover.Kept = leftover.Run.Name() + " is running"
	}
	return err
}

// leftoverRun finds the check of this checkout a leftover was made for,
// and the attempt that made it; neither where none was.
func (e *Engine) leftoverRun(ctx context.Context, leftover *Leftover) error {
	leftover.Run, leftover.Execution = nil, nil
	return e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		var execution model.GuestExecution
		if leftover.Leftover.Execution != "" {
			var err error
			execution, err = r.Execution(leftover.Leftover.Execution)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if execution.Environment.Provider != leftover.Provider || execution.Launch != leftover.Ref {
				return nil
			}
		} else {
			executions, err := r.ExecutionsReferred(leftover.Ref)
			if err != nil || len(executions) == 0 {
				return err
			}
			execution = executions[len(executions)-1]
		}
		run, err := r.Run(execution.Run)
		leftover.Run, leftover.Execution = &run, &execution
		return err
	})
}

// BranchLeftovers are what the branches' checks left in their providers:
// the clones they kept for dockhand shell, and any environment one left
// when its process died, each judged as PlanLeftovers judges it, one whose
// check is running kept and said. A clean naming the branches removes
// them, and clean --delete before it forgets them.
func (e *Engine) BranchLeftovers(ctx context.Context, branches ...model.BranchID) ([]Leftover, error) {
	session, err := e.Session(ctx, model.SessionForeground)
	if err != nil {
		return nil, err
	}
	defer session.End(context.WithoutCancel(ctx))
	all, err := e.planLeftoversWithAsked(ctx, session, false, false)
	return slices.DeleteFunc(all, func(leftover Leftover) bool {
		return !leftover.ListingProblem() && (leftover.Run == nil || !slices.Contains(branches, leftover.Run.Branch))
	}), err
}

// KeptClones are the clones this checkout's checks kept for dockhand
// shell, each with its check and attempt, the newest check's first. This
// asks only local Leftovers, never AttemptLeftovers: entering a kept clone
// must not depend on GitHub's network or login (#241).
func (e *Engine) KeptClones(ctx context.Context) ([]Leftover, error) {
	var kept []Leftover
	for _, name := range slices.Sorted(maps.Keys(e.Providers)) {
		provider, ok := e.Providers[name].(buildenv.LeftoverProvider)
		if !ok {
			continue
		}
		found, err := provider.Leftovers(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing what %s checks left: %w", name, err)
		}
		for _, reported := range found {
			if reported.KeptAt.IsZero() {
				continue
			}
			reported.Provider = name
			leftover := Leftover{Leftover: reported, Kept: reported.Kept}
			if err := e.leftoverRun(ctx, &leftover); err != nil {
				return nil, err
			}
			if leftover.Run != nil && leftover.Execution != nil {
				kept = append(kept, leftover)
			}
		}
	}
	slices.SortStableFunc(kept, func(a, b Leftover) int { return b.Run.Number - a.Run.Number })
	return kept, nil
}

// providerLeftovers gives providers the recorded attempts too: a GitHub
// push can leave a branch without ever recording a run URL (#241).
func (e *Engine) providerLeftovers(ctx context.Context, provider buildenv.LeftoverProvider) ([]buildenv.Leftover, error) {
	listing, ok := provider.(buildenv.AttemptLeftovers)
	if !ok {
		return provider.Leftovers(ctx)
	}
	var attempts []model.GuestExecution
	if err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		runs, err := r.Runs(store.RunFilter{})
		if err != nil {
			return err
		}
		for _, run := range runs {
			executions, err := r.Executions(run.ID)
			if err != nil {
				return err
			}
			for _, execution := range executions {
				if execution.Environment.Provider == provider.Name() {
					attempts = append(attempts, execution)
				}
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return listing.AttemptLeftovers(ctx, attempts)
}

// removeLeftover checks a launch note again under its launch lock and the
// check's lease. A driver stopped before its last attempt's settlement
// can still be resumed, so its shared branch stays (#241).
func (e *Engine) removeLeftover(ctx context.Context, provider buildenv.LeftoverProvider, leftover *Leftover) error {
	if leftover.Leftover.Execution != "" && leftover.Execution != nil {
		release, err := e.checks().LaunchLock(leftover.Execution.ID).Hold(ctx, 30*time.Second)
		if err != nil {
			return err
		}
		defer release()
		if err := e.leftoverRun(ctx, leftover); err != nil {
			return err
		}
		if leftover.Run == nil {
			leftover.Kept = "no check of this checkout made it"
			return nil
		}
		if leftover.SettledOnly && !leftover.Run.State.Terminal() {
			leftover.Kept = leftover.Run.Name() + " can still be resumed"
			return nil
		}
	}
	return provider.RemoveLeftover(ctx, leftover.Ref)
}

// RemoveLeftovers removes what PlanLeftovers found removable. Each goes
// under its check's lease, so no process takes the check up while its
// environment is removed; one a process took up since is kept.
func (e *Engine) RemoveLeftovers(ctx context.Context, session *coord.Session, leftovers []Leftover) ([]Leftover, error) {
	var problems []error
	for i := range leftovers {
		leftover := &leftovers[i]
		provider, ok := e.Providers[leftover.Provider].(buildenv.LeftoverProvider)
		if leftover.Kept != "" || leftover.Spared || leftover.Run == nil || !ok {
			continue
		}
		lease, holder, err := session.TakeIfUnattended(ctx, checks.RunResource(leftover.Run.ID))
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if holder != nil {
			leftover.Kept = leftover.Run.Name() + " is running"
			continue
		}
		err = e.removeLeftover(ctx, provider, leftover)
		releaseErr := session.Release(context.WithoutCancel(ctx), lease)
		if errors.Is(err, buildenv.ErrLeftoverRunning) && releaseErr == nil {
			leftover.Kept = buildenv.ErrLeftoverRunning.Error()
			continue
		}
		if errors.Is(err, buildenv.ErrLeftoverGone) && releaseErr == nil {
			// Another process removed it under the same lease first.
			leftover.Kept = "already removed"
			continue
		}
		if err == nil || errors.Is(err, buildenv.ErrLeftoverGone) {
			err = releaseErr
		}
		var moved *git.RefConflict
		if errors.As(err, &moved) {
			leftover.Kept = "it moved since the check"
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("removing %s: %w", leftover.What, err))
			continue
		}
		if leftover.Kept != "" {
			continue
		}
		leftover.Done = true
		if err := e.Store.Update(ctx, e.Repository, func(tx store.Tx) error {
			_, err := session.Emit(tx, model.Event{At: e.now(), Branch: leftover.Run.Branch, Run: leftover.Run.ID, Kind: model.EventCleanup, Level: model.LevelInfo,
				Message: fmt.Sprintf("removed %s, left by %s", leftover.What, leftover.Run.Name())})
			return err
		}); err != nil {
			problems = append(problems, err)
		}
	}
	return leftovers, errors.Join(problems...)
}

// reclaim removes, of the provider's environments refs names, those a
// check left whose owner is gone, judged and removed as cleanup removes
// them: a check of this checkout made it, no live process holds that
// check's lease, and it isn't kept for dockhand shell. A check waiting for
// one of the Mac's VM slots asks it each time it counts again (#239). It
// only reads unless something is removable; the removals go under a
// session of their own, so the waiting check's own session, which may
// drive the check whose VM it is, never takes that check's lease. It
// returns one line for each it removed.
func (e *Engine) reclaim(ctx context.Context, judge *coord.Session, provider string, refs []string) ([]string, error) {
	leftovers, ok := e.Providers[provider].(buildenv.LeftoverProvider)
	if !ok || len(refs) == 0 {
		return nil, nil
	}
	found, err := e.providerLeftovers(ctx, leftovers)
	if err != nil {
		return nil, err
	}
	var removable []Leftover
	for _, reported := range found {
		if !slices.Contains(refs, reported.Ref) || !reported.KeptAt.IsZero() {
			continue
		}
		reported.Provider = provider
		leftover := Leftover{Leftover: reported, Kept: reported.Kept}
		if err := e.judgeLeftover(ctx, judge, &leftover); err != nil {
			return nil, err
		}
		if leftover.Kept == "" {
			removable = append(removable, leftover)
		}
	}
	if len(removable) == 0 {
		return nil, nil
	}
	session, err := e.Session(ctx, model.SessionForeground)
	if err != nil {
		return nil, err
	}
	defer session.End(context.WithoutCancel(ctx))
	done, err := e.RemoveLeftovers(ctx, session, removable)
	var said []string
	for _, leftover := range done {
		if leftover.Done {
			said = append(said, fmt.Sprintf("removed %s, left by %s: its check is no longer running", leftover.What, leftover.Run.Name()))
		}
	}
	return said, err
}

// superseded says the ports master declares at other versions than a
// branch started from, as a newer update in master leaves them; empty
// where it has none.
func superseded(moves []portMove) string {
	var moved []string
	for _, move := range moves {
		if move.master != move.was {
			moved = append(moved, fmt.Sprintf("%s at %s, where the branch took %s to %s", move.port, move.master, move.was, move.mine))
		}
	}
	if len(moved) == 0 {
		return ""
	}
	return "master has " + strings.Join(moved, "; ")
}

// portMove is a port a branch changes, with the version its Portfile
// declares where the branch started, in the branch, and on master.
type portMove struct {
	port, was, mine, master string
}

// portMoves are the ports a branch changes whose Portfiles declare their
// versions as literals (portfile.DeclaredVersion), where it started and on
// master; one that doesn't says nothing.
func (e *Engine) portMoves(ctx context.Context, master, head string) ([]portMove, error) {
	base, err := e.Repo.MergeBase(ctx, head, master)
	if err != nil {
		return nil, err
	}
	trees, err := e.Repo.CommitTrees(ctx, []string{base, head, master})
	if err != nil {
		return nil, err
	}
	changed, err := e.Repo.ChangedPaths(ctx, trees[base], trees[head])
	if err != nil {
		return nil, err
	}
	declared := func(tree, directory string) (string, bool) {
		_, data, err := e.Repo.File(ctx, tree, directory+"/Portfile")
		if err != nil || data == nil {
			return "", false
		}
		return portfile.DeclaredVersion(data, "")
	}
	var moves []portMove
	for _, directory := range macports.ScopeOf(changed).Ports {
		was, ok := declared(trees[base], directory)
		now, okNow := declared(trees[master], directory)
		if !ok || !okNow {
			continue
		}
		mine, _ := declared(trees[head], directory)
		moves = append(moves, portMove{port: path.Base(directory), was: was, mine: mine, master: now})
	}
	return moves, nil
}

// unreachedRemotes are the remotes this run found refusing this Mac, for
// want of a key or credentials, by URL.
type unreachedRemotes struct {
	mu      sync.Mutex
	refused map[string]error
}

// unreached is why a remote refused this Mac in this run; nil where it
// didn't.
func (e *Engine) unreached(remote string) error {
	e.unreachedRemotes.mu.Lock()
	defer e.unreachedRemotes.mu.Unlock()
	return e.unreachedRemotes.refused[remote]
}

func (e *Engine) unreachable(remote string, err error) {
	e.unreachedRemotes.mu.Lock()
	defer e.unreachedRemotes.mu.Unlock()
	if e.unreachedRemotes.refused == nil {
		e.unreachedRemotes.refused = map[string]error{}
	}
	e.unreachedRemotes.refused[remote] = err
}
