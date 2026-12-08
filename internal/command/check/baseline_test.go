package check

import (
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/herbygillot/dockhand/internal/command/cmdtest"
	"github.com/herbygillot/dockhand/internal/term"
	"github.com/stretchr/testify/require"
)

func TestBaselineComparesWithTheBase(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	next := cmdtest.WithOutcomeScript(t, w, "")
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-update"))
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)

	_, _, err = cmdtest.Dockhand(t, "check", "--baseline")
	require.ErrorContains(t, err, "has no finished check to compare with")
	next("passed")
	_, _, err = cmdtest.Dockhand(t, "check")
	require.NoError(t, err)
	_, _, err = cmdtest.Dockhand(t, "check", "--baseline")
	require.ErrorContains(t, err, "nothing failed in check-1, so there is nothing to compare; name ports with --only")

	// A failed check points to the baseline.
	next("failed")
	out, _, err := cmdtest.Dockhand(t, "check")
	require.Equal(t, 2, term.ExitCode(err))
	require.Regexp(t, "\n\nTo see whether jq fails at master [0-9a-f]{7} too: dockhand check --baseline --branch jq-update\n$", out)
	// --plan shows the baseline, and runs nothing: the numbers below would
	// move if it had (the libuv run's finding 4).
	previewed, _, err := cmdtest.Dockhand(t, "check", "--baseline", "--plan")
	require.NoError(t, err)
	require.Regexp(t, "jq-update · baseline at master [0-9a-f]{7}: jq\n", previewed)
	require.Contains(t, previewed, "Also        jq\nProvider    command · tests where declared\n")
	next("passed")
	out, _, err = cmdtest.Dockhand(t, "check", "--baseline", "--yes")
	require.NoError(t, err, "a baseline is evidence, and never fails")
	require.Regexp(t, "jq-update · baseline at master [0-9a-f]{7}: jq\n", out)
	require.Contains(t, out, "\njq · command\n", "the heading named master's commit")
	require.Contains(t, out, "  ✓ builds at the base. This branch's result differs (check-2); the cause isn't established.\n")

	// What --baseline doesn't take is refused, where it was read past;
	// --of names the check it compares with (Codex's additions).
	_, _, err = cmdtest.Dockhand(t, "check", "--baseline", "--on", "command")
	require.EqualError(t, err, "--baseline builds at master as the check it compares with built, in its environments, with its variants and tests, so it takes no --on")
	// --variants is refused naming the check, and its variants where it
	// had them (field testing's curl +sectrust notes, note 2).
	_, _, err = cmdtest.Dockhand(t, "check", "--baseline", "--variants", "+tests")
	require.EqualError(t, err, "--baseline builds at master as check-2 built, in its environments, with its variants and tests, so it takes no --variants")
	_, _, err = cmdtest.Dockhand(t, "check", "--baseline", "--tests", "required", "--fresh")
	require.ErrorContains(t, err, "so it takes no --tests and --fresh")
	_, _, err = cmdtest.Dockhand(t, "check", "--of", "check-2")
	require.EqualError(t, err, "--of names the check a baseline compares with; add --baseline")
	_, _, err = cmdtest.Dockhand(t, "check", "--baseline", "--of", "check-3")
	require.EqualError(t, err, "check-3 is a baseline; name the check it compares with")
	previewed, _, err = cmdtest.Dockhand(t, "check", "--baseline", "--of", "check-2", "--plan")
	require.NoError(t, err)
	require.Regexp(t, "jq-update · baseline at master [0-9a-f]{7}: jq\n", previewed)

	out, _, err = cmdtest.Dockhand(t, "status")
	require.NoError(t, err)
	require.Contains(t, out, "check-2", "the branch's check is still its latest")
	require.NotContains(t, out, "passed for", "a baseline's pass is not the branch's")
	_, _, err = cmdtest.Dockhand(t, "submit", "--no-check", "--yes", "--head")
	require.Error(t, err, "nothing committed yet; the baseline changed nothing about that")

	// check.baseline runs one by itself after a failure.
	cmdtest.WithOutcomeScript(t, w, "[check]\nbaseline = true\n")
	next("failed")
	out, _, err = cmdtest.Dockhand(t, "check")
	require.Equal(t, 2, term.ExitCode(err))
	require.Contains(t, out, "dockhand check --baseline --branch jq-update\njq-update · baseline, since check.baseline is on: jq\n")
	require.Contains(t, out, "  ✗ fails at the base too, at install. Both results are kept; the cause isn't established.\n")

	// A port that failed before building is the branch's own doing: no
	// hint, and check.baseline doesn't run.
	next("failed fetch")
	out, _, err = cmdtest.Dockhand(t, "check")
	require.Equal(t, 2, term.ExitCode(err))
	require.Contains(t, out, "  jq  ✗ failed at fetch\n")
	require.NotContains(t, out, "--baseline")
	require.NotContains(t, out, "check.baseline")
	_, _, err = cmdtest.Dockhand(t, "check", "--baseline")
	require.ErrorContains(t, err, "jq failed only at lint, fetch, or checksum, which baselines do not compare automatically; --only builds these ports on master anyway")

	// Only the branch's newest check points to it, the one --baseline
	// looks into.
	out, _, err = cmdtest.Dockhand(t, "wait", "check-4")
	require.Equal(t, 2, term.ExitCode(err))
	require.NotContains(t, out, "--baseline")
}

// check reports the check's result whatever follows it: a baseline
// check.baseline runs is inside it, marked as that check's baseline.
func TestCheckReportsItsBaselineInsideIt(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	next := cmdtest.WithOutcomeScript(t, w, "[check]\nbaseline = true\n")
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-update"))
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)

	next("failed")
	checked, err := cmdtest.JSONOf(t, "check")
	require.Equal(t, 2, term.ExitCode(err))
	require.Equal(t, "check-1", cmdtest.Dig(t, checked.Result, "run", "name"))
	require.Equal(t, "failed", cmdtest.Dig(t, checked.Result, "run", "state"))
	require.NotContains(t, checked.Result["run"], "baseline_of", "the check is the branch's own")
	require.Equal(t, cmdtest.Dig(t, checked.Result, "run", "id"), cmdtest.Dig(t, checked.Result, "baseline", "run", "baseline_of"))
}

// check.baseline is the engine's: a check -d that fails, run by its drain,
// is followed by its baseline there too, where only the foreground check
// ran one (Then's item 4).
func TestABackgroundCheckRunsItsBaseline(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	next := cmdtest.WithOutcomeScript(t, w, "[check]\nbaseline = true\n")
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-update"))
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)

	_, _, err = cmdtest.Dockhand(t, "tidy", "--yes")
	require.NoError(t, err)
	next("failed")
	_, _, err = cmdtest.Dockhand(t, "check", "-d")
	require.NoError(t, err)
	_, _, err = cmdtest.Dockhand(t, "wait", "check-1")
	require.Equal(t, 2, term.ExitCode(err))
	out, _, err := cmdtest.Dockhand(t, "wait", "check-2")
	require.NoError(t, err, "the baseline queued after it, and run")
	require.Contains(t, out, "✗ fails at the base too, at install")
	out, _, err = cmdtest.Dockhand(t, "status")
	require.NoError(t, err)
	require.Contains(t, out, "--accept", "the verdict offers --accept, and accepts nothing itself")
}

// The refusal of --variants with --baseline names the check's variants
// (field testing's curl +sectrust notes, note 2).
func TestABaselineRefusesVariantsNamingTheChecks(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{}
	cmd.Flags().String("variants", "", "")
	require.NoError(t, cmd.Flags().Set("variants", "+sectrust"))
	err := baselineFlags(cmd, true, "", func() (string, string) { return "check-770", "+gnutls +sectrust" })
	require.EqualError(t, err, "--baseline builds at master as check-770 built, in its environments, with its variants (+gnutls +sectrust) and tests, so it takes no --variants")
}

// A baseline builds as the check it compares with was built, and reads
// nothing a ship kept on the branch: not the place, not the tests (#195,
// Codex's read of steps 4 and 5).
func TestABaselineReadsNothingKept(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	next := cmdtest.WithOutcomeScript(t, w, "")
	g := cmdtest.WithGitHub(t, w)
	g.Others = nil
	_, errs, err := cmdtest.Dockhand(t, "ship", "jq", "--to", "commit", "--tests", "skip", "--yes")
	require.NoError(t, err, errs)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-1.8.1"))
	next("failed")
	out, _, err := cmdtest.Dockhand(t, "check", "--tests", "declared")
	require.Equal(t, 2, term.ExitCode(err), out)
	require.NotContains(t, out, "Taken from what the branch's request kept: --tests", "--tests given is the check's own")

	previewed, _, err := cmdtest.Dockhand(t, "check", "--baseline", "--plan")
	require.NoError(t, err)
	require.NotContains(t, previewed, "Taken from what the branch's request kept")
	require.Contains(t, previewed, "tests where declared", "built as the check it compares with, not the kept --tests skip")
}
