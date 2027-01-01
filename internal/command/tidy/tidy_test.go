package tidy

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/buildenv"
	"github.com/herbygillot/dockhand/internal/command/cmdtest"
	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/term"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

func TestUndoCheckPlanNamesTheActivePortComparison(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	writeUndoPlan(&out, engine.UndoPlan{
		Run: &model.Run{Number: 12},
		Prefixes: []buildenv.PutBackPlan{{Place: "/opt/local", Snapshot: "7", Changes: []buildenv.PutBackChange{
			{Port: "jq", Current: "1.8.1_0", Previous: "1.7.1_0"},
			{Port: "zlib", Current: "1.4.0_0"},
		}}},
	})
	require.Equal(t, "check-12 · active ports that differ from the snapshot\n  /opt/local · MacPorts snapshot 7\n    jq @1.8.1_0 → @1.7.1_0\n    deactivate zlib @1.4.0_0\nNo prefix or store record was changed.\nNothing was restored (--plan).\n", out.String())
}

func TestTidyAppliesDockhandsOwnEditsAndUndoPutsThemBack(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-update")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)

	out, _, err := cmdtest.Dockhand(t, "tidy", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "jq-update · edits not yet committed\n\nProposed commit\n  1  jq: update to 1.8.1\n       includes edits not yet committed\n       files: textproc/jq/Portfile\n")
	// The body the update gives it is said, where field testing read a
	// proposal showing none as having none (#417); its trailer is said
	// once, as what it adds.
	require.Contains(t, out, "       body:\n         Updates from 1.7.1.\n")
	require.Equal(t, 1, strings.Count(out, "Generated-By:"), out)
	require.Equal(t, "jq: 1.7.1", testsupport.Git(t, dir, "log", "-1", "--format=%s"), "a plan changes nothing")

	out, _, err = cmdtest.Dockhand(t, "tidy")
	require.NoError(t, err, "a script applies an unambiguous plan")
	require.Contains(t, out, "Created 1 commit. The files are unchanged.\n")
	require.NotContains(t, out, "Checkpoint tidy-1", "it only committed edits, so there's nothing to want back")
	require.Equal(t, "jq: update to 1.8.1", testsupport.Git(t, dir, "log", "-1", "--format=%s"))

	out, _, err = cmdtest.Dockhand(t, "tidy")
	require.NoError(t, err)
	require.Contains(t, out, "nothing to tidy")

	undone, err := cmdtest.JSONOf(t, "undo", "tidy-1")
	require.NoError(t, err)
	require.Equal(t, "tidy-1", undone.Result["checkpoint"])
	require.Equal(t, "jq-update", undone.Result["branch"])
	require.Equal(t, "M textproc/jq/Portfile", testsupport.Git(t, dir, "status", "--porcelain"))
}

func TestUndoPlanShowsCheckpointWithoutMovingGitRefs(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-update")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)
	_, _, err = cmdtest.Dockhand(t, "tidy")
	require.NoError(t, err)
	refs := testsupport.Git(t, dir, "show-ref")
	out, _, err := cmdtest.Dockhand(t, "undo", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "jq-update · tidy-1")
	require.Contains(t, out, "Restore history")
	require.Contains(t, out, "No Git ref, index, file, or store record was changed.")
	require.Contains(t, out, "Nothing was restored (--plan).")
	require.Equal(t, refs, testsupport.Git(t, dir, "show-ref"))
}

func TestUndoPlanNamesRebaseFilesAndItsConditionalRefusal(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-update")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)
	testsupport.Git(t, dir, "commit", "-q", "-am", "jq: update to 1.8.1")
	testsupport.WriteFiles(t, w.Upstream, map[string]string{"devel/other/Portfile": "name other\n"})
	testsupport.Git(t, w.Upstream, "add", "devel/other/Portfile")
	testsupport.Git(t, w.Upstream, "commit", "-q", "-m", "other: add port")
	cmdtest.Setenv(t, "MACPORTS_TREE", w.Clone)
	_, _, err = cmdtest.Dockhand(t, "start", "master-refresh")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	_, _, err = cmdtest.Dockhand(t, "rebase", "--yes")
	require.NoError(t, err)
	refs := testsupport.Git(t, dir, "show-ref")
	out, _, err := cmdtest.Dockhand(t, "undo", "rebase-1", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "Restore history and files to")
	require.Contains(t, out, "An uncommitted change to a file master changed would stop restoration.")
	require.Equal(t, refs, testsupport.Git(t, dir, "show-ref"))
}

func TestTidyAsksAboutAPersonsCommits(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.WithBumper(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "update-jq")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# a\n"), 0o644))
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "wip")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# b\n"), 0o644))
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "oops")
	_, _, err := cmdtest.Dockhand(t, "adopt")
	require.NoError(t, err)

	_, _, err = cmdtest.Dockhand(t, "tidy")
	require.ErrorContains(t, err, "review this plan in an interactive terminal before applying it")

	var out, errs bytes.Buffer
	input := "a\ne\njq: describe the b option\nd\na\n"
	err = cmdtest.RunFor(t, t.Context(), []string{"tidy"}, term.Streams{In: strings.NewReader(input), Out: &out, Err: &errs}.AsTerminal())
	require.NoError(t, err)
	require.Contains(t, out.String(), "  1  (needs a subject)\n       combines \"wip\", \"oops\"\n")
	require.Contains(t, errs.String(), "Can't apply this plan: the commit for textproc/jq needs a subject")
	require.Contains(t, out.String(), "  1  jq: describe the b option\n")
	require.Contains(t, out.String(), "+# b", "the diff was shown")
	require.Contains(t, out.String(), "Created 1 commit.")
	require.Equal(t, "jq: describe the b option", testsupport.Git(t, w.Clone, "log", "-1", "--format=%s"))

}

// --message alone names the one commit a branch of uncommitted edits
// makes, where it asked for --squash with nothing to squash (field testing
// on v0.7.0, #53); a plan of several commits asks for --squash still.
func TestTidyMessageAloneNamesAPlansOneCommit(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.WithBumper(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "update-jq")
	_, _, err := cmdtest.Dockhand(t, "adopt")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# a\n"), 0o644))
	_, _, err = cmdtest.Dockhand(t, "tidy", "--message", "jq: describe the a option", "--yes")
	require.NoError(t, err)
	require.Equal(t, "jq: describe the a option", testsupport.Git(t, w.Clone, "log", "-1", "--format=%s"))
	// The flag line says so, where it named --squash's commit alone (#215).
	help, _, err := cmdtest.Dockhand(t, "tidy", "--help")
	require.NoError(t, err)
	require.Contains(t, cmdtest.Flat(help), cmdtest.Flat("the message of the one commit the plan proposes, or of the commit --squash makes"))
}

// A plan tidy proposes of a person's own edits, which needs a review on a
// terminal, applies as shown with --yes where nothing holds it, and isn't
// applied where something does: qemu's hand edit had no way to be taken
// without a terminal (field testing's seventh report, 2026-10-02).
func TestTidyYesAppliesAPersonsPlanAsShown(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.WithBumper(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "update-jq")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# a\n"), 0o644))
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "wip")
	_, _, err := cmdtest.Dockhand(t, "adopt")
	require.NoError(t, err)

	_, _, err = cmdtest.Dockhand(t, "tidy", "--yes")
	require.ErrorContains(t, err, "nothing was applied: the commit for textproc/jq needs a subject: name it with --message, or edit it", "--message first, which names the one commit alone (#215)")
	_, _, err = cmdtest.Dockhand(t, "tidy")
	require.ErrorContains(t, err, "approve the displayed plan with --yes")

	testsupport.Git(t, w.Clone, "commit", "-q", "--amend", "-m", "jq: note a")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# a, and b\n"), 0o644))
	out, _, err := cmdtest.Dockhand(t, "tidy", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, "Created 1 commit.")
	require.Equal(t, "jq: note a", testsupport.Git(t, w.Clone, "log", "-1", "--format=%s"))
	require.Empty(t, testsupport.Git(t, w.Clone, "status", "--porcelain"))
}

func TestRebaseAcceptsYesWithoutChangingItsBehavior(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	_, _, err := cmdtest.Dockhand(t, "start", "notes")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "notes")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	before := testsupport.Git(t, dir, "rev-parse", "HEAD")

	out, _, err := cmdtest.Dockhand(t, "rebase", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, "notes already starts from master ")
	require.Equal(t, before, testsupport.Git(t, dir, "rev-parse", "HEAD"), "--yes changes nothing when rebase asks nothing")
}

func TestTidyRegroupsAndAppliesASavedPlan(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "harbor")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "_resources/port1.0/group/github-1.0.tcl"), []byte("# group, for harbor\n"), 0o644))
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "github-1.0: follow harbor's releases")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# harbor\n"), 0o644))
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "jq: note harbor")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# harbor, uncommitted\n"), 0o644))
	_, _, err := cmdtest.Dockhand(t, "adopt")
	require.NoError(t, err)

	file := filepath.Join(t.TempDir(), "plan.toml")
	_, _, err = cmdtest.Dockhand(t, "tidy", "--out", file)
	require.ErrorContains(t, err, "add --plan")
	out, _, err := cmdtest.Dockhand(t, "tidy", "--plan", "--group", "2 1", "--out", file)
	require.NoError(t, err)
	require.Contains(t, out, "  1  jq: note harbor\n")
	require.Contains(t, out, "  2  github-1.0: follow harbor's releases\n")
	require.Contains(t, cmdtest.Flat(out), cmdtest.Flat("Saved the plan to "+file+"."))
	require.Equal(t, "jq: note harbor", testsupport.Git(t, w.Clone, "log", "-1", "--format=%s"), "saving changes nothing")

	// A message reads in the saved plan as the commit will say it, and is
	// edited as plain text (the hugo exercise's re-submitting sshuttle,
	// finding 1).
	saved, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Contains(t, string(saved), "message = '''\njq: note harbor\n'''\n")
	edited := strings.Replace(string(saved), "message = '''\njq: note harbor\n'''", "message = '''\njq: note harbor\n\nThe note says why harbor needs jq.\n\nIt names the build.\n'''", 1)
	require.NoError(t, os.WriteFile(file, []byte(edited), 0o644))

	out, _, err = cmdtest.Dockhand(t, "tidy", "--apply", file)
	require.NoError(t, err)
	require.Contains(t, cmdtest.Flat(out), cmdtest.Flat("harbor · the plan saved in "+file+"\n"))
	// It shows each message as it will be written, the edit included, and
	// not the notes on how the proposal was made (finding 2).
	require.Contains(t, out, "\nCommits to write\n  1  jq: note harbor\n       includes edits not yet committed\n       files: textproc/jq/Portfile\n       author: Test <test@example.org>\n       body:\n         The note says why harbor needs jq.\n\n         It names the build.\n  2  github-1.0: follow harbor's releases\n")
	require.NotContains(t, out, "subject from")
	require.Contains(t, out, "Created 2 commits.")
	require.Equal(t, "github-1.0: follow harbor's releases\njq: note harbor", testsupport.Git(t, w.Clone, "log", "-2", "--format=%s"))
	require.Equal(t, "jq: note harbor\n\nThe note says why harbor needs jq.\n\nIt names the build.", testsupport.Git(t, w.Clone, "log", "-1", "--format=%B", "HEAD~1"))
	_, _, err = cmdtest.Dockhand(t, "tidy", "--apply", file)
	require.ErrorContains(t, err, "it has new commits")

	_, _, err = cmdtest.Dockhand(t, "undo", "tidy-1")
	require.NoError(t, err)
	var buffer, errs bytes.Buffer
	err = cmdtest.RunFor(t, t.Context(), []string{"tidy"}, term.Streams{In: strings.NewReader("g\n1+3\ng\n1+2\na\n"), Out: &buffer, Err: &errs}.AsTerminal())
	require.NoError(t, err)
	require.Contains(t, errs.String(), "Review diff [d] · Change groups [g] · Edit message [e] · Apply [a] · Cancel [q]")
	require.Contains(t, errs.String(), `Not changed: "3" is not one of the commits, 1 to 2`)
	require.Contains(t, buffer.String(), "combines commits 1, 2 using the message from commit 1; check that the message describes all")
	require.Contains(t, buffer.String(), "Created 1 commit.")
	require.Equal(t, "github-1.0: follow harbor's releases", testsupport.Git(t, w.Clone, "log", "-1", "--format=%s"))
	require.Equal(t, "_resources/port1.0/group/github-1.0.tcl\ntextproc/jq/Portfile", testsupport.Git(t, w.Clone, "show", "--format=", "--name-only", "HEAD"))
}

// What MacPorts' rules warn of in commits tidy would keep is said, as
// submit says it, with the commits saved as they are to rewrite a message
// in: tidy said "nothing to tidy" where submit warned of a body line over
// 72 characters, and saved no plan to fix it (the rust and cargo run).
func TestTidySaysWhatTheRulesWarnOfAndSavesTheCommitsToRewrite(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "update-jq")
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# a\n"), 0o644))
	long := "This body line runs on past the seventy-two characters MacPorts asks of it."
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "jq: note a\n\n"+long)
	_, _, err := cmdtest.Dockhand(t, "adopt")
	require.NoError(t, err)
	commit := testsupport.Git(t, w.Clone, "rev-parse", "--short=7", "HEAD")

	out, _, err := cmdtest.Dockhand(t, "tidy", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "All changes are committed. The commits pass the required MacPorts checks, with these warnings:\n  ! commit "+commit+": body has lines over 72 characters [body-wrap]\n")
	require.Contains(t, out, "To rewrite a message: dockhand tidy --plan --out tidy.toml")

	file := filepath.Join(t.TempDir(), "tidy.toml")
	out, _, err = cmdtest.Dockhand(t, "tidy", "--plan", "--out", file)
	require.NoError(t, err)
	require.Contains(t, cmdtest.Flat(out), cmdtest.Flat("Saved the commits as they are to "+file+"."))
	saved, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Contains(t, string(saved), long)
	edited := strings.Replace(string(saved), long, "This body line now wraps at the seventy-two characters\nMacPorts asks of it.", 1)
	require.NoError(t, os.WriteFile(file, []byte(edited), 0o644))
	_, _, err = cmdtest.Dockhand(t, "tidy", "--apply", file)
	require.NoError(t, err)
	require.Equal(t, "jq: note a\n\nThis body line now wraps at the seventy-two characters\nMacPorts asks of it.", testsupport.Git(t, w.Clone, "log", "-1", "--format=%B"))
	out, _, err = cmdtest.Dockhand(t, "tidy", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "nothing to tidy", "with nothing left to warn of")
}

// tidy's review diff is written as it is on a terminal: wrapped at its
// width, a Portfile's long line broke (#93).
func TestTidysReviewDiffIsNotWrapped(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.WithBumper(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "update-jq")
	_, _, err := cmdtest.Dockhand(t, "adopt")
	require.NoError(t, err)
	long := "long_description    jq is a lightweight and flexible command-line JSON processor, akin to sed for JSON data, written in portable C"
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n"+long+"\n"), 0o644))
	var out, errs bytes.Buffer
	_ = cmdtest.RunFor(t, t.Context(), []string{"tidy"}, term.Streams{In: strings.NewReader("d\nq\n"), Out: &out, Err: &errs}.AsTerminal())
	require.Contains(t, out.String(), "+"+long+"\n")
}

// A commit's body and trailers are the person's text, payload, whole at
// any width: a saved plan's body and a proposal's kept trailer came back
// wrapped, written through Prose (#94, Codex's read).
func TestAPlansBodyAndTrailersAreWholeAtANarrowWidth(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "harbor")
	trailer := "Co-authored-by: Someone With A Long Name <someone.with.a.long.name@example.org>"
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# harbor\n"), 0o644))
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "jq: note harbor\n\n"+trailer)
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# harbor, again\n"), 0o644))
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "oops")
	_, _, err := cmdtest.Dockhand(t, "adopt")
	require.NoError(t, err)
	cmdtest.Setenv(t, "COLUMNS", "20")

	out, _, err := cmdtest.Dockhand(t, "tidy", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "keeps: "+trailer+"\n", "a proposal's trailer, whole")

	file := filepath.Join(t.TempDir(), "plan.toml")
	_, _, err = cmdtest.Dockhand(t, "tidy", "--plan", "--out", file)
	require.NoError(t, err)
	saved, err := os.ReadFile(file)
	require.NoError(t, err)
	body := "A body line of the person's own that runs well past twenty columns."
	edited := strings.Replace(string(saved), "message = '''\njq: note harbor\n", "message = '''\njq: note harbor\n\n"+body+"\n", 1)
	require.NotEqual(t, string(saved), edited)
	require.NoError(t, os.WriteFile(file, []byte(edited), 0o644))
	out, _, err = cmdtest.Dockhand(t, "tidy", "--apply", file)
	require.NoError(t, err)
	require.Contains(t, out, "         "+body+"\n", "a saved plan's body, whole")
}
