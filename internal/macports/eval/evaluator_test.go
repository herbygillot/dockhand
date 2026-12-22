package eval

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/testsupport"
	"github.com/stretchr/testify/require"
)

func liveEvaluator(t *testing.T) *Evaluator {
	t.Helper()
	// DOCKHAND_TEST_BASE_ADAPTER=preview runs the suite against a
	// development build of Base, which the evaluator otherwise refuses.
	return &Evaluator{Executable: testsupport.MacPortsTclsh(t), Adapter: testsupport.BaseAdapter()}
}

func putFile(t *testing.T, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
	require.NoError(t, os.WriteFile(file, []byte(content), 0600))
}

func fixtureTree(t *testing.T) macports.Tree {
	t.Helper()
	root := t.TempDir()
	putFile(t, root, "_resources/port1.0/group/dockhand-fixture-1.0.tcl", "set snapshot_major 7\n")
	putFile(t, root, "devel/fixture/files/metadata.tcl", "set snapshot_minor 5\n")
	putFile(t, root, "devel/fixture/Portfile", `PortSystem 1.0
PortGroup dockhand-fixture 1.0
name fixture
categories devel
license MIT
description {A fixture with spaces and [literal text]}
long_description {Values {with braces} and \ paths}
homepage https://example.invalid
source [file join ${filespath} metadata.tcl]
version [format "%s.%s" $snapshot_major $snapshot_minor]
revision [expr {1 + 1}]
depends_lib path:lib/pkgconfig/zlib.pc:zlib
variant debug description {Enable debug} { version ${version}.debug }
subport fixture-child {
    version [expr {10 + 1}].2
    revision 7
}
`)
	tree, err := macports.NewTree(model.Source{Tree: model.ObjectID(strings.Repeat("a", 40))}, root, model.Platform{})
	require.NoError(t, err)
	return tree
}

func TestEvaluateSnapshotResourcesVariantsAndSubports(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	variants := map[string]bool{"debug": true}
	targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "fixture", Variants: variants})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "devel/fixture/Portfile", targets[0].Portfile)
	source, err := tree.Select(targets[0])
	require.NoError(t, err)
	variants["debug"] = false
	snapshot, err := evaluator.Evaluate(t.Context(), source)
	require.NoError(t, err)
	require.Len(t, snapshot.Ports, 2)
	require.Equal(t, "7.5.debug", snapshot.Ports["fixture"].Version)
	require.Equal(t, 2, snapshot.Ports["fixture"].Revision)
	require.Equal(t, "11.2.debug", snapshot.Ports["fixture-child"].Version)
	require.Equal(t, "{A fixture with spaces and [literal text]}", snapshot.Ports["fixture"].Options["description"])
	require.Contains(t, snapshot.Ports["fixture"].Dependencies, macports.Dependency{Port: "zlib", Phase: "lib", Spec: "path:lib/pkgconfig/zlib.pc:zlib"})
	require.Equal(t, tree.Source(), snapshot.Source)
	require.NotEmpty(t, snapshot.Platform.Version)
	// Each PortGroup is recorded with its version, its file, and that
	// file's blob, every subport alike.
	groups, known := snapshot.Ports["fixture-child"].LoadedPortGroups()
	require.True(t, known)
	require.Equal(t, []macports.LoadedPortGroup{{Name: "dockhand-fixture", Version: "1.0", Path: "<source>/_resources/port1.0/group/dockhand-fixture-1.0.tcl",
		Blob: git.SHA1BlobID([]byte("set snapshot_major 7\n"))}}, groups)
	targets, err = evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "devel/fixture/Portfile", Subport: "fixture-child", Variants: map[string]bool{"debug": false}})
	require.NoError(t, err)
	require.Equal(t, "fixture-child", targets[0].Name)
	source, err = tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err = evaluator.Evaluate(t.Context(), source)
	require.NoError(t, err)
	require.Len(t, snapshot.Ports, 1)
	require.Equal(t, "11.2", snapshot.Ports["fixture-child"].Version)
}

func TestEvaluateTerraformStyleCalculatedVersion(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "sysutils/terraform/Portfile", `PortSystem 1.0
name terraform
version 1.4.0
categories sysutils
proc releaseSeries {} { global subport; return [lindex [split $subport -] 1] }
subport terraform-1.4 {
    set patch [expr {2 + 1}]
    version [join [list [releaseSeries] $patch] .]
    use_xcode yes
}
`)
	targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "sysutils/terraform", Subport: "terraform-1.4"})
	require.NoError(t, err)
	source, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := evaluator.Evaluate(t.Context(), source)
	require.NoError(t, err)
	require.Equal(t, "1.4.3", snapshot.Ports["terraform-1.4"].Version)
	requiresXcode, err := snapshot.Ports["terraform-1.4"].Bool("use_xcode")
	require.NoError(t, err)
	require.True(t, requiresXcode)
	require.Contains(t, snapshot.Ports["terraform-1.4"].OptionErrors, "livecheck.url")
}

func TestEvaluationDoesNotFallbackToInstalledPortGroups(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/missing/Portfile", "PortSystem 1.0\nPortGroup github 1.0\nname missing\nversion 1.0\ncategories devel\n")
	_, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "missing"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "PortGroup not found")
	require.NoError(t, os.Remove(filepath.Join(tree.Root(), "_resources/port1.0/group/dockhand-fixture-1.0.tcl")))
	_, err = evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "fixture"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "PortGroup not found")
}

func TestSnapshotFailsIfAnySubportFails(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/broken/Portfile", "PortSystem 1.0\nname broken\nversion 1\nsubport bad { error {deliberate failure} }\n")
	targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "broken"})
	require.NoError(t, err)
	source, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := evaluator.Evaluate(t.Context(), source)
	require.ErrorContains(t, err, "deliberate failure")
	require.Empty(t, snapshot.Ports)
}

func TestResolutionRefusesAmbiguityTraversalAndMissingSubports(t *testing.T) {
	t.Parallel()
	tree := fixtureTree(t)
	evaluator := &Evaluator{Executable: "missing-shell"}
	putFile(t, tree.Root(), "other/fixture/Portfile", "PortSystem 1.0\nname fixture\nversion 1\n")
	for _, selector := range []string{"fixture", "../fixture", "/devel/fixture", "missing", "all", "devel/fixture/extra/Portfile"} {
		_, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: selector})
		require.ErrorIs(t, err, macports.ErrTarget)
	}
	for _, selector := range []string{"devel/fixture/files", "_resources/fixture/Portfile"} {
		_, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: selector})
		require.ErrorIs(t, err, macports.ErrTarget)
		require.ErrorContains(t, err, "expected category/port/Portfile", selector)
	}
	evaluator = liveEvaluator(t)
	_, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "devel/fixture", Subport: "not-a-subport"})
	require.Error(t, err)
}

func TestEvaluationRejectsPlatformMismatchAndCancellation(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	tree, err := macports.NewTree(tree.Source(), tree.Root(), model.Platform{OS: "darwin", Version: "1", Architecture: "arm64"})
	require.NoError(t, err)
	_, err = evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "fixture"})
	require.ErrorIs(t, err, macports.ErrPlatform)
	tree, err = macports.NewTree(tree.Source(), tree.Root(), model.Platform{})
	require.NoError(t, err)
	putFile(t, tree.Root(), "devel/hang/Portfile", "PortSystem 1.0\nname hang\nversion 1\nafter 30000\n")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started := time.Now()
	_, err = evaluator.Resolve(ctx, tree, macports.Selection{Selector: "hang"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(started), 8*time.Second)
}

func TestDecodeMetadataPreservesTclValuesAndDependencySyntax(t *testing.T) {
	t.Parallel()
	info, subs, err := decodeMetadata(`name {demo} version 1.2 revision 0 epoch 0 description {a {b} [c] $d} depends_run {port:foo bin:bar:provider} depends_build {port:bin/cmake:cmake} subports {child}`)
	require.NoError(t, err)
	require.Equal(t, []string{"child"}, subs)
	require.Equal(t, "a {b} [c] $d", info.Options["description"])
	require.Equal(t, []macports.Dependency{{Port: "cmake", Phase: "build", Spec: "port:bin/cmake:cmake"},
		{Port: "foo", Phase: "run", Spec: "port:foo"}, {Port: "provider", Phase: "run", Spec: "bin:bar:provider"}}, info.Dependencies, "the port is the last field, as Base reads it")
	for _, reply := range []string{"name {", "name demo version 1 revision x epoch 0", "name demo version 1 revision 0 epoch 0 depends_run {foo}", "name demo version 1 revision -1 epoch 0"} {
		_, _, err := decodeMetadata(reply)
		require.Error(t, err)
	}
}

func TestStartupErrorsAreNotSuccessfulHandshakes(t *testing.T) {
	t.Parallel()
	executable, err := exec.LookPath("tclsh")
	if err != nil {
		t.Skip("tclsh is required")
	}
	evaluator := &Evaluator{Executable: executable}
	_, err = evaluator.NativePlatform(t.Context())
	require.True(t, errors.Is(err, macports.ErrStartup))
}

func TestEvaluationExposesComputedUpstreamTagMetadata(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/tagged/Portfile", `PortSystem 1.0
name tagged
version 1.8.1
options github.version github.tag_prefix github.tag_suffix git.branch
github.version ${version}
github.tag_prefix release/
github.tag_suffix -stable
git.branch ${github.tag_prefix}${github.version}${github.tag_suffix}
`)
	targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "tagged"})
	require.NoError(t, err)
	source, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := evaluator.Evaluate(t.Context(), source)
	require.NoError(t, err)
	info := snapshot.Ports["tagged"]
	require.Equal(t, "release/1.8.1-stable", info.Options["git.branch"])
	require.Equal(t, "release/", info.Options["github.tag_prefix"])
	require.Equal(t, "-stable", info.Options["github.tag_suffix"])
	require.Equal(t, "1.8.1", info.Options["github.version"])
}

func TestSelectedEvaluationLeavesSiblingFailuresToFullValidation(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/selected/Portfile", `PortSystem 1.0
name selected
version 1
subport selected-broken { error "sibling requires attention" }
`)
	targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: "selected"})
	require.NoError(t, err)
	bound, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := e.EvaluateSelected(t.Context(), bound)
	require.NoError(t, err)
	require.Len(t, snapshot.Ports, 1)
	observed, err := e.Observe(t.Context(), bound, macports.ObservationRequest{Declarations: true, SelectedOnly: true})
	require.NoError(t, err)
	require.Len(t, observed.Snapshot.Ports, 1)
	_, err = e.Evaluate(t.Context(), bound)
	require.ErrorContains(t, err, "sibling requires attention")
	_, err = e.Observe(t.Context(), bound, macports.ObservationRequest{Declarations: true})
	require.ErrorContains(t, err, "sibling requires attention")
}

// A port's default livecheck, with a plain master site, resolves through
// the tree's master-sites.tcl, which reads livecheck.distname: every such
// port read as unresolved, type default with no regex, while the resolver
// didn't take Base's globals, libt3config and tilde among them (batch 30).
func TestTheDefaultLivecheckResolvesFromTheMasterSite(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "_resources/port1.0/livecheck/fallback.tcl", "source [getdefaultportresourcepath \"port1.0/livecheck\"]/master-sites.tcl\n")
	putFile(t, tree.Root(), "_resources/port1.0/livecheck/master-sites.tcl", `set livecheck.type "regex"
if {${livecheck.name} eq "default"} {
    set livecheck.name ${name}
}
if {${livecheck.distname} eq "default"} {
    set livecheck.distname ${livecheck.name}
}
if {!$has_homepage || ${livecheck.url} eq ${homepage}} {
    if {!$has_master_sites || [llength ${master_sites}] == 0} {
        set livecheck.type "none"
    } else {
        set livecheck.url [lindex ${master_sites} 0]
    }
}
if {${livecheck.regex} eq ""} {
    set livecheck.regex [list "[quotemeta ${livecheck.distname}]-(\\d+(?:\\.\\d+)*)"]
}
`)
	putFile(t, tree.Root(), "devel/tilde/Portfile", "PortSystem 1.0\nname tilde\nversion 1.1.3\ncategories devel\nhomepage https://os.example.org/\nmaster_sites ${homepage}/dist/\n")
	targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "devel/tilde"})
	require.NoError(t, err)
	source, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := evaluator.Evaluate(t.Context(), source)
	require.NoError(t, err)
	port := snapshot.Ports["tilde"]
	require.Equal(t, "default", port.Options["dockhand.livecheck_declared"])
	require.Equal(t, "regex", port.Options["livecheck.type"])
	require.Equal(t, "https://os.example.org//dist/", port.Options["livecheck.url"])
	require.Contains(t, port.Options["livecheck.regex"], "tilde-")
}

// The php 1.1 PortGroup's pre-livecheck is a hook read as known: it turns
// livecheck off for a subport that keeps the first version its Portfile
// set, which reads as livecheck type none, and changes nothing for the
// port or a subport with a version of its own, whose livecheck runs as
// declared. An edited hook is unknown (the PECL extensions, the survey's
// insight 5). The PortGroups are stand-ins with the hook as MacPorts'
// php-1.1.tcl has it.
func TestThePHPPortGroupsLivecheckHookIsReadAsKnown(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	group := func(condition string) string {
		return `global php._first_version
option_proc version php._set_version
proc php._set_version {option action args} {
    if {"set" ne ${action}} {
        return
    }
    global php._first_version
    if {![info exists php._first_version]} {
        set php._first_version [option ${option}]
    }
}

# If a subport has not changed the version, disable livecheck.

pre-livecheck {
    global name subport version php._first_version
    if {` + condition + `} {
        livecheck.type          none
    }
}
`
	}
	putFile(t, tree.Root(), "_resources/port1.0/group/php-1.1.tcl", group(`${name} ne ${subport} && ${name} ne "php" && ${version} eq ${php._first_version}`))
	putFile(t, tree.Root(), "_resources/port1.0/group/phpedited-1.1.tcl", group(`${name} ne ${subport}`))
	portfile := func(group, name string) string {
		return "PortSystem 1.0\nPortGroup " + group + " 1.1\nname " + name + "\nversion 2.0\ncategories php\n" +
			"livecheck.type regexm\nlivecheck.url https://pecl.example.org/package/fix\nlivecheck.regex {fix-(\\d+(?:\\.\\d+)*)}\n" +
			"subport php83-" + strings.TrimPrefix(name, "php-") + " {}\nsubport php56-" + strings.TrimPrefix(name, "php-") + " { version 1.0 }\n"
	}
	putFile(t, tree.Root(), "php/php-fix/Portfile", portfile("php", "php-fix"))
	putFile(t, tree.Root(), "php/php-edited/Portfile", portfile("phpedited", "php-edited"))
	evaluate := func(name string) macports.Snapshot {
		targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "php/" + name})
		require.NoError(t, err)
		source, err := tree.Select(targets[0])
		require.NoError(t, err)
		snapshot, err := evaluator.Evaluate(t.Context(), source)
		require.NoError(t, err)
		return snapshot
	}
	known := evaluate("php-fix")
	for name, want := range map[string]string{"php-fix": "regexm", "php83-fix": "none", "php56-fix": "regexm"} {
		port := known.Ports[name]
		standard, err := port.LivecheckStandard()
		require.NoError(t, err, name)
		require.True(t, standard, name)
		require.Equal(t, want, port.Options["livecheck.type"], name)
	}
	edited := evaluate("php-edited")
	for _, name := range []string{"php-edited", "php83-edited", "php56-edited"} {
		port := edited.Ports[name]
		standard, err := port.LivecheckStandard()
		require.NoError(t, err, name)
		require.False(t, standard, "%s: an edited hook is not known", name)
		require.Equal(t, "regexm", port.Options["livecheck.type"], name)
	}
}

// A livecheck type such as pypi is resolved through the tree's own checker
// definitions, exactly as port livecheck does, so dockhand sees the regex
// livecheck it stands for rather than a type it would have to understand.
func TestEvaluateResolvesLivecheckTypesThroughTheTreesCheckers(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "_resources/port1.0/livecheck/pypi.tcl", `if {${livecheck.name} eq "default"} {
    livecheck.name ${name}
}
if {!$has_homepage || ${livecheck.url} eq ${homepage}} {
    livecheck.url https://pypi.org/pypi/${livecheck.name}/json
}
if {${livecheck.regex} eq ""} {
    livecheck.regex {"version": *"([^"]+)"[,\}]}
}
set livecheck.type "regex"
`)
	putFile(t, tree.Root(), "python/py-foo/Portfile", `PortSystem 1.0
name py-foo
version 1.2
categories python
homepage https://example.invalid/foo
master_sites https://example.invalid/
livecheck.type pypi
livecheck.name foo
`)
	targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "python/py-foo"})
	require.NoError(t, err)
	source, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := evaluator.Evaluate(t.Context(), source)
	require.NoError(t, err)
	port := snapshot.Ports["py-foo"]
	require.Equal(t, "pypi", port.Options["dockhand.livecheck_declared"])
	require.Equal(t, "regex", port.Options["livecheck.type"])
	require.Equal(t, "https://pypi.org/pypi/foo/json", port.Options["livecheck.url"])
	require.Equal(t, `{"version": *"([^"]+)"[,\}]}`, port.Options["livecheck.regex"], "option values keep their list encoding, as the raw path does")
	require.NotContains(t, port.OptionErrors, "livecheck.url")
}

// A host that is not a Mac describes the current macOS with its Command Line
// Tools: a port that compiles takes Apple's clang, even one that refuses old
// clangs, and needs no Xcode, as on a Mac with the tools installed. Another
// release is modeled when asked. A Mac describes itself, so this runs only
// where the host is not one.
func TestModeledHostDescribesAMacWithTheCommandLineTools(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	runtime, err := e.Inspect(t.Context())
	require.NoError(t, err)
	if !runtime.Modeled() {
		t.Skip("the host is a Mac and describes itself")
	}
	require.Equal(t, DefaultModel(), runtime.Platform)
	require.NotEqual(t, "darwin", runtime.Host.OS)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/compiled/Portfile", `PortSystem 1.0
name compiled
version 1.0
categories devel
license MIT
maintainers nomaintainer
description compiled
long_description compiled
homepage https://example.invalid
master_sites https://example.invalid
compiler.blacklist-append {clang < 1300}
`)
	targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: "compiled"})
	require.NoError(t, err)
	bound, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := e.Evaluate(t.Context(), bound)
	require.NoError(t, err)
	require.Equal(t, DefaultModel(), snapshot.Platform)
	port := snapshot.Ports["compiled"]
	for _, dependency := range port.Dependencies {
		require.NotContains(t, dependency.Port, "clang", "Apple's clang is the compiler")
	}
	require.Equal(t, "0", port.Options["use_xcode"])
	older := &Evaluator{Executable: e.Executable, Model: model.Platform{OS: "darwin", Version: "23", Architecture: "x86_64"}}
	chosen, err := older.NativePlatform(t.Context())
	require.NoError(t, err)
	require.Equal(t, older.Model, chosen)
}

// Whether a port declares tests is MacPorts' reading of test.run, which
// Base gives no default: set, or unset, and so off.
func TestTheEvaluatorReadsWhetherAPortDeclaresTests(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/tested/Portfile", "PortSystem 1.0\nname tested\nversion 1\ntest.run yes\n")
	putFile(t, tree.Root(), "devel/untested/Portfile", "PortSystem 1.0\nname untested\nversion 1\n")
	for name, want := range map[string]bool{"tested": true, "untested": false} {
		targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: name})
		require.NoError(t, err)
		bound, err := tree.Select(targets[0])
		require.NoError(t, err)
		snapshot, err := e.Evaluate(t.Context(), bound)
		require.NoError(t, err)
		tests, err := snapshot.Ports[name].Bool("dockhand.test_run")
		require.NoError(t, err)
		require.Equal(t, want, tests, name)
	}
}

// The PortGroups a port loads are reported by name, as Base records them,
// and a port that loads none reports an empty list, not nothing.
func TestTheEvaluatorReportsThePortGroupsAPortLoads(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/plain/Portfile", "PortSystem 1.0\nname plain\nversion 1\n")
	for name, want := range map[string]string{"fixture": "dockhand-fixture", "plain": ""} {
		targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: name})
		require.NoError(t, err)
		bound, err := tree.Select(targets[0])
		require.NoError(t, err)
		snapshot, err := e.Evaluate(t.Context(), bound)
		require.NoError(t, err)
		groups, set := snapshot.Ports[name].Options["dockhand.portgroups"]
		require.True(t, set, name)
		if want != "" {
			want = "{" + want + " 1.0 <source>/_resources/port1.0/group/" + want + "-1.0.tcl " + git.SHA1BlobID([]byte("set snapshot_major 7\n")) + "}"
		}
		require.Equal(t, want, groups, name)
		require.Equal(t, "./configure", snapshot.Ports[name].Options["configure.cmd"], name)
	}
}

// The Go a golang PortGroup port pins is read as MacPorts evaluates it:
// go.bin, with ${prefix} as Base sets it, beside the dependencies, as
// trivy pinned go-1.26 by both (the trivy run, #35083); a port building
// with the PortGroup's own ${prefix}/bin/go and port:go pins nothing. The
// PortGroup is a stand-in with MacPorts' own option and defaults.
func TestTheEvaluatorReadsTheGoAPortPins(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "_resources/port1.0/group/golang-1.0.tcl", "options go.bin\ndefault go.bin {${prefix}/bin/go}\ndefault depends_build port:go\n")
	putFile(t, tree.Root(), "security/trivy/Portfile", "PortSystem 1.0\nPortGroup golang 1.0\nname trivy\nversion 0.75.0\ndepends_build port:go-1.26\ngo.bin ${prefix}/bin/go-1.26\n")
	putFile(t, tree.Root(), "devel/current/Portfile", "PortSystem 1.0\nPortGroup golang 1.0\nname current\nversion 1\n")
	evaluated := func(name string) macports.PortInfo {
		t.Helper()
		targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: name})
		require.NoError(t, err)
		bound, err := tree.Select(targets[0])
		require.NoError(t, err)
		snapshot, err := e.Evaluate(t.Context(), bound)
		require.NoError(t, err)
		return snapshot.Ports[name]
	}
	trivy := evaluated("trivy")
	require.Equal(t, "go-1.26", path.Base(trivy.Options["go.bin"]))
	require.True(t, path.IsAbs(trivy.Options["go.bin"]), "${prefix} is substituted: %s", trivy.Options["go.bin"])
	pin, pinned := trivy.GoPinned()
	require.True(t, pinned)
	require.Equal(t, macports.GoPin{Series: "1.26", By: []string{"go.bin", "depends_build"}}, pin)

	current := evaluated("current")
	require.Equal(t, "go", path.Base(current.Options["go.bin"]))
	_, pinned = current.GoPinned()
	require.False(t, pinned)
}

// A python PortGroup port's Pythons are read as MacPorts evaluates them,
// its python.versions, python.version, and python.default_version, and the
// default the PortGroup would give it, from its own
// python_get_default_version; a port without the PortGroup has none. The
// PortGroup is a stand-in with MacPorts' own options, defaults, and procs,
// python_set_default_version's option_proc included: a port not named py-
// that pins the version has python.versions set to the pin, which the
// stand-in once left out, so sshuttle's pin read as the default (the
// sshuttle run with f075232d).
func TestTheEvaluatorReadsAPortsPythons(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "_resources/port1.0/group/python-1.0.tcl", `options python.versions python.version python.default_version
default python.default_version {[python_get_default_version]}
default python.version {[python_get_version]}
proc python_get_version {} {
    if {[string match py-* [option name]]} {
        return [string range [option subport] 2 [string first "-" [option subport]]-1]
    } else {
        return [option python.default_version]
    }
}
proc python_get_default_version {} {
    global python.versions
    set def_v 314
    if {[info exists python.versions] && ${def_v} ni ${python.versions}} {
        return [lindex ${python.versions} end]
    } else {
        return ${def_v}
    }
}
option_proc python.default_version python_set_default_version
proc python_set_default_version {option action args} {
    if {$action ne "set"} {
        return
    }
    if {![string match py-* [option name]]} {
        python.versions [option python.default_version]
    }
}
`)
	putFile(t, tree.Root(), "net/sshuttle/Portfile", "PortSystem 1.0\nPortGroup python 1.0\nname sshuttle\nversion 2.0.0\npython.default_version 313\n")
	putFile(t, tree.Root(), "python/py-demo/Portfile", "PortSystem 1.0\nPortGroup python 1.0\nname py-demo\nversion 1\npython.versions 312 313\n")
	putFile(t, tree.Root(), "net/current/Portfile", "PortSystem 1.0\nPortGroup python 1.0\nname current\nversion 1\n")
	putFile(t, tree.Root(), "python/py-behind/Portfile", "PortSystem 1.0\nPortGroup python 1.0\nname py-behind\nversion 1\npython.versions 312 313 314\npython.default_version 313\n")
	putFile(t, tree.Root(), "devel/plain/Portfile", "PortSystem 1.0\nname plain\nversion 1\n")
	evaluated := func(name string) macports.PortInfo {
		t.Helper()
		targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: name})
		require.NoError(t, err)
		bound, err := tree.Select(targets[0])
		require.NoError(t, err)
		snapshot, err := e.Evaluate(t.Context(), bound)
		require.NoError(t, err)
		return snapshot.Ports[name]
	}
	sshuttle := evaluated("sshuttle")
	require.Equal(t, []string{"3.13"}, sshuttle.Pythons())
	pinned, standard, ok := sshuttle.PythonPinned()
	require.True(t, ok)
	require.Equal(t, [2]string{"3.13", "3.14"}, [2]string{pinned, standard})

	demo := evaluated("py-demo")
	require.Equal(t, []string{"3.12", "3.13"}, demo.Pythons())
	pinned, standard, ok = demo.PythonPinned()
	require.True(t, ok)
	require.Equal(t, [2]string{"3.13", "3.13"}, [2]string{pinned, standard}, "the PortGroup's default is the newest the port builds for, without 3.14")

	pinned, standard, ok = evaluated("py-behind").PythonPinned()
	require.True(t, ok)
	require.Equal(t, [2]string{"3.13", "3.14"}, [2]string{pinned, standard}, "a py- port's own python.versions reach 3.14")

	pinned, standard, ok = evaluated("current").PythonPinned()
	require.True(t, ok)
	require.Equal(t, [2]string{"3.14", "3.14"}, [2]string{pinned, standard}, "a port that pins nothing has the default")

	plain := evaluated("plain")
	require.Empty(t, plain.Pythons())
	_, _, ok = plain.PythonPinned()
	require.False(t, ok)
}

// A probe of whether a port builds anything that fails is recorded as a
// failure, not taken for a port that builds, as it had been (the
// code-organization review's finding 27).
func TestAFailedMetadataProbeIsRecorded(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	// The probe fails through what it alone reads, replaced_by: base's
	// master reads distfiles as it opens a port (portextract.tcl's
	// find_methods), so a Portfile whose distfiles fail can't be opened
	// there at all, as port info says too, and 2.12 reads use_configure
	// as it opens one, for universal_variant (the weekly job against
	// base's master).
	putFile(t, tree.Root(), "devel/unsure/Portfile", "PortSystem 1.0\nname unsure\nversion 1\nreplaced_by other\ntrace add variable replaced_by read {apply {args {error boom}}}\n")
	targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: "unsure"})
	require.NoError(t, err)
	bound, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := e.Evaluate(t.Context(), bound)
	require.NoError(t, err)
	_, err = snapshot.Ports["unsure"].MetadataOnly()
	require.ErrorContains(t, err, "cannot tell whether the port builds anything")
}

// Whether a port is known to fail, and whether its platforms exclude the
// release, are MacPorts' own answers: beekeeper-studio declares no
// known_fail, and its platforms {darwin >= 23} make MacPorts mark it known
// to fail on macOS 12, which a plan names for its platforms (the
// beekeeper-studio run's finding 3). known_fail on is true, as Tcl reads it.
func TestTheEvaluatorSaysWhyAPortIsKnownToFail(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/newer/Portfile", "PortSystem 1.0\nname newer\nversion 1\nplatforms {darwin >= 23}\n")
	putFile(t, tree.Root(), "devel/failing/Portfile", "PortSystem 1.0\nname failing\nversion 1\nknown_fail on\n")
	observe := func(name, version string) macports.PortInfo {
		t.Helper()
		targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: name})
		require.NoError(t, err)
		bound, err := tree.Select(targets[0])
		require.NoError(t, err)
		got, err := e.Observe(t.Context(), bound, macports.ObservationRequest{Platform: model.Platform{OS: "darwin", Version: version, Architecture: "arm64"}})
		require.NoError(t, err)
		return got.Snapshot.Ports[name]
	}
	old := observe("newer", "21")
	eligibility, err := macports.BuildEligibility(old, model.Platform{OS: "darwin", Version: "21", Architecture: "arm64"})
	require.NoError(t, err)
	require.Equal(t, "platforms {darwin >= 23} exclude this release", eligibility.Reason())
	current := observe("newer", "25")
	eligibility, err = macports.BuildEligibility(current, model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"})
	require.NoError(t, err)
	require.True(t, eligibility.Eligible())
	eligibility, err = macports.BuildEligibility(observe("failing", "25"), model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"})
	require.NoError(t, err)
	require.Equal(t, macports.ExcludedKnownFail, eligibility.Excluded)
}

// A port's minimum_xcodeversions is read against the Xcode the evaluation
// models for the macOS: the one it asks of this macOS where that Xcode is
// older, and nothing where it's met or asked of another, where
// sand-runner's {24 26.0} read as a failed fetch on macOS 15 with Xcode
// 16.4 (the sand-runner port).
func TestTheEvaluatorReadsAMinimumXcode(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/swifty/Portfile", "PortSystem 1.0\nname swifty\nversion 1\noptions minimum_xcodeversions\ndefault minimum_xcodeversions {}\nminimum_xcodeversions {25 99.0 24 1.0}\n")
	putFile(t, tree.Root(), "devel/plain/Portfile", "PortSystem 1.0\nname plain\nversion 1\n")
	observe := func(name, version string) macports.PortInfo {
		t.Helper()
		targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: name})
		require.NoError(t, err)
		bound, err := tree.Select(targets[0])
		require.NoError(t, err)
		got, err := e.Observe(t.Context(), bound, macports.ObservationRequest{Platform: model.Platform{OS: "darwin", Version: version, Architecture: "arm64"}})
		require.NoError(t, err)
		return got.Snapshot.Ports[name]
	}
	for _, c := range []struct{ name, version, minimum string }{{"swifty", "25", "99.0"}, {"swifty", "24", ""}, {"swifty", "23", ""}, {"plain", "25", ""}} {
		port := observe(c.name, c.version)
		minimum, err := port.MinimumXcode()
		require.NoError(t, err)
		require.Equal(t, c.minimum, minimum, "%s on darwin %s", c.name, c.version)
		if minimum != "" {
			require.NotEmpty(t, port.Xcode(), "the Xcode the environment is modelled with, which doesn't meet it")
		} else {
			require.Empty(t, port.Xcode())
		}
	}
}

// The variants a port declares come from Base's own record of them, its
// universal among them:
// which are defaults, what each requires and conflicts with, and its
// description (PortInfo(variants), PortInfo(vinfo)).
func TestTheEvaluatorReportsTheVariantsAPortDeclares(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	root := t.TempDir()
	putFile(t, root, "devel/harbor/Portfile", `PortSystem 1.0
name harbor
version 1.0
categories devel
license MIT
description Harbor
long_description Harbor
homepage https://example.invalid
variant tests description {Build and run the tests} {}
variant docs requires tests description {Documentation} {}
variant python312 conflicts python313 description {Python 3.12} {}
variant python313 conflicts python312 description {Python 3.13} {}
default_variants +python313
`)
	tree, err := macports.NewTree(model.Source{Tree: model.ObjectID(strings.Repeat("a", 40))}, root, model.Platform{})
	require.NoError(t, err)
	targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "harbor"})
	require.NoError(t, err)
	source, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := evaluator.Evaluate(t.Context(), source)
	require.NoError(t, err)
	variants, err := snapshot.Ports["harbor"].Variants()
	require.NoError(t, err)
	require.Equal(t, []macports.Variant{
		{Name: "tests"},
		{Name: "docs", Requires: []string{"tests"}},
		{Name: "python312", Conflicts: []string{"python313"}},
		{Name: "python313", Default: true, Conflicts: []string{"python312"}},
		{Name: "universal"}, // Base's own, for a port it can build for several architectures
	}, variants)
}

// The port's code no option shows is reported as checksums: each hook's
// and variant's body, the rest of its procedures together, every
// option's value together, and source_date_epoch apart, as it moves
// with the Portfile's modification time.
func TestTheEvaluatorReportsThePortsCode(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/coded/Portfile", "PortSystem 1.0\nname coded\nversion 1\npost-destroot {\n    puts hello\n}\nvariant extra description {Extra} {\n    configure.args-append --extra\n}\n")
	targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: "coded"})
	require.NoError(t, err)
	bound, err := tree.Select(targets[0])
	require.NoError(t, err)
	snapshot, err := e.Evaluate(t.Context(), bound)
	require.NoError(t, err)
	port := snapshot.Ports["coded"]
	require.Empty(t, port.OptionErrors["dockhand.code"])
	code := strings.Fields(port.Options["dockhand.code"])
	var names []string
	for i := 0; i < len(code); i += 2 {
		names = append(names, code[i])
	}
	require.Contains(t, names, "userproc-post-org.macports.destroot-destroot-0")
	require.Contains(t, names, "variant-extra")
	require.Contains(t, names, "procedures")
	require.Contains(t, names, "options")
	require.Contains(t, names, "unstable:source_date_epoch")
}

// A Portfile that formats source_date_epoch into an option fidelity
// compares only through the options checksum, as uv's build.env, has the
// same code whenever its files were written: the epoch's default is one
// fixed value (#394).
func TestThePortsCodeDoesntMoveWithItsFilesTimes(t *testing.T) {
	t.Parallel()
	e := liveEvaluator(t)
	tree := fixtureTree(t)
	putFile(t, tree.Root(), "devel/dated/Portfile", "PortSystem 1.0\nname dated\nversion 1\nbuild.env-append SOURCE_DATE=[clock format ${source_date_epoch} -format {%Y-%m-%d %H:%M:%S} -gmt 1]\n")
	targets, err := e.Resolve(t.Context(), tree, macports.Selection{Selector: "dated"})
	require.NoError(t, err)
	bound, err := tree.Select(targets[0])
	require.NoError(t, err)
	var codes []string
	for _, when := range []time.Time{time.Unix(1700000000, 0), time.Unix(1800000000, 0)} {
		require.NoError(t, os.Chtimes(filepath.Join(tree.Root(), "devel/dated/Portfile"), when, when))
		snapshot, err := e.Evaluate(t.Context(), bound)
		require.NoError(t, err)
		codes = append(codes, snapshot.Ports["dated"].Options["dockhand.code"])
	}
	require.NotEmpty(t, codes[0])
	require.Equal(t, codes[0], codes[1])
}

// Each lint fix says whether it changes what a Portfile evaluates to, and
// what's kept of an evaluation of the files before rests on that: here
// the evaluator itself says, for a modeline, whitespace on command lines,
// whitespace inside a value, a continuation dropped, and a maintainers
// line (the architecture thread on W5, 2026-10-29).
func TestALintFixSaysWhetherItChangesTheEvaluation(t *testing.T) {
	t.Parallel()
	evaluator := liveEvaluator(t)
	base := "PortSystem 1.0\nname fixture\nversion 1.0\ncategories devel\nlicense MIT\nmaintainers {example.org:ada @ada}\n" +
		"description {A fixture\n    over two lines}\nhomepage https://example.invalid\n"
	// One root, so each evaluation's filespath is the same.
	root := t.TempDir()
	evaluate := func(text string) map[string]any {
		putFile(t, root, "devel/fixture/Portfile", text)
		// source_date_epoch reads the Portfile's time, which a write
		// moves: it's held, so only the text differs.
		at := time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
		require.NoError(t, os.Chtimes(filepath.Join(root, "devel/fixture/Portfile"), at, at))
		tree, err := macports.NewTree(model.Source{Tree: model.ObjectID(strings.Repeat("a", 40))}, root, model.Platform{})
		require.NoError(t, err)
		targets, err := evaluator.Resolve(t.Context(), tree, macports.Selection{Selector: "fixture"})
		require.NoError(t, err)
		source, err := tree.Select(targets[0])
		require.NoError(t, err)
		snapshot, err := evaluator.Evaluate(t.Context(), source)
		require.NoError(t, err)
		// What each port evaluates to, its fetch semantics by value.
		ports := map[string]any{}
		for name, port := range snapshot.Ports {
			var fetch macports.FetchSemantics
			if port.Fetch != nil {
				fetch = *port.Fetch
			}
			port.Fetch = nil
			ports[name] = []any{port, fetch}
		}
		return ports
	}
	for name, edited := range map[string]string{
		"whitespace on a command line": strings.Replace(base, "version 1.0\n", "version 1.0  \n", 1),
		"tabs on a command line":       portfile.Modeline + "\n" + strings.Replace(base, "license MIT\n", "\tlicense MIT\n", 1),
		"whitespace inside a value":    strings.Replace(base, "A fixture\n", "A fixture  \n", 1),
		"a continuation that swallows": strings.Replace(base, "license MIT\n", "license MIT \\\n", 1),
		"openmaintainer alone":         strings.Replace(base, "maintainers {example.org:ada @ada}\n", "maintainers openmaintainer\n", 1),
	} {
		fixed, fixes := portfile.FixTouched([]byte(base), []byte(edited))
		require.Len(t, fixes, 1, name)
		was, is := evaluate(edited), evaluate(string(fixed))
		if fixes[0].Evaluates {
			require.NotEqual(t, was, is, "%s says it changes the evaluation, and does", name)
		} else {
			require.Equal(t, was, is, "%s says it changes nothing evaluated, and doesn't", name)
		}
	}
	// A modeline is a comment on line 1.
	require.Equal(t, evaluate(base), evaluate(portfile.Modeline+"\n"+base))
	// The maintainers are among what's evaluated, as MacPorts' port
	// information carries them, which a change record keeps for a pull
	// request's merge fitness (macports.MergeFitness).
	evaluated := evaluate(base)["fixture"].([]any)[0].(macports.PortInfo)
	require.Equal(t, "{example.org:ada @ada}", evaluated.Options[macports.MaintainersOption])
}
