// Package local is the local provider (Design v3 §7): it builds a check's
// targets in a MacPorts prefix on this Mac, /opt/local or one of the
// person's own, with the guest program Tart's clones run (package guest),
// under the prefix's port-tclsh and in MacPorts CI's order.
package local

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/herbygillot/dockhand/internal/buildenv"
	"github.com/herbygillot/dockhand/internal/buildenv/guest"
	"github.com/herbygillot/dockhand/internal/buildenv/staging"
	"github.com/herbygillot/dockhand/internal/buildenv/starter"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macos"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/installation"
	"github.com/herbygillot/dockhand/internal/macports/portindex"
	"github.com/herbygillot/dockhand/internal/macports/workspace"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/procid"
	"github.com/herbygillot/dockhand/internal/subprocess"
)

// Local builds a check's targets in a MacPorts prefix on this Mac.
//
// The prefix is the person's, so the check changes it as little as it
// can: MacPorts reads the staged tree through a macports.conf of the
// check's own (PORTSRC), and the prefix's etc/macports is never written.
// It builds among whatever is active, unless the prefix is one dockhand
// may clean (Clean), makes a port snapshot before it changes anything,
// and puts the prefix back after, unless it keeps what it built (Keep, or
// check --keep). A check whose process ends first leaves its directory,
// which says the prefix is changed (Changes), and the next check there
// puts it back.
type Local struct {
	Repo *git.Repository
	// Index stages a tree's port index for a platform: the engine's.
	Index func() (portindex.Source, error)
	// Prefix is where --on local builds, /opt/local when empty.
	Prefix string
	// Keep leaves the branch's versions active after every check, as
	// check --keep does one.
	Keep bool
	// Clean are the prefixes dockhand may treat as its own: each target
	// builds with all but its dependencies deactivated, as in a clone.
	Clean []string
	// TestTimeout and BuildTimeout bound a target's tests and its build,
	// as Tart's do; Poll is how often its results are read, 10 seconds
	// when zero.
	TestTimeout  time.Duration
	BuildTimeout time.Duration
	Poll         time.Duration
	// Temp is where each check's directory is made, /var/tmp when empty:
	// MacPorts' unprivileged user reads the staged tree there, as it
	// can't in a home folder.
	Temp string
	// Env is the environment its programs run with, the command line's.
	Env []string
	// Locks is where a prefix's lock is kept, one for every dockhand
	// process on the Mac, whatever its user or database: dockhand-locks
	// in Temp when empty (own).
	Locks string
	// Proofs is the person's own directory where the probe of this Mac's
	// sudo is kept (rootproof.go); no probe is kept or read without one,
	// and no root build is stopped.
	Proofs string
	// Starter is the program the guest program is started through
	// (starter.Self, as compose gives it).
	Starter starter.Program

	workspaces workspace.Registry
	// sudo runs the guest program as root where the prefix's registry
	// isn't the person's to write; /usr/bin/sudo when nil.
	sudo []string
	// terminal is where sudo asks the person's password; /dev/tty when
	// empty.
	terminal string
	// stager replaces staging the revision in tests: it writes the guest
	// program, its input, and a tree into the check's directory.
	stager func(ctx context.Context, job buildenv.Job, input guest.Input, dir string) error
	// building guards the check directories this process is building in,
	// which Changes says are building.
	building sync.Map
}

var (
	_ buildenv.ReleaseProvider  = (*Local)(nil)
	_ buildenv.ChangingProvider = (*Local)(nil)
	_ buildenv.LinkReader       = (*Local)(nil)
)

// SnapshotSince is the MacPorts that first has port snapshot and port
// restore, which a check's put-back stands on.
const SnapshotSince = "2.9.0"

// The capabilities local has, asserted, so a signature that drifts fails
// the build rather than quietly turning one off (the docs dig's I39).
var (
	_ buildenv.Provider         = (*Local)(nil)
	_ buildenv.LinkReader       = (*Local)(nil)
	_ buildenv.ReleaseProvider  = (*Local)(nil)
	_ buildenv.ChangingProvider = (*Local)(nil)
)

func (l *Local) Name() string { return buildenv.Local }

// ReadsLinks says the guest program reads what a passed build's binaries
// link, as in a clone.
func (l *Local) ReadsLinks() bool { return true }

// localDirectory begins the name of every check's directory in Temp.
const localDirectory = "dockhand-local-"

func (l *Local) temp() string { return cmp.Or(l.Temp, "/var/tmp") }

func (l *Local) prefix() string { return cmp.Or(l.Prefix, macports.DefaultPrefix) }

// Environments is the prefix named, local:/opt/macports-test, or the
// configured one, on the platform its MacPorts reads this Mac as. A
// prefix whose MacPorts predates port snapshot is refused, saying so,
// since a check there couldn't be put back.
func (l *Local) Environments(ctx context.Context, prefix string) ([]model.Environment, error) {
	prefix = filepath.Clean(cmp.Or(prefix, l.prefix()))
	if !filepath.IsAbs(prefix) {
		return nil, fmt.Errorf("--on local:%s: the prefix must be an absolute path, such as /opt/local", prefix)
	}
	if _, err := os.Stat(filepath.Join(prefix, "bin", "port")); err != nil {
		return nil, fmt.Errorf("--on local:%s: no MacPorts installation was found here; use a prefix created by the MacPorts installer or a source installation", prefix)
	}
	facts, err := installation.Inspect(ctx, l.command, prefix)
	if err != nil {
		return nil, err
	}
	if len(facts.Problems) > 0 {
		return nil, fmt.Errorf("--on local:%s: %s", prefix, strings.Join(facts.Problems, "; "))
	}
	if !macports.BaseAtLeast(facts.Version, SnapshotSince) {
		return nil, fmt.Errorf("--on local:%s: MacPorts %s cannot restore the prefix after a check; port snapshot requires 2.9 or later. Run port selfupdate to upgrade it", prefix, facts.Version)
	}
	return []model.Environment{{Provider: buildenv.Local, Platform: facts.Platform, Prefix: prefix}}, nil
}

// command runs a program on this Mac, as installation.Inspect asks.
func (l *Local) command(ctx context.Context, input io.Reader, args ...string) ([]byte, error) {
	result, err := subprocess.Run(ctx, subprocess.Spec{Tool: filepath.Base(args[0]), Path: args[0], Args: args[1:], Env: l.Env, Stdin: input})
	return result.Output, err
}

// owner is who made a check's directory: the process, the check, and the
// prefix it builds in, which tell a directory a process left from one in
// use.
type owner struct {
	PID int `json:"pid"`
	// Start is when the process started (procid), so a PID the system
	// reused isn't taken for it; empty in a directory an older dockhand
	// made.
	Start  string `json:"start,omitempty"`
	Check  string `json:"check"`
	Prefix string `json:"prefix"`
	// Root is a build run as root under sudo, which a stop doesn't signal
	// on a Mac whose sudo hasn't passed the lifecycle design's test.
	Root bool `json:"root,omitempty"`
	// RootStop is a root build its starter was handed the root stop for,
	// its sudo handed the lock (the lifecycle design's rule 4): one an
	// older dockhand started, or the put-back, isn't stopped as one.
	RootStop bool `json:"root_stop,omitempty"`
	// InSession is a root build started in a group of its own in its
	// terminal's session, its sudo satisfied by a password typed there
	// (asRoot): its stop is proved by the probe of that launch (#332).
	InSession bool `json:"in_session,omitempty"`
}

// Execute builds the job's targets in the environment's prefix. A prefix
// an earlier check left changed is put back first. Trouble running the
// guest program is infrastructure; a target that fails to build is a
// result.
func (l *Local) Execute(ctx context.Context, job buildenv.Job, build buildenv.Build) (err error) {
	prefix := job.Environment.Prefix
	if prefix == "" {
		return buildenv.ErrDockhandFault.Because("a local environment named no prefix")
	}
	if err := os.MkdirAll(job.Directory, 0o755); err != nil {
		return err
	}
	cleanup := context.WithoutCancel(ctx)
	// One check owns the prefix from what it puts back first to its own
	// put-back: two, serve's and a person's, or two databases', each
	// snapshotted the other's half-built state (Codex's review of
	// 8e314b96, finding 1).
	letGo, err := l.own(ctx, prefix, job.Run.Name(), build)
	if err != nil {
		return err
	}
	defer letGo()
	if err := l.restoreLeft(ctx, prefix, build); err != nil {
		return err
	}
	keep := job.Plan.Keep || l.Keep
	input := guest.Input{Protocol: guest.Protocol, Prefix: prefix,
		Platform: job.Environment.Platform, Tests: cmp.Or(string(job.Plan.Tests), string(model.TestsDeclared)),
		TestTimeout: int(cmp.Or(l.TestTimeout, buildenv.DefaultTestTimeout) / time.Second), BuildTimeout: int(cmp.Or(l.BuildTimeout, buildenv.DefaultBuildTimeout) / time.Second),
		LintTimeout: int(guest.LintTimeout / time.Second), Settings: "providers.local", Targets: guest.Targets(job, build),
		Local: &guest.Local{Clean: slices.Contains(l.Clean, prefix), Keep: keep, Note: fmt.Sprintf("dockhand %s attempt %d", job.Run.Name(), job.Execution.Attempt)}}
	if !slices.ContainsFunc(input.Targets, func(t guest.Target) bool { return !t.Blocked }) {
		return nil
	}
	sudo, inSession, err := l.asRoot(ctx, prefix, build)
	if err != nil {
		return err
	}
	// A root build's first launch on this Mac probes its sudo once, for the
	// stop (the lifecycle design's rule 4), started as the build is:
	// whatever it finds, the build starts.
	if len(sudo) > 0 {
		l.proveRootOnce(ctx, sudo[:len(sudo)-1], filepath.Join(prefix, "bin", macports.TclShell), build.Progress, inSession)
	}
	build.Progress("staging the revision for " + prefix)
	dir, err := os.MkdirTemp(l.temp(), localDirectory)
	if err != nil {
		return buildenv.Infrastructure("making the check's directory: %w", err)
	}
	// MacPorts' unprivileged user reads the staged tree, and root writes
	// the program's results beside it.
	if err := os.Chmod(dir, 0o755); err != nil {
		return buildenv.Infrastructure("making the check's directory: %w", err)
	}
	l.building.Store(dir, true)
	defer l.building.Delete(dir)
	stage := l.stage
	if l.stager != nil {
		stage = l.stager
	}
	err = stage(ctx, job, input, dir)
	if err == nil {
		err = configure(dir, prefix)
	}
	if err != nil {
		os.RemoveAll(dir)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("staging the revision: %w", err)
	}
	// The guest is started through the starter, under the attempt's launch
	// lock, its directory noted first (buildenv.Build.Launch): the starter
	// holds the lock from its fork and records itself in the directory.
	var started *localRun
	note := launchNote{Directory: dir}.String()
	err = build.Launch(note, func(ctx context.Context) (string, error) {
		if err := build.Refer(dir); err != nil {
			return note, err
		}
		locks := buildenv.LaunchLocks(ctx)
		if len(locks) == 0 {
			return note, buildenv.ErrDockhandFault.Because("the guest's launch held no lock")
		}
		var err error
		if started, err = l.start(dir, prefix, job.Run.Name(), sudo, inSession, locks[0]); err != nil {
			return note, buildenv.Infrastructure("starting the guest program: %w", err)
		}
		return note, nil
	})
	if err != nil {
		os.RemoveAll(dir)
		return err
	}
	build.Progress(fmt.Sprintf("building in %s (%s)", prefix, map[bool]string{true: "as root", false: "as you"}[len(sudo) > 0]))
	follower := &guest.Follower{Prefix: prefix, Root: dir, Poll: l.Poll, Ended: func() error { return started.ended(prefix) }}
	release, _ := hostRelease(job.Environment.Platform)
	err = follower.Follow(ctx, hostGuest{}, started, job, build, release)
	select {
	case <-started.Done():
	default:
		// A run whose stop isn't seen through is left with its record
		// and its lock, and nothing is put back under it: the attempt
		// isn't known to have ended, and the cancel says so.
		if stopErr := started.Stop(cleanup, runStopBound); stopErr != nil {
			return errors.Join(err, buildenv.NeedsAttention("%v; nothing was put back in %s while it may still run", stopErr, prefix))
		}
	}
	l.settle(cleanup, follower, dir, prefix, job.Run.Name(), sudo, build)
	return err
}

// sayLeftInactive says, in one line, each port whose newer version the
// check left installed but inactive in the prefix once its put-back made
// the older active again (left), and, in a clause of its own, each it left
// installed that had no version active before (added), as the guest
// program found them, "name @version" items: port upgrade outdated passes
// over a port whose newest installed version is as new as the tree's,
// though an older one is active, so the person's own upgrades stalled
// unsaid (#350); a port new to the prefix stalls none, but stays there
// (#351). Nothing where none was left.
func (l *Local) sayLeftInactive(prefix, left, added string, sudo []string, build buildenv.Build) {
	left, added = strings.TrimSpace(left), strings.TrimSpace(added)
	if left == "" && added == "" {
		return
	}
	asRoot := ""
	if len(sudo) > 0 {
		asRoot = "sudo "
	}
	var said string
	if left != "" {
		first, _, _ := strings.Cut(left, ", ")
		said = fmt.Sprintf("Left installed but inactive in %s, newer than what is active: %s. port upgrade outdated passes these over until each is activated (%sport activate %s) or removed (%sport reclaim)", prefix, left, asRoot, first, asRoot)
	}
	if added != "" {
		first, _, more := strings.Cut(added, ", ")
		removes := fmt.Sprintf("%sport uninstall %s removes it, as does %sport reclaim", asRoot, first, asRoot)
		if more {
			removes = fmt.Sprintf("%sport uninstall %s removes one, and %sport reclaim all of them", asRoot, first, asRoot)
		}
		if said == "" {
			said = fmt.Sprintf("Left installed in %s, with no version active before: %s (%s)", prefix, added, removes)
		} else {
			said += fmt.Sprintf(". Also left installed, with no version active before: %s (%s)", added, removes)
		}
	}
	build.Progress(said)
}

// hostRelease is the macOS release a local environment's platform is.
func hostRelease(platform model.Platform) (macos.Release, error) {
	return macos.ReleaseForDarwinText(platform.Version)
}

// settle says how the check left the prefix, from what the guest program
// wrote last, and removes the check's directory where nothing is left to
// put back. A prefix the program didn't put back, as when its check was
// stopped, is put back now; one that can't be is said, with how.
func (l *Local) settle(ctx context.Context, follower *guest.Follower, dir, prefix, check string, sudo []string, build buildenv.Build) {
	results, err := follower.Read(ctx, hostGuest{})
	snapshot := results.Environment["snapshot"]
	restored := results.Environment["restored"]
	switch {
	case err != nil:
		// An unreadable record says nothing of whether the prefix was
		// changed, so it stays, and the next check here waits on it: it
		// was removed as one that changed nothing, the prefix's only
		// record with it (Codex's sixth review, #69).
		build.Progress(unreadableWords(check, prefix, dir, err))
	case snapshot == "":
		// Nothing was changed before the program stopped: its snapshot
		// comes before anything does.
		remove(dir, build)
	case restored == "yes":
		remove(dir, build)
		l.sayLeftInactive(prefix, results.Environment["left_inactive"], results.Environment["left_added"], sudo, build)
	case restored == "kept":
		// Its directory stays, marked kept, for dockhand undo's put-back,
		// which the next check leaves to it.
		build.Progress(fmt.Sprintf("kept the branch's versions active in %s; dockhand undo %s puts it back as it was", prefix, check))
	case restored == "":
		restoring, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		// A long build outlasts the sudo it was given at the start, five
		// minutes by default: root is asked again, on the terminal where
		// there is one, as at the start.
		if len(sudo) > 0 {
			if again, _, err := l.asRoot(restoring, prefix, build); err == nil {
				sudo = again
			}
		}
		if err := l.restore(restoring, dir, prefix, check, sudo); err != nil {
			build.Progress(fmt.Sprintf("could not restore %s: %v. Run dockhand undo %s to retry; the next check in this prefix also retries restoration. %s", prefix, err, check, l.byHand(dir, check, snapshot)))
			return
		}
		// What the put-back left is read before its directory goes: read
		// after, it was never said (Codex's review of the rc2 fixes found
		// this path untested).
		again, readErr := follower.Read(ctx, hostGuest{})
		remove(dir, build)
		build.Progress("put " + prefix + " back as it was")
		if readErr == nil {
			l.sayLeftInactive(prefix, again.Environment["left_inactive"], again.Environment["left_added"], sudo, build)
		}
	default:
		build.Progress(fmt.Sprintf("could not restore %s: %s. Run dockhand undo %s to retry; the next check in this prefix also retries restoration. %s", prefix, strings.TrimPrefix(restored, "no: "), check, l.byHand(dir, check, snapshot)))
	}
}

// byHand is how a prefix is put back where dockhand's own put-back can't
// run: MacPorts' port restore brings back the ports requested before and
// what they need, not the active set, so the rest active before are
// activated from the check's record (G2's rerun on rc8, 2026-10-29).
func (l *Local) byHand(dir, check, snapshot string) string {
	words := fmt.Sprintf("If dockhand cannot restore the prefix, sudo port restore --snapshot-id %s restores the ports requested before %s and their dependencies", snapshot, check)
	before, err := os.ReadFile(filepath.Join(dir, "before.txt"))
	if err != nil {
		return words
	}
	var activate []string
	previous := activePortVersions(before)
	for _, name := range slices.Sorted(maps.Keys(previous)) {
		activate = append(activate, name+" "+previous[name])
	}
	if len(activate) == 0 {
		return words
	}
	return words + ". To restore the other ports that were active, run sudo port activate " + strings.Join(activate, " ")
}

// remove removes a check's directory, saying where it can't, as where
// its guest program, root, left what dockhand, as the person, can't
// remove (G4 on rc8, 2026-10-29).
func remove(dir string, build buildenv.Build) {
	if err := os.RemoveAll(dir); err != nil {
		build.Progress(fmt.Sprintf("%s couldn't be removed: %v; sudo rm -rf %s removes it", dir, err, dir))
	}
}

// stage packs the revision's tree, its port index, and the guest program
// and its input, and unpacks them in the check's directory.
func (l *Local) stage(ctx context.Context, job buildenv.Job, input guest.Input, dir string) error {
	if l.Index == nil {
		return errors.New("no port index source")
	}
	index, err := l.Index()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(input, "", "  ")
	if err != nil {
		return err
	}
	var rest []model.Target
	for _, target := range job.Targets[1:] {
		rest = append(rest, target.Target)
	}
	archive := filepath.Join(job.Directory, buildenv.StagedTree)
	defer os.Remove(archive)
	payload := map[string][]byte{"guest.tcl": guest.Program, "input.json": data}
	if err := staging.Archive(ctx, l.Repo, &l.workspaces, staging.Request{Source: job.Revision.Source, Target: job.Targets[0].Target, AdditionalTargets: rest,
		Platform: job.Environment.Platform, Index: index}, archive, payload, nil); err != nil {
		return err
	}
	if _, err := subprocess.Run(ctx, subprocess.Spec{Tool: "tar", Path: "/usr/bin/tar", Args: []string{"xf", archive, "-C", dir}, Env: l.Env, Combined: true}); err != nil {
		return fmt.Errorf("unpacking the staged tree: %w", err)
	}
	return nil
}

// configure writes the macports.conf MacPorts reads the staged tree
// through, which PORTSRC names, read after the prefix's own so it wins:
// its sources_conf names the staged tree first, then the prefix's own
// sources, with their default, so MacPorts finds the branch's ports
// before anything else, and the prefix's own files stay as they are.
func configure(dir, prefix string) error {
	sources := "file://" + filepath.Join(dir, "ports") + " [nosync]\n"
	if theirs, err := os.ReadFile(sourcesConf(prefix)); err == nil {
		sources += string(theirs)
	}
	if err := os.WriteFile(filepath.Join(dir, "sources.conf"), []byte(sources), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "macports.conf"), []byte("sources_conf "+filepath.Join(dir, "sources.conf")+"\n"), 0o644)
}

// sourcesConf is the sources.conf a prefix's macports.conf names, its
// etc/macports/sources.conf where it names none.
func sourcesConf(prefix string) string {
	conf := filepath.Join(prefix, "etc", "macports", "macports.conf")
	if data, err := os.ReadFile(conf); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "sources_conf" {
				return fields[1]
			}
		}
	}
	return filepath.Join(prefix, "etc", "macports", "sources.conf")
}

// asRoot is how the guest program runs in the prefix: as the person,
// where they can write its registry, as a prefix MacPorts' source install
// made without root is; otherwise under sudo, which asks for their
// password once, where it must. Without a terminal to ask on, as under
// serve, it's refused unless sudo runs the prefix's port-tclsh asking no
// password, which it's asked of that command, the one every root step
// runs (start), saying the one sudoers line that lets it.
//
// inSession says sudo was satisfied by a password, typed on this terminal
// now or remembered from earlier in it, where no sudoers line spares one:
// a sudo that keeps the password for the terminal's session refuses sudo
// -n from any other, so the build is started in this session (start,
// starter.Spec.Group), where a session of its own was refused (#332). The
// first probe asks with -k, which leaves a remembered password unused for
// that one command without forgetting it, so it passes only where the
// sudoers line asks none.
func (l *Local) asRoot(ctx context.Context, prefix string, build buildenv.Build) (sudo []string, inSession bool, err error) {
	if syscall.Access(filepath.Join(prefix, "var", "macports", "registry"), 2) == nil {
		return nil, false, nil
	}
	sudo = l.sudoCommand()
	// An empty script: the interpreter as root, asked to do nothing.
	tclsh := filepath.Join(prefix, "bin", macports.TclShell)
	if _, err := subprocess.Run(ctx, subprocess.Spec{Tool: "sudo", Path: sudo[0], Args: append(slices.Clone(sudo[1:]), "-n", "-k", tclsh, os.DevNull), Env: l.Env}); err == nil {
		return append(slices.Clone(sudo), "-n"), false, nil
	}
	tty, err := os.OpenFile(cmp.Or(l.terminal, "/dev/tty"), os.O_RDWR, 0)
	if err != nil {
		return nil, false, buildenv.NeedsAttention("%s's registry is root's, and sudo asks for a password, which this process has no terminal to ask on. This sudoers line, added with visudo, lets it: %s. It's root for anything a Portfile does, as a rule for port is, and no narrower: port-tclsh runs whatever script it's given, from a directory you can write. A prefix MacPorts installed without root needs no sudo, at the cost of MacPorts' binary archives", prefix, l.sudoersRule(tclsh, false))
	}
	defer tty.Close()
	build.Progress(fmt.Sprintf("%s's registry is root's: MacPorts builds there as root, so sudo asks for your password", prefix))
	// sudo asks on the terminal itself; what it says of a refusal goes to
	// standard error, which the person sees and the refusal reads.
	result, err := subprocess.Run(ctx, subprocess.Spec{Tool: "sudo", Path: sudo[0], Args: append(slices.Clone(sudo[1:]), "-v"), Env: l.Env,
		Stdin: tty, Stdout: tty, StdoutOnly: true, Stderr: tty})
	if err != nil && sudoRefused(result.Stderr) {
		return nil, false, buildenv.NeedsAttention("%s may not use sudo on this Mac, and %s's registry is root's, so MacPorts builds there as root. A sudoers rule for the prefix's port-tclsh is enough, added with visudo, one asking a password included, since a check run here has a terminal to ask on: %s. serve, which has none, needs the rule to ask no password: %s", l.username(), prefix, l.sudoersRule(tclsh, true), l.sudoersRule(tclsh, false))
	}
	if err != nil {
		return nil, false, buildenv.NeedsAttention("sudo didn't let the build run as root in %s: %v", prefix, err)
	}
	return append(slices.Clone(sudo), "-n"), true, nil
}

// sudoRefused says whether sudo refused the person outright, whatever
// their password, rather than the password being wrong: sudo's "Sorry,
// user <name> may not run sudo on <host>.", its words for a user no
// sudoers rule names. Where sudo says it otherwise, as in another
// language, the refusal is the plain one.
func sudoRefused(stderr []byte) bool {
	return bytes.Contains(stderr, []byte(" may not run sudo on "))
}

// sudoersRule is the sudoers rule that lets the person run the prefix's
// port-tclsh as root, asking their password where password is true; the
// one asking none lets serve, with no terminal, check in a prefix whose
// registry is root's. dockhand never writes sudoers itself.
func (l *Local) sudoersRule(tclsh string, password bool) string {
	if password {
		return fmt.Sprintf("%s ALL=(root) %s", l.username(), tclsh)
	}
	return fmt.Sprintf("%s ALL=(root) NOPASSWD: %s", l.username(), tclsh)
}

// username is the person a sudoers rule names: USER in the command
// line's environment, or the process's user.
func (l *Local) username() string {
	name := ""
	for _, variable := range l.Env {
		if value, ok := strings.CutPrefix(variable, "USER="); ok {
			name = value
		}
	}
	if name == "" {
		if current, err := user.Current(); err == nil {
			name = current.Username
		}
	}
	return cmp.Or(name, "<you>")
}

// launchNote is what an attempt notes before it starts the guest, in the
// form Stop reads (model.GuestExecution.Launch): the check's directory.
type launchNote struct {
	Directory string `json:"directory"`
}

func (n launchNote) String() string {
	data, _ := json.Marshal(n)
	return string(data)
}

// start runs the guest program in the check's directory under the
// prefix's port-tclsh, with MacPorts reading the check's macports.conf,
// as root where sudo is given, its output in runner.log, through the
// starter (starter.Start): it leads a session of its own, or, where
// inSession, a group of its own in this terminal's session, which its
// sudo's password is kept for (asRoot), so a terminal's interrupt reaches
// dockhand, which stops it, and it holds the attempt's launch lock, lock,
// for as long as it lives.
func (l *Local) start(dir, prefix, check string, sudo []string, inSession bool, lock *os.File) (*localRun, error) {
	self, _ := procid.Self()
	owned, err := json.Marshal(owner{PID: os.Getpid(), Start: self.Start, Check: check, Prefix: prefix, Root: len(sudo) > 0, RootStop: len(sudo) > 0, InSession: inSession})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "owner.json"), owned, 0o644); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(filepath.Join(dir, "runner.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	// One command, the prefix's port-tclsh, which one sudoers line names;
	// the program sets MacPorts' PORTSRC and PATH from its directory.
	args := append(slices.Clone(sudo), filepath.Join(prefix, "bin", macports.TclShell), filepath.Join(dir, "guest.tcl"), dir)
	// A root build's guest is handed the attempt's lock through its sudo as
	// its standard input, and given the lock's path to check that it was
	// (the lifecycle design's rule 4).
	if len(sudo) > 0 {
		args = append(args, lock.Name())
	}
	spec := starter.Spec{Program: l.Starter, Directory: dir, Signal: syscall.SIGTERM, Grace: stopGrace, Lock: lock,
		Command: args, StdinLock: len(sudo) > 0, Group: inSession, Env: l.Env, Stdout: log, Stderr: log}
	if len(sudo) > 0 {
		// The root stop: the same program, as root, only to stop.
		spec.RootStop = append(slices.Clone(sudo), filepath.Join(prefix, "bin", macports.TclShell), filepath.Join(dir, "guest.tcl"))
	}
	started, err := starter.Start(spec)
	if err != nil {
		log.Close()
		return nil, err
	}
	run := &localRun{done: make(chan struct{}), starter: started, lock: lock.Name(), dir: dir, root: len(sudo) > 0}
	go func() {
		defer log.Close()
		defer close(run.done)
		run.err = started.Wait()
	}()
	return run, nil
}

// stopGrace is how long a stopped guest program's group has, after its
// stop, before its starter kills what still runs.
const stopGrace = 30 * time.Second

// restore puts back the prefix a check's directory says was changed, with
// the guest program run to do only that, by the check that changed it.
func (l *Local) restore(ctx context.Context, dir, prefix, check string, sudo []string) error {
	path := filepath.Join(dir, "input.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var input guest.Input
	if err := json.Unmarshal(data, &input); err != nil || input.Local == nil {
		return fmt.Errorf("the check's input couldn't be read: %v", err)
	}
	input.Local.Restore = true
	if data, err = json.MarshalIndent(input, "", "  "); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return err
	}
	// The put-back builds nothing and launches nothing a stop must find:
	// it runs here, in a group of its own, its record the check's
	// directory's results, and not through the starter, whose record is
	// the build's. The directory says this process is the one in it.
	self, _ := procid.Self()
	if owned, err := json.Marshal(owner{PID: os.Getpid(), Start: self.Start, Check: check, Prefix: prefix, Root: len(sudo) > 0}); err == nil {
		if err := os.WriteFile(filepath.Join(dir, "owner.json"), owned, 0o644); err != nil {
			return err
		}
	}
	log, err := os.OpenFile(filepath.Join(dir, "runner.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	args := append(slices.Clone(sudo), filepath.Join(prefix, "bin", macports.TclShell), filepath.Join(dir, "guest.tcl"), dir)
	_, runErr := subprocess.Run(ctx, subprocess.Spec{Tool: macports.TclShell, Command: "guest", Path: args[0], Args: args[1:], Env: l.Env, Stdout: log, StdoutOnly: true, Combined: true, Group: true,
		WaitDelay: 30 * time.Second})
	log.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = runErr
	results, err := (&guest.Follower{Root: dir}).Read(ctx, hostGuest{})
	if err != nil {
		return err
	}
	if results.State != "finished" || results.Environment["restored"] != "yes" {
		return errors.New(cmp.Or(results.Detail, "the guest program didn't say it put the prefix back"))
	}
	return nil
}

// left are the check directories in Temp no live process is building in,
// with who made each, its snapshot where it made one, and whether it put
// its prefix back.
type leftDirectory struct {
	dir      string
	owner    owner
	snapshot string
	restored bool
	// kept is a check that kept its versions active, check --keep's,
	// whose directory stays for dockhand undo.
	kept bool
	// unreadable is why its record of how it left the prefix couldn't be
	// read, which says nothing of whether it changed it.
	unreadable error
}

// unreadableWords say a check whose record of how it left a prefix can't
// be read, and how the prefix is looked at by hand.
func unreadableWords(check, prefix, dir string, err error) string {
	return fmt.Sprintf("could not read %s's restoration record for %s (%v). The prefix may still contain changes from that check. Compare its active ports with %s, restore any differences, then remove %s", check, prefix, err, filepath.Join(dir, "before.txt"), dir)
}

// awaitOrphans waits for the guest programs a crashed dockhand left
// building in the prefix: one runs under sudo in a process group of its
// own and outlives its dockhand, whose lock died with it, and the next
// check, taking the lock, snapshotted and built beside it (the
// architecture thread's finding on rc7). Once each ends, its directory is
// an ordinary leftover. A directory whose dockhand runs still is that
// dockhand's, which the lock waits on already.
func (l *Local) awaitOrphans(ctx context.Context, prefix string, build buildenv.Build) error {
	said := map[string]bool{}
	for {
		orphans := l.orphans(prefix)
		if len(orphans) == 0 {
			return nil
		}
		for _, orphan := range orphans {
			if !said[orphan.dir] {
				said[orphan.dir] = true
				process := "build process"
				if orphan.program > 0 {
					process = fmt.Sprintf("build process (pid %d)", orphan.program)
				}
				build.Progress(fmt.Sprintf("waiting for %s's %s to finish in %s; it outlived the dockhand process that started it", orphan.owner.Check, process, prefix))
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cmp.Or(l.Poll, 10*time.Second)):
		}
	}
}

// orphan is a check's directory whose dockhand ended while its guest
// program, program, runs still.
type orphan struct {
	dir     string
	owner   owner
	program int
}

// orphans are the prefix's check directories whose dockhand ended and
// whose guest program runs still.
func (l *Local) orphans(prefix string) []orphan {
	var found []orphan
	for _, dir := range l.checkDirectories() {
		if _, ours := l.building.Load(dir); ours {
			continue
		}
		var made owner
		data, err := readYours(filepath.Join(dir, "owner.json"))
		if err != nil || json.Unmarshal(data, &made) != nil || made.Prefix != prefix || running(made.PID, made.Start) {
			continue
		}
		// A starter that holds its lock is building, its dockhand gone,
		// from the moment it was forked: before its program's results carry
		// a PID, where a directory nobody seemed to build in was removed.
		// Its starter's PID where it has recorded itself, else none yet.
		if starter.Building(context.Background(), dir) {
			record, _, _ := starter.ReadRecord(dir)
			found = append(found, orphan{dir: dir, owner: made, program: record.PID})
			continue
		}
		results, _ := (&guest.Follower{Root: dir}).Read(context.Background(), hostGuest{})
		if program, _ := strconv.Atoi(results.Environment["pid"]); alive(program) {
			found = append(found, orphan{dir: dir, owner: made, program: program})
		}
	}
	return found
}

func (l *Local) left() []leftDirectory {
	var found []leftDirectory
	for _, dir := range l.checkDirectories() {
		if _, ours := l.building.Load(dir); ours {
			continue
		}
		var left leftDirectory
		left.dir = dir
		data, err := readYours(filepath.Join(dir, "owner.json"))
		if err != nil || json.Unmarshal(data, &left.owner) != nil {
			continue
		}
		results, err := (&guest.Follower{Root: dir}).Read(context.Background(), hostGuest{})
		if building(dir, left.owner, results) {
			continue
		}
		if err != nil {
			left.unreadable = err
		} else {
			left.snapshot = results.Environment["snapshot"]
			left.restored = results.Environment["restored"] == "yes"
			left.kept = results.Environment["restored"] == "kept"
		}
		found = append(found, left)
	}
	return found
}

// building says whether a check's directory is still being built in: by
// the dockhand that made it, by its starter, which holds the attempt's
// launch lock from its fork, or by a guest program a dockhand from before
// the starter left, which goes on where dockhand ended first.
func building(dir string, made owner, results guest.Results) bool {
	program, _ := strconv.Atoi(results.Environment["pid"])
	return running(made.PID, made.Start) || starter.Building(context.Background(), dir) || alive(program)
}

// running reports whether the process a record names runs still: by its
// PID and start time where the record has one, so a reused PID isn't it,
// else by its PID alone.
func running(pid int, start string) bool {
	if start == "" {
		return alive(pid)
	}
	ok, err := procid.System{}.Alive(procid.Process{PID: pid, Start: start})
	return ok || err != nil && alive(pid)
}

// alive says whether a process is running.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// restoreLeft puts back the prefix a check left changed when its process
// ended first, before a check builds there again, and removes what checks
// left that changed nothing. One that can't be put back stops the check,
// saying how.
func (l *Local) restoreLeft(ctx context.Context, prefix string, build buildenv.Build) error {
	if err := l.awaitOrphans(ctx, prefix, build); err != nil {
		return err
	}
	for _, left := range l.left() {
		if left.kept {
			continue
		}
		if left.unreadable != nil {
			if left.owner.Prefix == prefix {
				return buildenv.NeedsAttention("%s", unreadableWords(left.owner.Check, prefix, left.dir, left.unreadable))
			}
			continue
		}
		if left.snapshot == "" || left.restored {
			remove(left.dir, build)
			continue
		}
		if left.owner.Prefix != prefix {
			continue
		}
		sudo, _, err := l.asRoot(ctx, prefix, build)
		if err != nil {
			return err
		}
		build.Progress(fmt.Sprintf("restoring %s after an earlier check ended without restoring it", prefix))
		if err := l.restore(ctx, left.dir, prefix, left.owner.Check, sudo); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return buildenv.NeedsAttention("%s couldn't be put back as it was before %s: %v; dockhand undo %s tries again. %s", prefix, left.owner.Check, err, left.owner.Check, l.byHand(left.dir, left.owner.Check, left.snapshot))
		}
		remove(left.dir, build)
	}
	return nil
}

// Changes are the prefixes checks are building in now, and those checks
// left changed when their process ended first, each with how to put it
// back (buildenv.ChangingProvider). One the person has put back already,
// its active ports as they were before the check, is forgotten.
func (l *Local) Changes(ctx context.Context) ([]buildenv.Change, error) {
	var changes []buildenv.Change
	for _, dir := range l.checkDirectories() {
		var made owner
		data, err := readYours(filepath.Join(dir, "owner.json"))
		if err != nil || json.Unmarshal(data, &made) != nil {
			continue
		}
		results, err := (&guest.Follower{Root: dir}).Read(ctx, hostGuest{})
		if err != nil && !building(dir, made, results) {
			changes = append(changes, buildenv.Change{Check: made.Check, Place: made.Prefix, Remedy: unreadableWords(made.Check, made.Prefix, dir, err)})
			continue
		}
		if err != nil || results.Environment["snapshot"] == "" || results.Environment["restored"] == "yes" {
			continue
		}
		if results.Environment["restored"] == "kept" {
			changes = append(changes, buildenv.Change{Check: made.Check, Place: made.Prefix, Kept: true, Remedy: "dockhand undo " + made.Check})
			continue
		}
		if _, ours := l.building.Load(dir); ours || building(dir, made, results) {
			changes = append(changes, buildenv.Change{Check: made.Check, Place: made.Prefix, Building: true, Holder: l.holder(made.Prefix)})
			continue
		}
		if l.putBackAlready(ctx, dir, made.Prefix) {
			os.RemoveAll(dir)
			continue
		}
		changes = append(changes, buildenv.Change{Check: made.Check, Place: made.Prefix, Remedy: "dockhand undo " + made.Check})
	}
	return changes, nil
}

// PutBack puts back the prefix a check kept, or left changed when its
// process ended first, as dockhand undo check-N asks: the check's own
// put-back, exact, run by its guest program from its record, where port
// restore brings back requested ports alone (G2's rerun on rc8). It takes
// the prefix as a check does, and says false where the check left nothing
// here to put back (buildenv.PuttingBackProvider).
func (l *Local) PutBack(ctx context.Context, check string, progress func(string)) (string, bool, error) {
	build := saying{say: progress}
	selected := l.selectPutBack(check)
	if selected.building != nil {
		return selected.place, true, fmt.Errorf("%s is building in %s now, and puts it back when it ends; dockhand cancel %s stops it, putting it back", check, selected.place, check)
	}
	if selected.left == nil {
		return "", false, nil
	}
	left, prefix := selected.left, selected.place
	if left.unreadable != nil {
		return prefix, true, buildenv.NeedsAttention("%s", unreadableWords(check, prefix, left.dir, left.unreadable))
	}
	letGo, err := l.own(ctx, prefix, check, build)
	if err != nil {
		return prefix, true, err
	}
	defer letGo()
	sudo, _, err := l.asRoot(ctx, prefix, build)
	if err != nil {
		return prefix, true, err
	}
	build.Progress(fmt.Sprintf("putting %s back as it was before %s", prefix, check))
	if err := l.restore(ctx, left.dir, prefix, check, sudo); err != nil {
		if ctx.Err() != nil {
			return prefix, true, ctx.Err()
		}
		return prefix, true, buildenv.NeedsAttention("%s couldn't be put back as it was before %s: %v. %s", prefix, check, err, l.byHand(left.dir, check, left.snapshot))
	}
	remove(left.dir, build)
	return prefix, true, nil
}

type putBackSelection struct {
	place    string
	building *buildenv.Change
	left     *leftDirectory
}

// selectPutBack is the read-only choice shared by putting a check back and
// its plan, including an active build and an unreadable restoration record.
func (l *Local) selectPutBack(check string) putBackSelection {
	if place, ok := l.buildingCheck(check); ok {
		change := buildenv.Change{Check: check, Place: place, Building: true}
		return putBackSelection{place: place, building: &change}
	}
	for _, left := range l.left() {
		if left.owner.Check != check {
			continue
		}
		if left.unreadable != nil {
			return putBackSelection{place: left.owner.Prefix, left: &left}
		}
		if left.snapshot != "" && !left.restored {
			return putBackSelection{place: left.owner.Prefix, left: &left}
		}
	}
	return putBackSelection{}
}

// buildingCheck reads whether this check is still running without using
// Changes, which may remove a leftover the person already restored.
func (l *Local) buildingCheck(check string) (string, bool) {
	for _, dir := range l.checkDirectories() {
		data, err := readYours(filepath.Join(dir, "owner.json"))
		var made owner
		if err != nil || json.Unmarshal(data, &made) != nil || made.Check != check {
			continue
		}
		if _, ours := l.building.Load(dir); ours {
			return made.Prefix, true
		}
		results, readErr := (&guest.Follower{Root: dir}).Read(context.Background(), hostGuest{})
		if building(dir, made, results) && (readErr != nil || results.Environment["snapshot"] != "" && results.Environment["restored"] != "yes" && results.Environment["restored"] != "kept") {
			return made.Prefix, true
		}
	}
	return "", false
}

// PlanPutBack reads the before snapshot and currently active versions for
// a check without locking or changing the prefix.
func (l *Local) PlanPutBack(ctx context.Context, check string) (buildenv.PutBackPlan, bool, error) {
	selected := l.selectPutBack(check)
	if selected.building != nil {
		return buildenv.PutBackPlan{}, true, fmt.Errorf("%s is building in %s now, and puts it back when it ends; dockhand cancel %s stops it, putting it back", check, selected.place, check)
	}
	if selected.left == nil {
		return buildenv.PutBackPlan{}, false, nil
	}
	left := selected.left
	if left.unreadable != nil {
		return buildenv.PutBackPlan{}, true, buildenv.NeedsAttention("%s", unreadableWords(check, left.owner.Prefix, left.dir, left.unreadable))
	}
	before, err := os.ReadFile(filepath.Join(left.dir, "before.txt"))
	if err != nil {
		return buildenv.PutBackPlan{}, true, err
	}
	active, err := l.command(ctx, nil, filepath.Join(left.owner.Prefix, "bin", "port"), "-q", "installed", "active")
	if err != nil {
		return buildenv.PutBackPlan{}, true, err
	}
	previous, current := activePortVersions(before), activePortVersions(active)
	ports := slices.Sorted(maps.Keys(previous))
	for port := range current {
		if !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	plan := buildenv.PutBackPlan{Place: left.owner.Prefix, Snapshot: left.snapshot}
	for _, port := range ports {
		if previous[port] != current[port] {
			plan.Changes = append(plan.Changes, buildenv.PutBackChange{Port: port, Current: strings.TrimPrefix(current[port], "@"), Previous: strings.TrimPrefix(previous[port], "@")})
		}
	}
	return plan, true, nil
}

var _ buildenv.PutBackPlanner = (*Local)(nil)

// saying is a put-back's progress, as a check's build says it: the prefix
// waited for and root asked for are all a put-back says, and none of a
// build's other methods is called.
type saying struct {
	buildenv.Build
	say func(string)
}

func (s saying) Progress(message string) { s.say(message) }

// putBackAlready says whether a prefix's active ports are those a check's
// directory says were active before it, as after the person's own port
// restore.
func (l *Local) putBackAlready(ctx context.Context, dir, prefix string) bool {
	before, err := os.ReadFile(filepath.Join(dir, "before.txt"))
	if err != nil {
		return false
	}
	now, err := l.command(ctx, nil, filepath.Join(prefix, "bin", "port"), "-q", "installed", "active")
	return err == nil && maps.Equal(activePortVersions(before), activePortVersions(now))
}

// Installed are a prefix's active ports, as port -q installed active says
// them, and the global variants its variants.conf sets, the person's own,
// for a check's estimate (buildenv.InstalledProvider).
func (l *Local) Installed(ctx context.Context, environment model.Environment) (active, variants []string, err error) {
	prefix := cmp.Or(environment.Prefix, l.prefix())
	listing, err := l.command(ctx, nil, filepath.Join(prefix, "bin", "port"), "-q", "installed", "active")
	if err != nil {
		return nil, nil, err
	}
	active = slices.Sorted(maps.Keys(activePortVersions(listing)))
	// A variants.conf that can't be read sets none.
	if conf, err := os.ReadFile(filepath.Join(prefix, "etc", "macports", "variants.conf")); err == nil {
		for _, line := range strings.Split(string(conf), "\n") {
			if comment := strings.IndexByte(line, '#'); comment >= 0 {
				line = line[:comment]
			}
			for _, word := range strings.Fields(line) {
				if strings.HasPrefix(word, "+") || strings.HasPrefix(word, "-") {
					variants = append(variants, word)
				}
			}
		}
	}
	return active, variants, nil
}

var _ buildenv.InstalledProvider = (*Local)(nil)

// activePortVersions reads a version only from a three-field active line:
// malformed lines have no version safe to pass to port activate.
func activePortVersions(listing []byte) map[string]string {
	active := map[string]string{}
	for _, line := range installation.ActivePorts(listing) {
		fields := strings.Fields(line)
		if len(fields) == 3 {
			active[fields[0]] = fields[1]
		}
	}
	return active
}

// localRun is the guest program running on this Mac, through its starter.
type localRun struct {
	done    chan struct{}
	err     error
	starter *exec.Cmd
	// lock is the attempt's launch lock's path, which the starter holds
	// for as long as it lives.
	lock string
	// dir is the attempt's directory, where the starter records how its
	// child ended, and root says its child is a sudo.
	dir  string
	root bool
	// stopped is dockhand's own Stop, whose signal is its own.
	stopped atomic.Bool
}

// ended is why the guest program's process ended short of its results,
// where it isn't tried again; nil for an end another attempt may meet
// differently, or dockhand's own stop. The starter, which waited for its
// child, owns how it ended (starter.End), and dockhand's wait on the
// starter answers only where it wrote nothing, as when it was killed
// itself (architecture's ruling on rc3's G9, 2026-12-03):
//   - a signal dockhand didn't send, as kill -9 of the guest's group, or
//     of the sudo or the starter: someone's choice, which another attempt
//     would only meet again (rc7's G9 on the M1, 2026-11-02);
//   - a sudo that ended with 128 and SIGKILL's or SIGTERM's number, as one
//     in a terminal's session says its command's kill, read as the kill;
//   - a stop asked of the starter by another dockhand: its own;
//   - any other end of a root build, a status with no cause dockhand can
//     name: root is tried again only for a cause known to be the
//     environment's, so it isn't;
//   - any other end as the person, as a crash: tried again.
func (r *localRun) ended(prefix string) error {
	if r.stopped.Load() {
		return nil
	}
	end, found, err := starter.ReadEnd(r.dir)
	switch {
	case err != nil:
		// A record that can't be read isn't none: the wait on the starter
		// can't tell its own signal from another's, so it isn't asked.
	case found && end.Stopped:
		return buildenv.NotTriedAgain("the guest program in %s was stopped by its starter, which another dockhand asked to stop it; no other attempt was made", prefix)
	case found && end.Signal != 0:
		return killedOutside(prefix, fmt.Sprintf("signal: %v", syscall.Signal(end.Signal)))
	case found && r.root && (end.Exit == 128+int(syscall.SIGKILL) || end.Exit == 128+int(syscall.SIGTERM)):
		return killedOutside(prefix, fmt.Sprintf("its sudo exited with status %d, as for signal: %v", end.Exit, syscall.Signal(end.Exit-128)))
	}
	var exit *exec.ExitError
	if !found && err == nil && errors.As(r.err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return killedOutside(prefix, exit.String())
		}
	}
	if !r.root {
		return nil
	}
	// A starter that couldn't record itself started nothing, as where
	// its directory can't be written: the environment's, tried again.
	if log, readErr := os.ReadFile(filepath.Join(r.dir, "runner.log")); !found && readErr == nil {
		if _, unrecorded := starter.Unrecorded(r.err, log); unrecorded {
			return nil
		}
	}
	how := "its starter recorded no end"
	switch {
	case found:
		how = fmt.Sprintf("its sudo exited with status %d", end.Exit)
	case err != nil:
		how = err.Error()
	case r.err != nil:
		how = fmt.Sprintf("its starter recorded no end, and ended with %v", r.err)
	}
	return buildenv.NotTriedAgain("the guest program in %s ran as root and ended before it finished, with no cause dockhand can name (%s); as root, no other attempt is made without one, and dockhand check runs it again", prefix, how)
}

// killedOutside is a guest program killed by a signal dockhand didn't
// send, how saying how that was seen.
func killedOutside(prefix, how string) error {
	return buildenv.NotTriedAgain("the guest program in %s was killed by a signal dockhand didn't send (%s); a kill is someone's choice, so no other attempt was made, and dockhand check runs it again", prefix, how)
}

func (r *localRun) Done() <-chan struct{} { return r.done }
func (r *localRun) Err() error            { return r.err }

// Stop asks the starter to stop the program, which sends its whole group
// SIGTERM, port's builds among it, and kills what still runs after its
// grace; under sudo, sudo passes the signal to the program. Stop waits for
// the starter to end, for ctx, or for within: a starter that hasn't ended
// by then isn't known to have, and is said with its PID and the lock it
// holds, the stop's "not known", where it waited for ever unsaid (the M1's
// gate, 2026-11-26). The starter is left as it is: its record is what a
// later stop reads.
func (r *localRun) Stop(ctx context.Context, within time.Duration) error {
	r.stopped.Store(true)
	_ = r.starter.Process.Signal(syscall.SIGTERM)
	var bound <-chan time.Time
	if within > 0 {
		timer := time.NewTimer(within)
		defer timer.Stop()
		bound = timer.C
	}
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-bound:
		return fmt.Errorf("the guest program's starter, PID %d, didn't end within %s of its stop, and still holds the attempt's launch lock %s, so its stop isn't known", r.starter.Process.Pid, within, r.lock)
	}
}

// runStopBound is how long Execute waits for a run it stops to end: past
// the starter's own grace, twice over for a root build's, whose sudo and
// then guest each have it.
const runStopBound = 2*stopGrace + 30*time.Second

// hostGuest is the guest program's directory on this Mac, as follow reads
// a clone's: its files are read as they are, since root writes them
// readable to all.
type hostGuest struct{}

func (hostGuest) Command(context.Context, io.Reader, ...string) ([]byte, error) {
	return nil, errors.New("a local check runs no commands through its guest")
}

func (hostGuest) Attach(context.Context, io.Reader, io.Writer, bool, string, ...string) (int, error) {
	return 0, errors.New("a local check has no guest to attach to")
}

func (hostGuest) Upload(context.Context, string, string, bool) error {
	return errors.New("a local check uploads nothing")
}

func (hostGuest) Read(_ context.Context, path string, _ bool) ([]byte, error) {
	return os.ReadFile(path)
}

// Download copies a file whole, as a clone's is downloaded.
func (hostGuest) Download(_ context.Context, path, local string, _ bool) error {
	if path == local {
		return nil
	}
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(local)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Append copies what a file has grown by past the copy's length.
func (hostGuest) Append(_ context.Context, path, local string, _ bool) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(local, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	info, err := out.Stat()
	if err == nil {
		_, err = in.Seek(info.Size(), io.SeekStart)
	}
	if err == nil {
		_, err = io.Copy(out, in)
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (hostGuest) Close(context.Context) {}

// Supported says whether the local provider can build here: on a Mac,
// MacPorts' own.
func Supported() bool { return runtime.GOOS == "darwin" }

// sudoCommand is the sudo a root build runs under, without -n: the one
// given, else /usr/bin/sudo.
func (l *Local) sudoCommand() []string {
	if l.sudo == nil {
		return []string{"/usr/bin/sudo"}
	}
	return l.sudo
}
