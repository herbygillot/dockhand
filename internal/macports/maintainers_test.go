package macports_test

import (
	"encoding/hex"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

// A maintainers value reads as MacPorts reads it: entries, each the
// spellings of one maintainer, an empty one dropped. (The private-helper
// review of 2026-09-28's table.)
func TestMaintainersReadAsMacPortsReadsThem(t *testing.T) {
	maintainers, err := macports.ReadMaintainers("{@ada example.org:ada} openmaintainer {} {bo {c d}}")
	require.NoError(t, err)
	require.Equal(t, []macports.Maintainer{{"@ada", "example.org:ada"}, {"openmaintainer"}, {"bo", "c d"}}, maintainers)
	for _, malformed := range []string{"{@ada example.org:ada", `{ada "bo}`} {
		_, err = macports.ReadMaintainers(malformed)
		require.Error(t, err, malformed)
	}
}

// Each spelling of a maintainer is one identity, as MacPorts reads
// spellings; a GitHub handle as Repology spells it is one too.
func TestAMaintainersSpellingsAreOneIdentity(t *testing.T) {
	for spelling, identity := range map[string]string{
		"@Ada":            "@ada",
		"ada@github":      "@ada",
		"Ada@Example.org": "ada@example.org",
		"example.org:ada": "ada@example.org",
		"example.org:a:b": "a:b@example.org",
		"ada":             "ada@macports.org",
		"openmaintainer":  "openmaintainer",
		"NoMaintainer":    "nomaintainer",
	} {
		require.Equal(t, identity, macports.MaintainerIdentity(spelling), spelling)
	}
	require.True(t, macports.MaintainerKeyword("openmaintainer"))
	require.True(t, macports.MaintainerKeyword("nomaintainer"))
	require.False(t, macports.MaintainerKeyword("ada"))
}

// A maintainer names whom any of its spellings names, as MacPorts reads
// spellings, and is written back as a maintainers line writes it: a lone
// spelling as it is, several braced.
func TestAMaintainerNamesWhomItsSpellingsDo(t *testing.T) {
	herby := macports.Maintainer{"gmail.com:herby.gillot", "@herbygillot"}
	require.True(t, herby.Names("@HerbyGillot"))
	require.True(t, herby.Names("herbygillot@github"))
	require.True(t, herby.Names("herby.gillot@gmail.com"))
	require.False(t, herby.Names("@herby"))
	require.False(t, herby.Names("herbygillot"), "a MacPorts handle is its address, another identity")
	require.Equal(t, "{gmail.com:herby.gillot @herbygillot}", herby.String())
	require.Equal(t, "@herbygillot", macports.Maintainer{"@herbygillot"}.String())
	read, err := macports.ReadMaintainers(herby.String() + " openmaintainer")
	require.NoError(t, err)
	require.Equal(t, []macports.Maintainer{herby, {"openmaintainer"}}, read, "it reads back as it was")
}

// A login typed to select ports names, when bare, both its MacPorts
// handle and its GitHub login; written with its @, as an address, or as a
// keyword, it names one identity, as a Portfile reads it (#386).
func TestASelectedLoginNamesItsGitHubLoginAndItsHandle(t *testing.T) {
	require.Equal(t, []string{"jamesog@macports.org", "@jamesog"}, macports.SelectedIdentities("JamesOG"))
	require.Equal(t, []string{"@jamesog"}, macports.SelectedIdentities("@jamesog"))
	require.Equal(t, []string{"@jamesog"}, macports.SelectedIdentities("jamesog@github"))
	require.Equal(t, []string{"jamesog@netinertia.co.uk"}, macports.SelectedIdentities("netinertia.co.uk:jamesog"))
	require.Equal(t, []string{"openmaintainer"}, macports.SelectedIdentities("OpenMaintainer"))
}

// checkedLines are maintainers lines as MacPorts writes them.
var checkedLines = []string{
	"{@ada example.org:ada} openmaintainer",
	"ada@example.org",
	"@ada",
	"nomaintainer",
	"{@ada\texample.org:ada}  {@bo bo} {}",
}

// A maintainers line is checked as MacPorts writes one, and holds nothing
// Tcl reads specially, since create writes it into a Portfile as it is.
func TestAMaintainersLineIsCheckedAsMacPortsWritesOne(t *testing.T) {
	for _, line := range checkedLines {
		require.NoError(t, macports.CheckMaintainers(line), line)
	}
	for line, problem := range map[string]string{
		"{@ada example.org:ada":  "leaves a group open",
		"@ada}":                  "has a stray brace",
		"a}b":                    "has a stray brace",
		"{a}b":                   "has a stray brace",
		"{a {b}}":                "opens a group inside another",
		"":                       "has no entries",
		"{} { }":                 "has no entries",
		"@ada$x":                 "has '$', which Tcl reads specially",
		"[exec rm -rf ~]":        "has '['",
		`"@ada example.org:ada"`: `has '"'`,
		"@ada\nopenmaintainer":   `has '\n'`,
		"@ada; openmaintainer":   "has ';'",
		`@ada\ bo`:               `has '\\'`,
	} {
		require.ErrorContains(t, macports.CheckMaintainers(line), problem, line)
	}
}

// A checked line means the same as a Portfile's words, as MacPorts' Tcl
// reads them, as it does read as the port index's list.
func TestACheckedMaintainersLineReadsAsItsWords(t *testing.T) {
	tclsh := testsupport.MacPortsTclsh(t)
	script := strings.Builder{}
	script.WriteString(`proc maintainers {args} {
    foreach entry $args {
        if {[llength $entry] == 0} continue
        set spellings {}
        foreach spelling $entry {
            lappend spellings [binary encode hex [encoding convertto utf-8 $spelling]]
        }
        puts [join $spellings ,]
    }
    puts --
}
`)
	var want strings.Builder
	for _, line := range checkedLines {
		script.WriteString("maintainers " + line + "\n")
		maintainers, err := macports.ReadMaintainers(line)
		require.NoError(t, err, line)
		for _, maintainer := range maintainers {
			spellings := make([]string, len(maintainer))
			for i, spelling := range maintainer {
				spellings[i] = hex.EncodeToString([]byte(spelling))
			}
			want.WriteString(strings.Join(spellings, ",") + "\n")
		}
		want.WriteString("--\n")
	}
	command := exec.CommandContext(t.Context(), tclsh)
	command.Stdin = strings.NewReader(script.String())
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Equal(t, want.String(), string(output))
}

// openmaintainer is added to a maintainers line that has neither keyword.
func TestWithOpenMaintainer(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]string{
		"@ada":                                  "@ada openmaintainer",
		"{@ada example.org:ada}":                "{@ada example.org:ada} openmaintainer",
		"{@ada example.org:ada} openmaintainer": "{@ada example.org:ada} openmaintainer",
		"nomaintainer":                          "nomaintainer",
		"":                                      "openmaintainer",
		"{@ada":                                 "{@ada",
	} {
		require.Equal(t, want, macports.WithOpenMaintainer(line), line)
	}
}

// A program MacPorts installs is found on PATH, else in its prefix, and
// one in neither is said so, naming both (rc7's F5).
func TestAProgramIsFoundOnPathThenInThePrefix(t *testing.T) {
	t.Parallel()
	prefixed := filepath.Join(macports.DefaultPrefix, "bin", "tart")
	look := func(found ...string) func(string) (string, error) {
		return func(name string) (string, error) {
			if slices.Contains(found, name) {
				return "/found/" + name, nil
			}
			return "", errors.New("not here")
		}
	}
	require.Equal(t, "/found/tart", macports.FindProgram(look("tart", prefixed), "tart"))
	require.Equal(t, "/found/"+prefixed, macports.FindProgram(look(prefixed), "tart"))
	require.Empty(t, macports.FindProgram(look(), "tart"))
	require.Equal(t, "tart isn't on PATH or in /opt/local/bin", macports.ProgramMissing("tart"))
}
