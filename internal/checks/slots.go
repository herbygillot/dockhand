package checks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/herbygillot/dockhand/internal/buildenv"
	"github.com/herbygillot/dockhand/internal/coord"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/store"
)

// slotPoll is how often a check waiting for a provider's slot looks again:
// two of the service's polls, 2 seconds unless a test sets them.
func (c *Service) slotPoll() time.Duration { return 2 * c.Poll }

// Capacity is how many checks a provider takes at once, its
// providers.<name>.capacity (Capacity), 1 where it's unset.
func (c *Service) Capacity(provider string) int {
	return max(c.Capacities[provider], 1)
}

// awaitSlot waits, before a check runs here, until reserve takes its
// slots, and returns the run's lease, which its driver holds: foreground
// checks keep to a provider's capacity as serve's do (the command UX
// review's §9: the capacity governed serve alone). Where it waits, the
// run's journal says so, once, with what fills each provider. A live
// process that took the run meanwhile is a coord.HeldError, and a run
// that ended meanwhile, cancelled, is ErrRunEnded.
func (c *Service) awaitSlot(ctx context.Context, session *coord.Session, id model.RunID) (model.Lease, error) {
	run, err := c.run(ctx, id)
	if err != nil {
		return model.Lease{}, err
	}
	needs, err := c.RunProviders(ctx, run)
	if err != nil {
		return model.Lease{}, err
	}
	said := false
	for {
		lease, full, err := c.Reserve(ctx, session, run, needs)
		if err != nil || len(full) == 0 {
			return lease, err
		}
		if !said {
			said = true
			if err := c.SayHeld(ctx, session, run, full); err != nil {
				return model.Lease{}, err
			}
		}
		select {
		case <-ctx.Done():
			return model.Lease{}, ctx.Err()
		case <-time.After(c.slotPoll()):
		}
	}
}

// Reserve takes a run's slots, the lease its driver holds, where each
// provider its plan builds on has fewer checks than its capacity held by
// live processes, serve's and this one's among them, deciding and taking
// in one transaction: the one capacity every driver keeps to, where a
// batch reserved its own slots, serve counted its own runs, and a
// foreground check counted other processes' alone, so a batch's checks
// didn't count serve's, nor serve's a batch's (Codex's review of
// 275125ff, finding 4). Where one is full, nothing is taken, and full
// says what fills each. A run that has ended is ErrRunEnded.
func (c *Service) Reserve(ctx context.Context, session *coord.Session, run model.Run, needs []string) (model.Lease, Full, error) {
	var lease model.Lease
	var full Full
	err := c.Store.Update(ctx, c.Repository, func(tx store.Tx) error {
		// The run as it is now, before any capacity: one cancelled while
		// it waited takes no slot, where a full provider kept its wait
		// going until the slot cleared (#398).
		now, err := tx.Run(run.ID)
		if err != nil {
			return err
		}
		if now.State.Terminal() {
			return ErrRunEnded
		}
		if full, err = c.fullProviders(tx, session, run.ID, needs); err != nil || len(full) > 0 {
			return err
		}
		lease, err = c.admit(tx, session, run.ID)
		return err
	})
	return lease, full, err
}

// ErrRunEnded is Reserve's refusal of a run that has ended, cancelled
// while it waited for its slots: it takes none, and its wait is over.
var ErrRunEnded = errors.New("the check has ended")

// Full are the providers whose capacity is filled, each with the checks
// filling it (Reserve).
type Full map[string][]slotHolder

// slotHolder is a check filling a provider's capacity, and the process
// that runs it.
type slotHolder struct {
	run     model.Run
	process *model.Session
}

// fullProviders are the providers among needs whose capacity the checks
// live processes hold fill, queued or running, with those checks; the run
// itself doesn't count.
func (c *Service) fullProviders(r store.Reader, session *coord.Session, id model.RunID, needs []string) (Full, error) {
	runs, err := r.Runs(store.RunFilter{States: []model.RunState{model.RunQueued, model.RunRunning}})
	if err != nil {
		return nil, err
	}
	holders, err := session.Holders(r, RunResources(runs)...)
	if err != nil {
		return nil, err
	}
	using := map[string][]slotHolder{}
	for _, other := range runs {
		holder := holders[RunResource(other.ID)]
		if other.ID == id || holder == nil {
			continue
		}
		plan, err := r.Plan(other.Plan)
		if err != nil {
			return nil, err
		}
		for _, provider := range needs {
			if slices.ContainsFunc(plan.Environments, func(environment model.Environment) bool { return environment.Provider == provider }) {
				using[provider] = append(using[provider], slotHolder{run: other, process: holder})
			}
		}
	}
	full := Full{}
	for provider, others := range using {
		if len(others) >= c.Capacity(provider) {
			full[provider] = others
		}
	}
	return full, nil
}

// slotWords say what fills each full provider, with the process that
// runs each check, its build, and how long the check has run, as status
// -v's processes give them: "providers.command.capacity is 1, and
// check-616 is using it (a foreground dockhand, pid 4242, v0.5.0-rc5, for
// 2 hours)"; Tart's is the Mac's VMs, which no setting names.
// "check-616 is using it" said nothing of whose it was (the bazel and
// exiv2 sessions' notes, 2026-10-24).
func (c *Service) slotWords(full Full) []string {
	var words []string
	for _, provider := range slices.Sorted(maps.Keys(full)) {
		var names []string
		for _, held := range full[provider] {
			name := held.run.Name()
			if p := held.process; p != nil {
				ran := "under a minute"
				if age := c.Now().Sub(held.run.CreatedAt); age >= time.Minute {
					ran = prose.Age(age.Round(time.Minute))
				}
				name += fmt.Sprintf(" (a %s dockhand, pid %d, %s, for %s)", p.Kind, p.PID, p.Version, ran)
			}
			names = append(names, name)
		}
		limit, it := fmt.Sprintf("providers.%s.capacity is %d", provider, c.Capacity(provider)), "it"
		switch provider {
		case buildenv.GitHub:
			// Not GitHub's own limit, which queues runs past an account's
			// jobs: dockhand's guard on its hourly API budget (#197).
			limit = fmt.Sprintf("providers.github.capacity, which guards the hourly GitHub API budget, is %d", c.Capacity(provider))
		case buildenv.Tart:
			limit, it = fmt.Sprintf("Tart takes as many checks as the Mac runs VMs, %d", c.Capacity(provider)), "them"
		}
		words = append(words, fmt.Sprintf("%s, and %s %s using %s", limit, prose.And(names), map[bool]string{true: "is", false: "are"}[len(names) == 1], it))
	}
	return words
}

// SayHeld says, in a run's journal, what holds the slots it waits for,
// which the person following it reads, wherever it waits: a check handed
// to serve said nothing while it waited, where local's own waiting words
// come only once a check runs (rc1's full stage, G14). A local prefix
// another check builds in is said as local says it, "waiting for
// /opt/local, held by check-786"; any other provider as "check-820 waits
// for a slot on tart: …", with each holder's process.
func (c *Service) SayHeld(ctx context.Context, session *coord.Session, run model.Run, full Full) error {
	return c.Store.Update(ctx, c.Repository, func(tx store.Tx) error {
		own, err := tx.Plan(run.Plan)
		if err != nil {
			return err
		}
		var words []string
		for _, held := range full[buildenv.Local] {
			plan, err := tx.Plan(held.run.Plan)
			if err != nil {
				return err
			}
			for _, environment := range plan.Environments {
				if environment.Provider == buildenv.Local && slices.ContainsFunc(own.Environments, func(mine model.Environment) bool { return mine.Prefix == environment.Prefix }) {
					words = append(words, fmt.Sprintf("waiting for %s, held by %s", environment.Prefix, held.run.Name()))
				}
			}
		}
		if len(words) == 0 {
			words = []string{fmt.Sprintf("waits for a slot on %s: %s", prose.And(slices.Sorted(maps.Keys(full))), strings.Join(c.slotWords(full), "; "))}
		}
		_, err = session.Emit(tx, model.Event{Branch: run.Branch, Run: run.ID, Kind: model.EventWaiting, Level: model.LevelInfo, Message: run.Name() + " " + strings.Join(words, "; ")})
		return err
	})
}
