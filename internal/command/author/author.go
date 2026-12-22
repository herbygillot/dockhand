package author

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/herbygillot/dockhand/internal/command/branchflags"
	"github.com/herbygillot/dockhand/internal/command/outdated"
	"github.com/herbygillot/dockhand/internal/command/settings"
	"github.com/herbygillot/dockhand/internal/command/view"
	"github.com/herbygillot/dockhand/internal/config"
	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/term"
)

func UpdateCommand(s *settings.Settings, streams term.Streams) *cobra.Command {
	var where branchflags.BranchChoice
	var plan, yes bool
	var selectors outdated.Selectors
	var version VersionUpdate
	cmd := &cobra.Command{
		Use:   "update <port> [version] | <port>...",
		Short: "Update a port to a newer release",
		Long: `Updates the branch's working files to the newest upstream release, or
the version named, and fills in the checksums. Nothing is committed.

Use --branch to select a branch, or run in its worktree. --new starts a
branch only when an edit is needed; an up-to-date port starts none.
--plan previews the edit without applying it and starts no branch. When
no current or existing branch changes the port, it plans against master,
as --new --plan does.

--revbump-dependents also bumps the revision of every port that links the
updated one directly, its library dependents in the port index at the
branch's base, so users rebuild them; tidy commits each as "<port>: rebuild
for <updated> <version>". --except leaves a dependent out. --plan lists them
first.

The old and new versions' archives are compared, and a changed license
file, a changed build file, or a new declared dependency is reported: what a
reviewer would ask about, and what a passing build can't catch.

For a port using the github PortGroup, the default --source suggest
reports suitable release assets for legacy tarball or Git sources. It
preserves the source, except that legacy tarballs move to GitHub's archive
format. --source choose can switch legacy tarballs or Git checkouts to
suitable release assets; an asset replacing a Git checkout must contain
every submodule.
Existing archive sources stay unless --source releases is requested.
--source keep preserves the source. --source releases or archive requests
that source and refuses unsupported choices. [update] source sets the default.

Several ports can be updated in one branch, each to its newest release:
"update kubectl-1.34 kubectl-1.35 --new" starts one branch, named for the
ports' directory where they share a Portfile, and tidy makes a commit for
each update. A version is given with a lone port: a second word that names
no port is the version.

--mine updates your outdated ports, as found by outdated --mine, with one
branch per Portfile from freshly fetched master. Nothing is committed.
It previews the branches and asks once; --yes starts them without asking.
Use dockhand ship --mine instead to take selected updates through
submission; --to selects an earlier stopping point. To continue a branch
created by update --mine, use dockhand ship -b <branch>.
--maintainer, --category, and --not-maintainer choose the ports by
master's index instead, or beside --mine, as outdated does.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			version.Read(cmd, s, "update")
			if selectors.Chosen() {
				if len(args) > 0 || where.Branch != "" || where.IsNew() {
					return errors.New("a selection starts a branch for each Portfile it chooses; it takes no port, --branch, or --new")
				}
				return updateMine(cmd.Context(), s, streams, version, selectors, plan, yes)
			}
			if yes {
				return errors.New("--yes goes with --mine, --maintainer, or --category")
			}
			if len(args) == 0 {
				return errors.New("name the port to update, or update your outdated ports with --mine")
			}
			if len(args) > 1 {
				return updateSeveral(cmd.Context(), s, streams, where, version, args, plan)
			}
			request, err := version.Request(args, plan)
			if err != nil {
				return err
			}
			_, _, err = Author(cmd.Context(), s, streams, where, engine.WorkUpdate, request, version.Linked)
			return err
		},
	}
	where.Register(cmd)
	version.Flags(cmd, s)
	cmd.Flags().BoolVar(&version.HandEdit, "hand-edit", false, "write Dockhand's best attempt when an update is refused, for you to finish manually; record the refusal")
	cmd.Flags().BoolVar(&plan, "plan", false, "show the edit and change nothing")
	selectors.Register(cmd, "update, a branch a Portfile,")
	settings.OverAllowanceFlag(cmd, s)
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "with a selection, start the branches without asking")
	cmd.MarkFlagsMutuallyExclusive("plan", "yes")
	settings.SupportsJSON(cmd)
	return cmd
}

// updateSeveral is update of more than one word: a port and the version
// to update it to, where the second names no port, else several ports,
// each to its newest release, in the one branch, which --new names for
// their directory where they share a Portfile (field testing's four
// kubectl subports, which took four calls).
func updateSeveral(ctx context.Context, s *settings.Settings, streams term.Streams, where branchflags.BranchChoice, version VersionUpdate, args []string, plan bool) error {
	e, err := s.Open(ctx)
	if err != nil {
		return err
	}
	var directories []string
	for i, word := range args {
		// The first word is a port, as a lone one is, which the update
		// says where it isn't; the second may be the version.
		directory, named := e.PortDirectory(ctx, word)
		if i == 0 {
			named = true
		}
		if !named && i == 1 && len(args) == 2 {
			e.Close()
			request, err := version.Request(args, plan)
			if err != nil {
				return err
			}
			_, _, err = Author(ctx, s, streams, where, engine.WorkUpdate, request, version.Linked)
			// "update jq --new name" took the name as the version; where
			// it names no release, the refusal says how to name a branch
			// (#216). A word that reads as a version, 9.9, names a release
			// that wasn't found, not a branch (#305).
			if errors.Is(err, engine.ErrReleaseMissing) && where.IsNew() && where.NewName() == "" && !engine.ReadsAsVersion(word) {
				err = fmt.Errorf("%w; to name the new branch %s, write --new=%s", err, word, word)
			}
			return err
		}
		if !named {
			e.Close()
			if i == 1 {
				return fmt.Errorf("%s names no port; a version goes with a lone port, as update %s %s", word, args[0], word)
			}
			return fmt.Errorf("%s names no port on master", word)
		}
		if directory != "" && !slices.Contains(directories, directory) {
			directories = append(directories, directory)
		}
	}
	e.Close()
	if where.IsNew() && where.NewName() == "" && len(directories) == 1 {
		where.New = path.Base(directories[0])
	}
	whole := &view.BatchJSON{}
	streams.LinkSteps(whole)
	var failed []string
	for i, port := range args {
		whole.Next()
		if i > 0 {
			fmt.Fprintln(streams.Prose())
		}
		request, err := version.Request([]string{port}, plan)
		if err == nil {
			var branch model.Branch
			branch, _, err = Author(ctx, s, streams, where, engine.WorkUpdate, request, version.Linked)
			// The ports after go in the branch the first started, or the
			// one named.
			if err == nil && branch.Name != "" && !plan {
				where = branchflags.BranchChoice{Branch: branch.Name}
			}
		}
		if err != nil {
			fmt.Fprintf(streams.Err, "%s: %v\n", port, view.SayNext(err))
			failed = append(failed, port)
		}
	}
	return view.BatchExit(failed, len(args), "updated")
}

// updateMine is update --mine, or another selection: ship's edit stage
// over the outdated ports chosen, a branch a Portfile, nothing
// committed (decision 7, 2026-10-13).
func updateMine(ctx context.Context, s *settings.Settings, streams term.Streams, version VersionUpdate, selectors outdated.Selectors, plan, yes bool) error {
	whole := &view.BatchJSON{}
	streams.LinkSteps(whole)
	e, err := s.Open(ctx)
	if err != nil {
		return err
	}
	outdated, err := outdated.Batch(ctx, s, e, streams, selectors)
	e.Close()
	if err != nil {
		return err
	}
	out := streams.Prose()
	if len(outdated.Updates) == 0 {
		fmt.Fprintln(out, "Nothing to update: no newer releases remain outside your existing branches.")
		return nil
	}
	fmt.Fprintf(out, "Will start %s, one per Portfile:\n", prose.Plural(len(outdated.Updates), "branch"))
	rows := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, update := range outdated.Updates {
		for i, port := range update.Ports() {
			name := engine.BranchName(update.Name)
			if i > 0 {
				name = ""
			}
			row := fmt.Sprintf("  %s\t%s %s → %s", name, port.Port, port.Current, port.Newest)
			if (engine.PlannedUpdate{Port: port}).CrossesMajor() {
				row += ", a new major version"
			}
			fmt.Fprintln(rows, row)
		}
	}
	_ = rows.Flush()
	if plan {
		fmt.Fprintln(out, "Nothing was started (--plan).")
		return nil
	}
	ok, _, err := streams.Decide(yes, term.Decision{Question: "? Start them? [y/N] ", Undone: "nothing was started", ByYes: "--yes starts what is shown"})
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(out, "Nothing was started.")
		return nil
	}
	var failed []string
	total := 0
	for _, update := range outdated.Updates {
		// The ports of one Portfile go in turn into the one branch the
		// first starts.
		where := branchflags.BranchChoice{New: update.Name}
		for _, port := range update.Ports() {
			total++
			whole.Next()
			fmt.Fprintln(out)
			request, err := version.Request([]string{port.Port}, false)
			if err == nil {
				request.Version, request.Release = port.Newest, port.Release
				var started model.Branch
				started, _, err = Author(ctx, s, streams, where, engine.WorkUpdate, request, version.Linked)
				if err == nil && started.Name != "" {
					where = branchflags.BranchChoice{Branch: started.Name}
				}
			}
			if err != nil {
				fmt.Fprintf(streams.Err, "%s: %v\n", port.Port, view.SayNext(err))
				failed = append(failed, port.Port)
			}
		}
	}
	return view.BatchExit(failed, total, "updated")
}

func ChecksumsCommand(s *settings.Settings, streams term.Streams) *cobra.Command {
	var where branchflags.BranchChoice
	var plan, keepOld, keepRevision bool
	cmd := &cobra.Command{
		Use:   "checksums [port]",
		Short: "Refresh a port's checksums for the version it names",
		Long: `Fetches the distfiles for the Portfile's current version and writes their
checksums into the branch's working files. Use this after editing the
version by hand. Nothing is committed.

A distfile that changed upstream under the same name, in a Portfile the
branch has not changed, is a stealth update: it says so, shows the checksums
before and after, bumps the revision, since the source changed, and sets
dist_subdir ${name}/${version}_${revision}, so mirrors keep both archives.
--no-revbump leaves the revision, for a change that needs no rebuild, and
numbers the directory instead: ${name}/${version}_1, the MacPorts guide's
recipe. A later version update removes either.

Reads the current Portfile across the modeled platforms, without release
discovery or update's holds. Reports and preserves checksums for contexts
it cannot evaluate or declarations not fetched in any evaluated context.

The branch is --branch, else the one checked out here; --new starts one.
With no port named, it's the branch's one port, what it changes or was
started for. --plan shows the edit and changes nothing, and is the check: it says
whether every distfile matches its checksums, starting no branch where
none is open, and exits 3 where any doesn't.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			port := ""
			if len(args) == 1 {
				port = args[0]
			} else {
				// As every other branch command does, it takes the
				// branch's port where none is named (field testing at
				// 23c5e2aa: "accepts 1 arg(s), received 0").
				var err error
				if port, err = branchPort(cmd.Context(), s, where); err != nil {
					return err
				}
			}
			request := engine.UpdateRequest{Action: model.EditChecksums, Port: port, EditIntent: model.EditIntent{KeepOldChecksums: keepOld}, KeepRevision: keepRevision, Plan: plan}
			_, _, err := Author(cmd.Context(), s, streams, where, engine.WorkChecksums, request, LinkedOptions{})
			return err
		},
	}
	where.Register(cmd)
	cmd.Flags().BoolVar(&plan, "plan", false, "show the edit and change nothing")
	cmd.Flags().BoolVar(&keepOld, "keep-old-checksums", false, "refresh legacy md5 or sha1 checksums in place rather than rewriting them as rmd160, sha256, and size")
	cmd.Flags().BoolVar(&keepRevision, "no-revbump", false, "for a stealth update, leave the revision as it is")
	settings.SupportsJSON(cmd)
	settings.KeepModelineFlag(cmd, s)
	settings.KeepHTTPFlag(cmd, s)
	return cmd
}

// branchPort is the port of the branch --branch names, or of the one
// checked out here, where a command names none: its one port, what it
// changes or was started for.
func branchPort(ctx context.Context, s *settings.Settings, where branchflags.BranchChoice) (string, error) {
	if where.IsNew() {
		return "", errors.New("name the port: --new starts a branch for it")
	}
	e, err := s.Open(ctx)
	if err != nil {
		return "", err
	}
	defer e.Close()
	selection, err := e.Select(ctx, engine.Selector{Branch: where.Branch, Policy: engine.SelectExisting}, engine.WorkNone)
	if err != nil {
		return "", err
	}
	port, ok, err := e.BranchPort(ctx, selection.Branch)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("name the port: %s changes no port yet, or more than one", selection.Branch.ShortName())
	}
	return port, nil
}

// versionUpdate is what update and bump share: how the edit is made, and
// what going on to the pull request takes.
type VersionUpdate struct {
	KeepOld, Shared, Obsolete, FollowMoves bool
	// HandEdit is update's --hand-edit alone: ship and bump never take it.
	HandEdit bool
	// Closes are --closes's Trac tickets, which the branch keeps for
	// tidy's Closes: trailer (the docs dig's I41).
	Closes []string
	Linked LinkedOptions
	NoNote bool
	// Origin, Asking and Settings are what the command asked, read once
	// its flags are parsed (Read), for the engine's resolver (#195).
	Origin   string
	Asking   model.ChangeRequest
	Settings engine.RequestSettings
	// Title and Note are --title and --note (--no-note an empty one) as
	// given, saved with the request from the start.
	Title, Note model.Flag[string]
}

// Read takes what the command asked from its parsed flags: the flags as
// given (Asked), the settings the resolver falls back on, and the
// statements withdrawn.
func (v *VersionUpdate) Read(cmd *cobra.Command, s *settings.Settings, origin string) {
	v.Origin, v.Asking, v.Settings = origin, v.Asked(cmd, s), RequestSettings(s)
	v.Withdrawn(cmd)
	if cmd.Flags().Lookup("title") != nil && cmd.Flags().Changed("title") {
		v.Title = model.Set(v.Linked.Title)
	}
	switch {
	case cmd.Flags().Lookup("note") != nil && cmd.Flags().Changed("note"):
		v.Note = model.Set(v.Linked.Note)
	case v.NoNote:
		v.Note = model.Set("")
	}
}

// flags adds the edit's flags, which update, ship, and bump share, those
// the settings carry with them: --source was update's alone, so a one-off
// source meant leaving ship (Codex's workflow review of 1caa6c3d, finding
// 9).
func (v *VersionUpdate) Flags(cmd *cobra.Command, s *settings.Settings) {
	cmd.Flags().BoolVar(&v.KeepOld, "keep-old-checksums", false, "refresh legacy md5 or sha1 checksums in place rather than rewriting them as rmd160, sha256, and size")
	cmd.Flags().BoolVar(&v.Shared, "shared-release", false, "update every subport that shares the release")
	cmd.Flags().BoolVar(&v.FollowMoves, "follow-moves", false, "update github.setup or go.setup when GitHub redirects the repository to a new name")
	cmd.Flags().BoolVar(&v.Obsolete, "with-obsolete", false, "also update an obsolete stub replaced by this port to the same version; may be added after the update")
	cmd.Flags().BoolVar(&v.Linked.Revbump, "revbump-dependents", false, "also bump the revision of the ports that link it directly")
	cmd.Flags().StringSliceVar(&v.Linked.Except, "except", nil, "leave this dependent out of --revbump-dependents")
	cmd.Flags().StringSliceVar(&v.Closes, "closes", nil, "the Trac ticket the update closes, by number, written as the commit's Closes: trailer with its URL; repeat for more")
	settings.KeepModelineFlag(cmd, s)
	settings.KeepHTTPFlag(cmd, s)
	settings.SourceFlag(cmd, s)
}

// Asked is the flags as given, each with whether it was, for the engine's
// resolver (engine.ResolveRequest): a flag left out is told from one given
// false or empty (#195). The check's and the submission's are read where
// the command has them.
func (v VersionUpdate) Asked(cmd *cobra.Command, s *settings.Settings) model.ChangeRequest {
	changed := cmd.Flags().Changed
	var asked model.ChangeRequest
	if changed("shared-release") {
		asked.Shared = model.Set(v.Shared)
	}
	if changed("source") {
		asked.Source.Source = model.Set(s.Source)
	}
	if changed("keep-http") {
		asked.Source.KeepHTTP = model.Set(s.KeepHTTP)
	}
	if changed("keep-old-checksums") {
		asked.Source.KeepOldChecksums = model.Set(v.KeepOld)
	}
	if changed("keep-modeline") {
		asked.Source.KeepModeline = model.Set(s.KeepModeline)
	}
	if changed("follow-moves") {
		asked.Source.FollowMoves = model.Set(v.FollowMoves)
	}
	if changed("with-obsolete") {
		asked.Actions.WithObsolete = model.Set(v.Obsolete)
	}
	if changed("revbump-dependents") {
		asked.Actions.RevbumpDependents = model.Set(v.Linked.Revbump)
	}
	if changed("except") {
		asked.Actions.Except = model.Set(v.Linked.Except)
	}
	if changed("closes") {
		asked.Actions.Closes = model.Set(v.Closes)
	}
	if cmd.Flags().Lookup("to") != nil && changed("to") {
		asked.To = model.Set(cmd.Flags().Lookup("to").Value.String())
	}
	if cmd.Flags().Lookup("on") == nil {
		return asked
	}
	if changed("on") {
		asked.Check.On = model.Set(v.Linked.On)
	}
	if changed("build") {
		asked.Check.Build = model.Set(v.Linked.Build)
	}
	if changed("tests") {
		asked.Check.Tests = model.Set(v.Linked.Tests)
	}
	if changed("draft") {
		asked.Publish.Draft = model.Set(v.Linked.Draft)
	}
	if changed("type") {
		asked.Publish.Type = model.Set(v.Linked.Types)
	}
	if changed("skip-notification") {
		asked.Publish.SkipNotification = model.Set(v.Linked.SkipNotification)
	}
	if changed("tested-binaries") {
		asked.Publish.TestedBinaries = model.Set(v.Linked.TestedBinaries)
	}
	if changed("tested-variants") {
		asked.Publish.TestedVariants = model.Set(v.Linked.TestedVariants)
	}
	return asked
}

// RequestSettings are the settings the resolver falls back on where no
// flag gives the source policy: [update]'s, never a flag's.
func RequestSettings(s *settings.Settings) engine.RequestSettings {
	return engine.RequestSettings{Source: s.File.Update.Source, KeepHTTP: s.File.Update.KeepHTTP}
}

// stageFlags adds the flags of the stages after the edit, defined once,
// which ship and bump share: where to check, and the pull request's.
func (v *VersionUpdate) StageFlags(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&v.Linked.On, "on", nil, "where to check, explicit environments (default: build.default's profile; build.unattended's for unattended work)")
	cmd.Flags().StringVar(&v.Linked.Build, "build", "", "where to check, by build profile: host (this Mac's macOS alone), minmax, macports-ci, all, or yours (default: build.default; build.unattended for unattended work)")
	cmd.Flags().StringVar(&v.Linked.Tests, "tests", "", "the check's tests: declared (advisory), required, or skip (default check.tests)")
	cmd.Flags().StringSliceVar(&v.Linked.Types, "type", nil, "the template's Type(s): bugfix, enhancement, security fix (default: enhancement for an update dockhand made)")
	cmd.Flags().BoolVar(&v.Linked.Draft, "draft", false, "open the pull request as a draft, even where its check fails")
	cmd.Flags().BoolVar(&v.Linked.TestedBinaries, "tested-binaries", false, "state that you tested the basic functionality of all binary files, for these files; =false withdraws it")
	cmd.Flags().BoolVar(&v.Linked.TestedVariants, "tested-variants", false, "state that you checked the most important variants, for these files; =false withdraws it")
	cmd.Flags().StringVar(&v.Linked.Title, "title", "", "the pull request's title (default: the commit subject)")
	cmd.Flags().StringVar(&v.Linked.Note, "note", "", "your own note in the pull request's description")
	cmd.Flags().BoolVar(&v.NoNote, "no-note", false, "remove your note from the pull request's description")
	cmd.MarkFlagsMutuallyExclusive("note", "no-note")
	cmd.Flags().BoolVar(&v.Linked.SkipNotification, "skip-notification", false, "add [skip notification], so maintainers are not mentioned")
	cmd.MarkFlagsMutuallyExclusive("build", "on")
}

// stageReady refuses what the later stages' flags can't take before
// anything is done: a misspelled --tests.
func (v VersionUpdate) StageReady() error {
	if v.Linked.NoteSet && strings.TrimSpace(v.Linked.Note) == "" && !v.NoNote {
		return errors.New("--note must not be empty; use --no-note to remove it")
	}
	if v.Linked.Tests != "" && !model.TestPolicy(v.Linked.Tests).Valid() {
		return fmt.Errorf("--tests %q is not declared, required, or skip", v.Linked.Tests)
	}
	return nil
}

// Request is the update of the port args name, to the version they name
// or the one the request resolves: the engine's, from what was asked
// (engine.AskUpdate).
func (v VersionUpdate) Request(args []string, plan bool) (engine.UpdateRequest, error) {
	return v.RequestOn(args, plan, nil)
}

// RequestOn is Request on a branch known before the edit, ship -b's,
// whose kept request the flags are judged against: --except where the
// branch keeps --revbump-dependents (#333).
func (v VersionUpdate) RequestOn(args []string, plan bool, branch *model.Branch) (engine.UpdateRequest, error) {
	asking := engine.Asking{Origin: cmp.Or(v.Origin, "update"), Asked: v.Asking, Settings: v.Settings, Title: v.Title, Note: v.Note, Branch: branch}
	if len(args) == 2 {
		asking.Named = args[1]
	}
	request, err := engine.AskUpdate(asking, args[0])
	if err != nil {
		return request, err
	}
	request.HandEdit, request.Plan = v.HandEdit, plan
	return request, nil
}

// linkedOptions are the edit's --revbump-dependents and --except, and what
// ship and bump pass on to the stages after it: where to check, the tests,
// and the pull request's words. unattended is bump's and ship's with --yes
// or no terminal: nobody
// looks before the submission, so it holds what serve's would.
type LinkedOptions struct {
	Revbump bool
	Except  []string
	// goesOn is ship's: the edit goes on to its commit and on, so no
	// next step is said after it.
	GoesOn                         bool
	On                             []string
	Build                          string
	TestedBinaries, TestedVariants bool
	// WithdrawBinaries and WithdrawVariants are --tested-binaries=false and
	// --tested-variants=false, which remove a kept statement (#153).
	WithdrawBinaries, WithdrawVariants bool
	// tests is the check's --tests; types and draft the submission's
	// --type and --draft (the second look's §6: bump lacked them).
	Tests      string
	Types      []string
	Draft      bool
	Unattended bool
	// title, note, and skipNotification are submit's, passed on; noteSet
	// is whether --note or --no-note was given. bump took none, so
	// a test's pull request couldn't be marked one (the rc6 full stage, B2).
	Title            string
	Note             string
	NoteSet          bool
	SkipNotification bool
}

// author finds the branch, makes the edit, and reports it.
func Author(ctx context.Context, s *settings.Settings, streams term.Streams, where branchflags.BranchChoice, work engine.Work, request engine.UpdateRequest, linked LinkedOptions) (branch model.Branch, update engine.Update, err error) {
	// A plan with --new is a look before starting a branch, against
	// master as fetched now, a version update's and a checksum refresh's
	// alike; anything else needs one.
	fromMaster := where.IsNew() && request.Plan
	if fromMaster && request.Action != model.EditUpdate && request.Action != model.EditChecksums {
		return model.Branch{}, engine.Update{}, fmt.Errorf("--plan changes nothing, so it starts no branch; plan in an existing one with --branch, or drop --plan")
	}
	e, err := s.Open(ctx)
	if err != nil {
		return branch, update, err
	}
	defer e.Close()
	// So is one with no branch to plan in, since a plan starts nothing: a
	// checksum refresh's too, whose plan started a branch, "this starts
	// dockhand/jq-checksums for it", for a plan that changes nothing.
	var beside string
	if request.Plan && (request.Action == model.EditUpdate || request.Action == model.EditChecksums) && !fromMaster {
		if fromMaster, beside, err = unbranchedPlan(ctx, e, where, request.Port); err != nil {
			return branch, update, err
		}
	}
	var started bool
	out := streams.Prose()
	// A version update with --new starts its branch once there is an edit
	// to make, so a port already current starts nothing.
	// It's named for the version it moves to, which the update finds.
	deferred := where.IsNew() && !request.Plan && request.Action == model.EditUpdate
	switch {
	case deferred:
		request.Start = &engine.StartRequest{Name: where.NewName()}
	case !fromMaster:
		// A plan asks nothing that would start a branch.
		choosing := streams
		if request.Plan {
			choosing = streams.Unattended()
		}
		var chosen branchflags.ChosenBranch
		chosen, err = branchflags.ChooseBranch(ctx, e, choosing, where, request.Port, work)
		if err != nil {
			return branch, update, err
		}
		branch, started = chosen.Branch, chosen.Started
		if err := branchflags.MayEvaluate(ctx, e, streams, branch); err != nil {
			return branch, update, err
		}
		if chosen.ForVersion {
			// The update starts it, named for the version it finds.
			deferred = true
			request.Start = &engine.StartRequest{}
		} else {
			announce(out, s.Places(), branch, started)
		}
	}
	request.Branch, request.FromMaster, request.Started = branch, fromMaster, started
	update, err = e.Update(ctx, request)
	// The dependents bumped are the request's, kept and given together
	// (#333).
	if update.Dependents != nil {
		linked.Revbump, linked.Except = update.Dependents.Revbump, update.Dependents.Except
	}
	for _, said := range update.Said {
		fmt.Fprintln(out, said)
	}
	if update.Started {
		branch, started = update.Branch, true
		announce(out, s.Places(), branch, started)
	}
	if update.RenamedFrom != "" {
		branch = update.Branch
		fmt.Fprintf(out, "Renamed %s to %s to match the update's target version.\n", update.RenamedFrom, branch.ShortName())
	}
	if err != nil && started {
		// The branch it started stays, for the edit by hand.
		streams.Emit(view.UpdateView(branch, started, update, request.Plan))
	}
	if fromMaster && err == nil {
		why := ""
		if beside != "" {
			why = fmt.Sprintf(", since %s doesn't change %s", beside, request.Port)
		}
		fmt.Fprintf(out, "Planned on master %s (fetched just now)%s; --new without --plan starts the branch\n", update.Base.Short(), why)
		// The dependents are the index's at the master planned on.
		branch.Base = update.Base
	}
	// What didn't go is the engine's to say, with what it kept and what
	// moves it on (R3-38), but for a hold before the edit.
	if held := new(engine.HeldBeforeEdit); errors.As(err, &held) {
		return branch, update, heldBeforeEdit(request, engine.HoldLines(held.Held))
	}
	if err != nil {
		return branch, update, err
	}
	result := view.UpdateView(branch, started, update, request.Plan)
	streams.Emit(result)
	if update.Current {
		switch {
		case deferred:
			fmt.Fprintf(out, "%s is already at %s%s; nothing to change, so no branch was started.\n", update.Port, update.After, currentWhere(branch, update))
		case request.Action == model.EditUpdate && update.Obsolete != nil && update.Obsolete.Moved:
			// --with-obsolete added after the update moves the stub (#122).
			fmt.Fprintf(out, "%s is already at %s; updating obsolete port %s to it.\n", update.Port, update.After, update.Obsolete.Port)
		case request.Action == model.EditUpdate:
			fmt.Fprintf(out, "%s is already at %s%s; nothing to change.\n", update.Port, update.After, currentWhere(branch, update))
		default:
			fmt.Fprintf(out, "%s %s: %s; nothing to change.\n", update.Port, update.After, matchWords(update.Compared))
		}
		writeLeft(out, update.ChecksumsLeft)
		view.WritePlainHTTP(out, update.HTTPS, update.PlainHTTP)
		// The dependents asked for are a part of the change of their own:
		// a second update jq --revbump-dependents said current and
		// bumped none (Codex's workflow review of 1caa6c3d, finding 1).
		// Those the branch changes already are left as they are.
		if linked.Revbump && request.Action == model.EditUpdate {
			if branch.ID == "" {
				fmt.Fprintln(out, "--revbump-dependents bumped nothing: there's no branch for them, since the version needs no change.")
				return branch, update, nil
			}
			if result.Revbumped, err = revbumpLinked(ctx, e, out, branch, update, linked.Except, request.Plan, view.ListShown(streams)); err != nil {
				return branch, update, err
			}
			streams.Emit(result)
		}
		return branch, update, nil
	}
	if request.Action == model.EditUpdate {
		var source string
		if update.Release != nil && engine.ReleaseSource(*update.Release) != "" {
			source = "   (" + engine.ReleaseSource(*update.Release) + ")"
		}
		// The port as the person named it: py-textual-fastdatatable's
		// update read "py314-textual-fastdatatable: 0.19.0 → 0.19.3", the
		// subport the edit evaluated (field testing at 23c5e2aa).
		named := cmp.Or(request.Port, update.Port)
		if update.Before.Version == "" || update.After.Version == "" {
			fmt.Fprintf(out, "%s: versions couldn't be evaluated%s\n", named, source)
		} else {
			fmt.Fprintf(out, "%s: %s → %s%s\n", named, update.Before, update.After, source)
		}
		// A plain bump read the same for semgrep's 0.14.0 to 1.179.0
		// (field testing, 2026-10-02).
		if update.CrossesMajor {
			fmt.Fprintf(out, "New major version: ports that depend on %s may also need updates.\n", update.Port)
		}
		if update.LeavesStable {
			fmt.Fprintf(out, "Prerelease: %s.\n", engine.LeavesStableWords(update.Port, update.Before.Version, update.After.Version))
		}
		// port upgrade takes a lower version only with a higher epoch,
		// which the edit raised (the docs dig's I3).
		if update.Release != nil && update.Release.Lowers {
			fmt.Fprintf(out, "Lower version: MacPorts orders %s below %s, so the epoch is raised by one for port upgrade to install it.\n", update.After.Version, update.Before.Version)
		}
		if update.ClosedBefore != "" {
			fmt.Fprintf(out, "Closed before: %s.\n", strings.TrimSuffix(update.ClosedBefore, "; a newer release lifts this"))
		}
		switch stub := update.Obsolete; {
		case stub == nil:
		case stub.Moved:
			fmt.Fprintf(out, "Also updating obsolete port %s to %s; tidy will include both updates in one commit.\n", stub.Port, update.After.Version)
		case stub.Version != update.After.Version:
			fmt.Fprintf(out, "%s (obsolete, replaced_by %s) stays at %s; --with-obsolete moves it to %s.\n", stub.Port, update.Port, stub.Version, update.After.Version)
		}
		// Where upstream was compared, the move is one of its findings.
		setup := cmp.Or(update.Setup, "github.setup")
		switch {
		case update.Followed != "" && setup == "go.setup":
			fmt.Fprintf(out, "Updated go.setup to github.com/%s, the current GitHub location of %s.\n", update.Followed, update.Release.Repository)
		case update.Followed != "":
			fmt.Fprintf(out, "Updated github.setup to %s, the current GitHub location of %s.\n", update.Followed, update.Release.Repository)
		case update.Renamed != "" && update.Upstream == nil:
			fmt.Fprintf(out, "Upstream moved: GitHub redirects %s to %s. Use update --follow-moves to update %s.\n", update.Release.Repository, update.Renamed, setup)
		}
	} else if update.Stealth != nil {
		fmt.Fprintf(out, "%s %s · the distfile changed upstream without a new name (stealth update)\n", update.Port, update.Before)
		writeStealth(out, update.Stealth)
	} else {
		fmt.Fprintf(out, "%s %s\n", update.Port, update.After)
	}
	// A context the update couldn't read keeps the checksums it has, and
	// is said by context, with the read it depended on (#125); a refresh
	// says its own below.
	if request.Action != model.EditChecksums && len(update.ChecksumsLeft) > 0 {
		writeLeft(out, update.ChecksumsLeft)
		if slices.ContainsFunc(update.ChecksumsLeft, engine.ChecksumLeft.Context) {
			fmt.Fprintln(out, "  MacPorts' builders check those releases after merge.")
		}
	}
	if request.Plan && update.HandEdit != "" && !update.Applied {
		// A plan of a port finished by hand concludes nothing (#408).
		fmt.Fprintf(out, "Would conclude %s as yours: %s. Plan, nothing changed.\n", update.Port, update.HandEdit)
		return branch, update, nil
	}
	if request.Plan {
		// The diff is written raw: wrapped, a Portfile's long lines broke
		// (#93, #94).
		fmt.Fprint(out, "Plan, nothing changed:\n\n")
		fmt.Fprint(streams.Out, update.Diff)
		if !strings.HasSuffix(update.Diff, "\n") {
			fmt.Fprintln(streams.Out)
		}
		if update.DistSubdirRemoved {
			fmt.Fprintln(out, "Removes "+distSubdirRemoved)
		}
		writeFixed(out, update, "Fixes")
		// What a reviewer would ask about is part of the look before.
		view.WriteUpstream(out, update.Upstream)
		writePatches(out, update)
		writeOthers(out, update)
		view.WritePlainHTTP(out, update.HTTPS, update.PlainHTTP)
		if linked.Revbump {
			result.Revbumped, err = revbumpLinked(ctx, e, out, branch, update, linked.Except, true, view.ListShown(streams))
			streams.Emit(result)
			return branch, update, err
		}
		// A checksum refresh's plan is its check: it says which archives
		// don't match, and exits 3 where any doesn't, for a script.
		if request.Action == model.EditChecksums {
			writeLeft(out, update.ChecksumsLeft)
			if len(update.Differing) > 0 {
				fmt.Fprintf(out, "%d of %s don't match their checksums: %s\n", len(update.Differing), prose.Plural(update.Compared, "distfile"), strings.Join(update.Differing, ", "))
				return branch, update, &term.ExitError{Code: term.ExitAttention}
			}
		}
		return branch, update, nil
	}
	// A hand edit's attempt is the person's to finish, and said so, with
	// the refusal it answers and what it couldn't write (Then's item 3).
	// A port the person finished by hand is concluded as theirs, nothing
	// written (#355).
	if update.HandEdit != "" && !update.Applied {
		fmt.Fprintf(out, "Concluded %s as yours: %s. Nothing was written; the check builds what you wrote.\n", update.Port, update.HandEdit)
		return branch, update, nil
	}
	if update.HandEdit != "" {
		// What was written, where, what it left, and the next command
		// (#166).
		fmt.Fprintf(out, "The update was refused: %s\n", update.HandEdit)
		var unrefreshed []string
		for _, left := range update.Left {
			if left.What != "the revision" {
				unrefreshed = append(unrefreshed, left.What)
			}
		}
		fmt.Fprintf(out, "Wrote the version change to branch %s for you to finish.", branch.ShortName())
		switch len(unrefreshed) {
		case 0:
		case 1:
			fmt.Fprintf(out, " %s was not refreshed.", unrefreshed[0])
		default:
			fmt.Fprintf(out, " %s were not refreshed.", prose.And(unrefreshed))
		}
		fmt.Fprintf(out, "\nChanged: %s\n", strings.Join(update.Files, ", "))
		for _, left := range update.Left {
			fmt.Fprintf(out, "  ! %s not written: %s\n", left.What, left.Reason)
		}
		if update.Upstream != nil {
			view.WriteUpstream(out, update.Upstream)
		}
		fmt.Fprintln(out, "It's recorded as your hand edit with that reason, which tidy, status, and the pull request say.")
		fmt.Fprintf(out, "Next: dockhand edit %s -b %s, then %s\n", request.Port, branch.ShortName(), nextAfterEdit(ctx, e, branch))
		return branch, update, nil
	}
	what := "Updated version and checksums"
	switch {
	case request.Action == model.EditChecksums:
		what = "Updated checksums"
	case update.Distfiles == 0:
		// A port cloned with Git, or one that fetches nothing, has no
		// checksums to update (the semgrep run's finding 5).
		what = "Updated version"
	}
	if update.Distfiles > 0 {
		what += fmt.Sprintf(" (%s)", prose.Plural(update.Distfiles, "distfile"))
	}
	// What the dependency blocks hold, which the diff shows line by line:
	// hk's said "1 distfile" of 280 lines of crates (the gh, usql, hk, and
	// pgdog run's finding 4).
	for _, block := range update.Regenerated {
		// A block with nothing in it, before or after, says nothing:
		// "and 0 Git crates (0 changed)" (the txt run's finding 6).
		if block.Count == 0 && block.Changed == 0 {
			continue
		}
		entry := map[string]string{"go.vendors": "Go module", "cargo.crates": "crate", "cargo.crates_github": "Git crate"}[block.Option]
		if entry == "" {
			entry = block.Option + " entry"
		}
		what += fmt.Sprintf(" and %s (%d changed)", prose.Plural(block.Count, entry), block.Changed)
	}
	if update.Before.Revision != 0 && update.After.Revision == 0 {
		what += "; revision reset to 0"
	}
	if stealth := update.Stealth; stealth != nil {
		var also []string
		if stealth.Revbumped {
			also = append(also, fmt.Sprintf("revision %d → %d", update.Before.Revision, update.After.Revision))
		}
		if stealth.DistSubdir != "" {
			also = append(also, "dist_subdir "+stealth.DistSubdir+", so mirrors keep both archives")
		}
		switch len(also) {
		case 1:
			what += " and " + also[0]
		case 2:
			what += ", " + also[0] + ", and " + also[1]
		}
	}
	// A move followed on a branch already at the version updated nothing
	// else, which "Updated version." said it had (duckdb, 2026-10-21).
	if update.Followed != "" && update.Before == update.After {
		fmt.Fprintf(out, "Changed: %s\n", strings.Join(update.Files, ", "))
	} else {
		fmt.Fprintf(out, "%s.\nChanged: %s\n", what, strings.Join(update.Files, ", "))
	}
	// A crate the Portfile pinned over its lock goes once the new lock
	// moves past it, and says so (termusic's, field testing, 2026-10-02).
	for _, block := range update.Regenerated {
		for _, pin := range block.Dropped {
			fmt.Fprintf(out, "Removed the Portfile pin for %s %s (lockfile version: %s); the new lockfile now specifies %s.\n", pin.Name, pin.Pinned, pin.Was, pin.Locked)
		}
		if block.Unchecked != "" {
			fmt.Fprintln(out, block.Unchecked)
		}
		for _, notice := range block.Notices {
			fmt.Fprintln(out, "Notice: "+notice)
		}
	}
	if stealth := update.Stealth; stealth != nil {
		if stealth.RevbumpProblem != "" {
			fmt.Fprintf(out, "! the revision was not bumped: %s. Bump it yourself if the change needs a rebuild.\n", stealth.RevbumpProblem)
		}
		if stealth.Problem != "" {
			fmt.Fprintf(out, "! dist_subdir was not set: %s. Set it yourself, so mirrors keep both archives: dist_subdir ${name}/${version}_${revision} with a revision bump, else ${name}/${version}_1\n", stealth.Problem)
		}
		// What the comparison with the archive MacPorts shipped found
		// decided the revision (the docs dig's I19).
		switch {
		case stealth.Unchanged:
			fmt.Fprintln(out, "Its contents are unchanged; only the archive's packaging differs, so the revision was not bumped.")
		case len(stealth.Differ) > 0:
			fmt.Fprintf(out, "Its contents changed: %s.\n", prose.Few(stealth.Differ, 5, "file"))
		case stealth.CompareProblem != "":
			fmt.Fprintf(out, "! Could not compare it with the archive MacPorts shipped: %s.\n", stealth.CompareProblem)
		}
		switch {
		case stealth.Unchanged:
		case stealth.Revbumped:
			fmt.Fprintln(out, "Bumped the revision because the source changed. Use --no-revbump only if the change needs no rebuild.")
		case stealth.RevbumpProblem == "":
			fmt.Fprintln(out, "Inspect the source change before deciding whether it needs a revision bump.")
		}
		if !stealth.Unchanged {
			fmt.Fprintln(out, "dockhand diff --source shows what changed inside the archive.")
		}
	}
	if update.DistSubdirRemoved {
		fmt.Fprintln(out, "Removed "+distSubdirRemoved)
	}
	writeFixed(out, update, "Fixed")
	// A port with nothing upstream to compare says so at -v alone (part
	// 5, item 3: said again by the submission's Upstream row).
	if update.Upstream == nil || !engine.NothingCompared(*update.Upstream) || streams.Verbose() > 0 {
		view.WriteUpstream(out, update.Upstream)
	}
	writePatches(out, update)
	writeOthers(out, update)
	view.WritePlainHTTP(out, update.HTTPS, update.PlainHTTP)
	if linked.Revbump {
		if result.Revbumped, err = revbumpLinked(ctx, e, out, branch, update, linked.Except, false, view.ListShown(streams)); err != nil {
			return branch, update, err
		}
		streams.Emit(result)
	}
	if !linked.GoesOn {
		fmt.Fprintln(out, "Next: "+nextAfterEdit(ctx, e, branch))
	}
	return branch, update, nil
}

// writeFixed says each lint finding the edit fixed on the lines it wrote,
// under a plan's "Fixes" or an edit's "Fixed".
func writeFixed(out io.Writer, update engine.Update, label string) {
	for _, fixed := range update.Fixed {
		fmt.Fprintf(out, "%s: %s\n", label, fixed)
	}
}

// distSubdirRemoved is why a version update removes a stealth update's
// dist_subdir, which the update says, and its plan before it (the hugo
// exercise's yq run, finding 2).
const distSubdirRemoved = "dist_subdir: a stealth update set it for the old version, and every archive of the new version has a name of its own."

// nextAfterEdit is what follows an edit (Design v3 §6.2): a check of the
// working files, whose own Next is the tidy that commits them. A branch
// other than the one checked out here is gone to first, since a check
// from elsewhere takes the branch's committed head.
func nextAfterEdit(ctx context.Context, e *engine.Engine, branch model.Branch) string {
	return branchflags.NextIn(ctx, e, branch, "dockhand check")
}

// announce says which branch an edit is in, and whether it was just
// started.
func announce(out io.Writer, places config.Places, branch model.Branch, started bool) {
	// The branch is named once, and its directory only where it isn't
	// this one (part 5, item 3).
	where := view.Where(places, branch.Worktree)
	if started {
		fmt.Fprintf(out, "Started %s from master %s (fetched just now)%s\n", branch.Name, branch.Base.Short(), where)
		return
	}
	fmt.Fprintf(out, "%s%s\n", branch.ShortName(), where)
}

// heldBeforeEdit is an update nobody looks over, bump's or ship's with
// --yes, held before its edit for what would hold its submission after
// the check, said as a held submission is. After a look, ship on a
// terminal goes ahead, since a person answers it; it named update
// --submit, which v0.4.0 removed (Codex's review's tests, rc2).
func heldBeforeEdit(request engine.UpdateRequest, held []string) error {
	next := "dockhand ship " + request.Port + ", on a terminal"
	if request.Version != "" {
		next = fmt.Sprintf("dockhand update %s %s --new, then dockhand ship -p %s on a terminal", request.Port, request.Version, request.Port)
	}
	return term.Exitf(term.ExitAttention, "%s needs review, so nothing was changed: %s\nAfter review: %s", request.Port, strings.Join(held, "; "), next)
}

// writeStealth shows each changed archive's checksums, before and after.
func writeStealth(out io.Writer, stealth *engine.Stealth) {
	for _, distfile := range stealth.Distfiles {
		if len(stealth.Distfiles) > 1 {
			fmt.Fprintf(out, "  %s\n", distfile.Name)
		}
		fmt.Fprintf(out, "  was   %s\n  now   %s\n", distfile.Was.Words(), distfile.Now.Words())
	}
}

// revbumpLinked has the engine bump the revision of the ports that link
// an updated one directly, or with plan list them, and says what it did,
// naming shown of them (view.ListShown).
func revbumpLinked(ctx context.Context, e *engine.Engine, out io.Writer, branch model.Branch, update engine.Update, except []string, plan bool, shown int) ([]string, error) {
	done, err := e.RevbumpLinked(ctx, branch, update, except, plan)
	if err != nil && len(done.Bump)+len(done.Changed)+len(done.Excepted) == 0 {
		return nil, err
	}
	// Those that link it only under a variant, which the index doesn't
	// record, are listed apart, and bumped as the rest are.
	var names, indexed, under []string
	for _, dependent := range done.Bump {
		names = append(names, dependent.Name)
		if len(dependent.Variants) > 0 {
			under = append(under, fmt.Sprintf("%s (+%s)", dependent.Name, strings.Join(dependent.Variants, " or +")))
		} else {
			indexed = append(indexed, dependent.Name)
		}
	}
	fmt.Fprintf(out, "Direct library dependents, from the index at %s:\n  %s\n", done.Base.Short(), view.OrNone(prose.Few(indexed, min(shown, 12), "port")))
	if len(under) > 0 {
		fmt.Fprintf(out, "    under a variant, found in the Portfile, which the index doesn't record: %s\n", strings.Join(under, ", "))
	}
	for _, dependent := range done.Changed {
		fmt.Fprintf(out, "    %s: the branch already changes it, so it is left as it is\n", dependent.Name)
	}
	if len(done.Excepted) > 0 {
		fmt.Fprintf(out, "    left out with --except: %s\n", strings.Join(done.Excepted, ", "))
	}
	if err != nil {
		return nil, err
	}
	if plan || len(done.Bump) == 0 {
		return view.NonNil(names), nil
	}
	fmt.Fprintf(out, "Revision bumped %s; subject \"<port>: %s\" recorded for tidy.\n", prose.Plural(len(done.Bumped), "port"), done.Subject)
	return names, nil
}

// unbranchedPlan reports whether a version update's plan has no branch to
// be planned in: none named, nothing tracked checked out here, and no open
// branch changing the port. It is planned on
// master, as --new --plan is, and beside is the untracked branch checked
// out here, if one is. What's checked out here and changes the port is
// refused instead, since a plan on master would leave it out (D7).
func unbranchedPlan(ctx context.Context, e *engine.Engine, where branchflags.BranchChoice, port string) (fromMaster bool, beside string, err error) {
	if where.Branch != "" {
		return false, "", nil
	}
	if _, err := e.Current(ctx); !errors.Is(err, engine.ErrNoBranch) {
		return false, "", nil
	}
	// Master's own changes to the port are left out too, which Select,
	// for a branch started from master, doesn't read.
	beside = e.Untracked(ctx)
	changes, err := e.ChangesHere(ctx, port)
	switch {
	case err != nil:
		return false, "", err
	case changes && beside != "":
		return false, "", fmt.Errorf("%w: %s changes %s, which a plan on master would leave out; dockhand adopt tracks it, so the plan reads its changes, or --new --plan plans on master without them", engine.ErrNoBranch, beside, port)
	case changes:
		return false, "", fmt.Errorf("what's checked out here changes %s, which a plan on master would leave out; --new --plan plans on master without it", port)
	}
	// No open branch changing it, as Select finds one, is none to plan in.
	if _, err = e.Select(ctx, engine.Selector{Port: port, Policy: engine.SelectExisting}, engine.WorkUpdate); errors.Is(err, engine.ErrNoBranch) {
		return true, beside, nil
	}
	return false, beside, err
}

// writePatches reports the patches an update found apply, those that no
// longer do, and those it couldn't check: that they apply is said too, so
// a check that found nothing isn't taken for none (the fluent-bit run).
func writePatches(out io.Writer, update engine.Update) {
	source := "the new source"
	if update.Release != nil && update.Release.Version != "" {
		source = update.Release.Version + "'s source"
	}
	// A worksrcdir the new source lacks comes first, its patches' results
	// following from it (the outdated-ports session's note 20).
	if update.MissingWorksrcdir != "" {
		fmt.Fprintf(out, "! worksrcdir %s isn't in %s\n", update.MissingWorksrcdir, source)
	}
	if update.PatchesApplied > 0 {
		fmt.Fprintf(out, "✓ %s to %s\n", engine.PatchesApply(update.PatchesApplied, len(update.PatchProblems)), source)
	}
	for _, problem := range update.PatchProblems {
		fmt.Fprintf(out, "! patch %s\n", problem)
	}
	for _, dropped := range update.PatchesDropped {
		fmt.Fprintf(out, "Removed patch %s and its file; the new source already includes the fix.\n", dropped)
	}
	for _, refreshed := range update.PatchesRefreshed {
		fmt.Fprintf(out, "Refreshed patch %s; it now applies as written, and its new form is in the diff for review.\n", refreshed)
	}
	for _, unchecked := range update.PatchesUnchecked {
		fmt.Fprintf(out, "  patch %s\n", unchecked)
	}
}

func writeOthers(out io.Writer, update engine.Update) {
	// A maintainer's instruction in the Portfile's comments, quoted for a
	// look, never read for intent (the docs dig's I7).
	for _, line := range update.Instructions {
		fmt.Fprintf(out, "! The Portfile's comment says, at %s\n", line)
	}
	view.WriteOthers(out, update.Port, update.Others)
}

// matchWords says that every archive a checksum refresh compared matches
// the Portfile's checksums for it.
func matchWords(compared int) string {
	switch compared {
	case 0:
		return "its checksums are current"
	case 1:
		return "its distfile matches its checksums"
	}
	return fmt.Sprintf("all %d distfiles match their checksums", compared)
}

// writeLeft says what a checksum refresh left as it was, and why, a line
// each: a context it couldn't read, a declaration none it read fetches,
// dependency entries it couldn't write.
func writeLeft(out io.Writer, left []engine.ChecksumLeft) {
	for _, l := range left {
		fmt.Fprintf(out, "Left as it was: %s, %s\n", l.What, l.Reason)
	}
}

// Withdrawn reads --tested-binaries=false and --tested-variants=false,
// said rather than left out, into the update's request.
func (v *VersionUpdate) Withdrawn(cmd *cobra.Command) {
	v.Linked.WithdrawBinaries = cmd.Flags().Changed("tested-binaries") && !v.Linked.TestedBinaries
	v.Linked.WithdrawVariants = cmd.Flags().Changed("tested-variants") && !v.Linked.TestedVariants
}

// currentWhere is where an update found its port current: the branch it
// read, or master as just fetched, by commit (#165).
func currentWhere(branch model.Branch, update engine.Update) string {
	switch {
	case branch.Name != "":
		return " on " + branch.ShortName()
	case update.Base != "":
		return " on master " + update.Base.Short()
	}
	return ""
}
