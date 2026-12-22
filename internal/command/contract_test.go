package command

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/command/cmdtest"
	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/term"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

// The shared-flag contract (the command UX review's §9, part 5's item 6),
// over the command tree: --json and --plan on every command but those that
// say why not, --plan and --yes apart
// wherever both are, an edit's --plan alike with no branch to plan in, and
// a question without a terminal refused alike. A check run here keeping
// to its provider's capacity is check's test
// (TestAForegroundCheckKeepsToTheProvidersCapacity).

// noJSON are the commands with no --json, each with why.
var noJSON = map[string]string{
	"console":      "a table redrawn on a terminal, or events as lines, read by a person",
	"open":         "opens a page in the browser, with nothing to report",
	"serve":        "a long-running log, read a line an event",
	"shell":        "prints a shell's completion script",
	"setup github": "a sign-in, asked on a terminal",
	"setup tart":   "makes an image, its provisioner's progress the output",
	"usage":        "prints a page of the guide, which is its output",
}

// noPlan are the commands with no --plan, each with why: what they do is
// what they'd show, they ask before what they change, or, create and
// rebase, a plan of their own is Later's, since each is undone already
// (the roadmap's bump and clean fix, 2026-10-22). Every other command
// takes --plan, so a new one says here why it doesn't.
var noPlan = map[string]string{
	"archive":      "sets a branch aside, which archive --undo brings back",
	"cancel":       "stops a check, keeping what it finished",
	"config":       "shows or sets one setting, which it names",
	"console":      "observes only; its keys run commands, each with its own --plan and questions",
	"decide":       "records one decision, which deciding again replaces",
	"diff":         "reads only",
	"edit":         "opens the Portfile in your editor",
	"explain":      "reads only",
	"usage":        "reads only",
	"impact":       "reads only",
	"logs":         "reads only",
	"artifacts":    "reads only",
	"backup":       "writes one new file, never replacing one, and changes nothing else",
	"open":         "opens a page",
	"outdated":     "reads only",
	"path":         "says a branch's directory, checking it out again where it's gone",
	"retry":        "queues a check again, as check --plan previews",
	"review":       "shows the review and posts it only when asked",
	"serve":        "runs what's queued; --drain says when it stops",
	"setup":        "says what's set up, and asks before each part it sets up",
	"setup github": "a sign-in, asked on a terminal",
	"setup tart":   "makes an image, saying its size first",
	"shell":        "prints a shell's completion script",
	"start":        "starts a branch, which archive sets aside",
	"status":       "reads only",
	"wait":         "follows a check",
}

// commands are the command tree's runnable commands, by their path below
// the root, as "setup tart".
func commands(t *testing.T) map[string]*cobra.Command {
	t.Helper()
	cmdtest.NewWorld(t)
	found := map[string]*cobra.Command{}
	var walk func(*cobra.Command, string)
	walk = func(c *cobra.Command, prefix string) {
		for _, sub := range c.Commands() {
			if sub.Hidden || sub.Name() == "help" || sub.Name() == "completion" {
				continue
			}
			name := strings.TrimSpace(prefix + " " + sub.Name())
			if sub.Runnable() {
				found[name] = sub
			}
			walk(sub, name)
		}
	}
	walk(newRoot(cmdtest.TestSettings(t), term.Streams{}), "")
	return found
}

// Every command reports with --json but those that say why not, and a
// command with --plan and --yes takes one or the other.
func TestTheSharedFlagsMeanOneThing(t *testing.T) {
	t.Parallel()
	for name, cmd := range commands(t) {
		if why, exempt := noJSON[name]; exempt {
			require.NotEmpty(t, why)
			require.NotContains(t, cmd.Annotations, "dockhand.json", "%s says why it has no --json, and has one", name)
			continue
		}
		require.Contains(t, cmd.Annotations, "dockhand.json", "%s has no --json; give it one, or say why in noJSON", name)
		if cmd.Flags().Lookup("plan") != nil && cmd.Flags().Lookup("yes") != nil {
			groups := cmd.Flags().Lookup("plan").Annotations["cobra_annotation_mutually_exclusive"]
			require.Contains(t, strings.Join(groups, ";"), "plan yes", "%s takes --plan and --yes together", name)
		}
	}
	for name := range noJSON {
		require.Contains(t, commands(t), name, "noJSON names a command there isn't")
	}
}

// These commands take --yes as the common script answer for an action or
// plan that can otherwise ask. Rebase currently asks nothing, but accepts
// the flag so scripts can pass it uniformly.
func TestCommandsThatAcceptYes(t *testing.T) {
	t.Parallel()
	found := commands(t)
	for _, name := range []string{"check", "clean", "rebase", "setup", "ship", "submit", "tidy", "update"} {
		cmd, ok := found[name]
		require.True(t, ok, "%s is a runnable command", name)
		require.NotNil(t, cmd.Flags().Lookup("yes"), "%s accepts --yes", name)
	}
}

// Every command takes --plan but those that say why not.
func TestEveryCommandPlansOrSaysWhyNot(t *testing.T) {
	t.Parallel()
	found := commands(t)
	for name, cmd := range found {
		_, exempt := noPlan[name]
		hasPlan := cmd.Flags().Lookup("plan") != nil
		require.True(t, hasPlan != exempt, "%s: --plan %v, and noPlan names it %v; give it --plan, or say why not", name, hasPlan, exempt)
	}
	for name := range noPlan {
		require.Contains(t, found, name, "noPlan names a command there isn't")
	}
}

// A repeated branch selector is refused while flags are parsed, before any
// command that binds it can act on the last value alone (#282).
func TestARepeatedBranchSelectorIsRefusedAcrossCommands(t *testing.T) {
	t.Parallel()
	for name, cmd := range commands(t) {
		if cmd.Flags().Lookup("branch") == nil {
			continue
		}
		err := cmd.ParseFlags([]string{"-b", "one", "-b", "two"})
		require.ErrorContains(t, err, "--branch takes one branch", name)
		if name == "ship" {
			require.ErrorContains(t, err, "pass the ports as operands", name)
		} else {
			require.ErrorContains(t, err, "run the command once per branch", name)
		}
	}
}

// An edit's --plan with no branch to plan in plans on master as fetched
// now, and starts nothing, with or without --new: update's did, and
// revbump's and checksums' refused (field testing, 2026-10-02).
func TestAnEditsPlanWithNoBranchPlansOnMaster(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	cmdtest.Setenv(t, "MACPORTS_TREE", w.Clone)
	for _, args := range [][]string{
		{"update", "jq", "--plan"}, {"update", "jq", "--plan", "--new"},
		{"checksums", "jq", "--plan"}, {"checksums", "jq", "--plan", "--new"},
		{"revbump", "jq", "--plan", "--subject", "rebuild"}, {"revbump", "jq", "--plan", "--new", "jq-rebuild", "--subject", "rebuild"},
	} {
		out, _, err := cmdtest.Dockhand(t, args...)
		require.NoError(t, err, args)
		require.Contains(t, out, "Planned on master ", args)
		require.Empty(t, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"), "%v started a branch", args)
		entries, _ := os.ReadDir(filepath.Join(w.Home, "Source", "macports-branches"))
		require.Empty(t, entries, "%v made a worktree", args)
	}
}

// A question without a terminal, and without --yes, is refused alike:
// exit 1, saying what --yes would do (Design v3 §12; field testing found
// submit's exit 1 and clean's 0).
func TestAQuestionWithoutATerminalIsRefusedAlike(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	cmdtest.WithGitHub(t, w)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-update"))
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)
	_, _, err = cmdtest.Dockhand(t, "tidy")
	require.NoError(t, err)
	_, _, err = cmdtest.Dockhand(t, "submit", "--no-check")
	require.Equal(t, term.ExitFailure, term.ExitCode(err))
	require.EqualError(t, err, "nothing was submitted: without a terminal, --yes submits exactly what is shown")
}

// changeCommands are the commands whose flags the flag table answers for
// (#195).
var changeCommands = []string{"update", "bump", "ship", "submit", "check", "edit", "revbump", "rebase", "clean", "archive"}

func TestYesFlagCoversArchiveAndBaselineChecks(t *testing.T) {
	t.Parallel()
	row, ok := engine.FlagRowOf("yes")
	require.True(t, ok)
	require.Contains(t, row.TakenBy, "archive")
	require.Contains(t, row.Outcomes, "baseline")
	require.NotNil(t, commands(t)["archive"].Flags().Lookup("yes"))
}

// Every flag of the commands that change a port has a row in the flag
// table, which says what it means and how long it lasts, or names the
// contract that owns it; and every row's flag is one of theirs.
func TestEveryChangeFlagHasARowAndEveryRowAFlag(t *testing.T) {
	t.Parallel()
	found := commands(t)
	seen := map[string]bool{}
	for _, name := range changeCommands {
		cmd, ok := found[name]
		require.True(t, ok, "%s is a command", name)
		visit := func(flag *pflag.Flag) {
			if flag.Name == "help" {
				return
			}
			seen["--"+flag.Name] = true
			_, has := engine.FlagRowOf(flag.Name)
			require.True(t, has, "%s's --%s has no row in engine.FlagTable", name, flag.Name)
		}
		cmd.LocalFlags().VisitAll(visit)
		cmd.InheritedFlags().VisitAll(visit)
	}
	for _, row := range engine.FlagTable {
		for _, flag := range row.Flags {
			if strings.HasPrefix(flag, "--") {
				require.True(t, seen[flag], "engine.FlagTable's %s is no flag of %s", flag, strings.Join(changeCommands, ", "))
			}
		}
	}
}
