package clean

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/herbygillot/dockhand/internal/command/branchflags"
	"github.com/herbygillot/dockhand/internal/command/settings"
	"github.com/herbygillot/dockhand/internal/command/view"
	"github.com/herbygillot/dockhand/internal/config"
	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/term"
)

// cleanStates are the kinds of branch clean takes: --closed adds to merged
// branches, which stay unless --merged=false leaves them, as the help's
// default says (clean --archived left three merged branches, unsaid, in
// the dogfood run with be3f3e06). An archived branch is cleaned by name:
// archive takes its worktree itself.
func cleanStates(merged, closed bool) []model.BranchState {
	var states []model.BranchState
	if merged {
		states = append(states, model.BranchMerged)
	}
	if closed {
		states = append(states, model.BranchClosed)
	}
	return states
}

func Command(s *settings.Settings, streams term.Streams) *cobra.Command {
	var merged, closed, yes, automatic, forget, plan, caches bool
	var keptOnly bool
	var where branchflags.BranchFlags
	cmd := &cobra.Command{
		Use:   "clean [branch...] [--merged] [--closed]",
		Short: "Remove worktrees and branches after merging",
		Long: `Removes a merged branch's worktree, local branch, and your fork's branch,
each only while it still holds the merged commit. A worktree with edits or
untracked files, and work that went on past the merge, are kept. The
branch's record stays: status --all lists it as cleaned, and status
<branch> still finds it.

--closed also takes branches whose pull request was closed without
merging: their worktree, and your fork's branch while it still holds what
dockhand pushed. Their work isn't merged, so a Git branch with commits of
its own and the checkpoints stay, and dockhand path or any command that
needs the worktree checks it out again. Any branch's check branches
(dockhand-check/<commit>) on your fork go with it, each while it holds the
commit checked.
A worktree with edits or untracked files is kept. Merged branches are
cleaned with them; --merged=false leaves those.

Whichever branches it cleans, it also removes what checks left in their
providers when the process running them died: a Tart clone, which a check
deletes when it ends, and a later attempt of the same check when it starts.
One is removed only when a check of this checkout made it and no process
is running that check; one no check of this checkout made is kept, since
another database may be using it.

It reads your open pull requests' state first, as status --refresh does,
so a branch merged since dockhand last looked is cleaned with the rest.

Naming branches cleans those alone, each as its state has it, merged,
closed, or archived, and nothing else: no other branch, nothing another
branch's checks left, and no branch from before v3; the named branches'
own kept clones go with them. --delete may also forget an open branch with no
pull request whose changes are already on master.

It shows what it would remove first; on a terminal it asks, and a script
passes --yes. archive hides a branch; clean removes a merged one's files;
cancel stops a check. None means another.

--delete permanently removes the named merged, closed, or archived branches,
and open branches with no pull request whose changes are already on master:
their Git branches, including any unmerged commits listed in
the preview, their worktrees, eligible fork branches, and the clones
their checks kept. It also deletes their records, except for check
results reused by other branches. It asks before proceeding; without a
terminal, pass --yes.

--kept check-12 removes only that check's kept clones; --kept with -b,
-p, or --pr removes all kept clones for that branch. These leave the
branch and its records alone. With no check or branch selector, --kept
removes only expired failure clones.
--plan shows what it would remove, or forget, and removes nothing.

--caches removes no branches and needs no checkout: it clears the port
index cache (dockhand/indexes in your cache directory, or
DOCKHAND_INDEX_CACHE) of indexes unused for cleanup.after, and of the
least recently used past 500 MB for each platform and portindex indexed.
The eight most recently used are kept whatever the size, and so are the
index later builds start from and any used within the hour. It
says what it removed and the space freed, and names a cache another
dockhand is using, which it leaves; --plan says what it would remove.
Each index build, and the daily cleanup, does the same.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if len(args) > 0 && where.Explicit() {
				return errors.New("clean takes branch words or one selector, not both")
			}
			if caches {
				// The cache is the user's, not the checkout's: no database
				// is opened, and no checkout needed.
				if len(args) > 0 || where.Explicit() || slices.ContainsFunc([]string{"merged", "closed", "delete", "kept"}, cmd.Flags().Changed) {
					return errors.New("clean --caches applies the port index cache's limits and takes no branches or other clean modes")
				}
				cache, err := s.ComposeOptions().IndexCache()
				if err != nil {
					return err
				}
				return cleanCaches(ctx, streams, cache, s.File.Cleanup.Age(), plan)
			}
			e, err := s.Open(ctx)
			if err != nil {
				return err
			}
			defer e.Close()
			if automatic {
				if len(args) > 0 || where.Explicit() {
					return errors.New("--automatic cleans what's due, not branches named")
				}
				if keptOnly || forget {
					return errors.New("clean --automatic cannot be combined with --kept or --delete")
				}
				return cleanAutomatically(ctx, e, streams, s.File)
			}
			if keptOnly {
				if cmd.Flags().Changed("merged") || closed || forget {
					return errors.New("clean --kept takes a check name or one branch selector, not other clean modes")
				}
				check := ""
				if len(args) > 1 {
					return errors.New("clean --kept takes at most one check name")
				}
				if len(args) == 1 {
					check = args[0]
				}
				branch := ""
				if where.Explicit() {
					chosen, err := where.ResolveForClean(ctx, e, streams)
					if err != nil {
						return err
					}
					branch = chosen.ShortName()
				}
				if branch != "" && check != "" {
					return errors.New("clean --kept takes a check name or one branch selector, not both")
				}
				return cleanKept(ctx, e, streams, check, branch, yes, plan)
			}
			names := args
			if where.Explicit() {
				chosen, err := where.ResolveForClean(ctx, e, streams)
				if err != nil {
					return err
				}
				names = []string{chosen.ShortName()}
			}
			if forget {
				return forgetBranches(ctx, e, streams, names, yes, plan)
			}
			// Which branches merged is their pull requests' to say, read
			// now: two merged a minute before were left out, unsaid, until
			// status --refresh (field testing, 2026-10-02).
			if err := view.ReadAndSay(ctx, e, streams.Err); err != nil {
				fmt.Fprintf(streams.Err, "%v; clean goes by the states last read\n", err)
			}
			var plans []engine.CleanBranch
			if len(names) > 0 {
				var named []model.Branch
				for _, name := range names {
					branch, err := e.ResolveRecord(ctx, name)
					if err != nil {
						return err
					}
					named = append(named, branch)
				}
				if plans, err = e.PlanCleanBranches(ctx, named); err != nil {
					return err
				}
			} else {
				states := cleanStates(merged, closed)
				if len(states) == 0 {
					return errors.New("nothing to clean: --merged or --closed names what")
				}
				if plans, err = e.PlanClean(ctx, states...); err != nil {
					return err
				}
			}
			session, err := e.Session(ctx, model.SessionForeground)
			if err != nil {
				return err
			}
			defer session.End(context.WithoutCancel(ctx))
			// Branches named are cleaned alone, with what their own checks
			// left, the clones they kept above all: what other branches'
			// checks left is for a clean that names none.
			var leftovers []engine.Leftover
			if len(names) == 0 {
				if leftovers, err = e.PlanLeftovers(ctx, session); err != nil {
					return err
				}
			} else {
				var ids []model.BranchID
				for _, plan := range plans {
					ids = append(ids, plan.Branch.ID)
				}
				if leftovers, err = e.BranchLeftovers(ctx, ids...); err != nil {
					return err
				}
			}
			streams.Emit(map[string]any{"branches": view.CleanView(plans), "leftovers": view.LeftoversView(leftovers), "applied": false})
			removable := writeClean(streams.Prose(), plans, false, s.Places()) + writeLeftovers(streams.Prose(), leftovers, false)
			if removable == 0 {
				fmt.Fprintln(streams.Prose(), "Nothing to remove.")
				// Archived branches keep their Git branches, which no
				// clean removes: said, with what forgets them (the
				// outdated-ports session's note 24).
				kept, err := e.ArchivedKept(ctx)
				if err != nil {
					return err
				}
				if len(names) > 0 {
					kept = slices.DeleteFunc(kept, func(branch model.Branch) bool {
						return !slices.ContainsFunc(names, func(name string) bool { return name == branch.ShortName() || name == branch.Name })
					})
				}
				if words := archivedKeptWords(kept); words != "" {
					fmt.Fprintln(streams.Prose(), words)
				}
				return nil
			}
			if plan {
				fmt.Fprintln(streams.Prose(), "Nothing was removed (--plan).")
				return nil
			}
			ok, _, err := streams.Decide(yes, term.Decision{Question: fmt.Sprintf("? Remove %s? [y/N] ", prose.Plural(removable, "item")), Undone: "nothing was removed", ByYes: "--yes removes these"})
			if err != nil {
				return err
			}
			if !ok {
				fmt.Fprintln(streams.Prose(), "Nothing was removed.")
				return nil
			}
			done, err := e.ApplyClean(ctx, plans)
			removed, leftoverErr := e.RemoveLeftovers(ctx, session, leftovers)
			streams.Emit(map[string]any{"branches": view.CleanView(done), "leftovers": view.LeftoversView(removed), "applied": true})
			// What was done is one line, its plan having been shown in
			// full: thirty branches' blocks printed twice were a lot to
			// read (field testing's cleanup, af03bbab); -v lists it, a
			// line a branch (part 5, item 4).
			fmt.Fprintln(streams.Prose())
			if streams.Verbose() > 0 {
				writeCleanDone(streams.Prose(), done, s.Places())
				writeLeftovers(streams.Prose(), removed, true)
			} else {
				fmt.Fprintln(streams.Prose(), cleanedWords(done, removed))
			}
			return errors.Join(err, leftoverErr)
		},
	}
	cmd.Flags().BoolVar(&merged, "merged", true, "merged branches: their worktree, local branch, and fork branch")
	cmd.Flags().BoolVar(&closed, "closed", false, "also branches whose pull request closed unmerged: their worktree and fork branches")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "remove without asking")
	cmd.Flags().BoolVar(&plan, "plan", false, "show what it would remove and change nothing")
	cmd.MarkFlagsMutuallyExclusive("plan", "yes")
	cmd.Flags().BoolVar(&forget, "delete", false, "forget merged, closed, archived, or open branches with no pull request whose changes are on master")
	cmd.Flags().BoolVar(&automatic, "automatic", false, "run automatic cleanup's pass, when it is due, as a command starts it once its work is done")
	cmd.Flags().BoolVar(&keptOnly, "kept", false, "remove kept clones; with a check name, remove that check's clones; with a branch selector, remove that branch's clones")
	where.Register(cmd, s, "clean")
	cmd.Flags().BoolVar(&caches, "caches", false, "clear the port index cache of indexes unused or past its size, and no branches")
	cmd.MarkFlagsMutuallyExclusive("caches", "automatic")
	_ = cmd.Flags().MarkHidden("automatic")
	settings.SupportsJSON(cmd)
	return cmd
}

func cleanKept(ctx context.Context, e *engine.Engine, streams term.Streams, check, branch string, yes, plan bool) error {
	session, err := e.Session(ctx, model.SessionForeground)
	if err != nil {
		return err
	}
	defer session.End(context.WithoutCancel(ctx))
	leftovers, err := e.PlanLeftovers(ctx, session)
	if err != nil {
		return err
	}
	var run model.Run
	var branchID model.BranchID
	if check != "" {
		run, err = e.RunNamed(ctx, check)
		if err != nil {
			return err
		}
	}
	if branch != "" {
		record, resolveErr := e.ResolveRecord(ctx, branch)
		if resolveErr != nil {
			return resolveErr
		}
		branchID = record.ID
	}
	leftovers = slices.DeleteFunc(leftovers, func(leftover engine.Leftover) bool {
		if leftover.KeptAt.IsZero() || leftover.Run == nil {
			return true
		}
		if check != "" && leftover.Run.ID != run.ID || branchID != "" && leftover.Run.Branch != branchID {
			return true
		}
		if check == "" && branchID == "" && (!leftover.Failed || time.Since(leftover.KeptAt) < engine.KeptFailedFor) {
			return true
		}
		return leftover.Kept != "" // running or otherwise protected
	})
	for i := range leftovers {
		leftovers[i].Spared = false
	}
	streams.Emit(map[string]any{"leftovers": view.LeftoversView(leftovers), "applied": false})
	count := writeLeftovers(streams.Prose(), leftovers, false)
	if count == 0 {
		fmt.Fprintln(streams.Prose(), "Nothing to remove.")
		return nil
	}
	if plan {
		fmt.Fprintln(streams.Prose(), "Nothing was removed (--plan).")
		return nil
	}
	ok, _, err := streams.Decide(yes, term.Decision{Question: fmt.Sprintf("? Remove %s? [y/N] ", prose.Plural(count, "clone")), Undone: "nothing was removed", ByYes: "--yes removes these"})
	if err != nil || !ok {
		if err == nil {
			fmt.Fprintln(streams.Prose(), "Nothing was removed.")
		}
		return err
	}
	removed, err := e.RemoveLeftovers(ctx, session, leftovers)
	streams.Emit(map[string]any{"leftovers": view.LeftoversView(removed), "applied": true})
	// What came back says what was removed, not the plan: a clone dockhand
	// shell is in comes back kept, and the provider left it (field
	// testing's kept-clone pass, #291).
	done := 0
	for _, leftover := range removed {
		switch {
		case leftover.Done:
			done++
		case leftover.Kept != "":
			fmt.Fprintf(streams.Prose(), "%s, kept by %s, was not removed: %s\n", leftover.What, leftover.Run.Name(), leftover.Kept)
		}
	}
	switch {
	case done == 0:
		fmt.Fprintln(streams.Prose(), "Nothing was removed.")
		if err == nil {
			err = &term.ExitError{Code: term.ExitAttention}
		}
	case streams.Verbose() > 0:
		writeLeftovers(streams.Prose(), removed, true)
	default:
		fmt.Fprintf(streams.Prose(), "Removed %s.\n", prose.Plural(done, "kept clone"))
	}
	return err
}

// archivedKeptWords say the archived branches that keep their Git
// branches for archive --undo, and that clean --delete forgets them: "1
// archived branch, am-utils-6.2, keeps its Git branch for archive --undo;
// dockhand clean --delete -b am-utils-6.2 then forgets it for good"; empty
// where none does.
func archivedKeptWords(kept []model.Branch) string {
	switch len(kept) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("1 archived branch, %s, keeps its Git branch for archive --undo; %s.", kept[0].ShortName(), engine.ForgetWords(kept[0]))
	}
	return fmt.Sprintf("%d archived branches keep their Git branches for archive --undo; dockhand clean --delete -b <branch> forgets one for good, and status --all lists them.", len(kept))
}

// cleanCaches is clean --caches: the port index cache held to its age and
// size now, as the daily cleanup does, and what it removed, or would, said.
func cleanCaches(ctx context.Context, streams term.Streams, cache string, after time.Duration, plan bool) error {
	collected, err := engine.CollectIndexCache(ctx, cache, after, time.Now(), plan)
	paths, busy := []string{}, append([]string{}, collected.Busy...)
	for _, item := range collected.Removed {
		if item.Completed || plan {
			paths = append(paths, item.Path)
		}
	}
	freed := collected.Freed(plan)
	streams.Emit(map[string]any{"indexes": paths, "freed_bytes": freed, "busy": busy, "applied": !plan})
	out := streams.Prose()
	switch {
	case len(paths) == 0:
		fmt.Fprintln(out, "Nothing to remove from the port index cache.")
	case plan:
		fmt.Fprintf(out, "Would remove %s from the port index cache, freeing %s.\n", prose.Plural(len(paths), "index"), prose.Bytes(freed))
	default:
		fmt.Fprintf(out, "Removed %s from the port index cache, freeing %s.\n", prose.Plural(len(paths), "index"), prose.Bytes(freed))
	}
	if streams.Verbose() > 0 {
		for _, path := range paths {
			fmt.Fprintf(out, "  %s\n", path)
		}
	}
	for _, environment := range busy {
		fmt.Fprintf(out, "Left %s: another dockhand is using it; run dockhand clean --caches again once it is done.\n", environment)
	}
	if plan && len(paths) > 0 {
		fmt.Fprintln(out, "Nothing was removed (--plan).")
	}
	return err
}

// cleanAutomatically is decision 36's automatic pass, as a command starts it
// apart from itself once its own work is done, and says what it removed.
func cleanAutomatically(ctx context.Context, e *engine.Engine, streams term.Streams, file config.File) error {
	session, err := e.Session(ctx, model.SessionForeground)
	if err != nil {
		return err
	}
	defer session.End(context.WithoutCancel(ctx))
	report, ran, err := e.CleanupIfDue(ctx, session, engine.CleanupEvery, file.Cleanup.Free(), file.Cleanup.Age(), func(why engine.CleanupReason) {
		fmt.Fprintf(streams.Prose(), "%s cleaning up: %s\n", time.Now().Format(time.RFC3339), why.Words)
	})
	if !ran {
		return err
	}
	for _, line := range report.Words(file.Cleanup.Age()) {
		fmt.Fprintf(streams.Prose(), "  %s\n", line)
	}
	fmt.Fprintf(streams.Prose(), "  removed %s\n", prose.Plural(report.Removed(), "item"))
	return err
}

// cleanupAfter starts automatic cleanup apart from this process once a
// command's own work is done, when it is due (decision 36): a day since the
// last, or free space short, which it says. The command doesn't wait for
// it. serve cleans up itself, and clean is cleaning.
func CleanupAfter(s *settings.Settings, streams term.Streams, command string) {
	e := s.Opened
	if e == nil || !s.File.Cleanup.On() || command == "clean" || command == "serve" {
		return
	}
	due, why := e.CleanupDue(engine.CleanupEvery, s.File.Cleanup.Free())
	if !due {
		return
	}
	if why.LowSpace {
		fmt.Fprintf(streams.Err, "Cleaning up in the background: %s.\n", why.Words)
	}
	if err := s.Host.StartCleanup(s.OpenedWith); err != nil {
		fmt.Fprintf(streams.Err, "Couldn't start cleaning up in the background: %v\n", err)
	}
}

// writeClean lists what clean would do, or did, and counts what it would
// remove.
func writeClean(out io.Writer, plans []engine.CleanBranch, done bool, places config.Places) int {
	count := 0
	for _, plan := range plans {
		line := plan.Branch.ShortName()
		pr := plan.Branch.PullRequest
		switch {
		case plan.Branch.State == model.BranchArchived:
			line += " (archived)"
		case pr != nil && plan.Branch.State == model.BranchClosed:
			line += fmt.Sprintf(" (#%d, closed unmerged)", pr.Number)
		case pr != nil:
			line += fmt.Sprintf(" (#%d, merged at %s)", pr.Number, plan.Merged.Short())
		}
		fmt.Fprintln(out, line)
		for _, step := range plan.Steps {
			if step.Said {
				continue
			}
			why := ""
			if step.Why != "" {
				why = ": " + step.Why
			}
			switch {
			case step.Unreached:
				// Said once, in the summary.
			case step.Kept != "":
				fmt.Fprintf(out, "  keep     %s: %s\n", cleanWords(places, step.What), step.Kept)
			case done && step.Done:
				fmt.Fprintf(out, "  removed  %s%s\n", cleanWords(places, step.What), why)
			default:
				fmt.Fprintf(out, "  remove   %s%s\n", cleanWords(places, step.What), why)
				count++
			}
		}
		if plan.KeptRefs > 0 {
			verb := "remove "
			if done {
				verb = "removed"
			}
			fmt.Fprintf(out, "  %s  %s an earlier clean left\n", verb, prose.Plural(plan.KeptRefs, "ref dockhand kept"))
			count++
		}
		// An unmerged branch's Git branch stays, but for one with nothing
		// master lacks, which goes with its worktree; one master
		// supersedes is said whether or not it has a worktree.
		branchStep := slices.ContainsFunc(plan.Steps, func(s engine.CleanStep) bool { return s.Kind == engine.CleanBranchRef })
		switch {
		case plan.Branch.State == model.BranchMerged || branchStep:
		case plan.Superseded != "":
			fmt.Fprintf(out, "  review   branch %s: %s; after review, git branch -D %s deletes it\n", plan.Branch.Name, plan.Superseded, plan.Branch.Name)
		case slices.ContainsFunc(plan.Steps, func(s engine.CleanStep) bool { return s.Kind == engine.CleanWorktree && s.Kept == "" }):
			fmt.Fprintf(out, "  keep     branch %s: dockhand path %s checks it out again\n", plan.Branch.Name, plan.Branch.ShortName())
		}
	}
	return count
}

// writeLeftovers lists what checks left in providers, what clean does with
// each, or did, and counts what it would remove.
func writeLeftovers(out io.Writer, leftovers []engine.Leftover, done bool) int {
	if len(leftovers) == 0 {
		return 0
	}
	fmt.Fprintln(out, "Left by checks")
	count := 0
	for _, leftover := range leftovers {
		// A listing problem was said in the preview; verbose completion
		// must not repeat it, or count it as something removed (#241).
		if done && leftover.ListingProblem() {
			continue
		}
		switch {
		case leftover.Kept != "":
			fmt.Fprintf(out, "  keep     %s: %s\n", leftover.What, leftover.Kept)
		case leftover.Spared:
			fmt.Fprintf(out, "  keep     %s: %s\n", leftover.What, leftover.SparedReason())
		case done && leftover.Done:
			fmt.Fprintf(out, "  removed  %s, %s\n", leftover.What, leftByWords(leftover))
		default:
			fmt.Fprintf(out, "  remove   %s, %s\n", leftover.What, leftByWords(leftover))
			count++
		}
	}
	return count
}

// leftByWords say whose a leftover is: "kept by check-771 for dockhand
// shell", or "left by check-771" where its process died.
func leftByWords(leftover engine.Leftover) string {
	if !leftover.KeptAt.IsZero() {
		return "kept by " + leftover.Run.Name() + " for dockhand shell"
	}
	return "left by " + leftover.Run.Name()
}

// cleanWords abbreviates a worktree's path under your home.
func cleanWords(places config.Places, what string) string {
	if path, ok := strings.CutPrefix(what, "worktree "); ok {
		return "worktree " + places.Tilde(path)
	}
	return what
}

// cleanedWords say what clean did in one line: what it removed, by kind,
// and how much it kept, which -v lists.
func cleanedWords(plans []engine.CleanBranch, leftovers []engine.Leftover) string {
	removed := map[engine.CleanKind]int{}
	kept, unreached := 0, 0
	for _, plan := range plans {
		for _, step := range plan.Steps {
			switch {
			case step.Unreached:
				unreached++
			case step.Kept != "":
				kept++
			case step.Done:
				removed[step.Kind]++
			}
		}
	}
	var parts []string
	for _, kind := range []engine.CleanKind{engine.CleanWorktree, engine.CleanBranchRef, engine.CleanFork, engine.CleanCheck} {
		if n := removed[kind]; n > 0 {
			parts = append(parts, prose.Plural(n, kind.Words()))
		}
	}
	left := 0
	for _, leftover := range leftovers {
		if leftover.Done {
			left++
		}
	}
	switch {
	case left == 1:
		parts = append(parts, "1 thing a check left")
	case left > 1:
		parts = append(parts, fmt.Sprintf("%d things checks left", left))
	}
	line := "Removed nothing"
	if len(parts) > 0 {
		line = "Removed " + prose.And(parts)
	}
	if kept > 0 {
		line += fmt.Sprintf("; kept %d, which dockhand clean -v lists with why", kept)
	}
	// A fork that refused this Mac is one line, where its branches each
	// counted as kept read as alarming: "kept 515" after a reboot left no
	// SSH key loaded.
	if unreached > 0 {
		line += fmt.Sprintf("; your fork couldn't be reached (is your SSH key loaded? ssh-add -l lists the agent's keys), so %s looked at", prose.Plural(unreached, "fork branch")+map[bool]string{true: " wasn't", false: " weren't"}[unreached == 1])
	}
	return line + "."
}

// writeCleanDone says what clean did, one line a branch: what it removed,
// and what it kept and why.
func writeCleanDone(out io.Writer, plans []engine.CleanBranch, places config.Places) {
	for _, plan := range plans {
		var removed, kept []string
		for _, step := range plan.Steps {
			switch {
			case step.Kept != "":
				kept = append(kept, cleanWords(places, step.What)+" ("+step.Kept+")")
			case step.Done:
				removed = append(removed, cleanWords(places, step.What))
			}
		}
		line := plan.Branch.ShortName()
		if len(removed) > 0 {
			line += ": removed " + strings.Join(removed, ", ")
		}
		if len(kept) > 0 {
			sep := ": "
			if len(removed) > 0 {
				sep = "; "
			}
			line += sep + "kept " + strings.Join(kept, ", ")
		}
		if len(removed) > 0 || len(kept) > 0 {
			fmt.Fprintln(out, line)
		}
	}
}

// forgetBranches is clean --delete: the ended branches named, each said
// with what goes, its unmerged commits listed, then forgotten once asked.
func forgetBranches(ctx context.Context, e *engine.Engine, streams term.Streams, names []string, yes, plan bool) error {
	if len(names) == 0 {
		return errors.New("--delete forgets merged, closed, archived, or open branches with no pull request whose changes are on master; name each")
	}
	var plans []engine.ForgetPlan
	for _, name := range names {
		branch, err := e.ResolveRecord(ctx, name)
		if err != nil {
			return err
		}
		plan, err := e.PlanForget(ctx, branch)
		if err != nil {
			return err
		}
		plans = append(plans, plan)
	}
	out := streams.Prose()
	for _, plan := range plans {
		fmt.Fprintf(out, "%s · %s\n", plan.Branch.ShortName(), plan.Branch.State)
		if plan.Worktree != "" {
			fmt.Fprintf(out, "  worktree %s\n", plan.Worktree)
		}
		if plan.KeptWorktree != "" {
			fmt.Fprintf(out, "  keep worktree %s: dockhand didn't make it\n", plan.KeptWorktree)
		}
		if plan.Head != "" {
			fmt.Fprintf(out, "  branch %s at %s\n", plan.Branch.Name, model.ObjectID(plan.Head).Short())
		}
		if len(plan.Unmerged) > 0 {
			fmt.Fprintf(out, "  ! %s not on master will be deleted with this branch:\n", prose.Plural(len(plan.Unmerged), "commit"))
			for _, commit := range plan.Unmerged {
				fmt.Fprintf(out, "    %s  %s\n", model.ObjectID(commit.ID).Short(), commit.Subject)
			}
		}
		for _, step := range plan.Fork {
			if step.Said {
				continue
			}
			if step.Kept != "" {
				fmt.Fprintf(out, "  keep %s: %s\n", step.What, step.Kept)
				continue
			}
			fmt.Fprintf(out, "  %s %s\n", step.Kind.Words(), step.What)
		}
		// What its checks left goes before the record, which alone
		// claims it.
		for _, leftover := range plan.Leftovers {
			if leftover.Kept != "" {
				fmt.Fprintf(out, "  keep %s: %s, so the record stays\n", leftover.What, leftover.Kept)
				continue
			}
			fmt.Fprintf(out, "  remove %s, %s\n", leftover.What, leftByWords(leftover))
		}
		fmt.Fprintln(out, "  branch record, except check results reused by other branches")
	}
	planned := map[string]any{}
	for _, plan := range plans {
		planned[plan.Branch.ShortName()] = map[string]any{"leftovers": view.LeftoversView(plan.Leftovers)}
	}
	if plan {
		streams.Emit(map[string]any{"branches": planned, "forgotten": []string{}})
		fmt.Fprintln(out, "Nothing was forgotten (--plan).")
		return nil
	}
	ok, _, err := streams.Decide(yes, term.Decision{Question: fmt.Sprintf("? Forget %s? [y/N] ", prose.Plural(len(plans), "branch")), Undone: "nothing was forgotten", ByYes: "--yes forgets these"})
	if err != nil || !ok {
		if err == nil {
			fmt.Fprintln(out, "Nothing was forgotten.")
		}
		return err
	}
	forgotten := []string{}
	for _, plan := range plans {
		if _, err := e.Forget(ctx, &plan); err != nil {
			return err
		}
		fmt.Fprintf(out, "Forgot %s.\n", plan.Branch.ShortName())
		for _, leftover := range plan.Leftovers {
			if leftover.Done {
				fmt.Fprintf(out, "  removed %s, %s\n", leftover.What, leftByWords(leftover))
			}
		}
		planned[plan.Branch.ShortName()] = map[string]any{"leftovers": view.LeftoversView(plan.Leftovers)}
		for _, step := range plan.Fork {
			if step.Kept != "" && !step.Said {
				fmt.Fprintf(out, "  kept %s: %s\n", step.What, step.Kept)
			}
		}
		forgotten = append(forgotten, plan.Branch.ShortName())
	}
	streams.Emit(map[string]any{"forgotten": forgotten, "branches": planned})
	return nil
}
