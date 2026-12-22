package tart

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/herbygillot/dockhand/internal/buildenv"
	guestprogram "github.com/herbygillot/dockhand/internal/buildenv/guest"
	"github.com/herbygillot/dockhand/internal/macos"
	"github.com/herbygillot/dockhand/internal/macports/binaryarchive"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/refusal"
	tartvm "github.com/herbygillot/dockhand/internal/tart"
	"github.com/herbygillot/dockhand/internal/tart/guestssh"
)

// fakeMac stands for the Mac's Tart: its images, what runs, and a guest
// whose results a test scripts.
type fakeMac struct {
	mu     sync.Mutex
	images []string
	// whose are dockhand's VMs running, by name, and theirs the person's,
	// as a wait names them.
	whose  []string
	theirs int
	// noAddress is a VM that takes no address, as one whose tart run
	// ended: Reach waits until it's given up on.
	noAddress bool
	cached    []tartvm.Image
	// live counts the VMs it starts until they stop, on top of base, the
	// person's own, rather than reading running's script; peak is the
	// most of its own it ran at once.
	live           bool
	base, up, peak int
	// beforeStop, where set, runs as a live VM stops, before it frees its
	// slot.
	beforeStop func()
	cloneErr   error
	// lostReply is a clone made whose answer was lost: Clone makes it and
	// answers this.
	lostReply error
	// onStop, where set, runs as Tart is asked to stop a VM, before it
	// answers.
	onStop func(vm string)
	// stopErr and deleteErr are how Tart answers a stop or a delete;
	// versionErr and listErr a version or a listing.
	stopErr, deleteErr, versionErr, listErr error
	running                                 []int // counts Running reports, one per call, the last repeating
	// countErrs is how many counts fail before one answers, as tart list
	// timing out does; -1 fails every one.
	countErrs int
	// countCause is why each count fails, a timeout where nil;
	// countCauses, while any are left, why the next ones do, in order.
	countCause  error
	countCauses []error
	// afterStart and runningAfterStart, where set, replace countCauses
	// and running when a VM starts: how the listings after it go.
	afterStart        []error
	runningAfterStart []int
	events            []string
	guest             *fakeGuest
	run               *fakeRun
	// version is Tart's; 2.41.1 when empty.
	version string
	// processes are the VMs' processes running, as VirtualMachines says.
	processes []int
}

func (m *fakeMac) log(event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, event)
}

// VirtualMachines are the VM processes the fake's runs left, one for each
// clone started, which Released waits on.
func (m *fakeMac) VirtualMachines(context.Context) ([]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.processes), nil
}

func (m *fakeMac) Released(_ context.Context, pids []int, _ time.Duration) {
	m.log(fmt.Sprintf("released %v", pids))
}

func (m *fakeMac) Version(context.Context) (string, error) {
	if m.versionErr != nil {
		return "", m.versionErr
	}
	if m.version == "" {
		return "2.41.1", nil
	}
	return m.version, nil
}

func (m *fakeMac) Images(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErr != nil {
		return nil, m.listErr
	}
	return slices.Clone(m.images), nil
}
func (m *fakeMac) Details(context.Context) ([]tartvm.Image, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	images := make([]tartvm.Image, 0, len(m.images))
	for _, name := range m.images {
		images = append(images, tartvm.Image{Name: name, Size: 28})
	}
	return images, nil
}
func (m *fakeMac) Running(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.countCauses) > 0 {
		cause := m.countCauses[0]
		m.countCauses = m.countCauses[1:]
		return 0, cause
	}
	if m.countErrs != 0 {
		m.countErrs = max(m.countErrs-1, -1)
		if m.countCause != nil {
			return 0, m.countCause
		}
		return 0, fmt.Errorf("%w after 2m0s; VM status is unknown", tartvm.ErrListingTimedOut)
	}
	if m.live {
		return m.base + m.up, nil
	}
	if len(m.running) == 0 {
		return 0, nil
	}
	count := m.running[0]
	if len(m.running) > 1 {
		m.running = m.running[1:]
	}
	return count, nil
}
func (m *fakeMac) Whose(context.Context) ([]string, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.whose), m.theirs, nil
}
func (m *fakeMac) Clone(_ context.Context, image, vm string) error {
	m.log("clone " + image + " " + vm)
	if m.live {
		// Cloning takes a moment, as Tart's does, in which another release
		// could take the same slot were starts not taken in turn.
		time.Sleep(20 * time.Millisecond)
	}
	if m.cloneErr != nil {
		return m.cloneErr
	}
	m.mu.Lock()
	m.images = append(m.images, vm)
	m.mu.Unlock()
	return m.lostReply
}
func (m *fakeMac) Start(vm string, _ ...*os.File) (run, error) {
	m.log("start " + vm)
	m.mu.Lock()
	m.processes = append(m.processes, 1000+len(m.processes))
	if m.runningAfterStart != nil {
		m.countCauses, m.running = m.afterStart, m.runningAfterStart
	}
	m.mu.Unlock()
	if m.live {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.up++
		m.peak = max(m.peak, m.up)
		return &liveRun{mac: m, done: make(chan struct{})}, nil
	}
	return m.run, nil
}

// liveRun is a VM a live fakeMac counts until it stops.
type liveRun struct {
	mac  *fakeMac
	done chan struct{}
	once sync.Once
}

func (r *liveRun) Done() <-chan struct{} { return r.done }
func (r *liveRun) Err() error            { return nil }
func (r *liveRun) Stop(context.Context, time.Duration) error {
	r.once.Do(func() {
		if r.mac.beforeStop != nil {
			r.mac.beforeStop()
		}
		r.mac.mu.Lock()
		r.mac.up--
		r.mac.mu.Unlock()
	})
	return nil
}
func (m *fakeMac) Stop(_ context.Context, vm string) error {
	m.log("stop " + vm)
	if m.onStop != nil {
		m.onStop(vm)
	}
	return m.stopErr
}

// logged are the events so far, read while another goroutine adds to them.
func (m *fakeMac) logged() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.events)
}
func (m *fakeMac) Delete(_ context.Context, vm string) error {
	m.log("delete " + vm)
	if m.deleteErr != nil {
		return m.deleteErr
	}
	m.mu.Lock()
	m.images = slices.DeleteFunc(m.images, func(name string) bool { return name == vm })
	m.mu.Unlock()
	return nil
}
func (m *fakeMac) Cached(context.Context) ([]tartvm.Image, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.cached), nil
}
func (m *fakeMac) DeleteCached(_ context.Context, name string) error {
	m.log("delete cached " + name)
	m.mu.Lock()
	m.cached = slices.DeleteFunc(m.cached, func(image tartvm.Image) bool { return image.Name == name })
	m.mu.Unlock()
	return nil
}
func (m *fakeMac) Reach(ctx context.Context, vm, image string) (guest, error) {
	m.log("reach " + vm + " as " + image)
	if m.noAddress {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return m.guest, nil
}

type fakeRun struct {
	done    chan struct{}
	stopped bool
	// output is how tart run ended, "it crashed" where it's empty.
	output string
}

func (r *fakeRun) Done() <-chan struct{}                     { return r.done }
func (r *fakeRun) Err() error                                { return errors.New(cmp.Or(r.output, "it crashed")) }
func (r *fakeRun) Stop(context.Context, time.Duration) error { r.stopped = true; return nil }

// fakeGuest answers the provider's commands. Each read of results.json
// gives the next of results, the last repeating; exited says whether the
// guest program's launchd job has exited.
type fakeGuest struct {
	mu       sync.Mutex
	results  []guestprogram.Results
	exited   bool
	uploaded string
	input    guestprogram.Input
	logs     map[string]string
	// uploads are the files sent other than the input, and commands the
	// commands run, other than launchd's.
	uploads  map[string][]byte
	commands [][]string
	// appended are the logs followed, a name each time.
	appended []string
	// attached are the commands shell ran.
	attached []attached
	// onRead runs at each read of the results, as the build is followed.
	onRead func()
}

// attached is a command shell ran, and whether on a terminal.
type attached struct {
	args     []string
	terminal bool
}

// Attach records the command a shell ran, says it, and exits 3.
func (g *fakeGuest) Attach(_ context.Context, _ io.Reader, output io.Writer, terminal bool, _ string, args ...string) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.attached = append(g.attached, attached{args: args, terminal: terminal})
	fmt.Fprintln(output, "ran", args[len(args)-1])
	return 3, nil
}

func (g *fakeGuest) Command(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if slices.Contains(args, "launchctl") || slices.Contains(args, "/bin/launchctl") {
		if g.exited {
			return []byte("state = not running"), nil
		}
		return []byte("state = running"), nil
	}
	g.commands = append(g.commands, args)
	return nil, nil
}
func (g *fakeGuest) Upload(_ context.Context, local, path string, _ bool) error {
	data, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !strings.HasSuffix(path, "input.tar") {
		if g.uploads == nil {
			g.uploads = map[string][]byte{}
		}
		g.uploads[path] = data
		return nil
	}
	g.uploaded = path
	return json.Unmarshal(data, &g.input)
}
func (g *fakeGuest) Read(_ context.Context, path string, _ bool) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if strings.HasSuffix(path, "runner.log") {
		return []byte("the runner's last words"), nil
	}
	if g.onRead != nil {
		g.onRead()
	}
	if len(g.results) == 0 {
		return nil, guestssh.ErrTransport
	}
	next := g.results[0]
	if len(g.results) > 1 {
		g.results = g.results[1:]
	}
	return json.Marshal(next)
}
func (g *fakeGuest) Download(_ context.Context, path, local string, _ bool) error {
	return os.WriteFile(local, []byte(g.logs[filepath.Base(path)]), 0o644)
}
func (g *fakeGuest) Append(_ context.Context, path, local string, _ bool) error {
	g.mu.Lock()
	text := g.logs[filepath.Base(path)]
	g.appended = append(g.appended, filepath.Base(path))
	g.mu.Unlock()
	had, _ := os.ReadFile(local)
	if len(had) > len(text) {
		return nil
	}
	file, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = file.WriteString(text[len(had):])
	return errors.Join(err, file.Close())
}
func (g *fakeGuest) Close(context.Context) {}

// fakeBuild records what the provider records.
type fakeBuild struct {
	// holding are the checks running in VMs, by name.
	holding  map[string]string
	mu       sync.Mutex
	blocked  map[model.TargetID]bool
	consumed map[model.TargetID][]model.ActivePort
	sourced  map[model.TargetID]map[string]model.ObjectID
	// keptWith are the PortGroups each dependency's kept archive was
	// built with, where the guest built it.
	keptWith map[string]map[string]model.ObjectID
	fetched  map[model.TargetID]string
	results  []model.TargetResult
	progress []string
	// details are the steps said at --verbose.
	details  []string
	observed []model.Observed
	refs     []string
	launches []string
	// kept are the archives fetched, by file name, to what arrived.
	kept map[string][]byte
	// dependencies are the ports whose archives KeepDependency kept.
	dependencies []string
}

// Launch notes what is launched and starts it, with no lock.
func (b *fakeBuild) Launch(note string, start func(context.Context) (string, error)) error {
	b.mu.Lock()
	b.launches = append(b.launches, note)
	b.mu.Unlock()
	_, err := start(context.Background())
	return err
}

func (b *fakeBuild) Refer(ref string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refs = append(b.refs, ref)
	return nil
}

func (b *fakeBuild) Observe(observed model.Observed) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.observed = append(b.observed, observed)
	return nil
}

func (b *fakeBuild) Keep(target model.TargetID, name string, fetch func(path string) error) error {
	directory, err := os.MkdirTemp("", "dockhand-kept-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	path := filepath.Join(directory, name)
	if err := fetch(path); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.kept == nil {
		b.kept = map[string][]byte{}
	}
	b.kept[name] = data
	return nil
}

func (b *fakeBuild) KeepDependency(port model.ActivePort, name string, fetch func(path string) error) error {
	if err := b.Keep("", name, fetch); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dependencies = append(b.dependencies, port.Name)
	if port.PortGroups != nil {
		if b.keptWith == nil {
			b.keptWith = map[string]map[string]model.ObjectID{}
		}
		b.keptWith[port.Name] = port.PortGroups
	}
	return nil
}

func (b *fakeBuild) Blocked(target model.TargetID) (model.TargetID, bool) {
	return "", b.blocked[target]
}
func (b *fakeBuild) Record(report buildenv.TargetReport) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	target := report.Result.Target
	if report.Active != nil {
		if b.consumed == nil {
			b.consumed = map[model.TargetID][]model.ActivePort{}
		}
		b.consumed[target] = report.Active
	}
	if report.Sourced != nil {
		if b.sourced == nil {
			b.sourced = map[model.TargetID]map[string]model.ObjectID{}
		}
		b.sourced[target] = report.Sourced
	}
	if report.Fetched != "" {
		if b.fetched == nil {
			b.fetched = map[model.TargetID]string{}
		}
		b.fetched[target] = report.Fetched
	}
	b.results = append(b.results, report.Result)
	return nil
}
func (b *fakeBuild) Progress(message string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.progress = append(b.progress, message)
}
func (b *fakeBuild) Detail(message string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.details = append(b.details, message)
}
func (b *fakeBuild) Waiting(message string) { b.Progress(message) }
func (b *fakeBuild) Holding(ref string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.holding[ref]
}
func (b *fakeBuild) Canceled() bool { return false }

var tahoe = model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"}

func tartJob(t *testing.T, attempt int) buildenv.Job {
	return buildenv.Job{
		Run:         model.Run{ID: "run_7", Number: 3, Origin: model.OriginPerson},
		Execution:   model.GuestExecution{ID: "ex_1", Attempt: attempt},
		Plan:        model.Plan{Tests: model.TestsDeclared},
		Environment: model.Environment{Provider: "tart", Platform: tahoe},
		Directory:   t.TempDir(),
		Targets: []buildenv.Target{
			{PlanTarget: model.PlanTarget{ID: "libharbor", Target: model.Target{Name: "libharbor", Portfile: "devel/libharbor/Portfile"}}},
			{PlanTarget: model.PlanTarget{ID: "harbor-cli", Target: model.Target{Name: "harbor", Subport: "harbor-cli", Portfile: "devel/harbor/Portfile"}}, DependsOn: []model.TargetID{"libharbor"}},
		},
	}
}

// testProvider builds on a fake Mac, staging only the guest's input.
func testProvider(mac *fakeMac) *Provider {
	return &Provider{machine: mac, Poll: time.Millisecond, host: 25,
		stager: func(_ context.Context, _ buildenv.Job, input guestprogram.Input, archive string) error {
			data, err := json.Marshal(input)
			if err != nil {
				return err
			}
			return os.WriteFile(archive, data, 0o644)
		}}
}

func newMac(results ...guestprogram.Results) *fakeMac {
	for i := range results {
		results[i].Protocol = guestprogram.Protocol
	}
	return &fakeMac{images: []string{"dockhand-base-tahoe"}, run: &fakeRun{done: make(chan struct{})},
		guest: &fakeGuest{results: results, logs: map[string]string{"target-1.log": "built libharbor", "target-2.log": "built harbor-cli"}}}
}

// Each target's result is recorded as the guest's results grow, with its
// log copied out and where each step began in it, and the clone is deleted
// after.
func TestTheProviderRecordsEachTargetAsTheGuestFinishesIt(t *testing.T) {
	t.Parallel()
	libharbor := guestprogram.Result{ID: "libharbor", Outcome: "passed", Tests: "passed", Log: "target-1.log", Active: []guestprogram.Port{}, Archive: "sha256:11",
		Sourced:     []guestprogram.Sourced{{Path: "_resources/port1.0/group/cmake-1.1.tcl", Blob: "3b18e512dba79e4c8300dd08aeb37f8e728b8dad"}},
		ArchiveFile: "/opt/local/var/macports/software/libharbor/libharbor-3_0.darwin_25.arm64.tbz2"}
	cli := guestprogram.Result{ID: "harbor-cli", Outcome: "failed", Phase: "install", Log: "target-2.log", Detail: "Failed to install harbor-cli",
		Active: []guestprogram.Port{{Name: "libharbor", Spec: "@3_0", Directory: "devel/libharbor", Archive: "sha256:11", ArchiveFile: "/opt/local/var/macports/software/libharbor/libharbor-3_0.darwin_25.arm64.tbz2"},
			{Name: "rust", Spec: "@1.91.0_0", Directory: "lang/rust", Archive: "sha256:22", ArchiveFile: "/opt/local/var/macports/software/rust/rust-1.91.0_0.darwin_25.arm64.tbz2",
				PortGroups: []guestprogram.Sourced{{Path: "_resources/port1.0/group/cargo-1.0.tcl", Blob: "4c18e512dba79e4c8300dd08aeb37f8e728b8dad"}}}},
		Steps: []guestprogram.Step{{Name: "lint", Line: 1}, {Name: "dependencies", Line: 3}, {Name: "fetch", Line: 900}, {Name: "checksum", Line: 902}, {Name: "install", Line: 903}}}
	mac := newMac(
		guestprogram.Results{State: "running"},
		guestprogram.Results{State: "running", Targets: []guestprogram.Result{libharbor}},
		guestprogram.Results{State: "finished", Targets: []guestprogram.Result{libharbor, cli}},
	)
	mac.guest.logs["libharbor-3_0.darwin_25.arm64.tbz2"] = "libharbor's archive"
	mac.guest.logs["rust-1.91.0_0.darwin_25.arm64.tbz2"] = "rust's archive"
	job := tartJob(t, 1)
	build := &fakeBuild{}
	// The staged tree is gone once launch returns, while the build goes
	// on, so a process stopped mid-build leaves none (Prime-time's v0.7.0
	// acceptance).
	var stagedDuringBuild []bool
	mac.guest.onRead = func() {
		_, err := os.Stat(filepath.Join(job.Directory, "input.tar"))
		stagedDuringBuild = append(stagedDuringBuild, err == nil)
	}
	require.NoError(t, testProvider(mac).Execute(t.Context(), job, build))
	require.NotEmpty(t, stagedDuringBuild)
	require.NotContains(t, stagedDuringBuild, true, "no staged tree beside the log while the build is followed")

	require.Len(t, build.results, 2)
	require.Equal(t, model.TargetResult{Target: "libharbor", Outcome: model.OutcomePassed, Tests: model.TestsPassed, Log: filepath.Join(job.Directory, "target-1.log"), Archive: "sha256:11"}, build.results[0])
	require.Equal(t, model.TargetResult{Target: "harbor-cli", Outcome: model.OutcomeFailed, Phase: model.PhaseInstall, Tests: model.TestsNone, Log: filepath.Join(job.Directory, "target-2.log"),
		Steps:  []model.LogStep{{Name: model.StepLint, Line: 1}, {Name: model.StepDependencies, Line: 3}, {Name: model.StepFetch, Line: 900}, {Name: model.StepChecksum, Line: 902}, {Name: model.StepInstall, Line: 903}},
		Detail: "Failed to install harbor-cli"}, build.results[1], "the guest's detail is the result's, and its steps")
	log, err := os.ReadFile(filepath.Join(job.Directory, "target-1.log"))
	require.NoError(t, err)
	require.Equal(t, "built libharbor", string(log))
	require.Contains(t, build.progress, "harbor-cli: Failed to install harbor-cli")
	require.Equal(t, map[model.TargetID][]model.ActivePort{
		"libharbor": {},
		"harbor-cli": {{Name: "libharbor", Spec: "@3_0", Directory: "devel/libharbor", Archive: "sha256:11"},
			{Name: "rust", Spec: "@1.91.0_0", Directory: "lang/rust", Archive: "sha256:22", PortGroups: map[string]model.ObjectID{"_resources/port1.0/group/cargo-1.0.tcl": "4c18e512dba79e4c8300dd08aeb37f8e728b8dad"}}},
	}, build.consumed, "what each build read, the guest's none included, and what a port it built from source loaded")
	require.Equal(t, map[model.TargetID]map[string]model.ObjectID{"libharbor": {"_resources/port1.0/group/cmake-1.1.tcl": "3b18e512dba79e4c8300dd08aeb37f8e728b8dad"}}, build.sourced,
		"the PortGroups a build loaded, by path, each by its blob; none where the guest didn't say")
	require.Equal(t, map[string][]byte{"libharbor-3_0.darwin_25.arm64.tbz2": []byte("libharbor's archive"), "rust-1.91.0_0.darwin_25.arm64.tbz2": []byte("rust's archive")}, build.kept,
		"a passed target's archive is kept, by MacPorts' name for it, and a dependency's (batch 90)")
	require.Equal(t, []string{"rust"}, build.dependencies, "a target active as another built is kept as a target, not a dependency")
	require.Equal(t, map[string]map[string]model.ObjectID{"rust": {"_resources/port1.0/group/cargo-1.0.tcl": "4c18e512dba79e4c8300dd08aeb37f8e728b8dad"}}, build.keptWith,
		"a dependency built from source is kept with the PortGroups it was built with")

	vm := "dockhand-check-run-7-tahoe-1"
	// The check ends once macOS has let its VM go, its process exited,
	// before the clone is deleted (rc2's staging, check-827).
	require.Equal(t, []string{"clone dockhand-base-tahoe " + vm, "start " + vm, "reach " + vm + " as dockhand-base-tahoe", "released [1000]", "delete " + vm}, mac.events)
	require.Equal(t, []string{vm}, build.refs, "the clone is the provider's own name for the run")
	require.Equal(t, []string{`{"clone":"` + vm + `"}`}, build.launches, "the clone is noted before it is made, for a stop to read")
	require.True(t, mac.run.stopped)
	require.Equal(t, "harbor-cli", mac.guest.input.Targets[1].Name, "a subport is built by its own name")
	require.Equal(t, []string{"libharbor"}, mac.guest.input.Targets[1].DependsOn)
	require.Equal(t, "declared", mac.guest.input.Tests)
	require.Equal(t, 1800, mac.guest.input.TestTimeout)
	require.NoFileExists(t, filepath.Join(job.Directory, "input.tar"), "the staged archive is removed once it's in the guest")
}

// An archive is kept only from where the guest's MacPorts keeps archives:
// a file the guest names elsewhere isn't fetched, and the result stands.
func TestAnArchiveIsKeptOnlyFromMacPortsSoftware(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"", "/etc/master.passwd", "/opt/local/var/macports/software/../../../../etc/master.passwd"} {
		libharbor := guestprogram.Result{ID: "libharbor", Outcome: "passed", Tests: "none", Log: "target-1.log", Archive: "sha256:11", ArchiveFile: file}
		mac := newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{libharbor}})
		mac.guest.logs["master.passwd"] = "secrets"
		build := &fakeBuild{}
		job := tartJob(t, 1)
		job.Targets = job.Targets[:1]
		require.NoError(t, testProvider(mac).Execute(t.Context(), job, build))
		require.Len(t, build.results, 1, "the result stands")
		require.Empty(t, build.kept, "%q isn't fetched", file)
		require.True(t, slices.ContainsFunc(build.progress, func(line string) bool { return strings.HasPrefix(line, "libharbor: its archive wasn't kept") }), "%q", file)
	}
}

// The kept archives a job installs go to the guest before its program
// starts: each signed with dockhand's archive keys both ways MacPorts
// verifies an archive site's, beside the keys' public halves, in a site
// the guest's input names, readable by MacPorts' own user. One whose file
// isn't the archive it was kept as stops the attempt.
func TestKeptArchivesGoToTheGuestSigned(t *testing.T) {
	t.Parallel()
	keys, err := binaryarchive.LoadKeys(t.TempDir())
	require.NoError(t, err)
	kept := filepath.Join(t.TempDir(), "kept")
	require.NoError(t, os.WriteFile(kept, []byte("libharbor's archive"), 0o644))
	sum := sha256.Sum256([]byte("libharbor's archive"))
	name := "libharbor-4_0.darwin_25.arm64.tbz2"
	install := buildenv.Archive{Target: "libharbor", Port: "libharbor", Name: name, Digest: "sha256:" + hex.EncodeToString(sum[:]), Path: kept}
	run := func(install buildenv.Archive) (*fakeMac, *fakeBuild, buildenv.Job, error) {
		mac := newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{{ID: "harbor-cli", Outcome: "passed", Tests: "none", Log: "target-2.log"}}})
		provider := testProvider(mac)
		provider.archiveKeys = func() (binaryarchive.Keys, error) { return keys, nil }
		job := tartJob(t, 1)
		job.Targets, job.Installs = job.Targets[1:], []buildenv.Archive{install}
		build := &fakeBuild{}
		return mac, build, job, provider.Execute(t.Context(), job, build)
	}

	mac, build, job, err := run(install)
	require.NoError(t, err)
	require.Len(t, build.results, 1)
	require.Equal(t, []guestprogram.Archive{{Port: "libharbor", Name: name}}, mac.guest.input.Archives)
	require.Equal(t, "/var/tmp/dockhand-archives", mac.guest.input.ArchiveSite)
	require.Equal(t, []string{"/var/tmp/dockhand-archives/dockhand.pem", "/var/tmp/dockhand-archives/dockhand.pub"}, mac.guest.input.ArchiveKeys)
	remote := "/var/tmp/dockhand-archives/libharbor/" + name
	uploads := mac.guest.uploads
	require.Equal(t, []byte("libharbor's archive"), uploads[remote])
	require.Equal(t, keys.Signify.Sign([]byte("libharbor's archive"), "verify with dockhand.pub"), uploads[remote+".sig"])
	require.Equal(t, keys.Signify.PublicKey("dockhand archives"), uploads["/var/tmp/dockhand-archives/dockhand.pub"])
	require.Equal(t, keys.RSAPublic, uploads["/var/tmp/dockhand-archives/dockhand.pem"])
	require.Len(t, uploads, 5)
	// The RIPEMD-160 signature verifies as MacPorts verifies one.
	check := t.TempDir()
	for file, data := range map[string][]byte{"archive": uploads[remote], "archive.rmd160": uploads[remote+".rmd160"], "dockhand.pem": keys.RSAPublic} {
		require.NoError(t, os.WriteFile(filepath.Join(check, file), data, 0o644))
	}
	verify := exec.CommandContext(t.Context(), "/usr/bin/openssl", "dgst", "-ripemd160", "-verify", filepath.Join(check, "dockhand.pem"), "-signature", filepath.Join(check, "archive.rmd160"), filepath.Join(check, "archive"))
	out, err := verify.CombinedOutput()
	require.NoError(t, err, "%s", out)
	at := func(command ...string) int {
		return slices.IndexFunc(mac.guest.commands, func(c []string) bool {
			return slices.Equal(c, command) || (len(command) == 1 && slices.Contains(c, command[0]))
		})
	}
	mkdir, chmod := at("sudo", "-n", "/bin/mkdir", "-p", "/var/tmp/dockhand-archives/libharbor"), at("sudo", "-n", "/bin/chmod", "-R", "a+rX", "/var/tmp/dockhand-archives")
	require.True(t, mkdir >= 0 && chmod > mkdir && at("/var/tmp/dockhand-check-input.tar") > chmod, "the site is made, then readable to all, before the program starts: %q", mac.guest.commands)
	require.Contains(t, build.progress, "giving the guest 1 archive kept of its target's build")
	require.Contains(t, build.details, "giving the guest libharbor, from the archive kept of its build", "each by name at --verbose")
	entries, err := os.ReadDir(job.Directory)
	require.NoError(t, err)
	for _, entry := range entries {
		require.NotContains(t, []string{name + ".sig", name + ".rmd160", "dockhand.pub", "dockhand.pem"}, entry.Name(), "the signatures and keys are sent, not left")
	}

	for _, port := range []string{"lib harbor", "lib\tharbor", "lib#harbor", "lib%20harbor", "..", ""} {
		refused := install
		refused.Port = port
		mac, build, _, err = run(refused)
		require.ErrorContains(t, err, "can't be installed", "%q", port)
		require.Empty(t, build.results, "%q", port)
		require.Empty(t, mac.guest.uploaded, "%q: the guest program isn't started", port)
	}

	require.NoError(t, os.WriteFile(kept, []byte("libharbor's archive, changed"), 0o644))
	mac, build, _, err = run(install)
	require.Equal(t, refusal.Infrastructure, refusal.KindOf(err))
	require.ErrorContains(t, err, "isn't the "+install.Digest+" it was kept as")
	require.Empty(t, build.results)
	require.Empty(t, mac.guest.uploaded, "the guest program isn't started")
}

// A target an earlier attempt found blocked goes to the guest marked so.
func TestABlockedTargetGoesToTheGuestMarked(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 2), &fakeBuild{blocked: map[model.TargetID]bool{"harbor-cli": true}}))
	require.False(t, mac.guest.input.Targets[0].Blocked)
	require.True(t, mac.guest.input.Targets[1].Blocked)
}

// A Git-fetched target goes to the guest with the commit its fetch must
// check out (batch 20), a port fetched otherwise without one, and the
// commit the guest says a fetch checked out is reported with the result.
// One that isn't a commit is a fault in dockhand's guest program.
func TestAGitFetchedTargetGoesToTheGuestWithTheCommitExpected(t *testing.T) {
	t.Parallel()
	commit := strings.Repeat("a", 40)
	libharbor := guestprogram.Result{ID: "libharbor", Outcome: "passed", Tests: "none", Log: "target-1.log", Fetched: commit}
	cli := guestprogram.Result{ID: "harbor-cli", Outcome: "passed", Tests: "none", Log: "target-2.log"}
	job := tartJob(t, 1)
	job.Targets[0].Git = &model.GitSource{URL: "https://example.org/libharbor.git", Ref: "v4", Commit: model.ObjectID(commit), ResolvedAt: time.Now()}
	mac := newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{libharbor, cli}})
	build := &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), job, build))
	require.Equal(t, &guestprogram.Git{Ref: "v4", Expect: commit}, mac.guest.input.Targets[0].Git)
	require.Nil(t, mac.guest.input.Targets[1].Git)
	require.Equal(t, map[model.TargetID]string{"libharbor": commit}, build.fetched)

	libharbor.Fetched = "v4"
	mac = newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{libharbor}})
	err := testProvider(mac).Execute(t.Context(), job, &fakeBuild{})
	require.ErrorIs(t, err, buildenv.ErrDockhandFault, "the guest program is dockhand's")
	require.ErrorContains(t, err, `fetched "v4", which isn't a commit`)
}

// A guest that errors, a program that stops without finishing, or a VM
// that stops is trouble with the environment, which the runner tries
// again; what was recorded stays, and the clone goes.
func TestGuestTroubleIsInfrastructure(t *testing.T) {
	t.Parallel()
	passed := guestprogram.Result{ID: "libharbor", Outcome: "passed", Log: "target-1.log"}
	for name, test := range map[string]struct {
		mac  *fakeMac
		want string
	}{
		"errored": {newMac(guestprogram.Results{State: "running", Targets: []guestprogram.Result{passed}}, guestprogram.Results{State: "errored", Detail: "the image already has ports installed"}), "the image already has ports installed"},
		"exited":  {newMac(guestprogram.Results{State: "running", Targets: []guestprogram.Result{passed}}), "the guest program stopped before it finished: the runner's last words"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "exited" {
				test.mac.guest.exited = true
			}
			build := &fakeBuild{}
			err := testProvider(test.mac).Execute(t.Context(), tartJob(t, 1), build)
			require.Equal(t, refusal.Infrastructure, refusal.KindOf(err))
			require.ErrorContains(t, err, test.want)
			require.Len(t, build.results, 1, "what the guest finished stays recorded")
			require.Contains(t, test.mac.events, "delete dockhand-check-run-7-tahoe-1")
		})
	}
	mac := newMac(guestprogram.Results{State: "running"})
	close(mac.run.done)
	err := testProvider(mac).Execute(t.Context(), tartJob(t, 1), &fakeBuild{})
	require.Equal(t, refusal.Infrastructure, refusal.KindOf(err))
	require.ErrorContains(t, err, "the VM stopped")
	require.NotContains(t, err.Error(), "<nil>", "a VM that ended without an error says it stopped alone")

	// A VM whose tart run ends before it takes an address is said at
	// once, not after tart ip's five minutes (the rc5 full stage).
	mac = newMac(guestprogram.Results{State: "running"})
	mac.noAddress = true
	close(mac.run.done)
	start := time.Now()
	err = testProvider(mac).Execute(t.Context(), tartJob(t, 1), &fakeBuild{})
	require.Equal(t, refusal.Infrastructure, refusal.KindOf(err))
	require.ErrorContains(t, err, "tart run exited before dockhand-check-run-7-tahoe-1 received an IP address: it crashed")
	require.Less(t, time.Since(start), 30*time.Second)
	require.NotErrorIs(t, err, buildenv.ErrNeedsAttention, "another start failure is tried again")

	// One Virtualization.framework refused for the locked login Keychain
	// needs the person, and is said with how, not tried three times
	// (rc7's F5, check-925).
	mac = newMac(guestprogram.Results{State: "running"})
	mac.noAddress = true
	mac.run.output = "Error Domain=VZErrorDomain Code=-9 \"The virtual machine encountered a security error.\" … Failed to get current host key … Failed to create new HostKey"
	close(mac.run.done)
	err = testProvider(mac).Execute(t.Context(), tartJob(t, 1), &fakeBuild{})
	require.ErrorIs(t, err, buildenv.ErrNeedsAttention)
	require.ErrorContains(t, err, "the login Keychain is locked, as it is over SSH with nobody at the screen; unlock it with security unlock-keychain in the same shell")
	require.True(t, strings.HasPrefix(err.Error(), "reaching "), "its own words alone, said once: %v", err)
	require.NotContains(t, err.Error(), "another attempt won't fix it")

	// A build the network failed upstream is tried again, its failure
	// recorded: dolt's go build met proxy.golang.org's stream reset (field
	// testing at 23c5e2aa).
	reset := `read "https://proxy.golang.org/x.zip": stream error: stream ID 575; INTERNAL_ERROR; received from peer`
	failed := guestprogram.Result{ID: "libharbor", Outcome: "failed", Phase: "install", Log: "target-1.log", Transient: reset}
	build := &fakeBuild{}
	err = testProvider(newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{failed}})).Execute(t.Context(), tartJob(t, 1), build)
	require.Equal(t, refusal.Network, refusal.KindOf(err))
	require.ErrorContains(t, err, "libharbor's build met a network fault upstream: "+reset)
	require.Len(t, build.results, 1, "the failure stays recorded")
}

// The target a lost guest was building is recorded as interrupted, with
// why the guest was lost, after what it finished (decision 44); a guest
// lost between targets, or before any, interrupts none.
func TestTheTargetALostGuestWasBuildingIsInterrupted(t *testing.T) {
	t.Parallel()
	passed := guestprogram.Result{ID: "libharbor", Outcome: "passed", Log: "target-1.log"}
	for name, test := range map[string]struct {
		mac  *fakeMac
		want []model.TargetResult
	}{
		"errored": {
			newMac(guestprogram.Results{State: "running", Targets: []guestprogram.Result{passed}}, guestprogram.Results{State: "errored", Building: "harbor-cli", Targets: []guestprogram.Result{passed}, Detail: "building harbor-cli: no such variable"}),
			[]model.TargetResult{{Target: "harbor-cli", Outcome: model.OutcomeInterrupted, Detail: "the guest: building harbor-cli: no such variable", Log: "harbor-cli.log"}},
		},
		// What the guest wrote last, read after it stopped, is taken first:
		// libharbor finished, and harbor-cli was building.
		"exited": {
			newMac(guestprogram.Results{State: "running", Building: "libharbor"}, guestprogram.Results{State: "running", Building: "harbor-cli", Targets: []guestprogram.Result{passed}}),
			[]model.TargetResult{{Target: "harbor-cli", Outcome: model.OutcomeInterrupted, Detail: "the guest program stopped before it finished: the runner's last words", Log: "harbor-cli.log"}},
		},
		"between targets": {newMac(guestprogram.Results{State: "running", Targets: []guestprogram.Result{passed}}), []model.TargetResult{}},
	} {
		t.Run(name, func(t *testing.T) {
			if name != "errored" {
				test.mac.guest.exited = true
			}
			build := &fakeBuild{}
			err := testProvider(test.mac).Execute(t.Context(), tartJob(t, 1), build)
			require.Equal(t, refusal.Infrastructure, refusal.KindOf(err))
			require.Equal(t, model.OutcomePassed, build.results[0].Outcome, "what the guest finished stays recorded")
			// The partial log of what it was building is fetched where the
			// guest still answers (the exiv2 field notes, 2026-10-19), by
			// its target's name.
			for i := range build.results[1:] {
				if log := build.results[1+i].Log; log != "" {
					require.FileExists(t, log)
					build.results[1+i].Log = filepath.Base(log)
				}
			}
			require.Equal(t, test.want, build.results[1:])
		})
	}
}

// Results dockhand's guest program writes that this dockhand can't read,
// or that name what the job didn't ask for, are dockhand's fault, not the
// environment's: another attempt would clone a VM to repeat it (the
// architecture review's X2). The clone still goes.
func TestResultsDockhandCantReadAreItsOwnFault(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		results guestprogram.Results
		want    string
	}{
		"protocol": {guestprogram.Results{Protocol: 9, State: "finished"}, "the guest program wrote protocol 9 results; this dockhand reads 2"},
		"unasked":  {guestprogram.Results{State: "finished", Targets: []guestprogram.Result{{ID: "fd", Outcome: "passed"}}}, `the guest reported "fd", which this job didn't ask for`},
		"outcome":  {guestprogram.Results{State: "finished", Targets: []guestprogram.Result{{ID: "libharbor", Outcome: "skipped"}}}, `the guest reported libharbor "skipped"`},
	} {
		t.Run(name, func(t *testing.T) {
			mac := newMac(test.results)
			if name == "protocol" {
				mac.guest.results[0].Protocol = 9
			}
			err := testProvider(mac).Execute(t.Context(), tartJob(t, 1), &fakeBuild{})
			require.ErrorIs(t, err, buildenv.ErrDockhandFault)
			require.NotEqual(t, refusal.Infrastructure, refusal.KindOf(err))
			require.ErrorContains(t, err, test.want)
			require.Contains(t, mac.events, "delete dockhand-check-run-7-tahoe-1")
		})
	}
}

// An attempt removes what an earlier attempt of its run and release left,
// and waits while the Mac already runs its two VMs.
func TestAnAttemptSweepsAndWaitsForRoom(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.images = append(mac.images, "dockhand-check-run-7-tahoe-1", "dockhand-check-run-7-sonoma-1", "dockhand-check-run-8-tahoe-1")
	mac.running = []int{2, 2, 1}
	// Whose they are is said: the check another session runs, and the
	// person's own (the exiv2 and bazel sessions' notes, 2026-10-24).
	mac.whose, mac.theirs = []string{"dockhand-check-run-9-tahoe-1"}, 1
	build := &fakeBuild{holding: map[string]string{"dockhand-check-run-9-tahoe-1": "check-616"}}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 2), build))
	require.Equal(t, []string{"stop dockhand-check-run-7-tahoe-1", "delete dockhand-check-run-7-tahoe-1"}, mac.events[:2], "only this run and release's earlier attempt")
	require.Contains(t, mac.images, "dockhand-check-run-7-sonoma-1")
	require.Contains(t, mac.images, "dockhand-check-run-8-tahoe-1")
	require.Contains(t, build.progress, "waiting for the Mac's VMs: 2 are running, and macOS runs two at most: check-616's dockhand-check-run-9-tahoe-1 and 1 of yours")
}

// The clone is named on the execution before it is made, so a process
// that dies while cloning leaves a clone clean can trace to its check.
func TestTheCloneIsNamedBeforeItIsMade(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.cloneErr = errors.New("tart clone failed")
	build := &fakeBuild{}
	err := testProvider(mac).Execute(t.Context(), tartJob(t, 1), build)
	require.Equal(t, refusal.Infrastructure, refusal.KindOf(err))
	require.Equal(t, []string{"dockhand-check-run-7-tahoe-1"}, build.refs)
}

// The leftovers are the check clones in dockhand's Tart home and nothing
// else, and removing one stops it first. The images checks clone from
// can't be removed this way, whatever is asked.
func TestLeftoversAreOnlyCheckClones(t *testing.T) {
	t.Parallel()
	mac := newMac()
	mac.images = []string{"dockhand-base-tahoe", "dockhand-golden-tahoe", "dockhand-xcode-tahoe", "dockhand-golden-xcode-tahoe",
		"dockhand-base-tahoe-check", "ghcr.io/cirruslabs/macos-tahoe-vanilla:latest", "dockhand-check-run-7-tahoe-1", "dockhand-check-run-8-sonoma-2"}
	p := testProvider(mac)
	p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
	require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
	leftovers, err := p.Leftovers(t.Context())
	require.NoError(t, err)
	require.Equal(t, []buildenv.Leftover{
		{Ref: "dockhand-check-run-7-tahoe-1", What: "Tart clone dockhand-check-run-7-tahoe-1", Size: 28},
		{Ref: "dockhand-check-run-8-sonoma-2", What: "Tart clone dockhand-check-run-8-sonoma-2", Size: 28},
	}, leftovers)

	require.NoError(t, p.RemoveLeftover(t.Context(), "dockhand-check-run-7-tahoe-1"))
	require.Equal(t, []string{"stop dockhand-check-run-7-tahoe-1", "delete dockhand-check-run-7-tahoe-1"}, mac.events)
	for _, image := range []string{"dockhand-base-tahoe", "dockhand-golden-tahoe", "dockhand-xcode-tahoe", "dockhand-base-tahoe-check"} {
		require.ErrorContains(t, p.RemoveLeftover(t.Context(), image), "is not a temporary build VM", image)
	}
	require.Len(t, mac.events, 2, "nothing else was stopped or deleted")
	require.Contains(t, mac.images, "dockhand-base-tahoe")
	require.ErrorIs(t, p.RemoveLeftover(t.Context(), "dockhand-check-run-7-tahoe-1"), buildenv.ErrLeftoverGone, "already removed, as by another waiter")
	require.Len(t, mac.events, 2)
}

func TestRemovingACloneHeldByShellSkipsItForLaterCleanup(t *testing.T) {
	t.Parallel()
	mac := newMac()
	clone := "dockhand-check-run-7-tahoe-1"
	mac.images = append(mac.images, clone)
	p := testProvider(mac)
	p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
	require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
	held, err := tartvm.AcquireClone(t.Context(), p.Tart.Home, clone)
	require.NoError(t, err)
	defer held.Close()
	require.ErrorIs(t, p.RemoveLeftover(t.Context(), clone), buildenv.ErrLeftoverRunning)
	require.NotContains(t, mac.events, "stop "+clone)
	require.NotContains(t, mac.events, "delete "+clone)
}

// A canceled check stops, and its clone goes.
func TestACanceledCheckStopsItsGuest(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "running"})
	ctx, cancel := context.WithCancel(t.Context())
	build := &fakeBuild{}
	go func() {
		for {
			build.mu.Lock()
			started := slices.Contains(build.progress, "building in dockhand-check-run-7-tahoe-1 (dockhand shell check-3 opens a shell there)")
			build.mu.Unlock()
			if started {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	err := testProvider(mac).Execute(ctx, tartJob(t, 1), build)
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, mac.events, "delete dockhand-check-run-7-tahoe-1")
	require.True(t, mac.run.stopped)
}

// A guest whose tools differ from the facts table's row is reported,
// never judged (decision 10).
func TestDriftFromTheFactsTableIsReported(t *testing.T) {
	t.Parallel()
	facts, ok := macos.Table().Lookup(25, "arm64", macos.ProfileTools)
	require.True(t, ok)
	mac := newMac(guestprogram.Results{State: "finished", Environment: map[string]string{"macos": "26.6.2", "build": "25G71", "architecture": "arm64", "tools": "27.0.0.0.1788430756"}})
	build := &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	require.Contains(t, build.progress, "drift: the guest has Command Line Tools 27.0.0.0.1788430756; the facts table has "+facts.Tools+", from "+facts.Source.From+" on "+facts.Source.Date)

	mac = newMac(guestprogram.Results{State: "finished", Environment: map[string]string{"macos": "26.6.2", "tools": facts.Tools}})
	build = &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	for _, message := range build.progress {
		require.NotContains(t, message, "drift")
	}

	// An image with Xcode is compared with the Xcode row, which its plan
	// was read with.
	xcode, ok := macos.Table().Lookup(25, "arm64", macos.ProfileXcode)
	require.True(t, ok)
	job := tartJob(t, 1)
	job.Environment.DeveloperTools = model.DeveloperToolsXcode
	mac = newMac(guestprogram.Results{State: "finished", Environment: map[string]string{"macos": "26.6.2", "build": "25G71", "architecture": "arm64", "tools": xcode.Tools, "xcode": "26.1", "xcode_build": "17B55"}})
	mac.images = append(mac.images, "dockhand-xcode-tahoe")
	build = &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), job, build))
	require.Contains(t, build.progress, "drift: the guest has Xcode 26.1; the facts table has "+xcode.Xcode+", from "+xcode.Source.From+" on "+xcode.Source.Date)
	require.Equal(t, []model.Observed{{MacOS: "26.6.2", Build: "25G71", Architecture: "arm64", Xcode: "26.1", XcodeBuild: "17B55", Tools: xcode.Tools}}, build.observed,
		"what the guest reported is kept, for the pull request's Tested on")
}

// --on tart builds on the Mac's own release, tart:all on every release
// with an image, and named releases on those; a release without its base
// image is refused with the command that makes one (decision 6). Xcode is
// an add-on: a release with its Xcode image builds with Xcode, and one
// without it with the Command Line Tools alone.
func TestEnvironmentsAreReleasesWithImages(t *testing.T) {
	t.Parallel()
	mac := newMac()
	mac.images = []string{"dockhand-base-tahoe", "dockhand-xcode-tahoe", "dockhand-base-sonoma", "dockhand-xcode-sequoia"}
	p := testProvider(mac)
	withXcode := model.Environment{Provider: "tart", Platform: tahoe, DeveloperTools: model.DeveloperToolsXcode}
	sonoma := model.Environment{Provider: "tart", Platform: model.Platform{OS: "darwin", Version: "23", Architecture: "arm64"}, DeveloperTools: model.DeveloperToolsCommandLine}
	for releases, want := range map[string][]model.Environment{
		"":            {withXcode},
		"all":         {sonoma, withXcode},
		"sonoma,26":   {sonoma, withXcode},
		"tahoe,tahoe": {withXcode},
	} {
		got, err := p.Environments(t.Context(), releases)
		require.NoError(t, err, releases)
		require.Equal(t, want, got, releases)
	}
	_, err := p.Environments(t.Context(), "sequoia")
	require.EqualError(t, err, "no Tart image for macOS 15 (Sequoia); setup creates dockhand-base-sequoia", "an Xcode image is an add-on to the base image")
	// An environment not set up, whose setup is what moves it on (R3-31).
	setup := refusal.Next{Verb: refusal.VerbSetup, Args: []string{"tart", "sequoia"}}
	require.Equal(t, refusal.Environment, refusal.KindOf(err))
	require.Equal(t, []refusal.Next{setup}, refusal.Of(err).Next)
	_, err = p.Environments(t.Context(), "leopard")
	require.ErrorContains(t, err, "unknown release")
	// A deleted image whose golden copy is kept is a restore, said as one;
	// check doesn't make it itself (the person's decision on D-R3).
	mac.images = append(mac.images, "dockhand-golden-sequoia")
	_, err = p.Environments(t.Context(), "sequoia")
	require.EqualError(t, err, "no Tart image for macOS 15 (Sequoia); setup restores dockhand-base-sequoia from dockhand-golden-sequoia in about a minute")
	require.Equal(t, []refusal.Next{setup}, refusal.Of(err).Next)

	// A Tart older than setup takes is refused before any VM starts, as
	// setup refuses it (the rc9 full stage's F8).
	mac.version = "2.38.0"
	_, err = p.Environments(t.Context(), "")
	require.EqualError(t, err, "Tart 2.38.0 is installed; Dockhand requires 2.41.1 or later, which lists running VMs with ASIF disks, says when a delete left a VM, and lists VMs while one is deleted. Upgrade with sudo port upgrade tart")
}

// A guest that finishes between a read and the look at whether it's still
// running is read once more; what it reported about itself is kept then
// too, since it writes that only with its first result. From prometheus's
// check, whose pull request had lost its macOS and Xcode.
func TestWhatAGuestReportedIsKeptWhenItFinishesBetweenReads(t *testing.T) {
	t.Parallel()
	passed := guestprogram.Result{ID: "libharbor", Outcome: "passed", Log: "target-1.log"}
	mac := newMac(
		guestprogram.Results{State: "running"},
		guestprogram.Results{State: "finished", Environment: map[string]string{"macos": "26.6.2", "build": "25G83", "architecture": "arm64", "xcode": "26.6", "xcode_build": "17F113",
			"developer_dir": "/Applications/Xcode.app/Contents/Developer", "macports": "Version: 2.12.6"},
			Targets: []guestprogram.Result{passed, {ID: "harbor-cli", Outcome: "passed", Log: "target-2.log"}}},
	)
	mac.guest.exited = true
	build := &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	require.Len(t, build.results, 2)
	require.Equal(t, []model.Observed{{MacOS: "26.6.2", Build: "25G83", Architecture: "arm64", Xcode: "26.6", XcodeBuild: "17F113",
		DeveloperDir: "/Applications/Xcode.app/Contents/Developer", MacPorts: "2.12.6"}}, build.observed, "port version's words read as its version")
}

// Cleanup deletes the vanilla images Tart pulled that have gone unused for
// longer than it's told, judging digests alone: Tart marks the digest it
// opens, not the tag that named it. A tag, a running image, and one Tart
// gives no time for are kept (decision 36).
func TestTheCacheKeepsWhatIsUsed(t *testing.T) {
	t.Parallel()
	mac := newMac()
	old, recent := time.Now().Add(-40*24*time.Hour), time.Now().Add(-time.Hour)
	mac.cached = []tartvm.Image{
		{Name: "ghcr.io/cirruslabs/macos-sonoma-vanilla:latest", Source: "OCI", Accessed: old},
		{Name: "ghcr.io/cirruslabs/macos-sonoma-vanilla@sha256:aaaa", Source: "OCI", Accessed: old},
		{Name: "ghcr.io/cirruslabs/macos-tahoe-vanilla:latest", Source: "OCI", Accessed: old},
		{Name: "ghcr.io/cirruslabs/macos-tahoe-vanilla@sha256:bbbb", Source: "OCI", Accessed: recent},
		{Name: "ghcr.io/cirruslabs/macos-sequoia-vanilla@sha256:cccc", Source: "OCI"},
		{Name: "ghcr.io/cirruslabs/macos-ventura-vanilla@sha256:dddd", Source: "OCI", Accessed: old, Running: true},
	}
	removed, err := testProvider(mac).PruneCache(t.Context(), 30*24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, []string{"ghcr.io/cirruslabs/macos-sonoma-vanilla@sha256:aaaa"}, removed)
	require.Equal(t, []string{"delete cached ghcr.io/cirruslabs/macos-sonoma-vanilla@sha256:aaaa"}, mac.events)
}

// Releases checked together start their VMs one at a time, each once the
// last is listed as running, so they never both take a slot the Mac has
// only one of: here the person's own VM holds the other. The first VM
// stops only once a release has said it's waiting, so they overlap
// however the machine schedules them: under load, the first had finished
// before the second asked for a slot, and nothing waited.
func TestReleasesTakeTheMacsSlotsInTurn(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.images = append(mac.images, "dockhand-base-sonoma")
	mac.live, mac.base = true, 1
	p := testProvider(mac)
	sonoma := model.Platform{OS: "darwin", Version: "23", Architecture: "arm64"}
	builds := []*fakeBuild{{}, {}}
	waiting := func() bool {
		for _, build := range builds {
			build.mu.Lock()
			said := slices.ContainsFunc(build.progress, func(line string) bool { return strings.HasPrefix(line, "waiting for the Mac's VMs: 2 are running") })
			build.mu.Unlock()
			if said {
				return true
			}
		}
		return false
	}
	mac.beforeStop = func() {
		for deadline := time.Now().Add(time.Minute); !waiting() && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
	}
	var group errgroup.Group
	for i, platform := range []model.Platform{tahoe, sonoma} {
		job := tartJob(t, 1)
		job.Environment.Platform = platform
		group.Go(func() error { return p.Execute(t.Context(), job, builds[i]) })
	}
	require.NoError(t, group.Wait())
	require.Equal(t, 1, mac.peak, "one slot was free, so the releases took it in turn")
	waited := slices.ContainsFunc(append(builds[0].progress, builds[1].progress...), func(line string) bool {
		return strings.HasPrefix(line, "waiting for the Mac's VMs: 2 are running")
	})
	require.True(t, waited, "the second waited for the first's VM")
}

// An archive given to the guest is named: a target's by the target, a
// dependency's by its file (the M1's run at 11491d4e).
func TestAnArchiveGivenToTheGuestIsNamed(t *testing.T) {
	t.Parallel()
	require.Equal(t, "giving the guest libharbor, from the archive kept of its build", givingWords(buildenv.Archive{Target: "libharbor", Port: "libharbor", Name: "libharbor-3_0.darwin_25.arm64.tbz2"}))
	require.Equal(t, "giving the guest rust-1.91.0_0.darwin_27.arm64.tbz2, from the archive an earlier guest installed it from", givingWords(buildenv.Archive{Port: "rust", Name: "rust-1.91.0_0.darwin_27.arm64.tbz2"}))
	// The archives are said once, each by name at --verbose (the omnidiff
	// session's note 9).
	kept := buildenv.Archive{Target: "libharbor", Port: "libharbor"}
	installed := buildenv.Archive{Port: "rust"}
	require.Equal(t, "giving the guest 2 archives earlier guests installed and 1 kept of its target's build", givenWords([]buildenv.Archive{installed, installed, kept}))
	require.Equal(t, "giving the guest 1 archive an earlier guest installed and 2 kept of their targets' builds", givenWords([]buildenv.Archive{installed, kept, kept}))
	require.Equal(t, "giving the guest 1 archive kept of its target's build", givenWords([]buildenv.Archive{kept}))
	require.Equal(t, "giving the guest 2 archives earlier guests installed", givenWords([]buildenv.Archive{installed, installed}))
}

// A status has the host's image where a base image is of this Mac's own
// release, by Darwin version.
func TestAStatusHasTheHostsImage(t *testing.T) {
	t.Parallel()
	tahoe, err := macos.ReleaseForDarwin(25)
	require.NoError(t, err)
	sequoia, err := macos.ReleaseForDarwin(24)
	require.NoError(t, err)
	require.True(t, Status{Base: []macos.Release{sequoia, tahoe}, Host: tahoe}.HasHostImage())
	require.False(t, Status{Base: []macos.Release{sequoia}, Host: tahoe}.HasHostImage())
	require.False(t, Status{Host: tahoe}.HasHostImage())
}

// What the guest is building, and the step under way, is said as it
// changes, once each, for live progress; between targets nothing is.
func TestTheGuestsProgressIsSaidAsItChanges(t *testing.T) {
	t.Parallel()
	passed := guestprogram.Result{ID: "libharbor", Outcome: "passed", Log: "target-1.log"}
	mac := newMac(
		guestprogram.Results{State: "running", Building: "libharbor", Phase: "fetch"},
		guestprogram.Results{State: "running", Building: "libharbor", Phase: "fetch"},
		guestprogram.Results{State: "running", Building: "libharbor", Phase: "install"},
		guestprogram.Results{State: "running", Targets: []guestprogram.Result{passed}},
		guestprogram.Results{State: "finished", Targets: []guestprogram.Result{passed, {ID: "harbor-cli", Outcome: "passed", Log: "target-2.log"}}},
	)
	build := &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	var building []string
	for _, line := range build.progress {
		if strings.HasPrefix(line, "building libharbor") {
			building = append(building, line)
		}
	}
	require.Equal(t, []string{"building libharbor (1 of 2): fetch", "building libharbor (1 of 2): install"}, building)
}

// A target's log is named by its target, for a multi-port check's
// directory to say whose each is (the exiv2 session's notes, 2026-10-21).
func TestALogIsNamedByItsTarget(t *testing.T) {
	t.Parallel()
	require.Equal(t, "luminance-hdr.log", buildenv.LogName("luminance-hdr"))
	require.Equal(t, "s2n-tls+tests.log", buildenv.LogName("s2n-tls+tests"))
	require.Equal(t, "a_b.log", buildenv.LogName("a/b"))
	require.Equal(t, "_.hidden.log", buildenv.LogName(".hidden"))
}

// The log of the target the guest is building is copied out as it grows,
// at each read, by its target's name, for logs --follow; the finished
// log's copy replaces it (the gnome-voice session's notes, 2026-10-20).
func TestTheBuildingTargetsLogIsCopiedAsItGrows(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "running", Building: "libharbor"}, guestprogram.Results{State: "running", Building: "libharbor"},
		guestprogram.Results{State: "finished", Targets: []guestprogram.Result{{ID: "libharbor", Outcome: "passed", Tests: "none", Log: "libharbor.log"}, {ID: "harbor-cli", Outcome: "passed", Tests: "none", Log: "harbor-cli.log"}}})
	mac.guest.logs["libharbor.log"] = "--->  Building libharbor\n"
	job := tartJob(t, 1)
	build := &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), job, build))
	require.Contains(t, mac.guest.appended, "libharbor.log")
	data, err := os.ReadFile(filepath.Join(job.Directory, "libharbor.log"))
	require.NoError(t, err)
	require.Equal(t, "--->  Building libharbor\n", string(data), "copied once as it grew, then replaced whole")
}

// shell starts only a clone a check kept, reached by its image's keys,
// runs the command in the port's work directory, else its staged one,
// says what it says, and stops the clone again, with the command's exit.
func TestShellStartsAKeptCloneAndStopsItAfter(t *testing.T) {
	t.Parallel()
	mac := newMac()
	p := testProvider(mac)
	p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
	require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
	clone := clonePrefix("run-1", "tahoe") + "-1"

	_, err := p.Shell(t.Context(), buildenv.ShellJob{Ref: clone, Portfile: "devel/libharbor/Portfile"})
	require.ErrorContains(t, err, "isn't a clone a check kept")

	require.NoError(t, p.keepClone(clone, "dockhand-base-tahoe", tartvm.KeptAsked))
	var out bytes.Buffer
	code, err := p.Shell(t.Context(), buildenv.ShellJob{Ref: clone, Portfile: "devel/libharbor/Portfile", Command: []string{"otool", "-L", "harbor"}, Output: &out})
	require.NoError(t, err)
	require.Equal(t, 3, code, "the command's exit")
	require.Equal(t, "ran harbor\n", out.String())
	require.Contains(t, mac.events, "reach "+clone+" as dockhand-base-tahoe")
	require.True(t, mac.run.stopped, "stopped after")
	shell := mac.guest.attached[0]
	require.False(t, shell.terminal)
	require.Equal(t, []string{guestRoot + "/ports/devel/libharbor", "otool", "-L", "harbor"}, shell.args[4:])
	require.True(t, strings.HasPrefix(shell.args[2], `PATH="/opt/local/bin:/opt/local/sbin:$PATH"; export PATH; `), "MacPorts first on the PATH, sshd's after: %s", shell.args[2])
}

// shell --test puts the port's directory, as it is now, where the check
// staged it, and runs its test phase alone again on the build, with the
// check's variants.
func TestShellTestRestagesThePortAndRunsItsTestPhase(t *testing.T) {
	t.Parallel()
	mac := newMac()
	p := testProvider(mac)
	p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
	require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
	clone := clonePrefix("run-1", "tahoe") + "-1"
	require.NoError(t, p.keepClone(clone, "dockhand-base-tahoe", tartvm.KeptAsked))
	port := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(port, "files"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(port, "Portfile"), []byte("name libharbor\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(port, "files", "patch-tests.diff"), []byte("--- a\n"), 0o644))

	code, err := p.Shell(t.Context(), buildenv.ShellJob{Ref: clone, Portfile: "devel/libharbor/Portfile", Test: port, Variants: "+docs -tests", Output: io.Discard})
	require.NoError(t, err)
	require.Equal(t, 3, code)
	staged := guestRoot + "/ports/devel/libharbor"
	archive := mac.guest.uploads[guestRoot+"/shell-port.tar"]
	var names []string
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, header.Name)
	}
	require.ElementsMatch(t, []string{"Portfile", "files", "files/patch-tests.diff"}, names)
	require.True(t, slices.ContainsFunc(mac.guest.commands, func(command []string) bool {
		return slices.Contains(command, staged) && slices.Contains(command, guestRoot+"/shell-port.tar")
	}), "the staged directory is replaced")
	require.Equal(t, []string{staged, "/usr/bin/sudo", "/opt/local/bin/port", "-o", "-N", "-D", staged, "test", "+docs", "-tests"}, mac.guest.attached[0].args[4:])
}

// A clone a target failed in is kept, stopped, marked as kept for its
// failure, where keep_failed is on; one whose targets all passed is
// deleted, as is a failed one with keep_failed off.
func TestAFailedChecksCloneIsKept(t *testing.T) {
	t.Parallel()
	failed := guestprogram.Result{ID: "libharbor", Outcome: "failed", Phase: "install", Log: "target-1.log", Detail: "Failed to install libharbor"}
	passed := guestprogram.Result{ID: "libharbor", Outcome: "passed", Tests: "passed", Log: "target-1.log", Active: []guestprogram.Port{}}
	vm := "dockhand-check-run-7-tahoe-1"
	for name, test := range map[string]struct {
		result     guestprogram.Result
		keepFailed bool
		kept       bool
		unattended bool
	}{
		"failed, kept":            {result: failed, keepFailed: true, kept: true},
		"serve failure, not kept": {result: failed, keepFailed: true, kept: false},
		"yes failure, not kept":   {result: failed, keepFailed: true, kept: false, unattended: true},
		"passed, deleted":         {result: passed, keepFailed: true, kept: false},
		"failed, not kept off":    {result: failed, keepFailed: false, kept: false},
	} {
		mac := newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{test.result}})
		p := testProvider(mac)
		p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
		require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
		p.KeepFailed = test.keepFailed
		job := tartJob(t, 1)
		if name == "serve failure, not kept" {
			job.Run.Origin = model.OriginServe
		}
		job.Plan.Unattended = test.unattended
		require.NoError(t, p.Execute(t.Context(), job, &fakeBuild{}), name)
		require.Equal(t, !test.kept, slices.Contains(mac.events, "delete "+vm), name)
		_, kept := tartvm.KeptAt(p.Tart.Home, vm)
		require.Equal(t, test.kept, kept, name)
		if test.kept {
			require.Equal(t, tartvm.KeptFailed, tartvm.KeptFor(p.Tart.Home, vm), name)
			require.True(t, mac.run.stopped, "stopped, kept")
		}
	}
}

func TestKeepingAFifthFailureCloneRemovesAndReportsTheOldest(t *testing.T) {
	t.Parallel()
	failed := guestprogram.Result{ID: "libharbor", Outcome: "failed", Phase: "install", Log: "target-1.log", Detail: "Failed to install libharbor"}
	mac := newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{failed}})
	p := testProvider(mac)
	p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
	require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
	p.KeepFailed = true
	var first string
	var fifth *fakeBuild
	for i := 1; i <= 5; i++ {
		job := tartJob(t, i)
		job.Run.ID = model.RunID(fmt.Sprintf("run_%d", i))
		job.Execution.ID = model.ExecutionID(fmt.Sprintf("ex_%d", i))
		build := &fakeBuild{}
		require.NoError(t, p.Execute(t.Context(), job, build))
		if i == 1 {
			first = clonePrefix(string(job.Run.ID), "tahoe") + "-1"
		}
		if i == 5 {
			fifth = build
		}
	}
	images, err := mac.Images(t.Context())
	require.NoError(t, err)
	require.NotContains(t, images, first, "the oldest fifth-clone eviction is immediate")
	require.True(t, slices.ContainsFunc(fifth.progress, func(line string) bool { return strings.Contains(line, first) && strings.Contains(line, "removed") }), "the fifth check reports its eviction")
}

func TestFailureCloneCapSkipsRunningOldestAndContinues(t *testing.T) {
	t.Parallel()
	failed := guestprogram.Result{ID: "libharbor", Outcome: "failed", Phase: "install", Log: "target-1.log", Detail: "Failed to install libharbor"}
	mac := newMac(guestprogram.Results{State: "finished", Targets: []guestprogram.Result{failed}})
	p := testProvider(mac)
	p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
	require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
	p.KeepFailed = true
	canonical, err := tartvm.CanonicalDirectory(p.Tart.Home)
	require.NoError(t, err)
	state, err := tartvm.StateDirectory(p.Tart.Home)
	require.NoError(t, err)
	keptDirectory := filepath.Join(state, "tart-kept", model.Digest([]byte(canonical)))
	refs := make([]string, 5)
	base := time.Now().Add(-time.Hour)
	for i := range refs {
		refs[i] = clonePrefix(fmt.Sprintf("run-%d", i+1), "tahoe") + "-1"
		mac.images = append(mac.images, refs[i])
		require.NoError(t, tartvm.KeepClone(p.Tart.Home, refs[i], "dockhand-base-tahoe", tartvm.KeptFailed))
		at := base.Add(time.Duration(i) * time.Minute)
		require.NoError(t, os.Chtimes(filepath.Join(keptDirectory, refs[i]), at, at))
	}
	guard, err := tartvm.AcquireClone(t.Context(), p.Tart.Home, refs[0])
	require.NoError(t, err)
	defer guard.Close()

	job := tartJob(t, 1)
	job.Run.ID, job.Execution.ID = "run_6", "ex_6"
	build := &fakeBuild{}
	require.NoError(t, p.Execute(t.Context(), job, build), "a clone in a dockhand shell is skipped, not a cap failure")
	require.Contains(t, mac.events, "delete "+refs[1])
	require.NotContains(t, mac.events, "delete "+refs[0])
	require.True(t, slices.ContainsFunc(build.progress, func(line string) bool {
		return strings.Contains(line, "skipped") && strings.Contains(line, refs[0])
	}), "the running clone is named as skipped")
	require.True(t, slices.ContainsFunc(build.progress, func(line string) bool {
		return strings.Contains(line, "removed") && strings.Contains(line, refs[1])
	}), "the next excess clone is removed and reported")
}

// A shell in a running check's clone reaches it by its image's keys and
// neither starts nor stops it: the check owns the VM.
func TestShellEntersARunningChecksCloneAndLeavesItRunning(t *testing.T) {
	t.Parallel()
	mac := newMac()
	p := testProvider(mac)
	p.Tart = tartvm.Client{Home: filepath.Join(t.TempDir(), ".dockhand", "tart"), Env: os.Environ()}
	require.NoError(t, os.MkdirAll(p.Tart.Home, 0o700))
	clone := clonePrefix("run-1", "tahoe") + "-1"
	tahoe := model.Environment{Provider: "tart", Platform: model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"}}
	var out bytes.Buffer
	code, err := p.Shell(t.Context(), buildenv.ShellJob{Ref: clone, Portfile: "devel/libharbor/Portfile", Command: []string{"ls"}, Output: &out, Running: true, Environment: tahoe})
	require.NoError(t, err)
	require.Equal(t, 3, code)
	require.Equal(t, []string{"reach " + clone + " as dockhand-base-tahoe"}, mac.events, "reached, never started or stopped")
	require.False(t, mac.run.stopped)
	_, err = p.Shell(t.Context(), buildenv.ShellJob{Ref: "harbor", Running: true, Environment: tahoe})
	require.ErrorContains(t, err, "isn't a check's clone")
}

// reclaimingBuild is a fakeBuild whose dockhand can reclaim the VMs a
// dead check left running (buildenv.Reclaimer).
type reclaimingBuild struct {
	*fakeBuild
	asked   [][]string
	answers []reclaimAnswer
}

type reclaimAnswer struct {
	said []string
	err  error
}

func (b *reclaimingBuild) Reclaim(_ context.Context, refs []string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, slices.Clone(refs))
	if len(b.answers) == 0 {
		return nil, nil
	}
	answer := b.answers[0]
	if len(b.answers) > 1 {
		b.answers = b.answers[1:]
	}
	return answer.said, answer.err
}

// A check waiting for a slot asks for the VMs running that are dockhand's
// to be reclaimed, says what was, and counts again at once: a check killed
// outright held its slot until the daily cleanup (#239).
func TestAWaitReclaimsADeadChecksVM(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.running = []int{2, 1}
	mac.whose, mac.theirs = []string{"dockhand-check-run-9-tahoe-1"}, 1
	build := &reclaimingBuild{fakeBuild: &fakeBuild{}, answers: []reclaimAnswer{{said: []string{"removed Tart clone dockhand-check-run-9-tahoe-1, left by check-616: its check is no longer running"}}}}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	require.Equal(t, [][]string{{"dockhand-check-run-9-tahoe-1"}}, build.asked)
	require.Contains(t, build.progress, "removed Tart clone dockhand-check-run-9-tahoe-1, left by check-616: its check is no longer running")
	require.False(t, slices.ContainsFunc(build.progress, func(line string) bool { return strings.HasPrefix(line, "waiting for the Mac's VMs") }), "%q", build.progress)
}

// A wait asks again each time it counts, since an owner can die while it
// waits, and says nothing more where nothing was reclaimed; one that
// can't be reclaimed is said once and the wait goes on (#239).
func TestAWaitAsksEachTimeItCountsAndNeverFailsOnIt(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.running = []int{2, 2, 2, 1}
	mac.whose = []string{"dockhand-check-run-9-tahoe-1", "dockhand-check-run-10-tahoe-1"}
	build := &reclaimingBuild{fakeBuild: &fakeBuild{}}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	require.Len(t, build.asked, 3)
	waits := slices.DeleteFunc(slices.Clone(build.progress), func(line string) bool { return !strings.HasPrefix(line, "waiting for the Mac's VMs") })
	require.Len(t, waits, 1, "%q", build.progress)

	mac = newMac(guestprogram.Results{State: "finished"})
	mac.running = []int{2, 2, 2, 1}
	mac.whose = []string{"dockhand-check-run-9-tahoe-1"}
	build = &reclaimingBuild{fakeBuild: &fakeBuild{}, answers: []reclaimAnswer{{err: errors.New("database is locked")}}}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	require.Len(t, build.asked, 3)
	failed := slices.DeleteFunc(slices.Clone(build.progress), func(line string) bool { return !strings.Contains(line, "database is locked") })
	require.Equal(t, []string{"couldn't look for a stopped check's VM to remove (database is locked); waiting for a slot as before"}, failed)

	// None of the VMs running is dockhand's: nothing is asked.
	mac = newMac(guestprogram.Results{State: "finished"})
	mac.running = []int{2, 1}
	mac.theirs = 2
	build = &reclaimingBuild{fakeBuild: &fakeBuild{}}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	require.Empty(t, build.asked)
}

// A Mac whose VMs can't be counted is waited for, not an attempt spent:
// for some hours tart list timed out, and every queued check failed each
// environment three times over and ended without a build (field testing's
// note 102, #405). The wait is said once; one that outlasts its limit
// fails once, naming tart list, and isn't tried again.
func TestAMacThatCantBeCountedIsWaitedFor(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.countErrs = 3
	build := &fakeBuild{}
	require.NoError(t, testProvider(mac).Execute(t.Context(), tartJob(t, 1), build))
	waits := slices.DeleteFunc(slices.Clone(build.progress), func(line string) bool { return !strings.HasPrefix(line, "waiting for tart list") })
	require.Equal(t, []string{"waiting for tart list to count the Mac's VMs: tart: tart list timed out after 2m0s; VM status is unknown"}, waits)

	stuck := newMac(guestprogram.Results{State: "finished"})
	stuck.countErrs = -1
	p := testProvider(stuck)
	p.CountWait = 20 * time.Millisecond
	err := p.Execute(t.Context(), tartJob(t, 1), &fakeBuild{})
	require.ErrorIs(t, err, buildenv.ErrNeedsAttention, "tried once, not again")
	require.ErrorContains(t, err, "tart list couldn't count the Mac's VMs")
	require.ErrorContains(t, err, "tart list timed out")

	// A listing that fails another way says so again while it waits.
	changing := newMac(guestprogram.Results{State: "finished"})
	timedOut := fmt.Errorf("%w after 2m0s; VM status is unknown", tartvm.ErrListingTimedOut)
	changing.countCauses = []error{timedOut, timedOut, errors.New("tart: fork/exec: resource temporarily unavailable")}
	build = &fakeBuild{}
	require.NoError(t, testProvider(changing).Execute(t.Context(), tartJob(t, 1), build))
	waits = slices.DeleteFunc(slices.Clone(build.progress), func(line string) bool { return !strings.HasPrefix(line, "waiting for tart list") })
	require.Equal(t, []string{"waiting for tart list to count the Mac's VMs: tart: tart list timed out after 2m0s; VM status is unknown",
		"waiting for tart list to count the Mac's VMs: tart: fork/exec: resource temporarily unavailable"}, waits)

	// Tart that can't be run isn't waited for.
	missing := newMac(guestprogram.Results{State: "finished"})
	missing.countErrs, missing.countCause = -1, &exec.Error{Name: "tart", Err: exec.ErrNotFound}
	p = testProvider(missing)
	p.CountWait = time.Hour
	err = p.Execute(t.Context(), tartJob(t, 1), &fakeBuild{})
	require.ErrorIs(t, err, buildenv.ErrNeedsAttention)
	require.ErrorIs(t, err, exec.ErrNotFound)
}

// A check waiting for another check's start, which here waits for tart
// list, ends when it is cancelled, not when that start does (#409).
// A listing that fails right after a launch doesn't end the wait for the
// VM to be listed: the next start would count the Mac without it (#411).
func TestAStartWaitsThroughAFailedListingForItsVM(t *testing.T) {
	t.Parallel()
	mac := newMac(guestprogram.Results{State: "finished"})
	mac.running = []int{0}
	mac.afterStart = []error{errors.New("tart: fork/exec: resource temporarily unavailable")}
	mac.runningAfterStart = []int{0, 1}
	p := testProvider(mac)
	_, _, _, err := p.start(t.Context(), mac, &fakeBuild{}, "dockhand-base-tahoe", "dockhand-check-1")
	require.NoError(t, err)
	mac.mu.Lock()
	defer mac.mu.Unlock()
	require.Equal(t, []int{1}, mac.running, "the start ended once its VM was listed, not at the failed listing")
}

func TestACheckWaitingBehindAStartCanBeCancelled(t *testing.T) {
	t.Parallel()
	stuck := newMac(guestprogram.Results{State: "finished"})
	stuck.countErrs = -1
	p := testProvider(stuck)
	p.CountWait = time.Hour
	first, stop := context.WithCancel(t.Context())
	held := make(chan error, 1)
	go func() { held <- p.Execute(first, tartJob(t, 1), &fakeBuild{}) }()
	t.Cleanup(func() {
		stop()
		<-held
	})
	require.Eventually(t, func() bool { return len(p.startLock()) == 1 }, 5*time.Second, time.Millisecond, "the first start holds the lock")

	second, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- p.Execute(second, tartJob(t, 2), &fakeBuild{}) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-ended:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled check waited for the other's start")
	}
}
