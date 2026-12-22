package author

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/command/cmdtest"
	"github.com/herbygillot/dockhand/internal/editprep"
	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/forge"
	"github.com/herbygillot/dockhand/internal/forge/forgetest"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/progress"
	"github.com/herbygillot/dockhand/internal/term"
	"github.com/herbygillot/dockhand/internal/testsupport"
	"github.com/herbygillot/dockhand/internal/upstream"
)

func TestUpdateInTheBranchCheckedOutHere(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-update")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)

	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "jq-update in ~/Source/macports-branches/jq-update\n")
	require.Contains(t, out, "jq: 1.7.1 → 1.8.1   (GitHub tag jq-1.8.1)\nPlan, nothing changed:\n\n")
	require.Contains(t, out, "+version 1.8.1")
	require.NoFileExists(t, filepath.Join(dir, "textproc/jq/Portfile"))

	out, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)
	require.Equal(t, "jq-update in ~/Source/macports-branches/jq-update\n"+
		"jq: 1.7.1 → 1.8.1   (GitHub tag jq-1.8.1)\n"+
		"Updated version.\n"+ // the fixture's jq fetches nothing
		"Changed: textproc/jq/Portfile\n"+ // nothing to compare upstream is -v's
		"Next: dockhand check\n", out)
	data, err := os.ReadFile(filepath.Join(dir, "textproc/jq/Portfile"))
	require.NoError(t, err)
	require.Equal(t, portfile.Modeline+"\n\n"+"name jq\nversion 1.8.1\n", string(data))

	out, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)
	require.Contains(t, out, "jq is already at 1.8.1 on jq-update; nothing to change.")

	out, _, err = cmdtest.Dockhand(t, "checksums", "jq")
	require.NoError(t, err)
	require.Contains(t, out, "jq 1.8.1\nUpdated checksums.\n")
}

// edit's branch selector refuses a second -b before opening a port or editor (#282).
func TestEditRefusesARepeatedBranchSelector(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	out, _, err := cmdtest.Dockhand(t, "edit", "jq", "-b", "one", "-b", "two")
	require.ErrorContains(t, err, "--branch takes one branch")
	require.Empty(t, out)
	require.Empty(t, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"))
}

func TestEditAcceptsPortSelector(t *testing.T) {
	t.Parallel()
	cmdtest.CheckedBranch(t)
	out, _, err := cmdtest.Dockhand(t, "edit", "jq", "-p", "jq", "--no-open")
	require.NoError(t, err)
	require.Contains(t, out, "textproc/jq/Portfile")
}

func TestEditRefusesNewWithPullRequestSelector(t *testing.T) {
	t.Parallel()
	cmdtest.NewWorld(t)
	_, _, err := cmdtest.Dockhand(t, "edit", "jq", "--new=edit-jq", "--pr", "35174", "--no-open")
	require.EqualError(t, err, "if any flags in the group [branch port pr new] are set none of the others can be; [new pr] were all set")
}

func TestEditSelectsTrackedPullRequest(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	g := cmdtest.WithGitHub(t, w)
	testsupport.Git(t, w.Upstream, "switch", "-q", "-c", "contrib")
	require.NoError(t, os.WriteFile(filepath.Join(w.Upstream, "textproc/jq/Portfile"), []byte("name jq\n# docs\n"), 0o644))
	testsupport.Git(t, w.Upstream, "commit", "-q", "-am", "jq: document options")
	testsupport.Git(t, w.Upstream, "update-ref", "refs/pull/35174/head", "contrib")
	testsupport.Git(t, w.Upstream, "switch", "-q", "master")
	g.Theirs = map[int]forge.PullRequest{35174: {
		Ref:            forge.PullRequestRef{Forge: forge.GitHub, Repository: "macports/macports-ports", Number: 35174},
		HeadRepository: "ada/macports-ports", HeadBranch: "contrib", BaseBranch: "master", State: forge.PullRequestOpen,
	}}
	_, _, err := cmdtest.Dockhand(t, "adopt", "--pr", "35174")
	require.NoError(t, err)
	_, _, err = cmdtest.Dockhand(t, "adopt", "--pr", "35174", "--evaluate")
	require.NoError(t, err)
	out, _, err := cmdtest.Dockhand(t, "edit", "jq", "--pr", "35174", "--no-open")
	require.NoError(t, err)
	require.Contains(t, out, "Source/macports-branches/pr-35174/textproc/jq/Portfile")
}

func TestUpdateWithoutABranchStartsOneOrUsesTheOne(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)

	// A plan changes nothing, so with no branch to plan in it plans on
	// master, as --new --plan does, and asks nothing on a terminal.
	none := testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*")
	planned, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.Regexp(t, `Planned on master [0-9a-f]+ \(fetched just now\); --new without --plan starts the branch\n`, planned)
	require.Contains(t, planned, "+version 1.8.1")
	var asked, told bytes.Buffer
	err = cmdtest.RunFor(t, t.Context(), []string{"update", "jq", "--plan"}, term.Streams{In: strings.NewReader("y\n"), Out: &told, Err: &asked}.AsTerminal())
	require.NoError(t, err)
	require.NotContains(t, asked.String(), "? ", "a plan asks nothing")
	require.Contains(t, told.String(), "Planned on master ")
	require.Equal(t, none, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"), "no branch was started")
	// A checksum refresh's plan too, which started one: "this starts
	// dockhand/jq-checksums for it" (batch a, 2026-10-15).
	planned, _, err = cmdtest.Dockhand(t, "checksums", "jq", "--plan")
	require.NoError(t, err)
	require.Regexp(t, `Planned on master [0-9a-f]+ \(fetched just now\)`, planned)
	require.Equal(t, none, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"), "no branch was started")

	// With no open branch changing the port, the update starts one, in
	// a script too, and says so first (the command-line UX review, §2).
	var out, errs bytes.Buffer
	err = cmdtest.RunFor(t, t.Context(), []string{"update", "jq"}, term.Streams{In: strings.NewReader(""), Out: &out, Err: &errs})
	require.NoError(t, err)
	require.Regexp(t, `^No open branch changes jq\. Starting a branch named for the new version\.\n`, errs.String())
	started := regexp.MustCompile(`Started dockhand/(jq-1\.8\.1) from master `).FindStringSubmatch(out.String())
	require.NotNil(t, started, out.String())
	name := started[1]
	require.Contains(t, out.String(), "Started dockhand/"+name+" from master ")
	require.Contains(t, cmdtest.Flat(out.String()), cmdtest.Flat(" (fetched just now) in ~/Source/macports-branches/"+name+"\n"), "named once, with its directory")
	testsupport.Git(t, filepath.Join(w.Home, "Source", "macports-branches", name), "commit", "-q", "-am", "jq: update to 1.8.1")

	// With exactly one, the work goes there, a plan's too, and says so.
	_, said, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.Contains(t, said, "Working in "+name+", the one open branch changing jq; --new starts another.\n")

	out.Reset()
	errs.Reset()
	err = cmdtest.RunFor(t, t.Context(), []string{"checksums", "jq"}, term.Streams{In: strings.NewReader(""), Out: &out, Err: &errs}.AsTerminal())
	require.NoError(t, err)
	require.Contains(t, errs.String(), "Working in "+name+", the one open branch changing jq")
	require.NotContains(t, errs.String(), "? ", "nothing else could be meant, so nothing is asked")
	require.Contains(t, out.String(), name+" in ")
	require.Contains(t, out.String(), "Updated checksums.")

	out.Reset()
	err = cmdtest.RunFor(t, t.Context(), []string{"update", "jq", "1.9", "--new"}, term.Streams{In: strings.NewReader(""), Out: &out, Err: &errs})
	require.NoError(t, err)
	another := regexp.MustCompile(`Started dockhand/(jq-1\.9) from master `).FindStringSubmatch(out.String())
	require.NotNil(t, another, out.String())
	require.NotEqual(t, name, another[1])
	require.Contains(t, out.String(), "jq: 1.7.1 → 1.9")
	require.Contains(t, out.String(), `Next: cd "$(dockhand path `+another[1]+`)", then dockhand check`+"\n",
		"a branch not checked out here is gone to first, since a check from elsewhere takes its committed head")

	out.Reset()
	err = cmdtest.RunFor(t, t.Context(), []string{"update", "jq", "2.0", "--branch", another[1]}, term.Streams{In: strings.NewReader(""), Out: &out, Err: &errs})
	require.NoError(t, err)
	require.Contains(t, out.String(), "jq: 1.9 → 2.0")

	// --new with --plan is a look before starting a branch, on master as
	// fetched now; it starts none.
	before := testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*")
	planned, _, err = cmdtest.Dockhand(t, "update", "jq", "--new", "--plan")
	require.NoError(t, err)
	require.Regexp(t, `Planned on master [0-9a-f]+ \(fetched just now\); --new without --plan starts the branch\n`, planned)
	require.Contains(t, planned, "Plan, nothing changed:")
	require.NotContains(t, planned, "Started ")
	require.Equal(t, before, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"), "no branch was started")
	planned, _, err = cmdtest.Dockhand(t, "checksums", "jq", "--new", "--plan")
	require.NoError(t, err)
	require.Contains(t, planned, "Planned on master ", "as update's plan does (the command UX review's §9)")
	require.Equal(t, before, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"), "no branch was started")
	_, _, err = cmdtest.Dockhand(t, "update", "jq", "--new", "--branch", name)
	require.ErrorContains(t, err, "none of the others can be")

	// --new takes no word of its own: "--new my-branch" is the version,
	// and where it names no release the refusal says how to name the
	// branch (#216).
	_, _, err = cmdtest.Dockhand(t, "update", "jq", "--new", "my-branch", "--plan")
	require.ErrorIs(t, err, upstream.ErrReleaseMissing)
	require.ErrorContains(t, err, `"my-branch"; to name the new branch my-branch, write --new=my-branch`)
	// A word that reads as a version names a release dockhand didn't find,
	// not a branch: no such hint (#305).
	_, _, err = cmdtest.Dockhand(t, "update", "jq", "--new", "9.9", "--plan")
	require.ErrorIs(t, err, upstream.ErrReleaseMissing)
	require.NotContains(t, err.Error(), "to name the new branch")
}

// A plan in a branch named with --branch is planned there, though the
// branch doesn't change the port yet.
func TestAPlanInANamedBranchIsPlannedThere(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "plain")
	require.NoError(t, err)
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan", "--branch", "plain")
	require.NoError(t, err)
	require.Contains(t, out, "plain in ~/Source/macports-branches/plain\n")
	require.NotContains(t, out, "Planned on master")
}

// -b names an existing branch, everywhere, and a name no branch has is
// refused, saying --new=<name> starts one: edit jq -b jq-typo said
// "Started dockhand/jq-typo" with no question (the command-line UX second
// look's §1 and §3). --new=<name> starts a branch of the name; a plan
// with it is made on master. A Git branch dockhand doesn't track is
// adopt's.
func TestBNamesAnExistingBranchAndNewNamesANewOne(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan", "--branch", "jq-new")
	require.ErrorContains(t, err, "no tracked branch named jq-new; --new=jq-new starts one")
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan", "--new=jq-new")
	require.NoError(t, err, "a plan starts nothing")
	require.Contains(t, out, "Planned on master")
	_, _, err = cmdtest.Dockhand(t, "revbump", "jq", "--subject", "rebuild for oniguruma 6.9.10", "--branch", "jq-rebuild")
	require.ErrorContains(t, err, "no tracked branch named jq-rebuild; --new=jq-rebuild starts one")
	_, _, err = cmdtest.Dockhand(t, "edit", "jq", "--branch", "jq-typo", "--no-open")
	require.ErrorContains(t, err, "no tracked branch named jq-typo; --new=jq-typo starts one")

	out, _, err = cmdtest.Dockhand(t, "edit", "jq", "--new=jq-rebuild", "--no-open")
	require.NoError(t, err)
	require.Regexp(t, `(?m)^Started dockhand/jq-rebuild from master [0-9a-f]+ \(fetched just now\)$`, out)
	out, _, err = cmdtest.Dockhand(t, "revbump", "jq", "--subject", "rebuild for oniguruma 6.9.10", "--branch", "jq-rebuild")
	require.NoError(t, err, "named again, it's the same branch")
	require.NotContains(t, out, "Started dockhand")

	testsupport.Git(t, w.Clone, "branch", "dockhand/theirs")
	_, _, err = cmdtest.Dockhand(t, "revbump", "jq", "--subject", "rebuild", "--branch", "theirs")
	require.ErrorContains(t, err, "dockhand adopt dockhand/theirs")
}

// A branch someone made with Git, which dockhand doesn't track, is theirs
// to adopt where it changes the port, in commits, edits, or files it adds,
// which work on master would leave out. Where it doesn't, it's no context,
// as master isn't: a plan is made on master, saying why, and an update
// says how to start a branch, as on master (D7, decided 2026-09-29).
func TestAnUntrackedBranchHereIsTheirsToAdopt(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	testsupport.Git(t, w.Clone, "switch", "-q", "-c", "mine")
	planned, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.Regexp(t, `Planned on master [0-9a-f]+ \(fetched just now\), since mine doesn't change jq; --new without --plan starts the branch\n`, cmdtest.Flat(planned))
	_, said, err := cmdtest.Dockhand(t, "update", "jq", "1.8.1")
	require.NoError(t, err)
	require.Contains(t, said, "No open branch changes jq. Starting a branch named for the new version.", "mine is no context, as master isn't")

	refused := func(why string) {
		t.Helper()
		_, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
		require.ErrorContains(t, err, "mine changes jq, which a plan on master would leave out; dockhand adopt tracks it, so the plan reads its changes, or --new --plan plans on master without them", why)
		_, _, err = cmdtest.Dockhand(t, "update", "jq")
		require.ErrorContains(t, err, "mine changes jq and isn't tracked; dockhand adopt tracks it, so the update is made there, or --new starts a branch from master without its changes", why)
	}
	patch := filepath.Join(w.Clone, "textproc/jq/files/patch-fix.diff")
	require.NoError(t, os.MkdirAll(filepath.Dir(patch), 0o755))
	require.NoError(t, os.WriteFile(patch, []byte("--- a\n+++ b\n"), 0o644))
	refused("a file it adds")
	require.NoError(t, os.RemoveAll(filepath.Dir(patch)))
	portfile := filepath.Join(w.Clone, "textproc/jq/Portfile")
	require.NoError(t, os.WriteFile(portfile, []byte("name jq\n# mine\n"), 0o644))
	refused("an edit not committed")
	testsupport.Git(t, w.Clone, "commit", "-q", "-am", "jq: mine")
	refused("a commit since it left master")
	planned, _, err = cmdtest.Dockhand(t, "update", "jq", "--new", "--plan")
	require.NoError(t, err)
	require.Regexp(t, `Planned on master [0-9a-f]+ \(fetched just now\); --new without --plan starts the branch\n`, planned)
}

// Master's own edits to a port, not committed, would be left out of a plan
// on master too, so it refuses them, and --new --plan plans without them
// (D7).
func TestAPlanOnMasterDoesntLeaveEditsOut(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	require.NoError(t, os.WriteFile(filepath.Join(w.Clone, "textproc/jq/Portfile"), []byte("name jq\n# mine\n"), 0o644))
	_, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
	require.ErrorContains(t, err, "what's checked out here changes jq, which a plan on master would leave out; --new --plan plans on master without it")
	planned, _, err := cmdtest.Dockhand(t, "update", "jq", "--new", "--plan")
	require.NoError(t, err)
	require.Contains(t, planned, "Planned on master ")
}

func TestUpdateRevbumpsTheLibraryDependents(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	for _, port := range []string{"yq", "jo"} {
		require.NoError(t, os.MkdirAll(filepath.Join(w.Upstream, "textproc", port), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(w.Upstream, "textproc", port, "Portfile"), []byte("name "+port+"\nversion 1\n"), 0o644))
	}
	testsupport.Git(t, w.Upstream, "add", "-A")
	testsupport.Git(t, w.Upstream, "commit", "-q", "-m", "yq and jo")
	cmdtest.WithBumper(t)
	cmdtest.UseDependents(cmdtest.Stands(t), cmdtest.JqDependents{})
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-update")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)

	_, _, err = cmdtest.Dockhand(t, "update", "jq", "--except", "yq")
	require.ErrorContains(t, err, "add --revbump-dependents")
	_, _, err = cmdtest.Dockhand(t, "update", "jq", "--revbump-dependents", "--except", "jo", "--plan")
	require.ErrorContains(t, err, "--except jo: it is not a library dependent of jq")

	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--revbump-dependents", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "Direct library dependents, from the index at ")
	require.Contains(t, out, ":\n  yq\n", "jo only builds with jq")
	require.NoFileExists(t, filepath.Join(dir, "textproc/yq/Portfile"), "a plan bumps nothing")

	// One that links it only under a variant is listed apart.
	cmdtest.UseDependents(cmdtest.Stands(t), cmdtest.JqDependents{Under: true})
	out, _, err = cmdtest.Dockhand(t, "update", "jq", "--revbump-dependents", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, ":\n  yq\n    under a variant, found in the Portfile, which the index doesn't record: jo (+jq)\n")
	cmdtest.UseDependents(cmdtest.Stands(t), cmdtest.JqDependents{})

	out, _, err = cmdtest.Dockhand(t, "update", "jq", "--revbump-dependents")
	require.NoError(t, err)
	require.Contains(t, out, "Revision bumped 1 port; subject \"<port>: rebuild for jq 1.8.1\" recorded for tidy.\n")
	yq, err := os.ReadFile(filepath.Join(dir, "textproc/yq/Portfile"))
	require.NoError(t, err)
	require.Equal(t, portfile.Modeline+"\n\n"+"name yq\nversion 1\nrevision 1\n", string(yq))
	require.NoFileExists(t, filepath.Join(dir, "textproc/jo/Portfile"))

	out, _, err = cmdtest.Dockhand(t, "update", "jq", "2.0", "--revbump-dependents")
	require.NoError(t, err)
	require.Contains(t, out, "    yq: the branch already changes it, so it is left as it is\n")
}

// Where an update found its version outlives the update's process: each
// command reads it back from the store, status before tidy and after, and
// its JSON too. From the architecture review of 2026-09-27, which found the
// chosen release's tag and upstream commit gone once update returned.
func TestAnUpdatesReleaseIsKept(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-update"))
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)

	const line = "  Release  jq 1.8.1, GitHub tag jq-1.8.1 of jqlang/jq at 1a2b3c4\n"
	out, _, err := cmdtest.Dockhand(t, "status", "jq-update")
	require.NoError(t, err)
	require.Contains(t, out, line)
	_, _, err = cmdtest.Dockhand(t, "tidy")
	require.NoError(t, err)
	out, _, err = cmdtest.Dockhand(t, "status", "jq-update")
	require.NoError(t, err)
	require.Contains(t, out, line, "committing the edit keeps where it came from")

	status, err := cmdtest.JSONOf(t, "status")
	require.NoError(t, err)
	release := cmdtest.Dig(t, status.Result, "branches", 0, "releases", 0)
	require.Equal(t, "jq", cmdtest.Dig(t, release, "port"))
	require.Equal(t, "jq-1.8.1", cmdtest.Dig(t, release, "tag"))
	require.Equal(t, "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b", cmdtest.Dig(t, release, "commit"))
	require.Equal(t, "jqlang/jq", cmdtest.Dig(t, release, "repository"))
}

// chatty is a bumper that reports as it works, as MacPorts' editor does.
type chatty struct{ cmdtest.Bumper }

func (c chatty) Prepare(ctx context.Context, r editprep.Request) (editprep.Result, error) {
	progress.Report(ctx, "Building the PortIndex; this may take several minutes")
	progress.VerboseReport(ctx, "Generating full PortIndex for source abc123")
	progress.VerboseReport(progress.Within(ctx, "macOS 15 (Tart)"), "Using the cached PortIndex for base abc123")
	return c.Bumper.Prepare(ctx, r)
}

// What the work reports goes to standard error as it goes (Design v3 §12):
// what a person needs to follow it, and with -v, the work behind the
// scenes too.
func TestProgressGoesToStandardError(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(e *engine.Engine) engine.Preparer { return chatty{cmdtest.Bumper{Repo: e.Repo}} }

	out, errs, err := cmdtest.Dockhand(t, "update", "jq", "--new")
	require.NoError(t, err)
	require.Contains(t, errs, "Building the PortIndex; this may take several minutes\n")
	require.NotContains(t, errs, "Generating full PortIndex", "the work behind the scenes waits for -v")
	require.NotContains(t, out, "PortIndex", "progress never mixes with the result")

	_, errs, err = cmdtest.Dockhand(t, "update", "jq", "--new", "-v")
	require.NoError(t, err)
	require.Contains(t, errs, "Building the PortIndex; this may take several minutes\nGenerating full PortIndex for source abc123\n")
	// A report about a part of the work is indented under the command's
	// own, as a check's run's lines are (the hugo exercise's check-65).
	require.Contains(t, errs, "\n  macOS 15 (Tart): Using the cached PortIndex for base abc123\n")
}

// An update names the port's other open pull requests, planned or made,
// and stops for none: libuv 1.53.0 was planned without a word of #34620
// (the libuv run's finding 1). So does start, for the ports it brings in,
// searching each once. A search that failed says nothing: a person can
// look (the person's "Add this to 0.7.0 as well", 2026-10-29).
func TestAnUpdateNamesOtherOpenPullRequests(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	g := &forgetest.GitHub{Others: []forge.PullRequestSummary{{Number: 34620, Title: "jq: update to 1.8.0", URL: "https://github.com/macports/macports-ports/pull/34620"}}}
	cmdtest.Stands(t).Forge = func(*engine.Engine) engine.Forge { return g }

	planned, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.Contains(t, planned, "Also open for jq: #34620 jq: update to 1.8.0\n")
	result, err := cmdtest.JSONOf(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.Equal(t, []any{map[string]any{"number": float64(34620), "title": "jq: update to 1.8.0", "url": "https://github.com/macports/macports-ports/pull/34620"}}, cmdtest.Dig(t, result.Result, "others"))

	made, _, err := cmdtest.Dockhand(t, "update", "jq", "--new")
	require.NoError(t, err, "it stops for none")
	require.Contains(t, made, "Also open for jq: #34620 jq: update to 1.8.0\n")

	searches := g.Searches
	started, _, err := cmdtest.Dockhand(t, "start", "--port", "jq")
	require.NoError(t, err)
	require.Regexp(t, `Directory: .*\nAlso open for jq: #34620 jq: update to 1\.8\.0\nNext: cd `, started)
	require.Equal(t, searches+1, g.Searches, "searched once")
	startJSON, err := cmdtest.JSONOf(t, "start", "--port", "jq")
	require.NoError(t, err)
	require.Equal(t, float64(34620), cmdtest.Dig(t, startJSON.Result, "others", 0, "number"))

	g.SearchErr = errors.New("rate limited")
	dir := filepath.Join(w.Home, "Source", "macports-branches")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(dir, entries[0].Name()))
	require.NoError(t, os.WriteFile(filepath.Join(dir, entries[0].Name(), "textproc/jq/Portfile"), []byte("name jq\nversion 1.7.1\n"), 0o644))
	again, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.NotContains(t, again, "Also open")
	require.NotContains(t, again, "rate limited", "a failed search says nothing")
}

// uncertainBumper is a bumper whose discovery set jq-1.9.0 aside, tagged
// on a commit older than jq-1.7.1's, and found nothing newer.
type uncertainBumper struct{ cmdtest.Bumper }

func (b uncertainBumper) ResolveRelease(ctx context.Context, r editprep.Request) (model.Release, error) {
	if r.Version == "" {
		return model.Release{}, &engine.UncertainRelease{Port: "jq", SetAside: []engine.SetAside{{Tag: "jq-1.9.0", Version: "1.9.0", Source: "1.9.0", Predates: "jq-1.7.1"}}}
	}
	return b.Bumper.ResolveRelease(ctx, r)
}

// An update to the newest release where discovery can't say which that is
// chooses none: it changes nothing, needs a look, and names the update that
// takes what was set aside, which then goes ahead (the update-workflow
// review's finding 6).
func TestAnUncertainNewestReleaseIsNamedNotChosen(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(e *engine.Engine) engine.Preparer { return uncertainBumper{cmdtest.Bumper{Repo: e.Repo}} }
	cmdtest.WithScript(t, w, "passed")
	cmdtest.WithGitHub(t, w)

	_, _, err := cmdtest.Dockhand(t, "update", "jq", "--new")
	require.Equal(t, 3, term.ExitCode(err), "it needs a look")
	require.EqualError(t, err, "can't tell whether jq is current, so nothing was changed: jq-1.9.0 compares newer, but its commit is older than jq-1.7.1's\nNext: if jq-1.9.0 is a release: dockhand update jq 1.9.0\nNext: if it isn't, as an old tag spelled oddly: a livecheck.regex in the Portfile that leaves jq-1.9.0 out keeps it out of later looks")
	_, _, err = cmdtest.BumpOn(t, "jq")
	require.Equal(t, 3, term.ExitCode(err))
	require.ErrorContains(t, err, "\nNext: if jq-1.9.0 is a release: dockhand bump jq 1.9.0")
	result, err := cmdtest.JSONOf(t, "update", "jq", "--plan")
	require.Equal(t, 3, term.ExitCode(err))
	require.Nil(t, result.Result, "a refusal before anything is done reports only its error")
	require.Empty(t, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"), "no branch was started")

	out, _, err := cmdtest.Dockhand(t, "update", "jq", "1.9.0", "--new")
	require.NoError(t, err)
	require.Contains(t, out, "jq: 1.7.1 → 1.9.0")
}

func TestHandEditPlanDoesNotPrintEmptyVersions(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(e *engine.Engine) engine.Preparer { return unevaluableBumper{cmdtest.Bumper{Repo: e.Repo}} }
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--new", "--hand-edit", "--plan")
	require.NoError(t, err)
	require.NotContains(t, out, "jq:  →    (GitHub tag")
	require.Contains(t, out, "jq: versions couldn't be evaluated")
}

type unevaluableBumper struct{ cmdtest.Bumper }

func (b unevaluableBumper) Prepare(ctx context.Context, request editprep.Request) (editprep.Result, error) {
	result, err := b.Bumper.Prepare(ctx, request)
	result.Fidelity = nil
	return result, err
}

// regenerating is a preparer whose update wrote a dependency block again.
type regenerating struct{ cmdtest.Bumper }

func (b regenerating) Prepare(ctx context.Context, r editprep.Request) (editprep.Result, error) {
	result, err := b.Bumper.Prepare(ctx, r)
	result.Regenerated = []editprep.Regenerated{{Option: "cargo.crates", Count: 352, Changed: 160, Dropped: []editprep.Override{{Name: "soundtouch", Pinned: "0.4.1", Was: "0.4.0", Locked: "0.5.4"}}}, {Option: "cargo.crates_github", Count: 0, Changed: 0}}
	return result, err
}

// An update says what it wrote of the dependency blocks, not only the
// distfiles: hk's said "1 distfile" of 280 lines of crates (the gh, usql,
// hk, and pgdog run's finding 4).
func TestAnUpdateCountsTheCratesItWrote(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(e *engine.Engine) engine.Preparer { return regenerating{cmdtest.Bumper{Repo: e.Repo}} }
	result, err := cmdtest.JSONOf(t, "update", "jq", "--plan")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"option": "cargo.crates", "count": float64(352), "changed": float64(160),
		"dropped_pins": []any{map[string]any{"name": "soundtouch", "pinned": "0.4.1", "lock_had": "0.4.0", "lock_has": "0.5.4"}}}, cmdtest.Dig(t, result.Result, "regenerated", 0))
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--new")
	require.NoError(t, err)
	require.Contains(t, out, " and 352 crates (160 changed).\n", "an empty block says nothing: no \"and 0 Git crates (0 changed)\" (the txt run's finding 6)")
	require.Contains(t, cmdtest.Flat(out), cmdtest.Flat("Removed the Portfile pin for soundtouch 0.4.1 (lockfile version: 0.4.0); the new lockfile now specifies 0.5.4.\n"))
}

// limitedBumper is a bumper GitHub's rate limit stops before it finds the
// release, as a request for a tag's commit is.
type limitedBumper struct{ cmdtest.Bumper }

func (limitedBumper) ResolveRelease(context.Context, editprep.Request) (model.Release, error) {
	limited := &forge.RateLimitError{RetryAt: time.Now().Add(18 * time.Minute), Err: errors.New("GitHub's rate limit for your login resets in 18 minutes, at 23:24 EDT")}
	return model.Release{}, fmt.Errorf("Get \"https://api.github.com/repos/jqlang/jq/git/commits/abc\": %w", limited)
}

// An update GitHub's rate limit stops says the limit, when it lifts, and
// that nothing changed, not the request it stopped (the rc6 full stage,
// D-R4).
func TestARateLimitedUpdateSaysSo(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(e *engine.Engine) engine.Preparer { return limitedBumper{cmdtest.Bumper{Repo: e.Repo}} }
	_, _, err := cmdtest.Dockhand(t, "update", "jq", "--new", "--plan")
	require.EqualError(t, err, "GitHub's rate limit for your login resets in 18 minutes, at 23:24 EDT; nothing was changed")
}

// subportBumper is bumper where the edit evaluates a subport, as a python
// port's evaluates py314-<name>.
type subportBumper struct{ cmdtest.Bumper }

func (b subportBumper) Prepare(ctx context.Context, r editprep.Request) (editprep.Result, error) {
	result, err := b.Bumper.Prepare(ctx, r)
	result.Target.Name = "py314-" + result.Target.Name
	for i, report := range result.Fidelity {
		for _, snapshot := range []*macports.Snapshot{&report.Before, &report.After} {
			ports := map[string]macports.PortInfo{}
			for name, info := range snapshot.Ports {
				ports["py314-"+name] = info
			}
			snapshot.Ports = ports
		}
		result.Fidelity[i] = report
	}
	return result, err
}

// update's header names the port as the person named it, not the subport
// the edit evaluated: py-textual-fastdatatable's read
// "py314-textual-fastdatatable: 0.19.0 → 0.19.3" (field testing at
// 23c5e2aa).
func TestAnUpdateNamesThePortAsAsked(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(e *engine.Engine) engine.Preparer { return subportBumper{cmdtest.Bumper{Repo: e.Repo}} }
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--new", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "jq: 1.7.1 → 1.8.1")
	require.NotContains(t, out, "py314-jq: ")
}

// checksums with no port takes the branch's one port, as every other
// branch command does (field testing at 23c5e2aa: "accepts 1 arg(s),
// received 0"), and asks for one where the branch is about several.
func TestChecksumsTakesTheBranchsPort(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-sums", "--port", "jq")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-sums"))
	out, _, err := cmdtest.Dockhand(t, "checksums", "--plan")
	require.NoError(t, err)
	require.Contains(t, out, "jq")
	require.Contains(t, out, "+checksums sha256 0000")

	_, _, err = cmdtest.Dockhand(t, "checksums", "--new", "--plan")
	require.Error(t, err)
}

// aheadBumper is a bumper whose discovery found jq ahead of every version
// upstream lists, its own tag among none of them.
type aheadBumper struct{ cmdtest.Bumper }

func (b aheadBumper) ResolveRelease(ctx context.Context, r editprep.Request) (model.Release, error) {
	if r.Version == "" {
		return model.Release{}, &engine.AheadRelease{Port: "jq", Current: "1.7.1", Tag: "jq-1.6"}
	}
	return b.Bumper.ResolveRelease(ctx, r)
}

// An update of a port ahead of every version upstream lists chooses none:
// the repository may have moved, as mergestat's CLI did, so it changes
// nothing, needs a look, and a version named still goes ahead (field
// testing, 2026-10-23).
func TestAPortAheadOfUpstreamIsNamedNotChosen(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(e *engine.Engine) engine.Preparer { return aheadBumper{cmdtest.Bumper{Repo: e.Repo}} }
	cmdtest.WithScript(t, w, "passed")
	cmdtest.WithGitHub(t, w)

	_, _, err := cmdtest.Dockhand(t, "update", "jq", "--new")
	require.Equal(t, 3, term.ExitCode(err), "it needs a look")
	require.EqualError(t, err, "can't tell whether jq is current, so nothing was changed: its 1.7.1 isn't among upstream's tags; the newest is jq-1.6; the repository may have moved\nNext: with the version to take: dockhand update jq <version>")
	require.Empty(t, testsupport.Git(t, w.Clone, "branch", "--list", "dockhand/*"), "no branch was started")
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "1.9.0", "--new")
	require.NoError(t, err)
	require.Contains(t, out, "jq: 1.7.1 → 1.9.0")
}

// A version the person names that takes a stable port to a prerelease is
// said, by update and again by submit's preview, and holds nothing; a
// stable one says nothing (the docs dig's I32).
func TestAnUpdateOutOfStableIsSaid(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	cmdtest.WithGitHub(t, w)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-update"))
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "1.8.1", "--plan")
	require.NoError(t, err)
	require.NotContains(t, out, "out of stable")
	out, _, err = cmdtest.Dockhand(t, "update", "jq", "2.0-rc1")
	require.NoError(t, err)
	require.Contains(t, out, "Prerelease: this takes jq out of stable (1.7.1 → 2.0-rc1).\n")
	_, _, err = cmdtest.Dockhand(t, "tidy")
	require.NoError(t, err)
	out, _, err = cmdtest.Dockhand(t, "submit", "--no-check", "--plan")
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(out, "this takes jq out of stable"), out)
	require.Contains(t, out, "  ! this takes jq out of stable (1.7.1 → 2.0-rc1)\n")
}

// update takes several ports into one branch; a version goes with a lone
// port, a second word naming no port being the version.
func TestUpdateTakesAVersionOnlyWithALonePort(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "update", "jq", "--plan", "--new")
	require.NoError(t, err)
	_, _, err = cmdtest.Dockhand(t, "update", "jq", "1.9.0", "zzz", "--plan", "--new")
	require.ErrorContains(t, err, "1.9.0 names no port; a version goes with a lone port, as update jq 1.9.0")
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "1.9.0", "--plan", "--new")
	require.NoError(t, err)
	require.Contains(t, out, "1.9.0", "a second word naming no port is the version")
}

// rename moves a port to its new name with an obsolete stub left behind,
// and move to another category, each said with what's next (the person's
// "I agree we add a `rename` action to Dockhand.", 2026-10-29).
func TestRenameAndMoveAPort(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-rename")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-rename")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	testsupport.Git(t, dir, "sparse-checkout", "add", "textproc/jq")
	cmdtest.UsePorts(cmdtest.Stands(t), versioned{})
	// A use of ${name}, which reads the new name after, is listed and
	// left as it is (rc1's quick stage, G6).
	require.NoError(t, os.WriteFile(filepath.Join(dir, "textproc/jq/Portfile"), []byte("name jq\nversion 1.7.1\n# ${name} in a comment\ndestroot {\n    xinstall ${worksrcpath}/${name} ${destroot}${prefix}/bin/$subport\n}\n"), 0o644))
	testsupport.Git(t, dir, "commit", "-q", "-am", "jq: install ${name}")

	out, _, err := cmdtest.Dockhand(t, "rename", "jq", "jq2", "--plan")
	require.NoError(t, err)
	require.Contains(t, cmdtest.Flat(out), "jq-rename · would rename jq to jq2: textproc/jq → textproc/jq2, with an obsolete stub at textproc/jq, replaced_by jq2, version 1.7.1_1")
	require.Contains(t, out, "Plan, nothing changed.\n")
	require.NoFileExists(t, filepath.Join(dir, "textproc/jq2/Portfile"))

	out, _, err = cmdtest.Dockhand(t, "rename", "jq", "jq2")
	require.NoError(t, err)
	require.Contains(t, cmdtest.Flat(out), "jq-rename · renamed jq to jq2: textproc/jq → textproc/jq2")
	require.Contains(t, cmdtest.Flat(out), "Next: dockhand update jq2 (for a new release), then dockhand check\n")
	require.Contains(t, out, "    Uses ${name}, which now reads jq2; yours to check:\n      line 5: xinstall ${worksrcpath}/${name} ${destroot}${prefix}/bin/$subport\n")
	require.NotContains(t, out, "line 1:", "the name line isn't a use")
	moved, err := os.ReadFile(filepath.Join(dir, "textproc/jq2/Portfile"))
	require.NoError(t, err)
	require.Contains(t, string(moved), "xinstall ${worksrcpath}/${name} ${destroot}${prefix}/bin/$subport\n", "none is changed")
	require.FileExists(t, filepath.Join(dir, "textproc/jq2/Portfile"))
	stub, err := os.ReadFile(filepath.Join(dir, "textproc/jq/Portfile"))
	require.NoError(t, err)
	require.Contains(t, string(stub), "replaced_by         jq2\n")

	testsupport.Git(t, dir, "commit", "-q", "-m", "jq2: rename from jq")
	out, _, err = cmdtest.Dockhand(t, "move", "jq2", "devel")
	require.NoError(t, err)
	require.Contains(t, out, "jq-rename · moved jq2: textproc/jq2 → devel/jq2\n")
	require.FileExists(t, filepath.Join(dir, "devel/jq2/Portfile"))
}

// versioned reads each directory as one port of its name at 1.7.1, the
// fixture's jq's version.
type versioned struct{ cmdtest.OnePort }

func (versioned) Ports(_ context.Context, _ model.Source, directory string, _ model.Environment, _ map[string]bool) ([]macports.PortInfo, error) {
	return []macports.PortInfo{{Name: filepath.Base(directory), Version: "1.7.1", Options: map[string]string{"categories": "textproc"}}}, nil
}

// A worksrcdir the new source lacks is said before the patches, whose
// results follow from it (field testing, the outdated-ports session's note
// 20: angelscript 2.38.0).
func TestAMissingWorksrcdirIsSaidBeforeThePatches(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	writePatches(&out, engine.Update{Release: &model.Release{Version: "2.38.0"}, MissingWorksrcdir: "sdk/angelscript/projects/gnuc macosx", PatchProblems: []string{"patch-makefile.diff: No file to patch"}})
	require.Equal(t, "! worksrcdir sdk/angelscript/projects/gnuc macosx isn't in 2.38.0's source\n! patch patch-makefile.diff: No file to patch\n", out.String())
}

// --revbump-dependents asked again of a port already at its version bumps
// its dependents: a second update jq --revbump-dependents said current and
// bumped none (Codex's workflow review of 1caa6c3d, finding 1, its probe).
func TestAnUpdateAlreadyCurrentStillBumpsItsDependents(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	require.NoError(t, os.MkdirAll(filepath.Join(w.Upstream, "textproc", "yq"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(w.Upstream, "textproc", "yq", "Portfile"), []byte("name yq\nversion 1\n"), 0644))
	testsupport.Git(t, w.Upstream, "add", "-A")
	testsupport.Git(t, w.Upstream, "commit", "-q", "-m", "yq")
	cmdtest.WithBumper(t)
	cmdtest.UseDependents(cmdtest.Stands(t), cmdtest.JqDependents{})
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-update")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.NoError(t, err)
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--revbump-dependents")
	require.NoError(t, err, out)
	require.Contains(t, out, "is already at")
	require.FileExists(t, filepath.Join(dir, "textproc", "yq", "Portfile"))
	require.Contains(t, out, "Revision bumped 1 port")
}

// rename --plan with --new plans on master and starts no branch: it left a
// tracked rename-preview worktree (Codex's workflow review of 1caa6c3d,
// finding 3, its probe).
func TestARenamePlanStartsNoBranch(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.UsePorts(cmdtest.Stands(t), versioned{})
	out, _, err := cmdtest.Dockhand(t, "rename", "jq", "jq2", "--new=rename-preview", "--plan")
	require.NoError(t, err, out)
	require.Contains(t, out, "master · would rename jq to jq2")
	require.NoDirExists(t, filepath.Join(w.Home, "Source", "macports-branches", "rename-preview"))
	out, _, err = cmdtest.Dockhand(t, "status", "--all")
	require.NoError(t, err)
	require.NotContains(t, out, "rename-preview")
}

// ship and bump take update's --source, as its other edit flags: a one-off
// source meant leaving them for update (Codex's workflow review of
// 1caa6c3d, finding 9, its probe).
func TestShipAndBumpTakeSource(t *testing.T) {
	t.Parallel()
	cmdtest.NewWorld(t)
	for _, verb := range []string{"bump", "ship"} {
		_, _, err := cmdtest.Dockhand(t, verb, "jq", "--source", "keep", "--plan")
		if err != nil {
			require.NotContains(t, err.Error(), "unknown flag", verb)
		}
	}
}

// update --plan's diff is written as it is on a terminal: wrapped at its
// width, a Portfile's long line broke (#93).
func TestAnUpdatePlansDiffIsNotWrapped(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	long := "long_description    jq is a lightweight and flexible command-line JSON processor, akin to sed for JSON data, written in portable C"
	require.NoError(t, os.WriteFile(filepath.Join(w.Upstream, "textproc/jq/Portfile"), []byte("name jq\nversion 1.7.1\n"+long+"\n"), 0o644))
	testsupport.Git(t, w.Upstream, "commit", "-q", "-am", "jq: 1.7.1")
	cmdtest.WithBumper(t)
	_, _, err := cmdtest.Dockhand(t, "start", "jq-update")
	require.NoError(t, err)
	cmdtest.Setenv(t, "MACPORTS_TREE", filepath.Join(w.Home, "Source", "macports-branches", "jq-update"))
	var out, errs bytes.Buffer
	require.NoError(t, cmdtest.RunFor(t, t.Context(), []string{"update", "jq", "--plan"}, term.Streams{Out: &out, Err: &errs}.AsTerminal()))
	require.Contains(t, out.String(), " "+long+"\n", "the long line whole, as context")
}

// Given after the person finished a refused update by hand, update
// --hand-edit concludes the port as theirs and says so, nothing written:
// it said it wrote a version change and printed an empty Changed line
// (Codex's read of #355).
func TestAHandFinishedPortIsSaidAsConcluded(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(*engine.Engine) engine.Preparer { return cmdtest.Refuser{} }
	_, _, err := cmdtest.Dockhand(t, "start", "jq-hand")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-hand")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	_, _, err = cmdtest.Dockhand(t, "update", "jq")
	require.ErrorContains(t, err, "Could not update jq automatically")
	testsupport.Git(t, dir, "sparse-checkout", "add", "textproc/jq")
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# finished by hand\n"})
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "--hand-edit")
	require.NoError(t, err)
	require.Contains(t, out, "Concluded jq as yours: jq to 1.8.1: finished by hand. Nothing was written;")
	require.NotContains(t, out, "Changed:")
}

// A refused update --hand-edit leaves the port's directory checked out
// and names its Portfile, which the person edits: bazel's left a worktree
// holding _resources alone, and the Portfile took dockhand edit to reach
// (field testing's note 110).
func TestARefusedHandEditChecksOutThePortfile(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(*engine.Engine) engine.Preparer { return cmdtest.Refuser{} }
	_, _, err := cmdtest.Dockhand(t, "update", "jq", "1.8.1", "--hand-edit", "--new")
	require.ErrorContains(t, err, "Could not update jq automatically")
	dirs, _ := filepath.Glob(filepath.Join(w.Home, "Source", "macports-branches", "jq-*"))
	require.Len(t, dirs, 1)
	portfile := filepath.Join(dirs[0], "textproc", "jq", "Portfile")
	require.FileExists(t, portfile, "the port's directory is checked out")
	require.ErrorContains(t, err, "The Portfile to edit: "+portfile)

	// On a branch already started, too.
	cmdtest.Setenv(t, "MACPORTS_TREE", dirs[0])
	testsupport.Git(t, dirs[0], "sparse-checkout", "set", "_resources")
	require.NoFileExists(t, portfile)
	_, _, err = cmdtest.Dockhand(t, "update", "jq", "1.8.1", "--hand-edit")
	require.ErrorContains(t, err, "The Portfile to edit: "+portfile)
	require.FileExists(t, portfile)
}

// A plan changes nothing: update --plan --hand-edit on a port finished by
// hand says what it would conclude, and writes no decision, no
// conclusion, and no file (architecture's read of #407's review).
func TestAHandEditPlanConcludesNothing(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	cmdtest.Versioned(t, w)
	cmdtest.Stands(t).Preparer = func(*engine.Engine) engine.Preparer { return cmdtest.Refuser{} }
	_, _, err := cmdtest.Dockhand(t, "start", "jq-plan")
	require.NoError(t, err)
	dir := filepath.Join(w.Home, "Source", "macports-branches", "jq-plan")
	cmdtest.Setenv(t, "MACPORTS_TREE", dir)
	_, _, err = cmdtest.Dockhand(t, "update", "jq", "1.8.1")
	require.ErrorContains(t, err, "Could not update jq automatically")
	testsupport.Git(t, dir, "sparse-checkout", "add", "textproc/jq")
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# finished by hand\n"})
	snapshot := func() string {
		files := testsupport.Git(t, dir, "status", "--porcelain=v2", "--untracked-files=all")
		sparse := testsupport.Git(t, dir, "sparse-checkout", "list")
		data, err := os.ReadFile(filepath.Join(dir, "textproc/jq/Portfile"))
		require.NoError(t, err)
		return files + sparse + string(data)
	}
	database := filepath.Join(w.Home, ".dockhand", "dockhand.db")
	before, tables := snapshot(), dumpTables(t, database)
	out, _, err := cmdtest.Dockhand(t, "update", "jq", "1.8.1", "--hand-edit", "--plan")
	require.NoError(t, err)
	require.Equal(t, before, snapshot(), "no file changed")
	require.Equal(t, tables, dumpTables(t, database), "no record written: no decision, no conclusion, no event")
	require.Contains(t, out, "Would conclude jq as yours: jq to 1.8.1: finished by hand.")
	require.NotContains(t, out, "Concluded")

	out, _, err = cmdtest.Dockhand(t, "update", "jq", "1.8.1", "--hand-edit")
	require.NoError(t, err)
	require.Contains(t, out, "Concluded jq as yours")
}

// planMayTouch are the tables a plan may write, as every command does or
// as a plan is documented to: the session rows each command's run
// registers, SQLite's own, and the network holds a submit plan records.
// Any other table, one added later too, is compared whole.
var planMayTouch = []string{"sessions", "leases", "sqlite_sequence", "sqlite_stat1", "sqlite_stat4", "network_holds"}

// dumpTables is every table of the database but planMayTouch, row by
// row, read only.
func dumpTables(t *testing.T, path string) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String())
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	require.NoError(t, err)
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		if !slices.Contains(planMayTouch, name) {
			names = append(names, name)
		}
	}
	require.NoError(t, rows.Err())
	rows.Close()
	dump := map[string][]string{}
	for _, name := range names {
		rows, err := db.Query(`SELECT * FROM "` + name + `"`)
		require.NoError(t, err)
		columns, err := rows.Columns()
		require.NoError(t, err)
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			require.NoError(t, rows.Scan(pointers...))
			dump[name] = append(dump[name], fmt.Sprint(values...))
		}
		require.NoError(t, rows.Err())
		rows.Close()
		slices.Sort(dump[name])
	}
	return dump
}
