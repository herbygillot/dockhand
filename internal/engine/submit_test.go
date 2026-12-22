package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/branchstate"
	"github.com/herbygillot/dockhand/internal/buildenv"
	"github.com/herbygillot/dockhand/internal/forge"
	"github.com/herbygillot/dockhand/internal/forge/forgetest"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/fidelity"
	"github.com/herbygillot/dockhand/internal/macports/prdescription"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/refusal"
	"github.com/herbygillot/dockhand/internal/remotewrite"
	"github.com/herbygillot/dockhand/internal/store"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

func TestSubmitPlanPreviewUpstreamAgreesWithPublicationHolds(t *testing.T) {
	t.Parallel()
	accepted := model.UpstreamChange{Kind: "license", Path: "LICENSE", Message: "upstream's LICENSE changed", Hold: true, Rule: "license-changed"}
	undecided := model.UpstreamChange{Kind: "build", Path: "Makefile", Message: "upstream's Makefile changed", Hold: true, Rule: "build-file"}
	allowed := model.UpstreamChange{Kind: "dependency", Path: "go.mod", Message: "upstream: go.mod changed", Hold: true, Rule: "local-policy"}
	plan := SubmitPlan{
		Upstream: []PortComparison{{Port: "neonmodem", Comparison: model.UpstreamComparison{Changes: []model.UpstreamChange{accepted, undecided, allowed}}}},
		Decided: map[string]model.Decision{"neonmodem license-changed": {
			Subject: "neonmodem license-changed", Answer: model.Accepted, Words: "the license remains free",
		}},
		allowed: func(port string) []string {
			if port == "neonmodem" {
				return []string{"local-policy"}
			}
			return nil
		},
	}

	preview := plan.PreviewUpstream()
	require.Len(t, preview, 1)
	var previewHolds []model.Concern
	for _, finding := range preview[0].Changes {
		if finding.Change.Hold {
			previewHolds = append(previewHolds, finding.Change.Concern("neonmodem"))
		}
	}
	require.Equal(t, plan.PublicationHolds(), previewHolds, "the preview and the publication gate use the same hold judgment")
	require.Equal(t, "the license remains free", preview[0].Changes[0].Accepted)
	require.False(t, preview[0].Changes[0].Change.Hold)
	require.True(t, preview[0].Changes[2].Allowed, "the view words this finding as allowed by holds.allow")
	require.False(t, preview[0].Changes[2].Change.Hold, "today the preview shows a holds.allow finding as held even though the gate lets it through")
}

func TestNoCheckStopsOnlyUnresolvedBuildHolds(t *testing.T) {
	t.Parallel()
	patch := model.UpstreamChange{Kind: "patch", Path: "patch.diff", Message: "patch.diff doesn't apply", Hold: true, Rule: "patch-rejected"}
	judgment := model.UpstreamChange{Kind: "license", Path: "LICENSE", Message: "upstream's LICENSE changed", Hold: true, Rule: "license-changed"}
	plan := SubmitPlan{Request: SubmitRequest{NoCheck: true}, Upstream: []PortComparison{{Port: "jq", Comparison: model.UpstreamComparison{Changes: []model.UpstreamChange{patch, judgment}}}}}
	require.Equal(t, []string{"patch.diff doesn't apply [patch-rejected]"}, HoldRuleLines(plan.NoCheckHolds()))
	plan.blockNoCheckBuildHolds()
	require.Len(t, plan.Blocks, 1)
	require.Equal(t, branchstate.BlockNoCheckBuildHold, plan.Blocks[0].Kind)

	plan.Decided = map[string]model.Decision{"jq patch-rejected": {Subject: "jq patch-rejected", Answer: model.Accepted, Words: "reviewed"}}
	require.Empty(t, plan.NoCheckHolds(), "a decision resolves the build hold")
	plan.Blocks, plan.Blocking = nil, nil
	plan.blockNoCheckBuildHolds()
	require.Empty(t, plan.Blocks, "PlanSubmit doesn't add a block after decide")

	plan.Decided = nil
	plan.allowed = func(string) []string { return []string{"patch-rejected"} }
	require.Empty(t, plan.NoCheckHolds(), "holds.allow resolves the build hold")
	plan.Blocks, plan.Blocking = nil, nil
	plan.blockNoCheckBuildHolds()
	require.Empty(t, plan.Blocks, "PlanSubmit doesn't add a block when holds.allow permits the rule")

	plan.allowed = nil
	plan.Request.NoCheck = false
	require.Empty(t, plan.NoCheckHolds(), "a submission resting on a check isn't stopped here")
}

// A source that moved after the check submit relies on stops the
// person's own submission too: the check built what the tag named then,
// so the pull request's checksums and its "Tested on" would describe
// another source (field testing's note 101, fluent-bit; #401). A decision
// on those two commits lets it go; holds.allow doesn't, nor does a move
// before the check, which the check built, or any other hold.
func TestASourceThatMovedAfterItsCheckStopsThePersonsSubmit(t *testing.T) {
	t.Parallel()
	checked, now := model.ObjectID(strings.Repeat("a", 40)), model.ObjectID(strings.Repeat("b", 40))
	tag := model.Concern{Origin: model.FromUpstream, Port: "fluent-bit", Rule: model.RuleTagMoved, Subject: model.MovedSubject(checked, now), Class: model.Introduced, Detail: "v5.2.2 now names bbbbbbb, not aaaaaaa, as when check-1236 built it"}
	branch := tag
	branch.Port, branch.Rule, branch.Detail = "tool", model.RuleSourceMoved, "tool: git.branch main moved"
	release := model.Concern{Origin: model.FromUpstream, Port: "other", Rule: model.RuleReleaseMoved, Subject: model.MovedSubject(now, checked), Class: model.Introduced, Detail: "other's release moved before its check"}
	license := model.Concern{Origin: model.FromUpstream, Port: "fluent-bit", Rule: "license-changed", Detail: "upstream's LICENSE changed"}
	plan := SubmitPlan{Moved: []model.Concern{tag, branch, release, license}}
	plan.blockMovedSources()
	require.Len(t, plan.Blocks, 2, "the two moves after the check, not the one before it, nor the license")
	require.Equal(t, branchstate.BlockSourceMoved, plan.Blocks[0].Kind)
	require.Equal(t, "fluent-bit's source moved after its check: v5.2.2 now names bbbbbbb, not aaaaaaa, as when check-1236 built it. The pull request's checksums and its tested-on table would describe a source its ref no longer names. Run dockhand checksums fluent-bit and check again, or, where the move is known to be harmless, dockhand decide tag-moved -p fluent-bit --because \"…\"", plan.Blocking[0])
	refused := branchstate.Publish(branchstate.Publication{Branch: "fluent-bit-5.2.2", Blocks: plan.Blocks, Holds: plan.PublicationHolds()}, branchstate.Mode{Answered: model.AnsweredAsked}, Vocabulary{})
	require.NotNil(t, refused, "the person's own submit doesn't go ahead")

	require.Equal(t, "tool's source moved after its check: tool: git.branch main moved. The pull request's tested-on table would describe a source its ref no longer names. Check again, or, where the move is known to be harmless, dockhand decide source-moved -p tool --because \"…\"", plan.Blocking[1], "a cloned source has no checksums")

	plan = SubmitPlan{Moved: []model.Concern{tag}, Decided: map[string]model.Decision{model.ConcernSubject(tag): {Subject: model.ConcernSubject(tag), Answer: model.Accepted, Words: "the move added only a CI workflow"}}}
	plan.blockMovedSources()
	require.Empty(t, plan.Blocks, "a decision on those two commits lets it go")

	plan = SubmitPlan{Moved: []model.Concern{tag}, allowed: func(string) []string { return []string{model.RuleTagMoved} }}
	plan.blockMovedSources()
	require.Len(t, plan.Blocks, 1, "holds.allow doesn't: it answers for every branch, not these commits")
	require.Equal(t, []model.Concern{tag}, plan.PublicationHolds(), "nor does it let the hold go, so status keeps it and decide finds its commits")
	require.Equal(t, []model.Concern{tag}, holding([]model.Concern{tag}, plan.allowed), "status's holds")

	plan = SubmitPlan{Moved: []model.Concern{release, license}}
	plan.blockMovedSources()
	require.Empty(t, plan.Blocks)
	require.Nil(t, branchstate.Publish(branchstate.Publication{Branch: "other", Holds: plan.PublicationHolds()}, branchstate.Mode{Answered: model.AnsweredAsked}, Vocabulary{}), "any other hold still lets the person's submit go ahead")
}

func TestAdoptedPullRequestBasisAndPushUseTheSameFreshAuthorization(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		maintainer bool
		role       string
		invited    bool
	}{
		{name: "maintainer edits off", role: "write"},
		{name: "permission missing", maintainer: true, role: "read"},
		{name: "both yes", maintainer: true, role: "write", invited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := forgetest.New("", "")
			fake.Role = tc.role
			pr := forge.PullRequest{Ref: forge.PullRequestRef{Forge: forge.GitHub, Repository: UpstreamRepository, Number: 34999}, Author: "ada", MaintainerCanModify: tc.maintainer}
			fake.Theirs = map[int]forge.PullRequest{34999: pr}
			e := &Engine{Forge: fake}
			plan := SubmitPlan{}
			err := e.mayPushTheirs(t.Context(), &plan, "ada", pr)
			basis, basisErr := e.pullRequestBasis(t.Context(), &model.PullRequest{Repository: UpstreamRepository, Number: 34999, Adopted: true}, "ada")
			if tc.invited {
				require.NoError(t, err)
				require.NoError(t, basisErr)
				require.Empty(t, plan.Blocking)
				require.Equal(t, remotewrite.Invited, basis)
			} else {
				require.NoError(t, err)
				require.Error(t, basisErr)
				var rejected *refusal.Refusal
				require.ErrorAs(t, basisErr, &rejected)
				require.Equal(t, refusal.Unsupported, rejected.Kind())
				require.Equal(t, []refusal.Next{{Verb: refusal.VerbSubmit, Args: []string{"--ready"}}}, rejected.Next)
				require.NotEmpty(t, plan.Blocking)
				require.NotEqual(t, remotewrite.Invited, basis)
			}
		})
	}
}

// withFork gives the clone a fork remote and the engine a fake GitHub.
func (f fixture) withFork(t *testing.T, e *Engine) *forgetest.GitHub {
	fork := filepath.Join(filepath.Dir(f.upstream), "fork.git")
	testsupport.Git(t, filepath.Dir(f.upstream), "clone", "-q", "--bare", f.upstream, fork)
	testsupport.Git(t, f.clone, "remote", "add", "fork", fork)
	fake := forgetest.New(f.upstream, fork)
	// GitHub opens a pull request on the engine's day, as the fixture's
	// clock has it.
	fake.Clock = e.now
	e.Forge = fake
	return fake
}

// committedUpdate starts a branch, updates jq, and tidies it into a commit.
func committedUpdate(t *testing.T, e *Engine) model.Branch {
	t.Helper()
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	return branch
}

// A closed or merged pull request from a branch of the same name, which
// isn't this branch's, is an earlier one: a new one opens beside it, and
// the plan names it. rc3's closed test pull request had dead-ended rc5's
// update of go-reflex to the same version (the rc5 full stage, A4).
func TestAnEarlierClosedPullRequestOfTheSameNameIsntThisOnes(t *testing.T) {
	t.Parallel()
	for _, state := range []forge.PullRequestState{forge.PullRequestClosed, forge.PullRequestMerged} {
		f := setup(t)
		e, _ := f.withPreparer(t)
		fake := f.withFork(t, e)
		branch := committedUpdate(t, e)
		fake.PRs[1] = &forge.PullRequest{Ref: forge.PullRequestRef{Forge: forge.GitHub, Repository: UpstreamRepository, Number: 1},
			HeadRepository: "ada/macports-ports", HeadBranch: "dockhand/jq-update", State: state, Title: "[testing] jq: update to 1.8.1"}

		plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
		require.NoError(t, err, state)
		require.Nil(t, plan.Existing)
		require.NotNil(t, plan.Earlier)
		require.Equal(t, 1, plan.Earlier.Ref.Number)
		submitted, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
		require.NoError(t, err)
		require.True(t, submitted.Created, "a new pull request")
		require.NotEqual(t, 1, submitted.PullRequest.Ref.Number)
	}
}

func TestSubmitWithoutACheckSaysSoAndOpensThePullRequest(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Blocking, 1)
	require.Contains(t, plan.Blocking[0], "no check has finished for this commit's files")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.ErrorContains(t, err, "can't submit yet")
	require.Empty(t, fake.Created)

	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Types: []string{"enhancement"}})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	require.Equal(t, "jq: update to 1.8.1", plan.Title)
	require.Equal(t, "ada/macports-ports:dockhand/jq-update", plan.Head())
	require.Equal(t, []string{"jq"}, plan.Ports)
	require.False(t, plan.Replaces)
	require.Contains(t, plan.Body, "#### Description\n\n###### Type(s)\n\n- [ ] bugfix\n- [x] enhancement\n- [ ] security fix\n")
	require.Contains(t, plan.Body, "Submitted with `dockhand submit --no-check`; no Dockhand check result is included.")
	require.Contains(t, plan.Body, "- [x] followed our [Commit Message Guidelines]")
	require.Contains(t, plan.Body, "- [x] checked that there aren't other open [pull requests]")
	require.Contains(t, plan.Body, "- [ ] checked your Portfile with `port lint`?")

	submitted, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.True(t, submitted.Created)
	require.True(t, submitted.Pushed)
	require.Equal(t, 34901, submitted.PullRequest.Ref.Number)
	head := testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD")
	require.Equal(t, model.ObjectID(head), fake.ForkHead("dockhand/jq-update"), "the fork has the commit")

	require.NoError(t, e.Store.View(t.Context(), e.Repository, func(r store.Reader) error {
		recorded, err := r.Branch(branch.ID)
		require.NoError(t, err)
		require.Equal(t, 34901, recorded.PullRequest.Number)
		require.Equal(t, model.ObjectID(head), recorded.PullRequest.Pushed)
		event, found, err := r.LatestBranchEvent(branch.ID, model.EventBranchPush)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, event.At, recorded.PullRequest.PushedAt)
		require.Equal(t, fmt.Sprintf("pushed %s to #%d", model.ObjectID(head).Short(), recorded.PullRequest.Number), event.Message)
		require.Equal(t, plan.Body, recorded.PullRequest.Body)
		return nil
	}))
}

func TestNoCheckBuildHoldRefusesBeforeAnyPush(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	plan.Upstream = append(plan.Upstream, PortComparison{Port: "jq", Comparison: model.UpstreamComparison{Changes: []model.UpstreamChange{{
		Kind: "patch", Path: "patch.diff", Message: "patch.diff doesn't apply", Hold: true, Rule: "patch-rejected",
	}}}})
	plan.blockNoCheckBuildHolds()
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.ErrorContains(t, err, "--no-check is refused")
	require.Empty(t, fake.Created)
	require.Empty(t, testsupport.Git(t, fake.Fork, "branch", "--list", "dockhand/jq-update"), "the branch was not pushed to the fork")
	plan.Decided = map[string]model.Decision{"jq patch-rejected": {Subject: "jq patch-rejected", Answer: model.Accepted, Words: "reviewed"}}
	plan.Blocks, plan.Blocking = nil, nil
	plan.blockNoCheckBuildHolds()
	submitted, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err, "deciding the hold lets the unchecked submission proceed")
	require.True(t, submitted.Created)

	g := setup(t)
	e2, _ := g.withPreparer(t)
	fake2 := g.withFork(t, e2)
	branch2 := committedUpdate(t, e2)
	allowedPlan, err := e2.PlanSubmit(t.Context(), SubmitRequest{Branch: branch2, NoCheck: true})
	require.NoError(t, err)
	allowedPlan.Upstream = append(allowedPlan.Upstream, PortComparison{Port: "jq", Comparison: model.UpstreamComparison{Changes: []model.UpstreamChange{{
		Kind: "patch", Path: "patch.diff", Message: "patch.diff doesn't apply", Hold: true, Rule: "patch-rejected",
	}}}})
	e2.options.AllowHolds = []string{"patch-rejected"}
	allowedPlan.blockNoCheckBuildHolds()
	_, err = e2.ApplySubmit(t.Context(), allowedPlan, model.AnsweredAsked)
	require.NoError(t, err, "allowing the rule lets the unchecked submission proceed")
	require.Len(t, fake2.Created, 1)
}

// A branch whose change record moves a port's version is an enhancement,
// whoever wrote its commits: abook's hand-made update ticked none (the
// abook session, 2026-10-28). A revbump ticks nothing, and --type says
// what it is.
func TestABranchThatUpdatesAPortIsAnEnhancement(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Contains(t, plan.Body, "###### Type(s)\n\n- [ ] bugfix\n- [x] enhancement\n- [ ] security fix\n")

	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Types: []string{"bugfix"}})
	require.NoError(t, err)
	require.Contains(t, plan.Body, "###### Type(s)\n\n- [x] bugfix\n- [ ] enhancement\n- [ ] security fix\n", "--type says what it is")

	// A hand-made update: its change record, as the evaluator makes one,
	// moves jq's version.
	hand, err := e.Start(t.Context(), StartRequest{Name: "jq-by-hand"})
	require.NoError(t, err)
	testsupport.WriteFiles(t, hand.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.9\n"})
	testsupport.Git(t, hand.Worktree, "add", "--sparse", "textproc/jq/Portfile")
	testsupport.Git(t, hand.Worktree, "commit", "-q", "-m", "jq: update to 1.9")
	tree := model.ObjectID(strings.TrimSpace(testsupport.Git(t, hand.Worktree, "rev-parse", "HEAD^{tree}")))
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error {
		return tx.RecordChange(model.ChangeRecord{Branch: hand.ID, Tree: tree, Base: hand.Base, Directory: "textproc/jq", Policy: fidelity.ChangePolicy, At: at,
			Ports: []model.SubportChange{{Port: "jq", Kind: model.SubportChanged, Fields: []model.FieldChange{{Field: "version", From: "1.7.1", To: "1.9"}}}}})
	}))
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: hand, NoCheck: true})
	require.NoError(t, err)
	require.Contains(t, plan.Body, "###### Type(s)\n\n- [ ] bugfix\n- [x] enhancement\n- [ ] security fix\n", "a hand-made update")

	rebuild, err := e.Start(t.Context(), StartRequest{Name: "jq-rebuild"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: rebuild, Action: model.EditRevbump, Port: "jq", Subject: "rebuild for oniguruma"})
	require.NoError(t, err)
	tidy, err := e.PlanTidy(t.Context(), TidyRequest{Branch: rebuild})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), tidy)
	require.NoError(t, err)
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: rebuild, NoCheck: true})
	require.NoError(t, err)
	require.Contains(t, plan.Body, "###### Type(s)\n\n- [ ] bugfix\n- [ ] enhancement\n- [ ] security fix\n", "a rebuild ticks nothing")
}

func TestSubmitUpdatesThePullRequestAndKeepsAPersonsDescription(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	first, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	branch, err = e.Resolve(t.Context(), "jq-update")
	require.NoError(t, err)

	// Review asks for a change; it is edited in and tidied into the commit.
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# reviewed\n"})
	tidy, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), tidy)
	require.NoError(t, err)

	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	require.NotNil(t, plan.Existing)
	require.True(t, plan.Replaces, "the tidied commit replaces the pushed one")
	require.False(t, plan.BodyKept)
	require.Equal(t, DescriptionSections{Description: SectionCurrent, Types: SectionCurrent, TestedOn: SectionCurrent}, plan.Sections)
	// --type names the Type(s) of a pull request already open, as of a new
	// one: the person named them.
	typed, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Types: []string{"bugfix"}})
	require.NoError(t, err)
	require.Contains(t, typed.Body, "- [x] bugfix")
	require.Equal(t, DescriptionSections{Description: SectionCurrent, Types: SectionRefreshed, TestedOn: SectionCurrent}, typed.Sections)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.Len(t, fake.Created, 1)
	require.Empty(t, fake.Updated, "the push is the update; the title and description had nothing new")
	require.Equal(t, model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD")), fake.ForkHead("dockhand/jq-update"))
	pushedBranch, err := e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	pushedAt := pushedBranch.PullRequest.PushedAt
	require.False(t, pushedAt.IsZero())
	e.options.Now = func() time.Time { return pushedAt.Add(time.Hour) }

	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Title: "jq: update to 1.8.1, reviewed"})
	require.NoError(t, err)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.Equal(t, first.PullRequest.Ref.Number, fake.Updated[0].ExistingPR.Number)
	require.Equal(t, "jq: update to 1.8.1, reviewed", fake.PRs[first.PullRequest.Ref.Number].Title, "--title retitles")
	afterEdit, err := e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	require.Equal(t, pushedAt, afterEdit.PullRequest.PushedAt, "an edit without a push preserves the time")

	// Someone edits the description on GitHub; dockhand leaves it be.
	fake.PRs[first.PullRequest.Ref.Number].Body = "My own words.\n"
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# reviewed twice\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-am", "jq: note the second review")
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.True(t, plan.BodyKept)
	require.Equal(t, "My own words.\n", plan.Body)
	require.False(t, plan.Replaces, "a new commit on top adds to the history")

	// And someone else pushes to the branch before this submit runs.
	other := filepath.Join(t.TempDir(), "other")
	testsupport.Git(t, t.TempDir(), "clone", "-q", "-b", "dockhand/jq-update", fake.Fork, other)
	testsupport.WriteFiles(t, other, map[string]string{"README": "theirs\n"})
	testsupport.Git(t, other, "add", "README")
	testsupport.Git(t, other, "commit", "-q", "-m", "their change")
	testsupport.Git(t, other, "push", "-q", "origin", "dockhand/jq-update")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.ErrorIs(t, err, ErrStaleSubmit, "the push is conditional on the head submit saw")
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Len(t, plan.Blocking, 1)
	require.Contains(t, plan.Blocking[0], "someone else pushed to #34901")
	require.NotEmpty(t, plan.OthersPushed, "the preview's Push line says it won't push (the rc6 full stage, D-S1)")

	// Built on what they pushed, the branch goes, their commit kept beneath
	// it (py-coremltools, #35220, field testing at 7a38bfff).
	theirs := strings.TrimSpace(testsupport.Git(t, other, "rev-parse", "HEAD"))
	testsupport.Git(t, branch.Worktree, "fetch", "-q", fake.Fork, "dockhand/jq-update")
	testsupport.Git(t, branch.Worktree, "reset", "-q", "--hard", theirs)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# on theirs\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-am", "jq: on their change")
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	require.Empty(t, plan.OthersPushed)
	require.False(t, plan.Replaces)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.Equal(t, model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD")), fake.ForkHead("dockhand/jq-update"))

	// Made from what they pushed, as theirs amended in turn, which
	// MacPorts' one commit a change asks for, it goes too: the branch was
	// at their commit (#35220, the Vx language port session at a0470412).
	testsupport.Git(t, other, "pull", "-q", "--rebase=false", "origin", "dockhand/jq-update")
	testsupport.WriteFiles(t, other, map[string]string{"README": "theirs, again\n"})
	testsupport.Git(t, other, "commit", "-q", "-am", "their second change")
	testsupport.Git(t, other, "push", "-q", "origin", "dockhand/jq-update")
	again := strings.TrimSpace(testsupport.Git(t, other, "rev-parse", "HEAD"))
	testsupport.Git(t, branch.Worktree, "fetch", "-q", fake.Fork, "dockhand/jq-update")
	testsupport.Git(t, branch.Worktree, "reset", "-q", "--hard", again)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# amended over theirs\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-a", "--amend", "-m", "jq: amended from theirs")
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.True(t, plan.Replaces, "the amend replaces their commit")
	require.Empty(t, plan.Blocking, "made from it, as the branch's reflog shows")
	require.Equal(t, model.ObjectID(again), plan.Amended, "the preview names the commit only the reflog vouches for")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.Equal(t, model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD")), fake.ForkHead("dockhand/jq-update"))

	// Pulled, reset away, and replaced by an amend of the branch's own
	// commit, theirs is someone else's push still, though the reflog once
	// saw it: the replacement isn't theirs amended (the rc4 full stage,
	// D-S1, herbyg-test/macports-ports#84).
	ours := strings.TrimSpace(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD"))
	testsupport.Git(t, other, "pull", "-q", "--rebase=false", "origin", "dockhand/jq-update")
	testsupport.WriteFiles(t, other, map[string]string{"README": "theirs, a third time\n"})
	testsupport.Git(t, other, "commit", "-q", "-am", "their third change")
	testsupport.Git(t, other, "push", "-q", "origin", "dockhand/jq-update")
	third := strings.TrimSpace(testsupport.Git(t, other, "rev-parse", "HEAD"))
	testsupport.Git(t, branch.Worktree, "fetch", "-q", fake.Fork, "dockhand/jq-update")
	testsupport.Git(t, branch.Worktree, "reset", "-q", "--hard", third)
	testsupport.Git(t, branch.Worktree, "reset", "-q", "--hard", ours)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# amended over ours\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-a", "--amend", "-m", "jq: amended from ours")
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Len(t, plan.Blocking, 1)
	require.Contains(t, plan.Blocking[0], "someone else pushed to #34901")
	require.Equal(t, model.ObjectID(third), plan.OthersPushed)
}

// A pull request's title that dockhand took from the commits it last
// pushed follows its commits to a newer release, and the plan says so:
// ship continued croc-11.6.1's #36310 with "croc: update to 11.6.2", and
// it stayed "croc: update to 11.6.1" (field testing's croc update,
// 2026-11-01). A title a person edited on GitHub, an adopted pull
// request's, and one --title gives stay theirs.
func TestADockhandTitleFollowsItsCommits(t *testing.T) {
	t.Parallel()
	// submitted opens jq's pull request as "jq: update to 1.8.1" and moves
	// the branch's commit to "jq: update to 1.8.2", which submit plans.
	submitted := func(t *testing.T, before func(e *Engine, fake *forgetest.GitHub, branch model.Branch, number int), request SubmitRequest) (*Engine, *forgetest.GitHub, SubmitPlan) {
		t.Helper()
		f := setup(t)
		e, _ := f.withPreparer(t)
		fake := f.withFork(t, e)
		branch := committedUpdate(t, e)
		plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
		require.NoError(t, err)
		require.Equal(t, "jq: update to 1.8.1", plan.Title)
		first, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
		require.NoError(t, err)
		branch, err = e.Resolve(t.Context(), "jq-update")
		require.NoError(t, err)
		if before != nil {
			before(e, fake, branch, first.PullRequest.Ref.Number)
		}
		testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.2\n"})
		testsupport.Git(t, branch.Worktree, "commit", "-q", "-a", "--amend", "-m", "jq: update to 1.8.2")
		request.Branch, request.NoCheck = branch, true
		plan, err = e.PlanSubmit(t.Context(), request)
		require.NoError(t, err)
		require.NotNil(t, plan.Existing)
		return e, fake, plan
	}

	t.Run("dockhand's", func(t *testing.T) {
		t.Parallel()
		e, fake, plan := submitted(t, nil, SubmitRequest{})
		require.True(t, plan.Retitled)
		require.Equal(t, "jq: update to 1.8.2", plan.Title)
		_, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
		require.NoError(t, err)
		require.Len(t, fake.Updated, 1)
		require.Equal(t, "jq: update to 1.8.2", fake.PRs[plan.Existing.PullRequest.Ref.Number].Title)
	})
	t.Run("edited on GitHub after the preview", func(t *testing.T) {
		t.Parallel()
		e, fake, plan := submitted(t, nil, SubmitRequest{})
		require.True(t, plan.Retitled)
		fake.PRs[plan.Existing.PullRequest.Ref.Number].Title = "jq: update to 1.8.2, my words"
		_, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
		require.NoError(t, err)
		require.Equal(t, "jq: update to 1.8.2, my words", fake.PRs[plan.Existing.PullRequest.Ref.Number].Title, "the person's edit stands")
	})
	t.Run("a person's", func(t *testing.T) {
		t.Parallel()
		_, _, plan := submitted(t, func(_ *Engine, fake *forgetest.GitHub, _ model.Branch, number int) {
			fake.PRs[number].Title = "jq: update to 1.8.1, my words"
		}, SubmitRequest{})
		require.False(t, plan.Retitled)
		require.Equal(t, "jq: update to 1.8.1, my words", plan.Title)
	})
	t.Run("adopted", func(t *testing.T) {
		t.Parallel()
		_, _, plan := submitted(t, func(e *Engine, _ *forgetest.GitHub, branch model.Branch, _ int) {
			branch.PullRequest.Adopted = true
			require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error { return tx.UpdateBranch(branch) }))
			require.NoError(t, e.AllowAdopted(t.Context(), branch))
		}, SubmitRequest{})
		require.False(t, plan.Retitled)
		require.Equal(t, "jq: update to 1.8.1", plan.Title)
	})
	t.Run("--title", func(t *testing.T) {
		t.Parallel()
		_, _, plan := submitted(t, nil, SubmitRequest{Title: "jq: update to 1.8.2, reviewed"})
		require.False(t, plan.Retitled)
		require.Equal(t, "jq: update to 1.8.2, reviewed", plan.Title)
	})
}

func TestSubmitNeedsCommittedWorkAndYourFork(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	fake := forgetest.New(f.upstream, "")
	e.Forge = fake

	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.ErrorContains(t, err, "these edits are not committed: textproc/jq/Portfile")
	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Head: true})
	require.ErrorContains(t, err, "has no commits above master yet")

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	// A preview pushes nothing, so no fork holds the plan, which says the
	// way on, rather than refusing it; applying it refuses (rc1's quick
	// stage, B2 and C15).
	held, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Equal(t, PushNoFork, held.Push())
	require.Contains(t, held.Blocking, "no Git remote pushes to a fork of macports/macports-ports that ada owns; fork it on GitHub, then git remote add fork https://github.com/ada/macports-ports.git")
	_, err = e.ApplySubmit(t.Context(), held, model.AnsweredAsked)
	require.Error(t, err)
	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Types: []string{"update"}})
	require.ErrorContains(t, err, `--type "update" is not one of the template's`)
}

// checked records a finished check of the branch's head tree: jq changed,
// harbor-viewer an extra from --also.
func checked(t *testing.T, e *Engine, branch model.Branch, jq, viewer model.Outcome) {
	t.Helper()
	checkedWith(t, e, branch, jq, viewer, nil)
}

// checkedWith is checked, with its execution and jq's result as alter
// leaves them.
func checkedWith(t *testing.T, e *Engine, branch model.Branch, jq, viewer model.Outcome, alter func(execution *model.GuestExecution, jq *model.TargetResult)) {
	t.Helper()
	checkedAs(t, e, branch, false, jq, viewer, alter)
}

// checkedAs is checkedWith, jq a port the branch adds where added, as a
// new port's check is planned.
func checkedAs(t *testing.T, e *Engine, branch model.Branch, added bool, jq, viewer model.Outcome, alter func(execution *model.GuestExecution, jq *model.TargetResult)) {
	t.Helper()
	head := model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD"))
	tree := model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD^{tree}"))
	at := time.Now().UTC().Truncate(time.Millisecond)
	tahoe := model.Environment{Provider: "tart", Platform: model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"}, DeveloperTools: model.DeveloperToolsXcode}
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error {
		revision := model.Revision{ID: model.RevisionID(store.NewID("rev")), Branch: branch.ID, Kind: model.RevisionCommit, Source: model.Source{Commit: head, Tree: tree, Base: branch.Base}, Head: head, CreatedAt: at}
		plan := model.Plan{ID: model.PlanID(store.NewID("plan")), Revision: revision.ID, Environments: []model.Environment{tahoe}, Tests: model.TestsDeclared, CreatedAt: at,
			Targets: []model.PlanTarget{
				{ID: "jq", Target: model.Target{Name: "jq"}, Directory: "textproc/jq", Kind: model.Substantive, Role: model.Changed, Added: added},
				{ID: "harbor-viewer", Target: model.Target{Name: "harbor-viewer"}, Directory: "graphics/harbor-viewer", Kind: model.Unchanged, Role: model.Also},
			},
			Builds: []model.EnvironmentPlan{{Environment: tahoe, Order: []model.TargetID{"jq", "harbor-viewer"}}}}
		number, err := tx.NextRunNumber()
		if err != nil {
			return err
		}
		state := model.RunPassed
		switch {
		case jq != model.OutcomePassed || viewer != model.OutcomePassed && viewer != "":
			state = model.RunFailed
		case viewer == "":
			state = model.RunAttention
		}
		runRecord := model.Run{ID: model.RunID(store.NewID("run")), Branch: branch.ID, Revision: revision.ID, Plan: plan.ID, Number: number, Origin: model.OriginPerson, State: model.RunQueued, CreatedAt: at}
		execution := model.GuestExecution{ID: model.ExecutionID(store.NewID("tart")), Run: runRecord.ID, Environment: tahoe, Attempt: 1, State: model.ExecutionWaiting, CreatedAt: at,
			Observed: model.Observed{MacOS: "26.6.2", Build: "25G71", Architecture: "arm64", Xcode: "26.6", XcodeBuild: "17F42", Tools: "26.6.0.0.1781586589"}}
		jqResult := model.TargetResult{Execution: execution.ID, Target: "jq", Outcome: jq, Tests: model.TestsPassed, RecordedAt: at}
		if jq == model.OutcomeFailed {
			jqResult.Phase, jqResult.Tests = model.PhaseInstall, model.TestsNone
		}
		if alter != nil {
			alter(&execution, &jqResult)
		}
		for _, step := range []func() error{
			func() error { return tx.AddRevision(revision) },
			func() error { return tx.AddPlan(plan) },
			func() error { return tx.AddRun(runRecord) },
			func() error { return tx.AddExecution(execution) },
			func() error { return tx.RecordResult(jqResult) },
			func() error {
				if viewer == "" {
					return nil // the check didn't reach it
				}
				// The viewer links oniguruma, which it doesn't declare: a
				// link hold where the provider reads links.
				result := model.TargetResult{Execution: execution.ID, Target: "harbor-viewer", Outcome: viewer, Tests: model.TestsNone, RecordedAt: at,
					Links: []model.Link{{Binary: "/opt/local/bin/viewer", Library: "/opt/local/lib/libonig.5.dylib", Port: "oniguruma"}}}
				if viewer == model.OutcomeFailed {
					result.Phase = model.PhaseInstall
				}
				return tx.RecordResult(result)
			},
		} {
			if err := step(); err != nil {
				return err
			}
		}
		for _, next := range []model.RunState{model.RunRunning, state} {
			runRecord.State = next
			if next == state {
				runRecord.FinishedAt = &at
			}
			if err := tx.UpdateRun(runRecord); err != nil {
				return err
			}
		}
		return nil
	}))
}

// submit --accept --standing takes a changed port whose every failure is a
// dependency failing to install, with no baseline, and records the
// acceptance for every branch: a later submission takes it unasked, until
// the dependency's version or the image changes (the person's choice,
// 2026-10-18).
func TestAStandingAcceptanceIsRecordedAndTaken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	gcc := model.FailedDependency{Name: "libgcc15", Version: "15.2.0_1"}
	dependencyFailed := func(identity string) func(*model.GuestExecution, *model.TargetResult) {
		return func(execution *model.GuestExecution, jq *model.TargetResult) {
			execution.Identity = identity
			jq.Phase, jq.Dependency, jq.Detail = model.PhaseDependencies, gcc, "Failed to build libgcc15: command execution failed"
		}
	}
	checkedWith(t, e, branch, model.OutcomeFailed, model.OutcomePassed, dependencyFailed("image sha256:12; setup 3"))

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Blocking, "nothing accepts it yet")
	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Standing: true})
	require.ErrorContains(t, err, "--standing takes the ports --accept names")
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}, Standing: true})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	require.Equal(t, AcceptedStanding, plan.Accepted["jq"].Kind)
	require.Contains(t, plan.Body, "| jq | ✗ a dependency failed, accepted: standing: libgcc15 15.2.0_1 fails on this image¹ |")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)

	// Taken unasked by a later submission of the same failure; not once
	// the image is another.
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	require.Equal(t, AcceptedStanding, plan.Accepted["jq"].Kind)
	checkedWith(t, e, branch, model.OutcomeFailed, model.OutcomePassed, dependencyFailed("image sha256:13; setup 3"))
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Blocking, "a new image lapses it")
}

func TestSubmitFollowsThePublicationRule(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)

	checked(t, e, branch, model.OutcomePassed, model.OutcomeFailed)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Blocking, 1)
	require.Contains(t, plan.Blocking[0], "harbor-viewer (an extra from --also) did not pass in check-1. If the failure was not caused by this branch, acknowledge it with --accept harbor-viewer")
	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
	require.ErrorContains(t, err, "this port passed in check-1; there is no failure to accept")

	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"harbor-viewer"}})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	require.Regexp(t, `###### Tested on\n\nmacOS 26\.6\.2 25G71 arm64\nXcode 26\.6 17F42 · tart: built in a clean VM \(Run ID: tart_[a-z0-9]{16} - checked in check-1\)\n\n\| Port \| macOS 26 \|\n`, plan.Body,
		"what the guest reported, in the template's words, and the run and check it was in")
	require.NotContains(t, plan.Body, "Checked by dockhand", "each run names its check")
	require.True(t, strings.HasPrefix(plan.Body, "Submitted by **[dockhand](https://github.com/herbygillot/dockhand)**\n\n#### Description\n\n"), "dockhand's line opens the description")
	require.Regexp(t, "\n\n- \\[dockhand\\]\\(https://github\\.com/herbygillot/dockhand\\) ver\\. \\S+\n$", plan.Body, "and its version closes it")
	require.Regexp(t, "\n- \\[ \\] checked that the Portfile's most important .+\n\n<!-- dockhand -->\n\n- \\[dockhand\\]", plan.Body,
		"a comment GitHub doesn't show ends the checklist, so dockhand's line isn't taken for its last item")
	require.Contains(t, plan.Body, "| jq | ✓ tests passed |\n| harbor-viewer | ✗ failed at install, accepted: cause not established |\n")
	require.Contains(t, plan.Body, "- [x] tried a full install with `sudo port -vst install`? (Dockhand builds from source, as MacPorts CI does, without trace mode)")
	require.Contains(t, plan.Body, "- [x] tried existing tests with `sudo port test`?")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.NoError(t, e.Store.View(t.Context(), e.Repository, func(r store.Reader) error {
		accepted, err := r.Decisions(branch.ID, model.FindingFailure, testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD"))
		require.NoError(t, err)
		require.Len(t, accepted, 1)
		return nil
	}))
	require.Len(t, fake.Created, 1)

	// An extra no check reached asks nothing, and there is nothing of it
	// to accept (TargetEvidence.Extra).
	h := setup(t)
	e3, _ := h.withPreparer(t)
	h.withFork(t, e3)
	branch3 := committedUpdate(t, e3)
	checked(t, e3, branch3, model.OutcomePassed, "")
	plan, err = e3.PlanSubmit(t.Context(), SubmitRequest{Branch: branch3})
	require.NoError(t, err)
	require.NotContains(t, strings.Join(plan.Blocking, "\n"), "harbor-viewer")
	_, err = e3.PlanSubmit(t.Context(), SubmitRequest{Branch: branch3, Accept: []string{"harbor-viewer"}})
	require.ErrorContains(t, err, "--accept harbor-viewer: no check of these files built this port, so there is no failure to accept")

	// A changed port that fails goes out only as a draft.
	g := setup(t)
	e2, _ := g.withPreparer(t)
	fake2 := g.withFork(t, e2)
	branch2 := committedUpdate(t, e2)
	checked(t, e2, branch2, model.OutcomeFailed, model.OutcomePassed)
	_, err = e2.PlanSubmit(t.Context(), SubmitRequest{Branch: branch2, Accept: []string{"jq"}})
	require.ErrorContains(t, err, "can be accepted only if the baseline fails the same way")
	plan, err = e2.PlanSubmit(t.Context(), SubmitRequest{Branch: branch2})
	require.NoError(t, err)
	require.Contains(t, strings.Join(plan.Blocking, "\n"), "jq did not pass in check-1. Fix the failure, submit a draft with --draft, or run dockhand check --baseline to see whether master fails in the same way")
	plan, err = e2.PlanSubmit(t.Context(), SubmitRequest{Branch: branch2, Draft: true})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	_, err = e2.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.True(t, fake2.Created[0].Draft)
}

// A changed port whose baseline fails it the same way is no regression,
// the usual case for a MacPorts pull request: submit names it, a person
// accepts it with --accept, and the pull request says the base fails it
// too (pgdog 0.1.62 on macOS 12, field testing; the person's word,
// 2026-10-17). A baseline that fails it otherwise, or passes, isn't one.
func TestAFailureTheBaseHasTooIsAccepted(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		outcome model.Outcome
		phase   model.Phase
		alike   bool
	}{
		{"alike", model.OutcomeFailed, model.PhaseInstall, true},
		{"at another phase", model.OutcomeFailed, model.PhaseTest, false},
		{"passing at the base", model.OutcomePassed, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			g := setup(t)
			e, _ := g.withPreparer(t)
			g.withFork(t, e)
			branch := committedUpdate(t, e)
			checked(t, e, branch, model.OutcomeFailed, model.OutcomePassed)
			baselined(t, e, branch, test.outcome, test.phase)
			plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
			require.NoError(t, err)
			blocking := strings.Join(plan.Blocking, "\n")
			_, acceptErr := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
			if !test.alike {
				require.Contains(t, blocking, "jq did not pass in check-1. Fix the failure")
				require.ErrorContains(t, acceptErr, "can be accepted only if the baseline fails the same way")
				return
			}
			require.Contains(t, blocking, "jq failed in check-1 and has the same failure at the base (check-2). Use --accept jq to submit with this existing failure disclosed")
			require.NoError(t, acceptErr)
			plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
			require.NoError(t, err)
			require.Empty(t, plan.Blocking)
			require.Contains(t, plan.Body, "| jq | ✗ failed at install, accepted: fails at the base too (check-2) |")
		})
	}
}

// baselined records a finished baseline of the branch's newest check, its
// jq built at the base with outcome, at phase where it failed.
func baselined(t *testing.T, e *Engine, branch model.Branch, outcome model.Outcome, phase model.Phase) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Millisecond)
	tahoe := model.Environment{Provider: "tart", Platform: model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"}, DeveloperTools: model.DeveloperToolsXcode}
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error {
		runs, err := tx.Runs(store.RunFilter{Branch: branch.ID, Limit: 1})
		if err != nil {
			return err
		}
		of := runs[0]
		plan := model.Plan{ID: model.PlanID(store.NewID("plan")), Revision: of.Revision, Environments: []model.Environment{tahoe}, Tests: model.TestsDeclared, CreatedAt: at,
			Targets: []model.PlanTarget{{ID: "jq", Target: model.Target{Name: "jq"}, Directory: "textproc/jq", Kind: model.Substantive, Role: model.Changed}},
			Builds:  []model.EnvironmentPlan{{Environment: tahoe, Order: []model.TargetID{"jq"}}}}
		number, err := tx.NextRunNumber()
		if err != nil {
			return err
		}
		run := model.Run{ID: model.RunID(store.NewID("run")), Branch: branch.ID, Revision: of.Revision, Plan: plan.ID, Number: number, Origin: model.OriginPerson, State: model.RunQueued, CreatedAt: at, BaselineOf: of.ID}
		execution := model.GuestExecution{ID: model.ExecutionID(store.NewID("tart")), Run: run.ID, Environment: tahoe, Attempt: 1, State: model.ExecutionWaiting, CreatedAt: at}
		result := model.TargetResult{Execution: execution.ID, Target: "jq", Outcome: outcome, Phase: phase, Tests: model.TestsNone, RecordedAt: at}
		for _, step := range []func() error{
			func() error { return tx.AddPlan(plan) },
			func() error { return tx.AddRun(run) },
			func() error { return tx.AddExecution(execution) },
			func() error { return tx.RecordResult(result) },
		} {
			if err := step(); err != nil {
				return err
			}
		}
		state := model.RunFailed
		if outcome == model.OutcomePassed {
			state = model.RunPassed
		}
		for _, next := range []model.RunState{model.RunRunning, state} {
			run.State = next
			if next == state {
				run.FinishedAt = &at
			}
			if err := tx.UpdateRun(run); err != nil {
				return err
			}
		}
		return nil
	}))
}

// Someone's repository is pushed to by a remote that already pushes there,
// else at its GitHub address, over SSH where your remotes push over it.
func TestTheirRemoteIsOneThatPushesThereOrTheirAddress(t *testing.T) {
	t.Parallel()
	e := &Engine{Forge: &forgetest.GitHub{Repos: map[string]string{"bo/macports-ports": "/remotes/bo"}}}
	remotes := []git.Remote{{Name: "fork", PushURL: "git@github.com:ada/macports-ports.git"}}
	name, push, err := e.theirRemote(t.Context(), remotes, "bo/macports-ports")
	require.NoError(t, err)
	require.Equal(t, "git@github.com:bo/macports-ports.git", name)
	require.Equal(t, name, push)
	remotes[0].PushURL = "https://github.com/ada/macports-ports.git"
	name, push, err = e.theirRemote(t.Context(), remotes, "bo/macports-ports")
	require.NoError(t, err)
	require.Equal(t, "https://github.com/bo/macports-ports.git", name)
	require.Equal(t, name, push)
	remotes = append(remotes, git.Remote{Name: "bo", PushURL: "/remotes/bo"})
	name, push, err = e.theirRemote(t.Context(), remotes, "bo/macports-ports")
	require.NoError(t, err)
	require.Equal(t, "bo", name)
	require.Equal(t, "/remotes/bo", push)
}

// restricted is GitHub's refusal of an app an organization hasn't
// approved, as the forge's client reports it.
type restricted struct{ error }

func (restricted) Is(target error) bool { return target == forge.ErrAppRestricted }

// signedInCLI is a GitHub CLI signed in as login, recording what it marks
// ready.
type signedInCLI struct {
	login            string
	readied, drafted []int
}

func (c *signedInCLI) Login(context.Context) (string, error) { return c.login, nil }

func (c *signedInCLI) MarkReady(_ context.Context, ref forge.PullRequestRef) error {
	c.readied = append(c.readied, ref.Number)
	return nil
}

func (c *signedInCLI) MarkDraft(_ context.Context, ref forge.PullRequestRef) error {
	c.drafted = append(c.drafted, ref.Number)
	return nil
}

// Where an organization refuses dockhand's app, the GitHub CLI marks the
// draft ready when it's signed in as dockhand is, and the journal says it
// did; with none, the refusal says what to do (D8).
func TestAReadyTheOrganizationRefusesGoesThroughTheGitHubCLI(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Draft: true})
	require.NoError(t, err)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	fake.ReadyRefused = restricted{errors.New("github: the `macports` organization has enabled OAuth App access restrictions")}

	_, byCLI, err := e.Ready(t.Context(), branch)
	require.ErrorIs(t, err, forge.ErrAppRestricted)
	require.False(t, byCLI)
	require.NotContains(t, err.Error(), "GitHub CLI wasn't used", "with no CLI, nothing more to say")

	cli := &signedInCLI{login: "ada"}
	e.GitHubCLI = cli
	readied, byCLI, err := e.Ready(t.Context(), branch)
	require.NoError(t, err)
	require.True(t, byCLI)
	require.False(t, readied.PullRequest.Draft)
	require.Equal(t, []int{readied.PullRequest.Number}, cli.readied)
	events, err := e.Events(t.Context(), 0, "")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("marked #%d ready for review with the GitHub CLI", readied.PullRequest.Number), events[len(events)-1].Message)
}

// A submission waiting on a check of its files that hasn't finished names
// it and the wait, not a new check to run (the sshuttle run).
func TestASubmissionNamesTheCheckItWaitsOn(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	usePorts(e, fakePorts{directories: map[string][]macports.PortInfo{"textproc/jq": {port("jq")}}})
	e.Providers = map[string]buildenv.Provider{"command": &scriptedProvider{}}
	capture, err := e.Capture(t.Context(), CaptureRequest{Branch: branch, Mode: CaptureHead})
	require.NoError(t, err)
	checkPlan, err := e.PlanCheck(t.Context(), PlanRequest{Revision: capture.Revision, Environments: []model.Environment{tahoeArm}})
	require.NoError(t, err)
	queued, err := e.Enqueue(t.Context(), branch, checkPlan, model.OriginPerson)
	require.NoError(t, err)

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Equal(t, []string{queued.Name() + " checks this commit’s files and is queued. Run dockhand wait " + queued.Name() + ", then submit; or use --draft to submit now"}, plan.Blocking)
}

// The search for a port's other open pull requests leaves out the branch's
// own, and finds each once however many of the ports it's for.
func TestOtherOpenPullRequestsLeaveOutTheBranchsOwn(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	fake.Others = []forge.PullRequestSummary{{Number: 35044, Title: "flatbuffers: update"}, {Number: 34620, Title: "libsigmf, flatbuffers: rebuild"}, {Number: 35000, Title: "libuv: update for flatbuffers"}}
	others, problem := e.openPullRequests(t.Context(), []string{"flatbuffers", "libsigmf"}, 35044)
	require.Empty(t, problem)
	require.Equal(t, []forge.PullRequestSummary{{Number: 34620, Title: "libsigmf, flatbuffers: rebuild"}}, others, "a title naming the port as a subject does, once")
}

// A Portfile the branch adds, which its base doesn't have, is a new port,
// said in the pull request as the submitted files evaluate it; a port the
// base already has is none (the txt run's finding 4).
func TestSubmitSaysTheNewPortsTheBranchAdds(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"devel/harbor/Portfile": "name harbor\nversion 1.0\n"})
	testsupport.Git(t, branch.Worktree, "add", "--sparse", "devel/harbor/Portfile")
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-m", "harbor: new port, version 1.0")
	harbor := macports.PortInfo{Name: "harbor", Version: "1.0", Options: map[string]string{"description": "{Harbor tools for the command line}", "homepage": "https://harbor.example/", "license": "{MIT Apache-2}"}}
	usePorts(e, fakePorts{directories: map[string][]macports.PortInfo{"devel/harbor": {harbor}, "textproc/jq": {port("jq")}}})
	checked(t, e, branch, model.OutcomePassed, model.OutcomePassed)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Title: "jq: update to 1.8.1; harbor: new port"})
	require.NoError(t, err)
	require.Contains(t, plan.Body, "#### Description\n\nNew port **harbor** 1.0: Harbor tools for the command line\n\n- homepage: https://harbor.example/\n- license: MIT or Apache-2\n\n")
	require.NotContains(t, plan.Body, "New port **jq**", "jq is in the base")
}

// A person's note is the branch's, and the description gives it under
// Description each time dockhand writes it: submitting again keeps it,
// --note replaces it, which counts as a change to the pull request, and an
// empty one takes it out. dockhand writes the whole description, so a
// person had no way to say in it why rust's tests failed (the rust run,
// #35084). A plan records nothing; a Description a person edited on
// GitHub stays theirs, and the plan says the note isn't in it.
func TestANoteIsKeptInTheDescription(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	recordedNote := func() string {
		t.Helper()
		var note string
		require.NoError(t, e.Store.View(t.Context(), e.Repository, func(r store.Reader) error {
			recorded, err := r.Branch(branch.ID)
			note = recorded.Note
			return err
		}))
		return note
	}

	note := "  rust's tests didn't run: bootstrap panicked on a permission error.\r\n\r\nThe environment's, not the tests'.\n"
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Note: new(note)})
	require.NoError(t, err)
	// The commit's body is its attribution alone, so the note is the
	// Description itself, unquoted (field testing, 2026-10-20).
	quoted := "rust's tests didn't run: bootstrap panicked on a permission error.\n\nThe environment's, not the tests'.\n\n"
	require.Contains(t, plan.Body, "#### Description\n\n"+quoted+"###### Type(s)\n")
	require.Empty(t, recordedNote(), "a plan records nothing")
	submitted, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	number := submitted.PullRequest.Ref.Number
	require.Equal(t, "rust's tests didn't run: bootstrap panicked on a permission error.\n\nThe environment's, not the tests'.", recordedNote())

	// Submitting again, without --note, keeps it.
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Contains(t, plan.Body, quoted)
	require.Equal(t, DescriptionSections{Description: SectionCurrent, Types: SectionCurrent, TestedOn: SectionCurrent}, plan.Sections)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.Empty(t, fake.Updated, "nothing new")

	// A new note replaces it, and the pull request is updated for it alone.
	// One with a line that would begin a heading has its # written as
	// &#35;, and so stays within the Description when replaced again.
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Note: new("Fixed upstream in\n#35090.")})
	require.NoError(t, err)
	require.Equal(t, SectionRefreshed, plan.Sections.Description)
	require.Contains(t, plan.Body, "#### Description\n\nFixed upstream in\n&#35;35090.\n\n###### Type(s)\n")
	require.NotContains(t, plan.Body, "permission error")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.Len(t, fake.Updated, 1, "the note's change is the pull request's")
	require.Equal(t, plan.Body, fake.PRs[number].Body)
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Note: new("Fixed upstream.")})
	require.NoError(t, err)
	require.Contains(t, plan.Body, "#### Description\n\nFixed upstream.\n\n###### Type(s)\n")
	require.NotContains(t, plan.Body, "#35090")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)

	// An empty note takes it out.
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Note: new("")})
	require.NoError(t, err)
	require.Equal(t, SectionRefreshed, plan.Sections.Description)
	require.Contains(t, plan.Body, "#### Description\n\n###### Type(s)\n")
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	require.Len(t, fake.Updated, 3)
	require.NotContains(t, fake.PRs[number].Body, "Author's note")
	require.Empty(t, recordedNote())

	// A Description a person edited on GitHub is theirs, and the plan says
	// the note isn't in it.
	fake.PRs[number].Body = strings.Replace(fake.PRs[number].Body, "#### Description\n\n", "#### Description\n\nMy own words.\n\n", 1)
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Note: new("Fixed upstream.")})
	require.NoError(t, err)
	require.Equal(t, SectionKept, plan.Sections.Description)
	require.True(t, plan.NoteLeftOut)
	require.NotContains(t, plan.Body, "Author's note")
}

// archive says a pull request is still open as GitHub has it now, not as
// last recorded: one closed with gh was said to be still open (the rc6
// full stage).
func TestArchiveReadsThePullRequestsState(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	submitted, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	branch, err = e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)

	fake.PRs[submitted.PullRequest.Ref.Number].State = forge.PullRequestClosed
	archived, err := e.ArchiveBranch(t.Context(), ArchiveRequest{Branch: branch, KeepWorktree: true})
	require.NoError(t, err)
	require.False(t, archived.PullRequestOpen, "closed on GitHub since it was recorded open")

	_, err = e.ArchiveBranch(t.Context(), ArchiveRequest{Branch: archived.Branch, Undo: true})
	require.NoError(t, err)
	fake.PRs[submitted.PullRequest.Ref.Number].State = forge.PullRequestOpen
	archived, err = e.ArchiveBranch(t.Context(), ArchiveRequest{Branch: archived.Branch, KeepWorktree: true})
	require.NoError(t, err)
	require.True(t, archived.PullRequestOpen)
}

// A commit no check passed, on a branch whose earlier check passed, as
// after a rebase, says the check it needs reuses that check's builds (the
// rc6 full stage, B5).
func TestSubmitSaysACheckWouldReuseTheEarlierOne(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	checked(t, e, branch, model.OutcomePassed, model.OutcomePassed)
	portfile := filepath.Join(branch.Worktree, "textproc/jq/Portfile")
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": read(t, portfile) + "# a later commit\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-am", "jq: a later commit")

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Blocking)
	require.Contains(t, plan.Blocking[0], "no completed check covers this commit’s files. Run dockhand check; it reuses eligible builds from check-1 and builds only what changed")
}

// What create marked unconfirmed holds a submission until a person
// confirms it (the rc6 full stage, B8: serie said ready with six marks).
func TestSubmitHoldsWhatsMarkedUnconfirmed(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	portfile := filepath.Join(branch.Worktree, "textproc/jq/Portfile")
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": read(t, portfile) + "# dockhand: unconfirmed, from the forge's license detection\nlicense MIT\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-am", "jq: license")

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	require.Contains(t, plan.Blocking, `textproc/jq/Portfile contains 1 guess marked unconfirmed (license). Verify each item, remove its "# dockhand: unconfirmed," line, and run dockhand tidy`)
}

// A standing acceptance is one eligibility: what submit takes, serve's
// candidates and ship --passing take, and status says it waits to be
// submitted, accepted, where they judged without it; and where its
// evidence lapses, none takes it (Codex's review of 8c007979, C8-3, its
// probe).
func TestAStandingAcceptanceIsOneEligibility(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	gcc := model.FailedDependency{Name: "libgcc15", Version: "15.2.0_1"}
	failed := func(dependency model.FailedDependency) {
		checkedWith(t, e, branch, model.OutcomeFailed, model.OutcomePassed, func(execution *model.GuestExecution, jq *model.TargetResult) {
			execution.Identity = "image sha256:12; setup 3"
			jq.Phase, jq.Dependency, jq.Detail = model.PhaseDependencies, dependency, "Failed to build "+dependency.Name
		})
	}
	failed(gcc)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}, Standing: true})
	require.NoError(t, err)
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error {
		for _, decision := range plan.Standing {
			decision.At = e.now()
			if err := tx.AddDecision(decision); err != nil {
				return err
			}
		}
		return nil
	}))
	agree := func(eligible bool, why string) {
		t.Helper()
		plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
		require.NoError(t, err)
		require.Equal(t, eligible, len(plan.Blocking) == 0, "submit: %s", why)
		passing, err := e.PassingBranches(t.Context())
		require.NoError(t, err)
		require.Equal(t, eligible, slices.ContainsFunc(passing.Ready, func(s BranchStatus) bool { return s.Branch.ID == branch.ID }), "serve and ship --passing: %s", why)
		status, err := e.BranchStatus(t.Context(), branch)
		require.NoError(t, err)
		rows := branchstate.Attend(status.Facts())
		require.Len(t, rows, 1)
		// Accepted, it goes on as a pass does, here to what holds it
		// unattended; not, it's the failure to look at.
		require.Equal(t, !eligible, rows[0].Kind == branchstate.Failed, "status and Next: %s, got %s", why, rows[0].Reason)
		require.Equal(t, branchstate.CheckFailed, status.CheckStanding(), "what happened stays failed")
	}
	agree(true, "the standing acceptance takes libgcc15 15.2.0_1's failure")
	// A newer libgcc15 lapses it.
	failed(model.FailedDependency{Name: "libgcc15", Version: "15.3.0_0"})
	agree(false, "libgcc15 15.3.0_0 is no failure it accepted")
}

// The link guard reads a tree's combined evidence, where a narrower check
// after a full one keeps the full one's results: the viewer's undeclared
// oniguruma, which the first check found, still holds after a check of jq
// alone, where the narrower run's results dropped it (Codex's review of
// 8e314b96, finding 4).
func TestALinkHoldStandsAfterANarrowerCheck(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch := committedUpdate(t, e)
	usePorts(e, fakePorts{directories: map[string][]macports.PortInfo{"textproc/jq": {port("jq")}, "graphics/harbor-viewer": {port("harbor-viewer")}}})
	e.Providers = map[string]buildenv.Provider{"tart": &scriptedProvider{readsLinks: true}}
	tree := model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD^{tree}"))
	checkedWith(t, e, branch, model.OutcomePassed, model.OutcomePassed, nil)
	first, found, err := e.EvidenceFor(t.Context(), branch.ID, tree)
	require.NoError(t, err)
	require.True(t, found)
	firstHeld, _ := e.linkHolds(t.Context(), &first)
	require.NotEmpty(t, firstHeld, "the full check finds the viewer's undeclared link")

	checkedWith(t, e, branch, model.OutcomePassed, "", nil)
	combined, found, err := e.EvidenceFor(t.Context(), branch.ID, tree)
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, combined.Failed(), "the viewer's earlier result still stands")
	held, _ := e.linkHolds(t.Context(), &combined)
	require.Len(t, held, 1, "a narrower check keeps the earlier result's hold")
	require.Equal(t, "oniguruma", held[0].Subject)
}

// Status loads the decisions a standing reads, a new port's lint
// acceptance among them, where it loaded them only when a target failed:
// submit took a passed new port whose lint warnings were accepted, and
// status, serve, and ship --passing said it wasn't ready (Codex's review
// of 8e314b96, finding 6).
func TestStatusReadsALintAcceptanceAsSubmitDoes(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	checkedAs(t, e, branch, true, model.OutcomePassed, model.OutcomePassed, func(_ *model.GuestExecution, jq *model.TargetResult) {
		jq.Lint, jq.Nitpicked = []string{"warning: review new port"}, true
	})
	status, err := e.BranchStatus(t.Context(), branch)
	require.NoError(t, err)
	require.False(t, status.Check().Publishable(), "unaccepted, a new port's lint warning holds")
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error {
		return tx.AddDecision(model.Decision{Branch: branch.ID, Finding: model.FindingFailure, Subject: "jq", Evidence: plan.Commit, Answer: model.Accepted, At: e.now()})
	}))
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking, "submit reads the acceptance")
	status, err = e.BranchStatus(t.Context(), branch)
	require.NoError(t, err)
	require.True(t, status.Check().Publishable(), "status reads it too: %#v", status.Accepted)
	passing, err := e.PassingBranches(t.Context())
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(passing.Ready, func(s BranchStatus) bool { return s.Branch.ID == branch.ID }), "serve and ship --passing take it")
}

// A one-port branch of several commits is titled for the commit naming
// the version its change record moves the port to, else its first: abook's
// fix, then its update, titled the pull request for the fix (the abook
// session, 2026-10-28).
func TestAOnePortPullRequestIsTitledForItsUpdate(t *testing.T) {
	t.Parallel()
	commits := func(subjects ...string) []git.HistoryCommit {
		var made []git.HistoryCommit
		for _, subject := range subjects {
			made = append(made, git.HistoryCommit{Message: subject + "\n\nbody\n"})
		}
		return made
	}
	record := model.ChangeRecord{Ports: []model.SubportChange{{Port: "abook", Kind: model.SubportChanged,
		Fields: []model.FieldChange{{Field: "revision", From: "1", To: "0"}, {Field: "version", From: "0.6.1", To: "0.6.2"}}}}}
	moved := movedVersions(map[string]model.ChangeRecord{"mail/abook": record})
	require.Equal(t, map[string]string{"abook": "0.6.2"}, moved)
	require.Equal(t, "abook: update to 0.6.2", portTitle("abook", moved["abook"], commits("abook: fix formatting", "abook: update to 0.6.2")))
	require.Equal(t, "abook: fix formatting", portTitle("abook", "", commits("abook: fix formatting", "abook: fix a typo")), "two fixes keep the first")
	require.Equal(t, "abook: fix formatting", portTitle("abook", "0.6.2", commits("abook: fix formatting", "abook: fix a typo")), "none naming the version keeps the first")
	_, ok := model.ChangeRecord{Ports: []model.SubportChange{{Port: "abook", Kind: model.SubportChanged, Fields: []model.FieldChange{{Field: "revision", From: "0", To: "1"}}}}}.MovedVersion("abook")
	require.False(t, ok, "a revbump moves no version")
}

// submit --draft on a pull request that's ready for review returns it to
// draft before it pushes failing work to it, and the record says draft,
// where the failing change reached the ready pull request (Codex's review
// of 2ad896d2, W3, its probe inverted). Where the forge refuses, nothing
// is pushed, and the refusal names gh pr ready --undo.
func TestADraftSubmissionReturnsAReadyPullRequestToDraft(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	checked(t, e, branch, model.OutcomePassed, model.OutcomePassed)
	firstPlan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	first, err := e.ApplySubmit(t.Context(), firstPlan, model.AnsweredAsked)
	require.NoError(t, err)
	require.False(t, recordedPullRequest(t, e, branch).Draft)

	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.2\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-q", "-am", "jq: update to 1.8.2")
	checked(t, e, branch, model.OutcomeFailed, model.OutcomePassed)
	draft, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Draft: true})
	require.NoError(t, err)
	require.Empty(t, draft.Blocking)
	require.True(t, draft.ToDraft())

	// Refused, nothing is pushed.
	fake.DraftRefused = fmt.Errorf("%w: github: not allowed", forge.ErrRejected)
	before := fake.ForkHead(draft.RemoteBranch())
	_, err = e.ApplySubmit(t.Context(), draft, model.AnsweredAsked)
	require.ErrorContains(t, err, fmt.Sprintf("returning #%d to draft: %s: github: not allowed\nNothing was pushed.", first.PullRequest.Ref.Number, forge.ErrRejected))
	require.ErrorContains(t, err, fmt.Sprintf("gh pr ready %d --undo --repo", first.PullRequest.Ref.Number))
	require.Equal(t, before, fake.ForkHead(draft.RemoteBranch()))

	fake.DraftRefused = nil
	result, err := e.ApplySubmit(t.Context(), draft, model.AnsweredAsked)
	require.NoError(t, err)
	require.True(t, result.Drafted)
	require.True(t, result.Pushed)
	require.Equal(t, []int{first.PullRequest.Ref.Number}, fake.Drafted)
	require.True(t, recordedPullRequest(t, e, branch).Draft, "the record says the draft it made")
}

// A description edited on GitHub while submit waited for confirmation is
// kept: the submission reads it again and merges against it, where it
// replaced it with the body prepared before (Codex's review of 2ad896d2,
// W7, its probe inverted). One the person wrote whole can't be merged
// into, and is refused, nothing pushed.
func TestADescriptionEditedAfterThePreviewIsKept(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	firstPlan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	first, err := e.ApplySubmit(t.Context(), firstPlan, model.AnsweredAsked)
	require.NoError(t, err)
	number := first.PullRequest.Ref.Number

	note := "My planned note"
	planned, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Note: &note})
	require.NoError(t, err)
	require.Contains(t, planned.Body, note)
	human := "#### Description\n\nA human edited the PR on GitHub while submit was awaiting confirmation.\n" + firstPlan.Body[strings.Index(firstPlan.Body, "###### Type(s)"):]
	fake.PRs[number].Body = human

	// One the person wrote whole is refused, nothing pushed.
	described := planned
	described.Describe("my own description\n")
	_, err = e.ApplySubmit(t.Context(), described, model.AnsweredAsked)
	require.ErrorContains(t, err, fmt.Sprintf("#%d's description changed on GitHub since the preview, and this submission would replace it; nothing was pushed", number))
	require.Equal(t, human, fake.PRs[number].Body)

	_, err = e.ApplySubmit(t.Context(), planned, model.AnsweredAsked)
	require.NoError(t, err)
	require.Contains(t, fake.PRs[number].Body, "A human edited the PR on GitHub", "their Description is kept")
	require.NotEqual(t, planned.Body, fake.PRs[number].Body, "not the body prepared before")
}

// A branch whose Git history moved past the base this database records,
// onto a newer master, as another database's dockhand on the same
// checkout moved dhtest's, is refused: its commits since the recorded
// base include master's, and its pull request was titled with master's
// subject, "lang/sbcl: update to sbcl-2.6.10" (rc2's full stage,
// 2026-10-31). rebase records the base, and submit goes on.
func TestABranchCarryingMastersCommitsIsntSubmitted(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	testsupport.WriteFiles(t, f.upstream, map[string]string{"lang/sbcl/Portfile": "name sbcl\nversion 2.6.10\n"})
	testsupport.Git(t, f.upstream, "add", ".")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "lang/sbcl: update to sbcl-2.6.10")
	// The person fetches master and rebases onto it with Git, as another
	// database's dockhand could; this database's record keeps the old
	// base, and its own master is the one it fetched before.
	testsupport.Git(t, branch.Worktree, "fetch", "-q", "origin")
	testsupport.Git(t, branch.Worktree, "rebase", "-q", "origin/master")

	_, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.ErrorContains(t, err, "jq-update's history has 1 commit master already has, past the base "+branch.Base.Short()+" this database records for it, so nothing was submitted")
	require.Equal(t, []refusal.Next{{Verb: refusal.VerbRebase, Branch: "jq-update"}}, refusal.Of(err).Next)
	// tidy would have folded master's commit into the branch's own.
	_, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.ErrorContains(t, err, "so nothing was tidied")

	_, err = e.Rebase(t.Context(), branch)
	require.NoError(t, err)
	branch, err = e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Equal(t, "jq: update to 1.8.1", plan.Title)
}

// --accept and --standing accept what a check found, so with --no-check
// they're refused, saying so, where no test reached them (the test
// analysis's step b).
func TestSubmitRefusesAcceptingWithoutACheck(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	_, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Accept: []string{"jq"}})
	require.ErrorContains(t, err, "--accept requires a failed check and cannot be combined with --no-check")
	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Standing: true})
	require.ErrorContains(t, err, "--standing accepts a failure a check found, and cannot be combined with --no-check")
}

// A branch whose own pull request was closed on GitHub isn't pushed to it
// again: submit says to start a new branch, where nothing tested it.
func TestSubmitRefusesABranchWhosePullRequestClosed(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	submitted, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	branch, err = e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	number := submitted.PullRequest.Ref.Number
	fake.PRs[number].State = forge.PullRequestClosed
	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.ErrorContains(t, err, fmt.Sprintf("#%d is closed; start a new branch for further work (dockhand start)", number))
}

// A description past GitHub's limit with someone's own part kept is said
// before anything is pushed, since GitHub would refuse it after the push.
func TestSubmitRefusesADescriptionPastGitHubsLimit(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	fake := f.withFork(t, e)
	branch := committedUpdate(t, e)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	plan.Body += strings.Repeat("a person's own words ", prdescription.Limit/10)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.ErrorContains(t, err, "past GitHub's limit of ")
	require.ErrorContains(t, err, "shorten it on GitHub, or submit --rewrite-description; nothing was pushed")
	require.Empty(t, fake.ForkHead(branch.Name), "nothing was pushed")
	require.Empty(t, fake.PRs)
}

// failingUpdate is a forge whose pull request updates fail while fail is
// set.
type failingUpdate struct {
	*forgetest.GitHub
	fail bool
}

func (g *failingUpdate) Update(ctx context.Context, in forge.PullRequestInput) (forge.PullRequestObservation, error) {
	if g.fail {
		return forge.PullRequestObservation{}, errors.New("GitHub refused the update")
	}
	return g.GitHub.Update(ctx, in)
}

// A push after review whose pull request update then failed still leaves
// the reviewers' re-request due once a retry records it: the retry pushed
// nothing, so the push went unsaid (#117; Codex's review of b2e7b616, its
// probe).
func TestAPushWhoseUpdateFailedStillAsksTheReviewersAgain(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	g := f.withFork(t, e)
	wrapped := &failingUpdate{GitHub: g}
	e.Forge = wrapped
	branch := committedUpdate(t, e)
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true})
	require.NoError(t, err)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)
	g.Status = forge.PullRequestStatus{Review: "changes-requested", ChangesRequested: 1, ChangesRequestedBy: []string{"reviewer"}, ReviewedAt: at.Add(time.Hour)}
	e.options.Now = func() time.Time { return at.Add(2 * time.Hour) }
	_, err = e.RefreshPullRequests(t.Context())
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# review addressed\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-qam", "jq: address review")
	branch, err = e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Title: "jq: review addressed", Rerequest: true})
	require.NoError(t, err)
	require.Equal(t, []string{"reviewer"}, plan.Rerequests())
	wrapped.fail = true
	partial, err := e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.ErrorContains(t, err, "GitHub refused the update")
	require.True(t, partial.Pushed)
	require.Empty(t, partial.Asked)
	wrapped.fail = false
	// The retry, which pushes nothing, settles the publication and carries
	// the yes it still owed: the reviewer is asked, once (#191).
	again, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, NoCheck: true, Title: "jq: review addressed"})
	require.NoError(t, err)
	require.True(t, again.Request.Rerequest, "the earlier yes is carried")
	complete, err := e.ApplySubmit(t.Context(), again, model.AnsweredAsked)
	require.NoError(t, err)
	require.False(t, complete.Pushed, "the fork had it")
	require.Equal(t, []string{"reviewer"}, complete.Asked)
	branch, err = e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	require.Nil(t, branch.Publication, "nothing more is owed")
	require.Equal(t, model.SentRequest, branch.PullRequest.Rerequested.Reviewers[0].Sent, "the receipt")
}

// A tested statement is about the files it was made for: it stands while
// every port directory the branch changes is the same, across a message
// amended, and is unticked, said, once the Portfile changes or a port
// joins; it stands again where the files return; =false withdraws it; and
// one kept before trees were kept stands for nothing (#153; Codex's
// probe: state it, edit the Portfile, submit, unticked).
func TestATestedStatementStandsForItsFilesAlone(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	f.withFork(t, e)
	branch := committedUpdate(t, e)
	plan := func(request SubmitRequest) SubmitPlan {
		t.Helper()
		current, err := e.Branch(t.Context(), branch.ID)
		require.NoError(t, err)
		request.Branch, request.NoCheck = current, true
		plan, err := e.PlanSubmit(t.Context(), request)
		require.NoError(t, err)
		return plan
	}
	stated := plan(SubmitRequest{TestedBinaries: true})
	_, err := e.ApplySubmit(t.Context(), stated, model.AnsweredAsked)
	require.NoError(t, err)
	require.True(t, plan(SubmitRequest{}).Request.TestedBinaries, "kept for the same files")

	testsupport.Git(t, branch.Worktree, "commit", "-q", "--amend", "-m", "jq: update to 1.8.1, said again")
	require.True(t, plan(SubmitRequest{}).Request.TestedBinaries, "a message amended leaves the files as they were")

	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# a comment\n"})
	testsupport.Git(t, branch.Worktree, "commit", "-qam", "jq: a comment")
	edited := plan(SubmitRequest{})
	require.False(t, edited.Request.TestedBinaries, "a change under the port's directory unticks it")
	require.Equal(t, []string{"Your --tested-binaries statement was about an earlier state of the files, so it isn't ticked; --tested-binaries says it again"}, edited.TestedStale)

	testsupport.Git(t, branch.Worktree, "revert", "--no-edit", "HEAD")
	require.True(t, plan(SubmitRequest{}).Request.TestedBinaries, "back to the files it was about")

	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq-extra/Portfile": "name jq-extra\nversion 1.0\n"})
	testsupport.Git(t, branch.Worktree, "add", "--sparse", "textproc/jq-extra/Portfile")
	testsupport.Git(t, branch.Worktree, "commit", "-qm", "jq-extra: new port")
	require.False(t, plan(SubmitRequest{}).Request.TestedBinaries, "a port joining the branch unticks it")

	withdrawn := plan(SubmitRequest{WithdrawBinaries: true})
	require.False(t, withdrawn.Request.TestedBinaries)
	require.Empty(t, withdrawn.TestedStale, "withdrawn, there's nothing to say again")
	_, err = e.ApplySubmit(t.Context(), withdrawn, model.AnsweredAsked)
	require.NoError(t, err)
	current, err := e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	require.Nil(t, current.TestedBinaries, "=false withdraws it")

	// One kept before #153, with no trees, stands for nothing.
	current.TestedVariants = &model.TestedStatement{}
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error { return tx.UpdateBranch(current) }))
	require.False(t, plan(SubmitRequest{}).Request.TestedVariants)
}

// Where a changed port's only builds are variant builds and several
// failed, a baseline reproducing one of them accepts that build alone:
// --accept by the port's bare name is refused, naming each build to accept
// by its build, and the build no baseline reproduces is refused (#235).
func TestABaselineOfOneVariantBuildAcceptsThatBuildAlone(t *testing.T) {
	t.Parallel()
	g := setup(t)
	e, _ := g.withPreparer(t)
	g.withFork(t, e)
	branch := committedUpdate(t, e)
	docs := model.Target{Name: "jq", Variants: map[string]bool{"docs": true}}
	tests := model.Target{Name: "jq", Variants: map[string]bool{"tests": true}}
	of := recordedRun(t, e, branch, "", []built{{target: docs, outcome: model.OutcomeFailed}, {target: tests, outcome: model.OutcomeFailed}})
	recordedRun(t, e, branch, of, []built{{target: docs, outcome: model.OutcomeFailed}, {target: tests, outcome: model.OutcomePassed}})

	_, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
	require.ErrorContains(t, err, "--accept jq:")
	require.ErrorContains(t, err, "'jq +docs'")
	require.ErrorContains(t, err, "'jq +tests'")

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq +docs"}})
	require.NoError(t, err)
	blocking := strings.Join(plan.Blocking, "\n")
	require.NotContains(t, blocking, "jq +docs")
	require.Contains(t, blocking, "jq +tests did not pass in check-1")
	require.Equal(t, AcceptedFailure{Kind: AcceptedAtBase, Baselines: []string{"check-2"}}, plan.Accepted["jq +docs"])
	require.NotContains(t, plan.Accepted, "jq +tests")

	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq +tests"}})
	require.ErrorContains(t, err, "can be accepted only if the baseline fails the same way")

	// +tests passes: its build's own name still takes +docs, and the bare
	// name now names it too, the port's one failed build.
	recordedRun(t, e, branch, "", []built{{target: tests, outcome: model.OutcomePassed}})
	for _, name := range []string{"jq +docs", "jq"} {
		plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{name}})
		require.NoError(t, err, name)
		require.Empty(t, plan.Blocking, name)
		require.Equal(t, AcceptedFailure{Kind: AcceptedAtBase, Baselines: []string{"check-2"}}, plan.Accepted["jq +docs"], name)
	}
}

// An acceptance is kept as the build it took when it was given: a bare
// name that took the port's one failed build doesn't come to take another
// build a later check at the same commit fails, though a baseline fails
// it alike (#235).
func TestAnAcceptanceKeepsTheBuildItTook(t *testing.T) {
	t.Parallel()
	g := setup(t)
	e, _ := g.withPreparer(t)
	g.withFork(t, e)
	branch := committedUpdate(t, e)
	docs := model.Target{Name: "jq", Variants: map[string]bool{"docs": true}}
	tests := model.Target{Name: "jq", Variants: map[string]bool{"tests": true}}
	of := recordedRun(t, e, branch, "", []built{{target: docs, outcome: model.OutcomeFailed}, {target: tests, outcome: model.OutcomePassed}})
	recordedRun(t, e, branch, of, []built{{target: docs, outcome: model.OutcomeFailed}})
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)
	_, err = e.ApplySubmit(t.Context(), plan, model.AnsweredAsked)
	require.NoError(t, err)

	of = recordedRun(t, e, branch, "", []built{{target: docs, outcome: model.OutcomePassed}, {target: tests, outcome: model.OutcomeFailed}})
	recordedRun(t, e, branch, of, []built{{target: tests, outcome: model.OutcomeFailed}})
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Contains(t, strings.Join(plan.Blocking, "\n"), "jq +tests failed in check-3 and has the same failure at the base (check-4)")
}

// A new port built only as a variant build that lint warned of is
// accepted by its build's name, as its failure would be, or by the port's
// bare name, its one build to accept (#235).
func TestANewVariantBuildsLintIsAcceptedByItsBuild(t *testing.T) {
	t.Parallel()
	g := setup(t)
	e, _ := g.withPreparer(t)
	g.withFork(t, e)
	branch := committedUpdate(t, e)
	docs := model.Target{Name: "jq", Variants: map[string]bool{"docs": true}}
	recordedRun(t, e, branch, "", []built{{target: docs, outcome: model.OutcomePassed, lint: []string{"Line 3 has trailing whitespace"}, added: true}})
	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch})
	require.NoError(t, err)
	require.Contains(t, strings.Join(plan.Blocking, "\n"), "lint --nitpick warned")
	for _, name := range []string{"jq +docs", "jq"} {
		plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{name}})
		require.NoError(t, err, name)
		require.Empty(t, plan.Blocking, name)
	}
}

// In a port built only as variant builds, the bare name takes a failure
// before lint: where one build failed and another passed with lint
// warnings, --accept <port> takes the failure, and the lint block names
// the build to accept it by. Two builds lint warned of, and none failed,
// are refused by the bare name, each named (#235).
func TestABareNameTakesAFailureBeforeLint(t *testing.T) {
	t.Parallel()
	g := setup(t)
	e, _ := g.withPreparer(t)
	g.withFork(t, e)
	branch := committedUpdate(t, e)
	docs := model.Target{Name: "jq", Variants: map[string]bool{"docs": true}}
	tests := model.Target{Name: "jq", Variants: map[string]bool{"tests": true}}
	warned := []string{"Line 3 has trailing whitespace"}
	of := recordedRun(t, e, branch, "", []built{{target: docs, outcome: model.OutcomeFailed, added: true}, {target: tests, outcome: model.OutcomePassed, lint: warned, added: true}})
	recordedRun(t, e, branch, of, []built{{target: docs, outcome: model.OutcomeFailed, added: true}})

	plan, err := e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
	require.NoError(t, err)
	require.Equal(t, []string{"jq +tests is a new port, and lint --nitpick warned in check-1: Line 3 has trailing whitespace. Fix it and check again, or accept it with --accept 'jq +tests'"}, plan.Blocking)
	require.Equal(t, AcceptedAtBase, plan.Accepted["jq +docs"].Kind)
	plan, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq", "jq +tests"}})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking)

	recordedRun(t, e, branch, "", []built{{target: docs, outcome: model.OutcomePassed, lint: warned, added: true}, {target: tests, outcome: model.OutcomePassed, lint: warned, added: true}})
	_, err = e.PlanSubmit(t.Context(), SubmitRequest{Branch: branch, Accept: []string{"jq"}})
	require.ErrorContains(t, err, "--accept jq: jq was warned of by lint in 2 builds in check-3, and each is accepted by its build's name. Name the builds to accept: --accept 'jq +docs' --accept 'jq +tests'")
}

// built is a target recordedRun builds, with its outcome, what lint
// warned of, and whether the branch adds its port.
type built struct {
	target  model.Target
	outcome model.Outcome
	lint    []string
	added   bool
}

// recordedRun records a finished check of the branch's head tree on Tahoe,
// each build a changed build of jq with its outcome, failed at
// install; a baseline of the check of where of is given.
func recordedRun(t *testing.T, e *Engine, branch model.Branch, of model.RunID, builds []built) model.RunID {
	t.Helper()
	head := model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD"))
	tree := model.ObjectID(testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD^{tree}"))
	at := time.Now().UTC().Truncate(time.Millisecond)
	tahoe := model.Environment{Provider: "tart", Platform: model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"}, DeveloperTools: model.DeveloperToolsXcode}
	var targets []model.PlanTarget
	for _, b := range builds {
		targets = append(targets, model.PlanTarget{ID: b.target.ID(), Target: b.target, Directory: "textproc/jq", Kind: model.Substantive, Role: model.Changed, Added: b.added})
	}
	var id model.RunID
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error {
		revision := model.Revision{ID: model.RevisionID(store.NewID("rev")), Branch: branch.ID, Kind: model.RevisionCommit, Source: model.Source{Commit: head, Tree: tree, Base: branch.Base}, Head: head, CreatedAt: at}
		plan := model.Plan{ID: model.PlanID(store.NewID("plan")), Revision: revision.ID, Environments: []model.Environment{tahoe}, Tests: model.TestsDeclared, CreatedAt: at, Targets: targets,
			Builds: []model.EnvironmentPlan{{Environment: tahoe}}}
		for _, target := range targets {
			plan.Builds[0].Order = append(plan.Builds[0].Order, target.ID)
		}
		number, err := tx.NextRunNumber()
		if err != nil {
			return err
		}
		run := model.Run{ID: model.RunID(store.NewID("run")), Branch: branch.ID, Revision: revision.ID, Plan: plan.ID, Number: number, Origin: model.OriginPerson, State: model.RunQueued, CreatedAt: at, BaselineOf: of}
		id = run.ID
		execution := model.GuestExecution{ID: model.ExecutionID(store.NewID("tart")), Run: run.ID, Environment: tahoe, Attempt: 1, State: model.ExecutionWaiting, CreatedAt: at,
			Observed: model.Observed{MacOS: "26.6.2", Build: "25G71", Architecture: "arm64", Xcode: "26.6", XcodeBuild: "17F42", Tools: "26.6.0.0.1781586589"}}
		steps := []func() error{
			func() error { return tx.AddRevision(revision) },
			func() error { return tx.AddPlan(plan) },
			func() error { return tx.AddRun(run) },
			func() error { return tx.AddExecution(execution) },
		}
		state := model.RunPassed
		for _, b := range builds {
			result := model.TargetResult{Execution: execution.ID, Target: b.target.ID(), Outcome: b.outcome, Tests: model.TestsPassed, RecordedAt: at, Lint: b.lint, Nitpicked: true}
			if result.Outcome == model.OutcomeFailed {
				result.Phase, result.Tests, state = model.PhaseInstall, model.TestsNone, model.RunFailed
			}
			steps = append(steps, func() error { return tx.RecordResult(result) })
		}
		for _, step := range steps {
			if err := step(); err != nil {
				return err
			}
		}
		for _, next := range []model.RunState{model.RunRunning, state} {
			run.State = next
			if next == state {
				run.FinishedAt = &at
			}
			if err := tx.UpdateRun(run); err != nil {
				return err
			}
		}
		return nil
	}))
	return id
}
