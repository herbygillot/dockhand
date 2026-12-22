package tart

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/buildenv"
	guestprogram "github.com/herbygillot/dockhand/internal/buildenv/guest"
	"github.com/herbygillot/dockhand/internal/checks"
	"github.com/herbygillot/dockhand/internal/coord"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/store"
	"github.com/herbygillot/dockhand/internal/store/sqlite"
	"github.com/herbygillot/dockhand/internal/store/sqlite/sqlitetest"
	tartvm "github.com/herbygillot/dockhand/internal/tart"
)

// sessions start a test's sessions as the engine starts them.
type sessions struct{ c *coord.Coordinator }

func (s sessions) Session(ctx context.Context, kind model.SessionKind) (*coord.Session, error) {
	return s.c.Start(ctx, kind, "test")
}

func (s sessions) Observing(ctx context.Context) (context.Context, *coord.Session, func(), error) {
	session, err := s.Session(ctx, model.SessionObserver)
	if err != nil {
		return ctx, nil, func() {}, err
	}
	return ctx, session, func() { session.End(context.WithoutCancel(ctx)) }, nil
}

// A check driven by the check runner on a Mac whose tart list fails a few
// times, then answers, runs its guest in one attempt: the listing's
// failures are waited for, and spend none of the check's attempts (#405).
func TestAListingThatFailsThenAnswersSpendsOneAttempt(t *testing.T) {
	t.Parallel()
	s, err := sqlite.Open(t.Context(), sqlitetest.Fresh(t, filepath.Join(t.TempDir(), "dockhand.db")), sqlite.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	repository, err := s.Register(t.Context(), "/src/macports-ports/.git")
	require.NoError(t, err)
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	// The guest finishes with no target built, which the runner reads as
	// the check's own outcome, not the environment's: one attempt.
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.countErrs = 3
	provider := testProvider(mac)
	provider.Tart = tartvm.Client{Home: t.TempDir(), Env: []string{}}
	c := &checks.Service{Store: s, Repository: repository, Sessions: sessions{&coord.Coordinator{Store: s, Repository: repository}},
		Logs: t.TempDir(), Launches: t.TempDir(), Archives: &checks.Archives{Directory: t.TempDir(), Store: s, Repository: repository, Now: now},
		Now: now, Poll: 10 * time.Millisecond, Providers: map[string]buildenv.Provider{"tart": provider}}

	commit := model.ObjectID("1111111111111111111111111111111111111111")
	branch := model.Branch{ID: model.BranchID(store.NewID("br")), Repository: repository, Name: model.BranchPrefix + "jq-listing", Base: commit, State: model.BranchOpen, CreatedAt: at}
	revision := model.Revision{ID: model.RevisionID(store.NewID("rev")), Branch: branch.ID, Kind: model.RevisionCommit, Head: commit, CreatedAt: at,
		Source: model.Source{Commit: commit, Tree: "2222222222222222222222222222222222222222", Base: commit}}
	require.NoError(t, s.Update(t.Context(), repository, func(tx store.Tx) error {
		if err := tx.AddBranch(branch); err != nil {
			return err
		}
		return tx.AddRevision(revision)
	}))
	environment := model.Environment{Provider: "tart", Platform: tahoe}
	plan := model.Plan{ID: model.PlanID(store.NewID("plan")), Revision: revision.ID, Environments: []model.Environment{environment}, Tests: model.TestsSkip, CreatedAt: at,
		Targets: []model.PlanTarget{{ID: "jq", Target: model.Target{Name: "jq", Portfile: "textproc/jq/Portfile"}, Directory: "textproc/jq", Kind: model.Substantive, Role: model.Changed}},
		Builds:  []model.EnvironmentPlan{{Environment: environment, Order: []model.TargetID{"jq"}}}}
	run, err := c.Enqueue(t.Context(), branch, plan, model.OriginPerson)
	require.NoError(t, err)

	session, err := c.Sessions.Session(t.Context(), model.SessionForeground)
	require.NoError(t, err)
	t.Cleanup(func() { session.End(context.WithoutCancel(t.Context())) })
	driven, err := c.Drive(t.Context(), session, run.ID)
	require.NoError(t, err)
	var executions []model.GuestExecution
	require.NoError(t, s.View(t.Context(), repository, func(r store.Reader) error {
		executions, err = r.Executions(run.ID)
		return err
	}))
	require.Len(t, executions, 1, "one attempt, with the listing's failures waited for: %+v", executions)
	require.Equal(t, 1, executions[0].Attempt)
	require.NotEqual(t, model.ExecutionInfrastructure, executions[0].State, "%+v", executions[0])
	require.Equal(t, "jq did not finish", driven.Detail)
	require.Zero(t, mac.countErrs, "the listing failed its three times first")
}
