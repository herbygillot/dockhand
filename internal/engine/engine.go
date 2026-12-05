// Package engine carries out dockhand v3's operations (docs/design-v3.md):
// it binds a person's request to the ports checkout, Git, and the store,
// and does the work. The command package parses and renders; the engine
// decides and acts.
package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/herbygillot/dockhand/internal/buildenv"
	"github.com/herbygillot/dockhand/internal/buildinfo"
	"github.com/herbygillot/dockhand/internal/coord"
	forgegithub "github.com/herbygillot/dockhand/internal/forge/github"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/github"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/binaryarchive"
	"github.com/herbygillot/dockhand/internal/macports/depblock"
	"github.com/herbygillot/dockhand/internal/macports/patchcheck"
	"github.com/herbygillot/dockhand/internal/macports/portindex"
	"github.com/herbygillot/dockhand/internal/macports/selection"
	"github.com/herbygillot/dockhand/internal/macports/treequery"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/procid"
	"github.com/herbygillot/dockhand/internal/progress"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/refusal"
	"github.com/herbygillot/dockhand/internal/remotewrite"
	"github.com/herbygillot/dockhand/internal/store"
	"github.com/herbygillot/dockhand/internal/store/sqlite"
	"github.com/herbygillot/dockhand/internal/upstream"
)

// UpstreamURL is where master is fetched from, whatever the checkout's
// remotes are called, so a branch always starts from MacPorts' own master.
const UpstreamURL = "https://github.com/macports/macports-ports.git"

// UpstreamRepository is MacPorts' ports repository on GitHub.
const UpstreamRepository = remotewrite.Upstream

// Options selects what an engine works on.
type Options struct {
	// Tree is a directory inside the ports checkout; "." when empty.
	Tree string
	// Git is the git executable; "git" on Env's PATH when empty.
	Git string
	// Named are the programs the command line, its environment, or the
	// configuration named, which setup says the source of and the
	// processes dockhand starts are given as --tool.
	Named []NamedProgram
	// Env is the environment the programs dockhand runs run in, git,
	// port-tclsh, Tart, and ssh among them: the command line's, as compose
	// builds it.
	Env []string
	// GitHook and WrapStore are the fault sweep's two seams
	// (docs/designs/fault-sweep.md, #129): GitHook is asked before each
	// git command a repository the engine opens runs (git.Program.Hook),
	// and WrapStore wraps the store once it's open and migrated, before
	// the repository is registered, so every service the engine makes
	// reads the wrap. Nil in production.
	GitHook   func(ctx context.Context, args []string, run func() error) error
	WrapStore func(store.Store) store.Store
	// Process and Liveness are the sweep's third seam: the process a
	// session is recorded for, this one where nil, and what says whether
	// another session's process still runs, the operating system where
	// nil. A run the sweep stops is a process of its own, which recovery
	// then finds gone, as it finds a killed one (docs/designs/
	// fault-sweep.md, "dead"; #129's fix list, 4). Nil in production.
	Process  func() (coord.Process, error)
	Liveness coord.Liveness
	// Heartbeat is how often a session records that it is alive, the
	// coordinator's default where zero: the sweep's worlds set one no run
	// lasts, so no heartbeat falls inside a run (docs/designs/
	// fault-sweep.md). Zero in production.
	Heartbeat time.Duration
	// OtherDockhands are the other dockhand processes on this Mac, which a
	// migration that waits for quiet waits on; this Mac's own, by name
	// (otherDockhands), where nil. A test's own world counts none, so it
	// doesn't read the person's running dockhands as its own.
	OtherDockhands func() ([]store.QuietProcess, error)
	// Database is the store's path.
	Database string
	// Worktrees is the directory managed worktrees live in; when empty,
	// ~/Source/macports-branches (DefaultWorktrees).
	Worktrees string
	// Home is the person's home directory, which DefaultWorktrees is
	// under.
	Home string
	// Upstream is the URL master is fetched from; UpstreamURL when empty.
	Upstream string
	// PullRequests is the repository pull requests go to;
	// UpstreamRepository when empty. The acceptance test names its
	// sandbox, a fork of MacPorts' repository that takes pull requests
	// within itself, so its repeatable rows open nothing at MacPorts.
	PullRequests string
	// PullRequestsURL is where a sandbox's pull requests' heads are
	// fetched from: its address on github.com when empty, as compose
	// leaves it; a test's stand-in, as Upstream is master's.
	PullRequestsURL string
	// Tclsh is MacPorts' port-tclsh, which evaluates Portfiles: this
	// Mac's, which compose finds (macports.FindTclsh), and none where it's
	// empty.
	Tclsh string
	// Programs are the other programs the engine's readers and editors
	// run, which compose finds.
	Programs Programs
	// MigrateUnderLive migrates the database's schema though dockhand
	// processes that read the older one are working: a person's answer to
	// store.LiveUnderMigrationError, which the migration is otherwise.
	MigrateUnderLive bool
	// MigrateRelease migrates a database a release last opened though this
	// build isn't one, a person's answer to ReleaseUnderMigrationError.
	MigrateRelease bool
	// MigrateDevelopment migrates the default database though this build
	// isn't a release, the person's consent by --migrate-database to
	// DevelopmentMigrationError (#281).
	MigrateDevelopment bool
	// KeepHTTP is --keep-http, or [update] keep_http: every update,
	// create, and checksums refresh, serve's among them, leaves plain-HTTP
	// links as they are, asking nothing and saying nothing of them, where
	// each that answers over HTTPS is otherwise switched (the person's
	// "keep_http", 2026-10-29).
	KeepHTTP bool
	// Source is --source, or [update] source: what every version update
	// does about a GitHub port's source, suggest, choose, keep, releases,
	// or archive (editprep.SourceMode); empty suggests.
	Source string
	// NamedDatabase is a Database named, with --db or DOCKHAND_DB, other
	// than the default one a release opens: a copy the person made to try
	// this build, as the refusal advises, which migrates without asking
	// where a release last opened it, said so (field testing's .backup
	// copy, 2026-10-29).
	NamedDatabase bool
	// Now defaults to time.Now.
	Now func() time.Time
	// Poll is how often a driver looks for a cancel request; a second when
	// zero.
	Poll time.Duration
	// Readings is where readings of upstream's archives are kept
	// (ReadingCache); none are kept when empty.
	Readings string
	// Indexes is where port indexes are cached, which staging an index
	// needs; IndexMirror is the directory a cache with no generation near
	// enough is seeded from, MacPorts' own when empty.
	Indexes, IndexMirror string
	// AllowMajors lets an update nobody looks over move a port's major
	// version without a look; holds.majors = "allow". Held otherwise.
	AllowMajors bool
	// AllowHolds are the rules whose concerns don't hold an update nobody
	// looks over, though they're said (holds.allow; HoldRules).
	AllowHolds []string
	// Baseline runs, after a check that fails, the baseline it points to,
	// check.baseline: queued by the engine as the check's continuation, so
	// a check -d, ship's, and serve's run it as the foreground one does
	// (Then's item 4).
	Baseline bool
	// PortHolds are ports' own holds, over AllowMajors and AllowHolds for
	// each, [holds.ports."<port>"], which holdsFor composes.
	PortHolds map[string]PortHolds
	// Tests are the tests a check runs where it asks none, check.tests,
	// which ProposeCheck resolves for check, ship, and serve alike (the
	// architecture review of 5897a82, R3-35); declared where it's empty.
	Tests model.TestPolicy
}

// Programs are where the programs dockhand runs beside MacPorts'
// evaluator are, each found once, by compose, on the PATH dockhand was run
// with: diff and patch, which check a port's patches; go2port and
// cargo2port, which regenerate its vendored dependencies; and portindex,
// which indexes a tree, found as port-tclsh is (macports.FindPortindex).
// One not found is empty, and what needs it says so.
type Programs struct {
	Patches   patchcheck.Tools
	Vendoring depblock.Tools
	Portindex string
}

// FindPrograms finds each of the programs with look, as compose does on
// the PATH dockhand was run with, once.
func FindPrograms(look func(name string) (string, error)) Programs {
	found := Programs{Vendoring: depblock.Tools{Look: look}, Portindex: macports.FindPortindex(look)}
	for name, path := range map[string]*string{"diff": &found.Patches.Diff, "patch": &found.Patches.Patch} {
		*path, _ = look(name)
	}
	// MacPorts installs go2port and cargo2port, so they're found where
	// port-tclsh is, PATH first, then its prefix.
	found.Vendoring.Go2Port = macports.FindProgram(look, "go2port")
	found.Vendoring.Cargo2Port = macports.FindProgram(look, "cargo2port")
	return found
}

// NamedProgram is a program a person named: its name as dockhand runs it,
// its path, and what named it, "--tool git", "GIT_BIN", or "[tools] git".
type NamedProgram struct {
	Name, Path, Source string
}

// ToolArgs are the --tool flags that name the same programs to a process
// dockhand starts, a path each.
func (o Options) ToolArgs() []string {
	var args []string
	for _, program := range o.Named {
		args = append(args, "--tool", program.Name+"="+program.Path)
	}
	return args
}

// git is the git dockhand runs, in Env.
func (o Options) git() git.Program {
	return git.Program{Executable: o.Git, Env: o.Env, Hook: o.GitHook}
}

// Engine is bound to one ports checkout and its registered repository.
type Engine struct {
	// beforeStageApply, a test's, runs before each round of a stage's
	// submission is made (SubmitUnderRequest).
	beforeStageApply func(round int)
	Repo             *git.Repository
	Store            store.Store
	Repository       model.RepositoryID
	// Preparer edits ports; MacPorts' own evaluator when nil.
	Preparer Preparer
	// KeepModeline leaves the first line of every Portfile an edit writes
	// as it was, where each edit otherwise gives it MacPorts' modeline
	// (portfile.WithModeline): the person's --keep-modeline, for the
	// command's whole run, serve's every update.
	KeepModeline bool
	// Forge publishes; GitHub when nil.
	Forge Forge
	// Ports are what the engine reads of ports, each capability a field;
	// MacPorts' own where no Reader is given (Ports).
	Ports Ports
	// macPorts is MacPorts' own reader, made on first use.
	macPorts *treequery.Reader
	// GitHub is the process's one GitHub runtime, which the forge,
	// discovery, the source archiver, and project inspection share; the
	// runtime with no login when nil, which compose never leaves it.
	GitHub *github.Runtime
	// GitHubCLI marks a draft ready where an organization refuses the
	// forge's app; none when nil.
	GitHubCLI GitHubCLI
	// GitHubMoves reads where a repository moved from GitHub's web pages,
	// for the engine's forge client to note beside a current port; none
	// are read where nil.
	GitHubMoves *forgegithub.Moves
	// Builds are where checks build: build.default's profile, which a
	// branch's evidence always requires (D17), build.unattended's, and the
	// person's own profiles.
	Builds Builds
	// SourceArchiver writes a Git-fetched port's forge's archive of a
	// commit, for its assessment; upstream discovery's forges when nil.
	SourceArchiver SourceArchiver
	// Discovery finds ports' newest releases, on GitHub and GitLab, which
	// outdated reads; compose composes it with the preparer and the
	// archiver (Then's item 15).
	Discovery *upstream.Service
	// Capacity is how many checks each provider takes at once, by its
	// name, from providers.<name>.capacity: serve keeps to it, and so does
	// a check run here (awaitSlot).
	Capacity map[string]int
	// Serves is the selection serve's daily look is for, your maintainer
	// entries' ports by default, and whose look status shows
	// (LastOutdatedLook).
	Serves PortSelection
	// TartHome is dockhand's Tart home, which status -v names to reach a
	// running check's VMs.
	TartHome string
	// LocalServe lets serve check in a MacPorts prefix on this Mac
	// ([providers.local] serve), which it otherwise doesn't (localAllowed).
	LocalServe bool
	// stall is how long a target's log may go without growing, and how
	// often it's looked at (watchStalls); stallAfter and stallPoll where
	// zero, a test's otherwise.
	stall [2]time.Duration
	// ConfigFile is the configuration file the command read, which a hint
	// to set something there names: $DOCKHAND_CONFIG, or the default
	// (configFile) where empty.
	ConfigFile string
	// ArchiveMirror is MacPorts' distfiles mirror, which an assessment
	// fetches an archive from where upstream no longer serves it;
	// archives.MacPortsMirror when empty.
	ArchiveMirror string
	// OutdatedReader finds newer releases for outdated; MacPorts' evaluator
	// and upstream discovery when nil.
	OutdatedReader OutdatedReader
	// ProjectReader observes upstream projects for create; GitHub when nil.
	ProjectReader ProjectReader
	// HTTPS says whether a URL answers over HTTPS, for a port's plain-HTTP
	// URLs; a request of the URL when nil.
	HTTPS HTTPSProbe
	// Catalog is what packages.macports.org serves of ports' archives,
	// kept as compose places it: the listings a check's install estimate
	// counts archives by, and master's archive's reading, an install
	// finding's earlier one. Neither is had where it's nil.
	Catalog *binaryarchive.Catalog
	// Builders read what MacPorts' builders made of a port, as
	// ports.macports.org keeps it, for impact and a failed check's offer
	// of a baseline; nothing is read where it's nil.
	Builders BuilderHistory
	// Providers are where checks build, by name.
	Providers map[string]buildenv.Provider
	ports     *selection.Reader
	// began is when the engine opened, the command's start: a pull
	// request read before it is read again before a branch is chosen
	// for work (stillOpen).
	began time.Time
	// checkIndex stages the index a check ships; checkIndex.
	checkIndex *portindex.Stager
	options    Options
	// stopAt stops a history change at a step, as if the process ended
	// there: tests set it (historyStep).
	stopAt func(step string) error
	// betweenReads runs between a capture's two reads of the working
	// files: tests change them there.
	betweenReads func()
	// lazy guards what the engine assembles on first use (assemble, and
	// the forge), which serve's runs, and a check's environments building
	// together, share.
	lazy sync.Mutex
	// analyses are the revisions analyzed, by tree and base (analyze).
	analyses map[revisionKey]RevisionAnalysis
	// forgeMade is whether forge assembled Forge, rather than being given it.
	forgeMade bool
	// githubOnce makes githubClient, the one forge client the engine's
	// GitHub runtime serves (github).
	githubOnce   sync.Once
	githubClient *forgegithub.Client
	// required is build.default's environments as last resolved, kept for
	// requiredWait (requiredEnvironments).
	required requiredRead
	// unreachedRemotes are the remotes this run found refusing this Mac.
	unreachedRemotes unreachedRemotes
	// others are the run's searches for ports' open pull requests, which
	// start, update, bump, ship, serve, and submit share (othersCache).
	others othersCache
	// https are the answers of URLs over HTTPS this run has had, which
	// every update, create, bump, ship, serve, and submit in it shares
	// (httpsAnswers).
	https httpsCache
}

// requiredRead is one resolution of build.default's environments, and
// when.
type requiredRead struct {
	mu           sync.Mutex
	at           time.Time
	profile      string
	environments []model.Environment
	problem      string
}

// assemble returns what field holds, building it on first use. The build
// runs outside the engine's lock, so it may assemble what it needs in
// turn; two callers building at once both get the one set first.
func assemble[T comparable](e *Engine, field *T, build func() (T, error)) (T, error) {
	var none T
	e.lazy.Lock()
	held := *field
	e.lazy.Unlock()
	if held != none {
		return held, nil
	}
	built, err := build()
	if err != nil {
		return none, err
	}
	e.lazy.Lock()
	defer e.lazy.Unlock()
	if *field == none {
		*field = built
	}
	return *field, nil
}

// Checkouts are the ports checkouts the database has registered whose Git
// directory is still there, for a command run outside any checkout that
// names a branch: dockhand path <branch> run elsewhere failed "not a
// MacPorts ports tree", though the branch's worktree was recorded (the
// exiv2 field notes). It opens the database without a tree; one that
// doesn't exist yet has none.
func Checkouts(ctx context.Context, options Options) ([]string, error) {
	if _, err := os.Stat(options.Database); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	s, err := sqlite.Open(ctx, options.Database, options.storeOptions())
	if refused := new(store.LiveUnderMigrationError); errors.As(err, &refused) {
		return nil, &LiveUnderMigrationError{refused}
	}
	if refused := new(store.ReleaseUnderMigrationError); errors.As(err, &refused) {
		return nil, &ReleaseUnderMigrationError{refused}
	}
	if refused := new(store.DevelopmentMigrationError); errors.As(err, &refused) {
		return nil, &DevelopmentMigrationError{refused}
	}
	if err != nil {
		return nil, err
	}
	defer s.Close()
	dirs, err := s.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	var checkouts []string
	for _, dir := range dirs {
		// A clone's common directory is its .git; its checkout is beside it.
		if filepath.Base(dir) != ".git" {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			checkouts = append(checkouts, filepath.Dir(dir))
		}
	}
	return checkouts, nil
}

// Open checks that Tree is inside a ports checkout, opens the store, and
// registers the repository. A directory that is not a ports tree is
// refused before anything is recorded for it.
func Open(ctx context.Context, options Options) (*Engine, error) {
	// A database there already is opened first, so a migration's question
	// is asked wherever the command runs: it's the database's, not a
	// tree's, and dhtest's status from ~ refused for want of a checkout
	// before it could ask (rc1's A7). One not made yet waits for the tree,
	// so a directory that's no ports tree records nothing.
	var repo *git.Repository
	if _, err := os.Stat(options.Database); err != nil {
		if repo, err = OpenPortsTree(ctx, options.Tree, options.git()); err != nil {
			return nil, err
		}
	}
	s, err := sqlite.Open(ctx, options.Database, options.storeOptions())
	if refused := new(store.LiveUnderMigrationError); errors.As(err, &refused) {
		return nil, &LiveUnderMigrationError{refused}
	}
	if refused := new(store.ReleaseUnderMigrationError); errors.As(err, &refused) {
		return nil, &ReleaseUnderMigrationError{refused}
	}
	if refused := new(store.DevelopmentMigrationError); errors.As(err, &refused) {
		return nil, &DevelopmentMigrationError{refused}
	}
	if err != nil {
		return nil, err
	}
	// A migration can't be undone by an older build, which can't open the
	// database after it, so it's said, with the copy kept of the database
	// before it.
	if migrated := s.Migration(); migrated != nil && migrated.Release != "" && !options.MigrateRelease {
		progress.Report(ctx, "Migrated the database at %s, last opened by Dockhand release %s, from schema %d to %d. This non-default database was migrated without prompting; dockhand %s can no longer open it. Its schema %d form is kept at %s.", options.Database, migrated.Release, migrated.From, migrated.To, migrated.Release, migrated.From, migrated.Copy)
	} else if migrated != nil {
		progress.Report(ctx, "Migrated dockhand's database from schema %d to %d; dockhand builds older than this one can't open it now. Its schema %d form is kept at %s.", migrated.From, migrated.To, migrated.From, migrated.Copy)
	}
	if repo == nil {
		if repo, err = OpenPortsTree(ctx, options.Tree, options.git()); err != nil {
			s.Close()
			return nil, err
		}
	}
	var opened store.Store = s
	if options.WrapStore != nil {
		opened = options.WrapStore(s)
	}
	id, err := opened.Register(ctx, repo.CommonDir)
	if err != nil {
		opened.Close()
		return nil, err
	}
	e := &Engine{Repo: repo, Store: opened, Repository: id, options: options}
	e.began = e.now()
	return e, nil
}

// Close releases the store.
func (e *Engine) Close() error { return e.Store.Close() }

func (e *Engine) now() time.Time {
	if e.options.Now != nil {
		return e.options.Now()
	}
	return time.Now()
}

// Upstream is the URL master is fetched from.
func (e *Engine) Upstream() string {
	if e.options.Upstream != "" {
		return e.options.Upstream
	}
	return UpstreamURL
}

// PullRequestRepository is the repository pull requests go to, and are
// read from: MacPorts' ports, unless Options.PullRequests names a sandbox.
func (e *Engine) PullRequestRepository() string {
	if e.options.PullRequests != "" {
		return e.options.PullRequests
	}
	return UpstreamRepository
}

// Sandboxed says whether pull requests go to a sandbox, not MacPorts.
func (e *Engine) Sandboxed() bool {
	return !strings.EqualFold(e.PullRequestRepository(), UpstreamRepository)
}

// pullRequestsVariable is the setting that names the repository pull
// requests go to (Options.PullRequests), as refusals name it.
const pullRequestsVariable = "DOCKHAND_PULL_REQUESTS"

// pullRequestRemote is where the heads of PullRequestRepository's pull
// requests are fetched from: a sandbox's own repository on GitHub, never
// master's Upstream, whose #n is another pull request; unsandboxed,
// Upstream, a mirror's or a test's where DOCKHAND_UPSTREAM names one (the
// rc6 full stage's G22).
func (e *Engine) pullRequestRemote() string {
	if !e.Sandboxed() {
		return e.Upstream()
	}
	if e.options.PullRequestsURL != "" {
		return e.options.PullRequestsURL
	}
	return github.Remote(e.PullRequestRepository(), false)
}

// pullRequestHere refuses a branch whose recorded pull request is in a
// repository other than the one pull requests go to, before anything is
// fetched, pushed, or recorded for it: its number there is another pull
// request, and a record written beside the configured repository would
// rename it (the rc6 full stage's G22). The words name the setting that
// reaches the branch's own. A record naming no repository is let be.
func (e *Engine) pullRequestHere(branch model.Branch) error {
	pr := branch.PullRequest
	configured := e.PullRequestRepository()
	if pr == nil || pr.Repository == "" || strings.EqualFold(pr.Repository, configured) {
		return nil
	}
	setting, remedy := fmt.Sprintf("%s names %s", pullRequestsVariable, configured), "set it to "+pr.Repository
	switch {
	case !e.Sandboxed():
		setting, remedy = fmt.Sprintf("pull requests go to %s, %s being unset", configured, pullRequestsVariable), fmt.Sprintf("set %s=%s", pullRequestsVariable, pr.Repository)
	case strings.EqualFold(pr.Repository, UpstreamRepository):
		remedy = "unset it"
	}
	return refusal.New(refusal.Failed, "%s is %s#%d, and %s; %s to work on %s", branch.ShortName(), pr.Repository, pr.Number, setting, remedy, branch.ShortName()).
		With("nothing was fetched, pushed, or recorded")
}

// TrackedElsewhere refuses pull request number where an open branch
// tracks a pull request of that number in a repository other than the one
// pull requests go to (pullRequestHere): adopt's and review --check's
// refusal of the branch they'd find by number, before either fetches
// anything.
func (e *Engine) TrackedElsewhere(ctx context.Context, number int) error {
	var open []model.Branch
	if err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		var err error
		open, err = r.Branches(store.BranchFilter{States: []model.BranchState{model.BranchOpen}})
		return err
	}); err != nil {
		return err
	}
	for _, branch := range open {
		if branch.PullRequest != nil && branch.PullRequest.Number == number {
			if err := e.pullRequestHere(branch); err != nil {
				return err
			}
		}
	}
	return nil
}

// otherDockhands are the other processes on this Mac running a program
// named dockhand, which the publication record's migration waits on
// (store.QuietUnderMigrationError), each with the background work it is
// where dockhand started it itself (BackgroundWork).
func otherDockhands() ([]store.QuietProcess, error) {
	named, err := procid.Named("dockhand")
	if err != nil {
		return nil, err
	}
	var processes []store.QuietProcess
	for _, process := range named {
		// One whose arguments can't be read is the person's to judge.
		args, _ := procid.Arguments(process.PID)
		processes = append(processes, store.QuietProcess{PID: process.PID, Background: BackgroundWork(args)})
	}
	return processes, nil
}

// BackgroundWork names the work a dockhand process does that dockhand
// started itself, from its arguments, the program first: the daily
// cleanup, clean --automatic, and the drain a command starts, serve
// --drain, both of which end by themselves (command/host's startCleanup
// and startDrain). Empty for any other command, which a person started.
func BackgroundWork(args []string) string {
	// The launchers' own shape, flags in their order, so a person's serve
	// --drain --drain=false, which keeps serving, isn't read as one.
	switch {
	case len(args) >= 3 && args[1] == "clean" && args[2] == "--automatic":
		return "dockhand's daily cleanup"
	case len(args) >= 4 && args[1] == "serve" && args[2] == "--drain" && args[3] == "--no-notify" && !slices.ContainsFunc(args[4:], func(arg string) bool { return strings.HasPrefix(arg, "--drain=") }):
		return "dockhand's run of the queue"
	}
	return ""
}

// storeOptions are what the store opens with: the person's answers to a
// migration's refusals, and this build, which a release's database is
// refused to unasked where it isn't one.
func (o Options) storeOptions() sqlite.Options {
	quiet := o.OtherDockhands
	if quiet == nil {
		quiet = otherDockhands
	}
	return sqlite.Options{MigrateUnderLive: o.MigrateUnderLive, MigrateRelease: o.MigrateRelease || o.NamedDatabase, Default: !o.NamedDatabase, MigrateDevelopment: o.MigrateDevelopment,
		Build: buildinfo.Current().String(), LiveWithin: coord.DefaultHungAfter, Heartbeat: coord.DefaultHeartbeat, Quiet: quiet}
}

// ReleaseUnderMigrationError is a migration Open refused, since a release
// last opened the database and this build isn't one: it would lock that
// release out. Options.MigrateRelease is a person's answer to it.
type ReleaseUnderMigrationError struct {
	*store.ReleaseUnderMigrationError
}

func (e *ReleaseUnderMigrationError) Error() string {
	words := e.ReleaseUnderMigrationError.Error() + fmt.Sprintf(". To try this build without touching it, copy the database with sqlite3 <database> \".backup <file>\", since a plain copy of a database in use can miss its last writes, and point DOCKHAND_DB at the copy, which migrates on its own; to migrate this one, run dockhand status on a terminal, from any directory, which asks, keeping its schema %d form at %s", e.From, e.Copy)
	return words + e.Working()
}

// Working says the processes working on the database now, as status does,
// after a sentence of its own; empty where there are none.
func (e *ReleaseUnderMigrationError) Working() string {
	if len(e.Live) == 0 {
		return ""
	}
	return ". Working on it now:" + liveWords(e.Live)
}

func (e *ReleaseUnderMigrationError) Unwrap() error { return e.ReleaseUnderMigrationError }

// DevelopmentMigrationError is a migration Open refused, since this build
// isn't a release and the database is the default one; the person
// consents by --migrate-database, or answers at a terminal (#281).
type DevelopmentMigrationError struct {
	*store.DevelopmentMigrationError
}

func (e *DevelopmentMigrationError) Error() string {
	return e.DevelopmentMigrationError.Error() + fmt.Sprintf(". Nothing was migrated. To migrate it, run this again with --migrate-database, which keeps its schema %d form at %s; to try this build without touching it, point DOCKHAND_DB at a copy made with sqlite3 <database> \".backup <file>\"", e.From, e.Copy)
}

func (e *DevelopmentMigrationError) Unwrap() error { return e.DevelopmentMigrationError }

// LiveUnderMigrationError is a migration Open refused, since dockhand
// processes that read the older schema are working, said with the way on;
// Options.MigrateUnderLive is a person's answer to it. The store says what
// it found, and the engine the way on (the architecture review of
// 5897a82, R3-19).
type LiveUnderMigrationError struct {
	*store.LiveUnderMigrationError
}

func (e *LiveUnderMigrationError) Error() string {
	return e.LiveUnderMigrationError.Error() + "; wait for them to finish, or stop them, and run this again" + liveWords(e.Live)
}

// liveWords are the processes a refusal found, a line each, as status's
// rows say them: "serve, pid 4711, v0.5.0, since 2026-10-28 10:02, leads
// the queue and runs check-12". Two refusals said a count and builds, or
// nothing of them, and four field sessions asked which they were (the
// abook session, 2026-10-28).
func liveWords(live []store.LiveProcess) string {
	var lines []string
	for _, p := range live {
		var doing, checks []string
		if p.Leads {
			doing = append(doing, "leads the queue")
		}
		for _, number := range p.Checks {
			checks = append(checks, model.Run{Number: number}.Name())
		}
		if len(checks) > 0 {
			doing = append(doing, "runs "+prose.And(checks))
		}
		line := fmt.Sprintf("%s, pid %d, %s, since %s", p.Kind, p.PID, cmp.Or(p.Build, "an unknown build"), p.Started.Local().Format("2006-01-02 15:04"))
		if len(doing) > 0 {
			line += ", " + strings.Join(doing, " and ")
		}
		lines = append(lines, "\n  "+line)
	}
	return strings.Join(lines, "")
}

func (e *LiveUnderMigrationError) Unwrap() error { return e.LiveUnderMigrationError }

// Tclsh is the port-tclsh the engine evaluates Portfiles with, and
// empty where there's none: the one named, else this Mac's MacPorts'.
func (e *Engine) Tclsh() string { return e.options.Tclsh }

// Clone is the main checkout's directory, whichever worktree the engine
// was opened in.
func (e *Engine) Clone() string { return filepath.Dir(e.Repo.CommonDir) }

// DefaultWorktrees is where managed worktrees go unless configured
// otherwise: ~/Source/macports-branches, wherever the clone is, so a
// person's branches are in one place they know. Without a home directory,
// they go beside the clone.
func (e *Engine) DefaultWorktrees() string {
	if e.options.Home == "" {
		return filepath.Join(filepath.Dir(e.Clone()), "macports-branches")
	}
	return filepath.Join(e.options.Home, "Source", "macports-branches")
}

// Worktrees is where managed worktrees go.
func (e *Engine) Worktrees() string {
	if e.options.Worktrees != "" {
		return e.options.Worktrees
	}
	return e.DefaultWorktrees()
}

// ErrNotPortsTree reports a directory that is not a MacPorts ports checkout.
var ErrNotPortsTree = errors.New("not a MacPorts ports tree")

// GitVersion reads the version of the Git dockhand runs, options.Git or
// git on PATH, and refuses one older than dockhand works with
// (git.MinimumVersion), saying how to get a newer one.
func GitVersion(ctx context.Context, options Options) (git.Version, error) {
	executable := cmp.Or(options.Git, "git")
	version, err := git.ExecutableVersion(ctx, options.git())
	if err != nil {
		return version, fmt.Errorf("dockhand runs Git, and %s can't be run: %w; install Git, such as with: sudo port install git", executable, err)
	}
	if !version.AtLeast(git.MinimumVersion) {
		return version, fmt.Errorf("dockhand needs Git %s or newer, and %s is %s; install a newer one, such as with: sudo port install git, or name one with GIT_BIN", git.MinimumVersion, version.Path, version)
	}
	return version, nil
}

// Here is the checkout to work on in dir when a command is pointed at
// tree without naming it itself, as MACPORTS_TREE points one: dir's own
// worktree when it is a worktree of the same repository, whose branch is
// the one checked out here, and tree otherwise. Inside a branch's
// worktree, that worktree is the checkout it belongs to.
func Here(ctx context.Context, tree, dir string, program git.Program) string {
	named, err := git.Open(ctx, tree, program)
	if err != nil {
		return tree
	}
	here, err := git.Open(ctx, dir, program)
	if err != nil || !samePath(here.CommonDir, named.CommonDir) {
		return tree
	}
	return here.Root
}

// samePath reports whether two paths name the same directory, through any
// links, as Git reports a worktree's. If a path cannot be resolved, its
// cleaned spelling still identifies it.
func samePath(a, b string) bool {
	resolved := func(path string) string {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			return real
		}
		return filepath.Clean(path)
	}
	return resolved(a) == resolved(b)
}

// OpenPortsTree opens the checkout containing dir and refuses anything that
// is not a ports tree: at least one <category>/<port>/Portfile in the
// working tree, or, for a sparse checkout, on one of its local branches.
func OpenPortsTree(ctx context.Context, dir string, program git.Program) (*git.Repository, error) {
	if dir == "" {
		dir = "."
	}
	repo, err := git.Open(ctx, dir, program)
	if err != nil {
		progress.VerboseReport(ctx, "%v", err)
		return nil, &notCheckout{dir: dir, err: err}
	}
	if macports.ValidatePortsTree(repo.Root, dir) == nil || branchHoldsPorts(ctx, repo) {
		return repo, nil
	}
	return nil, fmt.Errorf("%w: %s has no <category>/<port>/Portfile (select your macports-ports clone with --tree or MACPORTS_TREE)", ErrNotPortsTree, repo.Root)
}

// notCheckout is a directory outside any Git checkout, which is no ports
// tree either (errors.Is ErrNotPortsTree), so a command naming a branch
// looks for the registered one from there too.
type notCheckout struct {
	dir string
	err error
}

func (n *notCheckout) Error() string {
	return fmt.Sprintf("%s is not in a Git checkout (select one with --tree or MACPORTS_TREE)", n.dir)
}

func (n *notCheckout) Unwrap() []error { return []error{ErrNotPortsTree, n.err} }

func branchHoldsPorts(ctx context.Context, repo *git.Repository) bool {
	var names []string
	if current, err := repo.CurrentBranch(ctx); err == nil {
		names = append(names, current)
	}
	if refs, err := repo.ReadRefs(ctx, "refs/heads/"); err == nil {
		for name := range refs {
			names = append(names, strings.TrimPrefix(name, "refs/heads/"))
		}
	}
	for _, name := range names {
		if _, tree, err := repo.Branch(ctx, name); err == nil && treeHoldsPorts(ctx, repo, tree) {
			return true
		}
	}
	return false
}

func treeHoldsPorts(ctx context.Context, repo *git.Repository, tree string) bool {
	categories, err := repo.ReadTree(ctx, tree)
	if err != nil {
		return false
	}
	for _, category := range categories {
		if category.Type != "tree" || !macports.IsCategory(category.Name) {
			continue
		}
		ports, err := repo.ReadTree(ctx, category.Object)
		if err != nil {
			continue
		}
		for _, port := range ports {
			if port.Type != "tree" || strings.HasPrefix(port.Name, ".") {
				continue
			}
			files, err := repo.ReadTree(ctx, port.Object)
			if err != nil {
				continue
			}
			for _, file := range files {
				if file.Name == "Portfile" && file.Type == "blob" {
					return true
				}
			}
		}
	}
	return false
}

// UpstreamRemote finds the checkout's remote for MacPorts' repository,
// whatever it is called; nil when it has none.
func (e *Engine) UpstreamRemote(ctx context.Context) (*git.Remote, error) {
	remotes, err := e.Repo.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	for _, remote := range remotes {
		if name, err := github.RemoteRepository(remote.FetchURL); err == nil && strings.EqualFold(name, UpstreamRepository) {
			return &remote, nil
		}
	}
	return nil, nil
}

// masterRef keeps the master dockhand last fetched, which a command that
// only reads, as status, compares a branch with (lastMaster).
const masterRef = "refs/dockhand/master"

// fetchMaster freezes MacPorts' current master in the repository, and
// keeps it as the master last fetched (masterRef). Keeping it is a saving
// for status: a ref that can't be written leaves the fetch as it was.
// fetchSaid is how long fetching master goes before it's said.
var fetchSaid = 2 * time.Second

func (e *Engine) fetchMaster(ctx context.Context) (model.ObjectID, error) {
	// It can take a while, and a bump said nothing for twenty seconds
	// before "Started" (field testing, 2026-10-02); a quick one says
	// nothing, and serve's, which nobody waits on, says nothing at all.
	after := progress.After
	if serving(ctx) {
		after = progress.VerboseAfter
	}
	stop := after(ctx, fetchSaid, "Fetching master from %s", e.Upstream())
	commit, _, err := e.Repo.FetchBranch(ctx, e.Upstream(), "master")
	stop()
	if err != nil {
		return "", fmt.Errorf("fetching master from %s: %w", e.Upstream(), err)
	}
	// From the value it had: another fetch moving it meanwhile leaves the
	// one it kept, as fresh.
	if kept, err := e.Repo.ReadRef(ctx, masterRef); err == nil {
		_ = e.Repo.UpdateRefs(ctx, []git.RefChange{{Name: masterRef, Expected: kept, Desired: git.RefValue{Exists: true, Object: commit}}})
	}
	return model.ObjectID(commit), nil
}

// lastMaster is the master dockhand last fetched, as fetchMaster kept it;
// false where it has fetched none since it kept one.
func (e *Engine) lastMaster(ctx context.Context) (model.ObjectID, bool) {
	value, err := e.Repo.ReadRef(ctx, masterRef)
	if err != nil || !value.Exists {
		return "", false
	}
	return model.ObjectID(value.Object), true
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
