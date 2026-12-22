package portedit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/model"
)

// Two operand forms end to end; the rest are recognized at the scanner's
// seam in TestScanPlatformNeedsRecognizesOperandForms.
func TestNativePlatformOperands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, setup, condition string }{
		{"scalar", "set minimum 17", `${os.major} >= $minimum`},
		{"option", "options fixture.minimum\nfixture.minimum 17", `${os.major} >= [option fixture.minimum]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, r, requests := archiveFixture(t, tc.setup+"\nif {"+tc.condition+`} {
version 1.2.3
revision 2
checksums sha256 aaaa size 2
} else {
version 0.9.0
revision 3
checksums sha256 bbbb size 3
}
master_sites @SITE@/${version}
`)
			result, err := s.Prepare(t.Context(), r)
			require.NoError(t, err)
			require.Len(t, *requests, 1)
			require.Contains(t, string(result.Files[0].After), "version 0.9.0\nrevision 3\nchecksums sha256 bbbb size 3")
			require.Contains(t, string(result.Files[0].After), "version 1.2.4\nrevision 0")
		})
	}
}

// An operand read with the same values in every context is a boundary at
// each: bazel's legacysupport.newest_darwin_requires_legacy is read at the
// PortGroup's 18 by the option procedure setting legacysupport.use_static
// runs, then at the Portfile's 13, on every release, and update refused it
// as changing value (#400). Two subports, or the baseline and the
// candidate, may read it with different values: neither is the
// platform's doing. Each case selects its archive by the operand, so both
// archives are fetched.
func TestAnOperandEveryContextReadsAlikeIsABoundaryAtEachValue(t *testing.T) {
	t.Parallel()
	pick := "if {${os.major} <= $newest} {distfiles old.tar.gz} else {distfiles new.tar.gz}\n" +
		"checksums old.tar.gz sha256 aaaa size 2 new.tar.gz sha256 bbbb size 3\n"
	for _, tc := range []struct{ name, body, group string }{
		{"a PortGroup's option procedure reads it at its default first", `PortGroup legacy 1.0
legacy.static yes
legacy.newest 13
version 1.2.3
revision 0
master_sites @SITE@/${version}
if {${os.major} <= [option legacy.newest]} {distfiles old.tar.gz} else {distfiles new.tar.gz}
checksums old.tar.gz sha256 aaaa size 2 new.tar.gz sha256 bbbb size 3
`, legacyGroup},
		{"two subports read it with different values", `subport fixture-old {}
if {${subport} eq "fixture-old"} {set newest 13} else {set newest 18}
version 1.2.3
revision 0
master_sites @SITE@/${version}
` + pick, ""},
		{"the candidate reads a value the baseline doesn't", `version 1.2.3
revision 0
if {[vercmp ${version} 1.2.4] >= 0} {set newest 13} else {set newest 18}
master_sites @SITE@/${version}
if {${os.major} <= $newest} {configure.cflags-append -DOLD}
if {${os.major} <= 15} {distfiles old.tar.gz} else {distfiles new.tar.gz}
checksums old.tar.gz sha256 aaaa size 2 new.tar.gz sha256 bbbb size 3
`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, r, requests := archiveFixture(t, tc.body)
			if tc.group != "" {
				writeGroup(t, r, "legacy-1.0.tcl", tc.group)
			}
			result, err := s.Prepare(t.Context(), r)
			require.NoError(t, err)
			require.Contains(t, string(result.Files[0].After), "version 1.2.4")
			require.Subset(t, *requests, []string{"/1.2.4/old.tar.gz", "/1.2.4/new.tar.gz"})
		})
	}
}

// An operand read with different values on different macOS versions is
// refused, naming the two contexts, before anything is downloaded: the
// value moves with the platform in a way the boundaries the scan knows
// don't model, so a release the observation didn't sample could select
// another archive (Codex's pass on #400).
func TestAnOperandContextsReadDifferentlyIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body string }{
		{"by macos_version_major", `if {${macos_version_major} >= 15} {set newest 25} else {set newest 20}
version 1.2.3
revision 0
master_sites @SITE@/${version}
if {${os.major} > 21 && ${os.major} <= $newest} {distfiles old.tar.gz} else {distfiles new.tar.gz}
checksums old.tar.gz sha256 aaaa size 2 new.tar.gz sha256 bbbb size 3
`},
		{"with every release", `set newest [expr {${os.major} - 1}]
version 1.2.3
revision 0
master_sites @SITE@/${version}
if {${os.major} <= $newest} {distfiles old.tar.gz} else {distfiles new.tar.gz}
checksums old.tar.gz sha256 aaaa size 2 new.tar.gz sha256 bbbb size 3
`},
		{"read early inside a platform branch", `options newest
default newest 18
if {${os.major} < 20} {
    if {${os.major} <= [option newest]} {configure.cflags-append -DOLD}
}
newest 13
version 1.2.3
revision 0
master_sites @SITE@/${version}
if {${os.major} <= [option newest]} {distfiles old.tar.gz} else {distfiles new.tar.gz}
checksums old.tar.gz sha256 aaaa size 2 new.tar.gz sha256 bbbb size 3
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, r, requests := archiveFixture(t, tc.body)
			_, err := s.Prepare(t.Context(), r)
			require.ErrorIs(t, err, errProbeInconclusive)
			require.ErrorContains(t, err, "platform operand newest is read with different values on different macOS versions: ")
			require.Empty(t, *requests)
		})
	}
}

// legacyGroup is a PortGroup shaped as legacysupport 1.1 is: setting either
// of its options runs a procedure that reads legacy.newest, at its default
// where the Portfile hasn't set it yet.
const legacyGroup = `namespace eval legacy {}
options legacy.newest legacy.static
default legacy.newest 18
default legacy.static no
proc legacy::apply {} {
    global os.major
    if {${os.major} <= [option legacy.newest]} {
        configure.cflags-append -DLEGACY
    }
}
proc legacy::changed {option action args} {
    if {$action eq "set"} {
        legacy::apply
    }
}
option_proc legacy.newest legacy::changed
option_proc legacy.static legacy::changed
`

// writeGroup writes a PortGroup file into the request's workspace.
func writeGroup(t *testing.T, r Request, name, contents string) {
	t.Helper()
	group := filepath.Join(r.Workspace.Root(), "_resources/port1.0/group", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(group), 0o700))
	require.NoError(t, os.WriteFile(group, []byte(contents), 0o600))
}

func TestExternalThresholdCannotEscapeThroughNativeOnlyProfiles(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `set minimum [exec /bin/echo 99]
version 1.2.3
revision 0
if {${os.major} < $minimum} {distfiles source.tar.gz} else {distfiles future.tar.gz}
checksums sha256 aaaa size 2
master_sites @SITE@/${version}
`)
	_, err := s.Prepare(t.Context(), r)
	require.ErrorIs(t, err, errProbeInconclusive)
	require.Contains(t, err.Error(), "host state")
	require.Empty(t, *requests)
}

func TestUnmodeledFormattingReadsDoNotBlockPreparation(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `version 1.2.3
revision 2
checksums sha256 aaaa size 2
master_sites @SITE@/${version}
configure.env-append MACOSX_DEPLOYMENT_TARGET=${macosx_deployment_target}
if {${os.platform} eq "darwin" && [vercmp $macosx_deployment_target 10.12] < 0} {
    configure.args-append --without-clock_gettime
}
post-patch {
    reinplace "s/TARGET/${macosx_deployment_target}/" ${worksrcpath}/Info.plist
}
`)
	result, err := s.Prepare(t.Context(), r)
	require.NoError(t, err)
	require.Len(t, *requests, 1)
	after := string(result.Files[0].After)
	require.Contains(t, after, "version 1.2.4\nrevision 0")
	require.Contains(t, after, "configure.env-append MACOSX_DEPLOYMENT_TARGET=${macosx_deployment_target}")
	require.Contains(t, after, "[vercmp $macosx_deployment_target 10.12] < 0")
}

func TestUnmodeledReadSelectingSourcesRefusedBeforeDownloads(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `version 1.2.3
revision 0
if {[vercmp $macosx_deployment_target 10.12] < 0} {distfiles legacy.tar.gz} else {distfiles source.tar.gz}
checksums sha256 aaaa size 2
master_sites @SITE@/${version}
`)
	_, err := s.Prepare(t.Context(), r)
	require.ErrorIs(t, err, errProbeInconclusive)
	require.Contains(t, err.Error(), "distfiles is selected by the OS minor version or deployment target")
	require.Empty(t, *requests)
}

// A context modelled on another Mac whose reading depends on host state
// is left as the Portfile has it, and said by context with the read it
// depended on; the update goes on with the contexts it can read, where it
// refused the whole port (#125). Nothing read of the context left reaches
// the plan: its own checksums stay as written.
func TestAnUpdateLeavesAContextItCantRead(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `version 1.2.3
revision 0
master_sites @SITE@/${version}
if {${os.major} < 15} {
    if {[file exists /opt/dockhand-absent/sdk]} {
        configure.args-append --sdk
    }
    distfiles old-${version}.tar.gz
    checksums sha256 bbbb size 3
} else {
    checksums sha256 aaaa size 2
}
`)
	result, err := s.Prepare(t.Context(), r)
	require.NoError(t, err)
	require.Len(t, *requests, 1, "only the context it could read is fetched")
	after := string(result.Files[0].After)
	require.Contains(t, after, "version 1.2.4\nrevision 0")
	require.Contains(t, after, "checksums sha256 bbbb size 3", "the context left keeps its checksums as written")
	require.NotContains(t, after, "checksums sha256 aaaa size 2", "the context read is updated")
	require.NotEmpty(t, result.Left)
	for _, left := range result.Left {
		require.Equal(t, LeftContext, left.Kind, "%+v", left)
		require.Regexp(t, `^darwin (8|9|1[0-4]) `, left.What, "only a context before Darwin 15 reads the host")
		require.Contains(t, left.Reason, "host state: filesystem state outside the captured ports tree (Portfile:", left.What)
	}
}

// A modelled context whose evaluation ends on a call the model has no
// answer for, uncaught, is left as the Portfile has it and said, as one
// whose reading depends on host state is; the update goes on with the
// contexts it can read, where resetting the revision refused the whole
// update (Codex's review of #110 and #125, finding 6).
func TestAnUpdateLeavesAContextTheModelCantAnswer(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `version 1.2.3
revision 1
master_sites @SITE@/${version}
if {${os.major} < 15} {
    set probe [exec /usr/bin/true]
    distfiles old-${version}.tar.gz
    checksums sha256 bbbb size 3
} else {
    checksums sha256 aaaa size 2
}
`)
	result, err := s.Prepare(t.Context(), r)
	require.NoError(t, err, "an unreadable modelled context is left")
	require.Len(t, *requests, 1, "only the context it could read is fetched")
	after := string(result.Files[0].After)
	require.Contains(t, after, "version 1.2.4\nrevision 0")
	require.Contains(t, after, "checksums sha256 bbbb size 3", "the context left keeps its checksums as written")
	require.NotEmpty(t, result.Left)
	for _, left := range result.Left {
		require.Equal(t, LeftContext, left.Kind, "%+v", left)
		require.Regexp(t, `^darwin (8|9|1[0-4]) `, left.What)
		require.Equal(t, "modeled context has no answer for `exec /usr/bin/true`, which the Portfile needs", left.Reason, left.What)
	}
}

// The same, with the boundary written through a variable: finding the
// boundary observes each context for the operand, and one that ends on a
// call the model has no answer for is left and named there too, as the
// plan leaves it, rather than refusing the whole update (the outside
// reader's point 7 on #110).
func TestAnUpdateLeavesAContextTheModelCantAnswerPastAVariableBoundary(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `version 1.2.3
revision 0
set minimum 15
master_sites @SITE@/${version}
if {${os.major} < $minimum} {
    set probe [exec /usr/bin/true]
    distfiles old-${version}.tar.gz
    checksums sha256 bbbb size 3
} else {
    checksums sha256 aaaa size 2
}
`)
	result, err := s.Prepare(t.Context(), r)
	require.NoError(t, err, "a source-bound boundary operand doesn't stop an unreadable modelled context being left")
	require.Len(t, *requests, 1, "only the context it could read is fetched")
	after := string(result.Files[0].After)
	require.Contains(t, after, "checksums sha256 bbbb size 3", "the context left keeps its checksums as written")
	require.NotEmpty(t, result.Left)
	for _, left := range result.Left {
		require.Equal(t, LeftContext, left.Kind, "%+v", left)
		require.Regexp(t, `^darwin (8|9|1[0-4]) `, left.What)
		require.Equal(t, "modeled context has no answer for `exec /usr/bin/true`, which the Portfile needs", left.Reason, left.What)
	}
}

// A modelled context that evaluates but reads host state, a caught closed
// exec or a closed file test, is left and named past a boundary written
// through a scalar or an option, as one the model can't answer is, and the
// update goes on with the contexts that read (the outside confirmation of
// #110 and #125 at 6ab59afb, finding 3).
func TestAnUpdateLeavesAContextReadingHostStatePastABoundary(t *testing.T) {
	t.Parallel()
	for _, setup := range []struct{ name, text, condition string }{
		{"scalar", "set minimum 15", `${os.major} < $minimum`},
		{"option", "options fixture.minimum\nfixture.minimum 15", `${os.major} < [option fixture.minimum]`},
	} {
		for _, probe := range []struct{ name, text string }{
			{"caught exec", `catch {exec /usr/bin/true}`},
			{"file exists", `if {[file exists /opt/dockhand-absent/sdk]} {configure.args-append --sdk}`},
		} {
			s, r, requests := archiveFixture(t, `version 1.2.3
revision 0
`+setup.text+`
master_sites @SITE@/${version}
if {`+setup.condition+`} {
    `+probe.text+`
    distfiles old-${version}.tar.gz
    checksums sha256 bbbb size 3
} else {
    checksums sha256 aaaa size 2
}
`)
			result, err := s.Prepare(t.Context(), r)
			require.NoError(t, err, "%s/%s: a context reading host state is left, not the whole update refused", setup.name, probe.name)
			require.Len(t, *requests, 1, "%s/%s: only the context it could read is fetched", setup.name, probe.name)
			require.Contains(t, string(result.Files[0].After), "checksums sha256 bbbb size 3", "%s/%s: the context left keeps its checksums", setup.name, probe.name)
			require.NotEmpty(t, result.Left, "%s/%s", setup.name, probe.name)
			for _, left := range result.Left {
				require.Equal(t, LeftContext, left.Kind, "%+v", left)
				require.Regexp(t, `^darwin (8|9|1[0-4]) `, left.What)
				require.Contains(t, left.Reason, "host state", left.What)
			}
		}
	}
}

// A checksum refresh that can't locate a declaration offers the values to
// write from the contexts it reads, and fetches nothing of a context it
// left: the fallback asks the one rule the plan does (Codex's review of
// #110 and #125, finding 5).
func TestTheChecksumFallbackFetchesNothingOfAContextLeft(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `version 1.2.3
master_sites @SITE@/${version}
if {${os.major} < 15} {
    if {[file exists /opt/dockhand-absent/sdk]} {configure.args-append --sdk}
    distfiles left-${version}.tar.gz
    checksums sha256 bbbb size 3
} elseif {${os.major} < 17} {
    distfiles base-${version}.tar.gz doc-${version}.tar.gz
    checksums base-${version}.tar.gz sha256 cccc size 4
    eval checksums-append doc-${version}.tar.gz sha256 dddd size 5
} else {
    distfiles source-${version}.tar.gz
    checksums sha256 aaaa size 2
}
`)
	r.Action, r.Version, r.Release = model.EditChecksums, "", nil
	_, err := s.Prepare(t.Context(), r)
	var toWrite *ChecksumsToWrite
	require.ErrorAs(t, err, &toWrite)
	require.NotEmpty(t, *requests)
	for _, path := range *requests {
		require.NotContains(t, path, "left-", "a context left isn't fetched by the fallback")
	}
}

// A fetch value set from Base's lookup of a program, in a modelled
// context, rests on this Mac's PATH, which the closed lookup doesn't
// read: the context is left and said by the lookup, never tolerated for
// being a lookup (architecture's conditions on #110's finding 1).
func TestAFetchValueFromALookupLeavesTheContext(t *testing.T) {
	t.Parallel()
	s, r, requests := archiveFixture(t, `version 1.2.3
revision 0
master_sites @SITE@/${version}
if {${os.major} < 15} {
    if {[catch {findBinary hostonly}]} { distfiles none-${version}.tar.gz } else { distfiles host-${version}.tar.gz }
    checksums sha256 bbbb size 3
} else {
    checksums sha256 aaaa size 2
}
`)
	result, err := s.Prepare(t.Context(), r)
	require.NoError(t, err)
	require.Len(t, *requests, 1, "only the context it could read is fetched")
	require.NotEmpty(t, result.Left)
	for _, left := range result.Left {
		require.Equal(t, LeftContext, left.Kind, "%+v", left)
		require.Regexp(t, `^darwin (8|9|1[0-4]) `, left.What)
		require.Contains(t, left.Reason, "hostonly, which findBinary looks for along this Mac's PATH", left.What)
	}
}
