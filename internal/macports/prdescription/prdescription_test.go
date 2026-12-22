package prdescription

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/model"
)

// Tested on states what the environment reported, as MacPorts' template
// has it, and the runs behind its results. Without a report it names the
// release and the tools the environment stated, as the engine words them:
// never a Darwin version read as macOS's.
func TestTestedOnSaysWhatTheEnvironmentWas(t *testing.T) {
	tart := []Run{{ID: "tart_7y62p4sigena6xlr", Ref: "dockhand-check-run-x-tahoe-1", Check: "check-11"}}
	tahoe := func(tools model.DeveloperTools) Report {
		return Report{Architecture: "arm64", Release: "macOS 26 (Tahoe) arm64", Tools: tools, Provider: "tart: built in a clean VM"}
	}
	with := func(r Report, observed model.Observed, runs []Run) Report {
		r.Observed, r.Runs = observed, runs
		return r
	}
	workflow := Report{Provider: "github: MacPorts' CI workflow in the author's fork"}
	for _, test := range []struct {
		name   string
		report Report
		want   string
	}{
		{"reported, with Xcode", with(tahoe(model.DeveloperToolsXcode), model.Observed{MacOS: "26.6.2", Build: "25G71", Architecture: "arm64", Xcode: "26.6", XcodeBuild: "17F42", Tools: "26.6.0.0.1781586589"}, tart),
			"macOS 26.6.2 25G71 arm64\nXcode 26.6 17F42 · tart: built in a clean VM (Run ID: tart_7y62p4sigena6xlr - checked in check-11)\n\n"},
		{"reported, with its MacPorts", with(tahoe(model.DeveloperToolsXcode), model.Observed{MacOS: "26.6.2", Build: "25G71", Architecture: "arm64", Xcode: "26.6", XcodeBuild: "17F42", MacPorts: "2.12.6"}, tart),
			"macOS 26.6.2 25G71 arm64\nXcode 26.6 17F42 · MacPorts 2.12.6 · tart: built in a clean VM (Run ID: tart_7y62p4sigena6xlr - checked in check-11)\n\n"},
		{"reported, with the tools", with(tahoe(model.DeveloperToolsCommandLine), model.Observed{MacOS: "26.6.2", Build: "25G71", Architecture: "arm64", Tools: "26.6.0.0.1781586589"},
			append([]Run{{ID: "tart_b3kq9wz0m1xv4ce7", Check: "check-10"}}, tart...)),
			"macOS 26.6.2 25G71 arm64\nCommand Line Tools 26.6.0.0.1781586589 · tart: built in a clean VM (Run IDs: tart_b3kq9wz0m1xv4ce7 - checked in check-10; tart_7y62p4sigena6xlr - checked in check-11)\n\n"},
		{"not reported", tahoe(model.DeveloperToolsXcode), "macOS 26 (Tahoe) arm64\nXcode version not recorded · tart: built in a clean VM\n\n"},
		{"an unknown release", Report{Architecture: "arm64", Release: "Darwin 30 arm64", Provider: "tart: built in a clean VM"}, "Darwin 30 arm64\nDeveloper tools not recorded · tart: built in a clean VM\n\n"},
		{"partly reported, a run of an unknown check", with(tahoe(model.DeveloperToolsXcode), model.Observed{MacOS: "26.6.2", Xcode: "26.6"}, []Run{{ID: "tart_q2w8e4r6t1y3u5i7"}}),
			"macOS 26.6.2 arm64\nXcode 26.6 · tart: built in a clean VM (Run ID: tart_q2w8e4r6t1y3u5i7)\n\n"},
		{"nothing known", Report{Provider: "command: built by the author's own command"}, "Developer tools not recorded · command: built by the author's own command\n\n"},
		{"a workflow run", with(workflow, model.Observed{}, []Run{{ID: "github_q2w8e4r6t1y3u5i7", Ref: "https://github.com/ada/macports-ports/actions/runs/123", Check: "check-11"}}),
			"Developer tools not recorded · github: MacPorts' CI workflow in the author's fork (Run ID: https://github.com/ada/macports-ports/actions/runs/123 - checked in check-11)\n\n"},
		{"a workflow run, its runners' releases reported", with(workflow,
			model.Observed{Builders: []model.BuilderObserved{{Builder: "macos-14", MacOS: "14"}, {Builder: "macos-15", MacOS: "15"}, {Builder: "macos-15-intel", MacOS: "15"}, {Builder: "macos-latest"}}},
			[]Run{{ID: "github_q2w8e4r6t1y3u5i7", Ref: "https://github.com/ada/macports-ports/actions/runs/123", Check: "check-11"}}),
			"macOS 14, 15\nDeveloper tools not recorded · github: MacPorts' CI workflow in the author's fork (Run ID: https://github.com/ada/macports-ports/actions/runs/123 - checked in check-11)\n\n"},
		{"a workflow run, its runners' tools reported", with(workflow,
			model.Observed{Builders: []model.BuilderObserved{
				{Builder: "macos-15", MacOS: "15", Version: "15.8.2", Architecture: "arm64", Xcode: "16.4", Tools: "16.4.0.0.1.1747106510", MacPorts: "2.12.7"},
				{Builder: "macos-26", MacOS: "26"},
				{Builder: "macos-26-intel", Version: "26.7.2", Architecture: "x86_64", Tools: "26.6.0.0.1781586589"},
				{Builder: "macos-latest"},
			}},
			[]Run{{ID: "github_q2w8e4r6t1y3u5i7", Ref: "https://github.com/ada/macports-ports/actions/runs/123", Check: "check-11"}}),
			"macOS 15.8.2 arm64 · Xcode 16.4 · MacPorts 2.12.7 (macos-15)\nmacOS 26 · Developer tools not recorded (macos-26)\nmacOS 26.7.2 x86_64 · Command Line Tools 26.6.0.0.1781586589 (macos-26-intel)\nDeveloper tools not recorded (macos-latest)\n" +
				"github: MacPorts' CI workflow in the author's fork (Run ID: https://github.com/ada/macports-ports/actions/runs/123 - checked in check-11)\n\n"},
		{"a workflow run whose runners named no release", with(workflow, model.Observed{Builders: []model.BuilderObserved{{Builder: "macos-latest"}}}, nil),
			"Developer tools not recorded · github: MacPorts' CI workflow in the author's fork\n\n"},
		{"a run reused in another check", with(tahoe(model.DeveloperToolsXcode), model.Observed{}, []Run{{ID: "tart_a", Check: "check-3", ReusedIn: "check-4"}}),
			"macOS 26 (Tahoe) arm64\nXcode version not recorded · tart: built in a clean VM (Run ID: tart_a - checked in check-3, reused in check-4)\n\n"},
	} {
		require.Equal(t, test.want, test.report.lines(), test.name)
	}
}

// The description's first line names dockhand, and its last line
// dockhand's version, or dockhand alone when the build doesn't know it.
func TestTheSignatureNeedsNoVersion(t *testing.T) {
	require.Equal(t, "Submitted by **[dockhand](https://github.com/herbygillot/dockhand)**", submittedBy)
	require.Equal(t, "- [dockhand](https://github.com/herbygillot/dockhand) ver. v3.1.0", signature("v3.1.0"))
	require.Equal(t, "- [dockhand](https://github.com/herbygillot/dockhand)", signature(" "))
}

// A description dockhand wrote before its first line named dockhand gains
// that line when submitting again rewrites its last line, which named
// dockhand then. One whose Tested on a person edited keeps its old last
// line, and gains nothing; a first line a person took out stays out.
func TestAnOlderDescriptionGainsItsFirstLine(t *testing.T) {
	old := "#### Description\n\nupdate\n\n###### Tested on\n\nmacOS 26\n\nSubmitted by **[dockhand](https://github.com/herbygillot/dockhand)** (ver. v3.0.0)\n"
	fresh := submittedBy + "\n\n#### Description\n\nupdate\n\n###### Tested on\n\nmacOS 26\n\n" + signature("v3.1.0") + "\n"
	merged, sections := Merge(old, old, fresh, false)
	require.Equal(t, fresh, merged)
	require.Equal(t, Refreshed, sections.TestedOn)

	edited := strings.Replace(old, "macOS 26", "macOS 26, and by hand", 1)
	merged, _ = Merge(edited, old, fresh, false)
	require.Equal(t, edited, merged, "its old last line stays, so no first line is added")

	removed := strings.TrimPrefix(fresh, submittedBy+"\n\n")
	merged, _ = Merge(removed, fresh, fresh, false)
	require.Equal(t, removed, merged, "a first line a person took out stays out")

	introduced := "Why now: a CVE.\n\n" + old
	merged, _ = Merge(introduced, old, fresh, false)
	require.True(t, strings.HasPrefix(merged, "Why now: a CVE.\n\n#### Description"), "one a person began otherwise begins as they did")

	// One dockhand began with the plain line, before it was bold, is given
	// the bold one, while it's as dockhand wrote it.
	plain := plainSubmittedBy + "\n\n#### Description\n\nupdate\n\n###### Tested on\n\nmacOS 26\n\n" + signature("v3.1.0") + "\n"
	merged, _ = Merge(plain, plain, fresh, false)
	require.Equal(t, fresh, merged)
	merged, _ = Merge("Why now.\n\n"+plain, plain, fresh, false)
	require.True(t, strings.HasPrefix(merged, "Why now.\n\n"+plainSubmittedBy+"\n"), "a line a person moved stays theirs")
}

// The template's Type(s) are its own, which no caller can change: one
// asked for that isn't one of them is refused by submit.
func TestTheTypesAreTheTemplates(t *testing.T) {
	require.Equal(t, []string{"bugfix", "enhancement", "security fix"}, Types())
	got := Types()
	got[0] = "feature"
	require.Equal(t, "bugfix", Types()[0], "a copy, never the template's own")
	require.True(t, IsType("security fix"))
	require.False(t, IsType("feature"))
	require.Equal(t, "¹⁰", superscript(10))
}

// A merged description rewrites only what dockhand wrote: everything from
// Tested on down while it's as dockhand last wrote it, GitHub's line
// endings aside.
func TestTheMergedDescriptionKeepsOnlyWhatDockhandWrote(t *testing.T) {
	fresh := "#### Description\n\nnew\n\n###### Tested on\n\nnew evidence\n"
	last := "#### Description\n\nold\n\n###### Tested on\n\nold evidence\n"
	merged, sections := Merge("#### Description\n\nmine\n\n###### Tested on\r\n\r\nold evidence\r\n", last, fresh, false)
	require.Equal(t, Refreshed, sections.TestedOn)
	require.Equal(t, "#### Description\n\nmine\n\n###### Tested on\n\nnew evidence\n", merged, "the description stays the person's")
	_, sections = Merge("#### Description\n\nmine\n\n###### Tested on\n\nI built it myself\n", last, fresh, false)
	require.Equal(t, Kept, sections.TestedOn)
	_, sections = Merge("#### Description\n\nmine\n", last, fresh, false)
	require.Equal(t, Absent, sections.TestedOn)
	_, sections = Merge(last, last, last, false)
	require.Equal(t, Current, sections.TestedOn, "dockhand's, and already as it would write it")
}

// The Type(s) are dockhand's while they are what it wrote: refreshed then,
// kept once a person edits them, and replaced by types the person names.
// A description that leaves them out, with Tested on alone, stays without,
// unless types are named, which go before Tested on. The merge says what
// it did to each part, rather than a second reading of its result.
func TestTheMergedDescriptionsTypesAreDockhandsWhileUnchanged(t *testing.T) {
	body := func(description string, ticked []string, evidence string) string {
		var types strings.Builder
		for _, kind := range Types() {
			types.WriteString("- [" + tick(slices.Contains(ticked, kind)) + "] " + kind + "\n")
		}
		return "#### Description\n\n" + description + "\n\n###### Type(s)\n\n" + types.String() + "\n###### Tested on\n\n" + evidence + "\n"
	}
	last := body("jq: update", nil, "old evidence")
	fresh := body("jq: update", []string{"enhancement"}, "new evidence")

	merged, sections := Merge(last, last, fresh, false)
	require.Equal(t, fresh, merged, "all of it as dockhand now writes it: the enhancement an update is, and the new evidence")
	require.Equal(t, Sections{Description: Current, Types: Refreshed, TestedOn: Refreshed}, sections)
	merged, _ = Merge(strings.ReplaceAll(last, "\n", "\r\n"), last, fresh, false)
	require.Contains(t, merged, "- [x] enhancement", "GitHub's line endings aren't a person's edit")
	ticked := body("jq: update", []string{"enhancement"}, "old evidence")
	merged, sections = Merge(ticked, ticked, body("jq: update", []string{"security fix"}, "new evidence"), false)
	require.Equal(t, body("jq: update", []string{"enhancement", "security fix"}, "new evidence"), merged,
		"what dockhand ticked stays ticked, though a person's commit since means it wouldn't tick it now; what's newly true is ticked too")
	require.Equal(t, Refreshed, sections.Types)
	_, sections = Merge(ticked, ticked, body("jq: update", nil, "old evidence"), false)
	require.Equal(t, Sections{Description: Current, Types: Current, TestedOn: Current}, sections, "nothing ticked goes, and nothing new is")

	edited := body("mine", []string{"bugfix"}, "old evidence")
	merged, sections = Merge(edited, last, fresh, false)
	require.Equal(t, body("mine", []string{"bugfix"}, "new evidence"), merged, "Type(s) a person ticked stay theirs")
	require.Equal(t, Sections{Description: Kept, Types: Kept, TestedOn: Refreshed}, sections)
	merged, sections = Merge(edited, last, body("jq: update", []string{"security fix"}, "new evidence"), true)
	require.Equal(t, body("mine", []string{"security fix"}, "new evidence"), merged, "types the person names replace them")
	require.Equal(t, Refreshed, sections.Types)

	elided := "#### Description\n\nmine\n\n###### Tested on\n\nold evidence\n"
	merged, sections = Merge(elided, last, fresh, false)
	require.Equal(t, "#### Description\n\nmine\n\n###### Tested on\n\nnew evidence\n", merged, "a description without Type(s) stays without")
	require.Equal(t, Sections{Description: Kept, Types: Absent, TestedOn: Refreshed}, sections, "Tested on alone is still dockhand's")
	merged, sections = Merge(elided, last, fresh, true)
	require.Equal(t, "#### Description\n\nmine\n\n###### Type(s)\n\n- [ ] bugfix\n- [x] enhancement\n- [ ] security fix\n\n###### Tested on\n\nnew evidence\n", merged,
		"types the person names go before Tested on")
	require.Equal(t, Sections{Description: Kept, Types: Refreshed, TestedOn: Refreshed}, sections)
}

// The Description is dockhand's while it is what dockhand wrote, as the
// Type(s) are: a commit's body written since the pull request opened
// reaches it then (the hugo exercise's re-submitting sshuttle, finding 3).
// One a person edited, or left out, stays so.
func TestTheMergedDescriptionsDescriptionIsDockhandsWhileUnchanged(t *testing.T) {
	types := typesSection([]string{"enhancement"})
	body := func(description string) string {
		return "#### Description\n\n" + description + types + "###### Tested on\n\nevidence\n"
	}
	last := body("")
	fresh := body("Build with Python 3.14, the python PortGroup's default.\n\n")
	merged, sections := Merge(last, last, fresh, false)
	require.Equal(t, fresh, merged)
	require.Equal(t, Refreshed, sections.Description)
	merged, sections = Merge(strings.ReplaceAll(last, "\n", "\r\n"), last, fresh, false)
	require.Contains(t, merged, "Build with Python 3.14", "GitHub's line endings aren't a person's edit")
	require.Equal(t, Refreshed, sections.Description)

	mine := body("What I tested by hand.\n\n")
	merged, sections = Merge(mine, last, fresh, false)
	require.Equal(t, mine, merged, "a person's Description stays theirs")
	require.Equal(t, Kept, sections.Description)
	elided := types + "###### Tested on\n\nevidence\n"
	merged, sections = Merge(elided, last, fresh, false)
	require.Equal(t, elided, merged, "a description without one stays without")
	require.Equal(t, Absent, sections.Description)
}

// The releases MacPorts' CI builds on that no check here did are said
// under the table, so a reviewer knows what the author's check didn't
// cover (field testing, #35157).
func TestUncoveredCIReleasesAreSaid(t *testing.T) {
	facts := Facts{TestedOn: TestedOn{Columns: []string{"macOS 26"}, Rows: []Row{{Port: "tart", Cells: []Cell{{Words: "✓"}}}}, UncoveredCI: "14 and 15"}}
	require.Contains(t, Owned(facts), "\nMacPorts CI also builds on macOS 14 and 15, which was not covered by these checks.\n")
	facts.TestedOn.UncoveredCI = ""
	require.NotContains(t, Owned(facts), "MacPorts CI also builds")
}

// Where a check reused an earlier one's builds over a change that builds
// nothing differently, what changed since is said under the table, a
// sentence of its own (the omnidiff session's note 8).
func TestACarriedReuseIsSaidUnderTheTable(t *testing.T) {
	line := "check-767 reused check-766's builds (commit 3f2a1c9): since then only omnidiff's maintainers changed, which builds nothing differently, and lint ran again on this Portfile"
	facts := Facts{TestedOn: TestedOn{Columns: []string{"macOS 26"}, Rows: []Row{{Port: "omnidiff", Cells: []Cell{{Words: "✓ (check-766)"}}}}, Carried: []string{line}}}
	require.Contains(t, Owned(facts), "| omnidiff | ✓ (check-766) |\n\n"+line+".\n")
	facts.TestedOn.Carried = nil
	require.NotContains(t, Owned(facts), "reused check-766's builds")
}

// A Description says nothing of the change where the one commit's body is
// empty or trailers alone, and nothing else is said there.
func TestADescriptionOfASubjectOnlyCommitSaysNothing(t *testing.T) {
	t.Parallel()
	one := func(message string) Facts { return Facts{Commits: []Commit{{ID: "abc", Message: message}}} }
	require.True(t, SaysNothing(one("py-coremltools: update to 9.0")))
	require.True(t, SaysNothing(one("py-coremltools: update to 9.0\n\nAssisted-by: Claude Code")))
	require.False(t, SaysNothing(one("py-coremltools: update to 9.0\n\nAdds NOTICE's Apache-2 parts to the license.")))
	withNote := one("py-coremltools: update to 9.0")
	withNote.Note = "Tested with a model conversion."
	require.False(t, SaysNothing(withNote))
	require.False(t, SaysNothing(Facts{Commits: []Commit{{Message: "a: x"}, {Message: "b: y"}}}), "a table of commits says what each did")
}

// What dockhand records as written keeps its own text where a person's
// edit was kept, so the next merge still tells them apart: recorded
// merged, an edited Description survived one re-submit (the architecture
// re-synthesis, L1).
func TestWrittenKeepsDockhandsTextWhereAPersonsWasKept(t *testing.T) {
	written := "#### Description\n\nupdate\n\n###### Tested on\n\nmacOS 26\n"
	edited := strings.Replace(written, "update", "What I tested by hand.", 1)
	fresh := strings.Replace(written, "macOS 26", "macOS 26 and 15", 1)
	merged, sections := Merge(edited, written, fresh, false)
	require.Equal(t, Kept, sections.Description)
	require.Contains(t, merged, "What I tested by hand.")
	recorded := Written(merged, written, sections)
	require.Equal(t, fresh, recorded, "dockhand's Description, and the Tested on it refreshed")
	again, sections := Merge(merged, recorded, fresh, false)
	require.Equal(t, Kept, sections.Description, "still theirs on the next submit")
	require.Equal(t, merged, again)
}

// A note that mostly says again what the commit's body says is found: a
// note given before the commit was amended to carry a body read twice
// (field testing, grafana 13.2.4, #35488).
func TestANoteRepeatingTheCommitBodyIsFound(t *testing.T) {
	commit := Commit{Message: "grafana: update to 13.2.4\n\n- Bump Go floor to 1.25\n- Refresh go.vendors\n\nAssisted-By: Claude Code\n"}
	repeats := Facts{Commits: []Commit{commit}, Note: "* bump go floor to 1.25\n* Refresh go.vendors\n* Tested on 26"}
	require.True(t, NoteRepeatsCommits(repeats))
	own := Facts{Commits: []Commit{commit}, Note: "The tests need network access.\nUpstream knows."}
	require.False(t, NoteRepeatsCommits(own))
	require.False(t, NoteRepeatsCommits(Facts{Commits: []Commit{commit}, Note: "Assisted-By: Claude Code"}), "a trailer is no body")
}

// A commit's attribution trailers aren't its Description, a reference
// trailer is, and a note where nothing else is said is the Description
// itself, unquoted, its lines that would begin a heading escaped so that
// submitting again reads it as dockhand's own; beside other text it's
// quoted (field testing, 2026-10-20).
func TestANoteAloneIsTheDescription(t *testing.T) {
	require.Empty(t, commitBody("jq: update to 1.8.1\n\nAssisted-by: Claude Code\nCo-authored-by: Ada <ada@example.org>\nSigned-off-by: Ada <ada@example.org>\nGenerated-By: Dockhand devel"))
	require.Equal(t, "Closes: https://trac.macports.org/ticket/71234", commitBody("jq: update to 1.8.1\n\nCloses: https://trac.macports.org/ticket/71234\nAssisted-by: Claude Code"))

	alone := Facts{Commits: []Commit{{ID: "1234567890abcdef", Message: "jq: update to 1.8.1\n\nAssisted-by: Claude Code\n"}}, Note: "Upstream's tests need network access.\n## Not a heading\n###### Tested on, nor this"}
	body := Compose(alone)
	require.Contains(t, body, "#### Description\n\nUpstream's tests need network access.\n&#35;&#35; Not a heading\n&#35;&#35;&#35;&#35;&#35;&#35; Tested on, nor this\n\n###### Type(s)\n")
	require.NotContains(t, body, "Assisted-by")
	from, to, ok := sectionSpan(body, descriptionHeading)
	require.True(t, ok)
	require.Contains(t, body[from:to], "nor this", "the note stays within the Description")
	at, ok := ownedSpan(body)
	require.True(t, ok)
	require.Equal(t, strings.Index(body, testedOnHeading+"\n"), at, "Tested on is dockhand's heading, not the note's line")
	merged, sections := Merge(body, body, body, false)
	require.Equal(t, body, merged)
	require.Equal(t, Current, sections.Description, "submitting again reads the note as dockhand's own")

	beside := alone
	beside.Commits = []Commit{{ID: "1234567890abcdef", Message: "jq: update to 1.8.1\n\nThe tests are new.\n\nAssisted-by: Claude Code\n"}}
	require.Contains(t, Compose(beside), "The tests are new.\n\n> **Author's note:** Upstream's tests need network access.\n")
}

// A port edited by hand from dockhand's attempt at an update it refused is
// said under Description, with the refusal, before the person's note, and
// the note is no longer the Description alone (Then's item 3).
func TestAHandEditIsSaidInTheDescription(t *testing.T) {
	t.Parallel()
	facts := Facts{Commits: []Commit{{ID: "abc1234", Message: "jq: update to 1.8.1"}}, Note: "Checked the build by hand.",
		HandEdits: []string{"**textproc/jq**: hand edit (dockhand's attempt, adjusted by hand): the update was refused, jq to 1.8.1: version probe is inconclusive"}}
	body := Compose(facts)
	require.Contains(t, body, "- **textproc/jq**: hand edit (dockhand's attempt, adjusted by hand): the update was refused, jq to 1.8.1: version probe is inconclusive\n\n")
	require.Less(t, strings.Index(body, "hand edit ("), strings.Index(body, "Checked the build by hand."))
	facts.Note = ""
	require.False(t, SaysNothing(facts), "the hand edit says something")
}

// GitHub refuses a body past 65,536 characters after the push, so no pull
// request opens: a description past it is trimmed under it, the table's
// rows first, then the runs' names, then the commits' rows, each saying
// what it left out and where the rest is. One within it is untouched (the
// docs dig's I41).
func TestADescriptionPastGitHubsLimitIsTrimmedUnderIt(t *testing.T) {
	t.Parallel()
	columns := []string{"macOS 14 arm64", "macOS 15 arm64", "macOS 26 arm64", "macOS 14 x86_64", "macOS 15 x86_64", "macOS 26 x86_64"}
	var rows []Row
	for i := range 900 {
		row := Row{Port: "py313-dependent-number-" + strings.Repeat("x", i%7)}
		for range columns {
			row.Cells = append(row.Cells, Cell{Words: "built, tests passed"})
		}
		rows = append(rows, row)
	}
	commits := []Commit{{ID: "abc1234", Message: "jq: update to 1.8.1"}, {ID: "def5678", Message: "yq: rebuild for jq 1.8.1"}}
	facts := Facts{Commits: commits, TestedOn: TestedOn{Columns: columns, Rows: rows,
		Reports: []Report{{Release: "macOS 26 (Tahoe) arm64", Provider: "tart: built in a clean VM", Runs: []Run{{ID: "tart_1"}}}}}}
	require.False(t, Fits(compose(facts)), "the case is past the limit")
	body := Compose(facts)
	require.True(t, Fits(body))
	require.Regexp(t, `\| \d+ more ports are left out to keep within GitHub's limit on a description \|( \|){6}\n`, body)
	require.Contains(t, body, "(Run ID: tart_1)", "the runs stay where the rows alone fit")

	var many []Commit
	for i := range 3000 {
		many = append(many, Commit{ID: "abc1234", Message: fmt.Sprintf("py-dependent-%04d: rebuild for python 3.13.9 with a subject long enough to count", i)})
	}
	facts = Facts{Commits: many, TestedOn: TestedOn{Columns: columns, Rows: rows,
		Reports: []Report{{Release: "macOS 26 (Tahoe) arm64", Provider: "tart: built in a clean VM", Runs: []Run{{ID: "tart_1"}}}}}}
	body = Compose(facts)
	require.True(t, Fits(body))
	require.Contains(t, body, "| 900 more ports are left out")
	require.Contains(t, body, "1 run behind these results is left out to keep within GitHub's limit on a description; the author's `dockhand logs` has them.")
	require.Regexp(t, `\d+ more commits are left out of this table to keep within GitHub's limit on a description; the Commits tab lists every one\.`, body)

	small := Facts{Commits: commits[:1], TestedOn: TestedOn{Columns: columns, Rows: rows[:3]}}
	require.Equal(t, compose(small), Compose(small), "one within the limit is as composed")
}

// The dependents a rebuild left out with --except are listed with the
// hand edits, for a reviewer to disagree with (the docs dig's I41).
func TestTheDependentsLeftOutAreListed(t *testing.T) {
	t.Parallel()
	body := Compose(Facts{Commits: []Commit{{ID: "abc1234", Message: "jq: update to 1.8.1"}, {ID: "def5678", Message: "yq: rebuild for jq 1.8.1"}},
		LeftOut: []string{"Left out of the rebuild for jq 1.8.1 with `--except`: **gojq**."}})
	require.Contains(t, body, "\n- Left out of the rebuild for jq 1.8.1 with `--except`: **gojq**.\n\n")
}

// The links each port's edits switched to HTTPS are listed with the hand
// edits, where the one commit's body the Description gives doesn't say so.
func TestTheLinksSwitchedToHTTPSAreSaid(t *testing.T) {
	t.Parallel()
	switched := []HTTPSSwitch{{Port: "jq", Line: "Switches homepage and master_sites to HTTPS."}}
	two := Facts{Commits: []Commit{{ID: "abc1234", Message: "jq: update to 1.8.1\n\nSwitches homepage and master_sites to HTTPS."}, {ID: "def5678", Message: "yq: rebuild for jq 1.8.1"}}, HTTPS: switched}
	require.Contains(t, Compose(two), "\n- **jq**: Switches homepage and master_sites to HTTPS.\n\n")
	one := Facts{Commits: two.Commits[:1], HTTPS: switched}
	body := Compose(one)
	require.Equal(t, 1, strings.Count(body, "Switches homepage and master_sites to HTTPS."), "the commit's body says it")
	require.NotContains(t, body, "**jq**:")
	bare := Facts{Commits: []Commit{{ID: "abc1234", Message: "jq: update to 1.8.1"}}, HTTPS: switched}
	require.Contains(t, Compose(bare), "\n- **jq**: Switches homepage and master_sites to HTTPS.\n")
	require.False(t, SaysNothing(bare))
}

// What the check's builds installed against the port's earlier build is
// said under Tested on, for a reviewer to weigh (Then's item 9).
func TestInstalledFindingsAreSaidUnderTestedOn(t *testing.T) {
	t.Parallel()
	body := Compose(Facts{Commits: []Commit{{ID: "abc1234", Message: "exiv2: update to 0.28.3"}}, TestedOn: TestedOn{Columns: []string{"macOS 26"}, Rows: []Row{{Port: "exiv2", Cells: []Cell{{Words: "✓"}}}},
		Installed: []string{"exiv2: libexiv2.27.dylib is libexiv2.28.dylib now on macOS 26 arm64 against check-12; darktable, gpsbabel link it, and this branch rebuilds each"}}})
	require.Contains(t, body, "\nAgainst the port's earlier build:\n\n- exiv2: libexiv2.27.dylib is libexiv2.28.dylib now on macOS 26 arm64 against check-12; darktable, gpsbabel link it, and this branch rebuilds each\n")
}

// A submission with no finished check names the releases MacPorts CI
// builds on, where they were read, and claims nothing for the others,
// where it said CI would build and test the change: nodejs22's fix for
// macOS 12 went out saying so, and CI builds on 15 and 26 (#204).
func TestNoCheckNamesTheReleasesCIBuildsOn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		tested TestedOn
		want   string
	}{
		{TestedOn{NoCheck: true, CIReleases: "15 and 26"}, "Submitted with `dockhand submit --no-check`; no Dockhand check result is included. MacPorts CI builds on macOS 15 and 26; nothing here covers any other release.\n"},
		{TestedOn{NoCheck: true}, "Submitted with `dockhand submit --no-check`; no Dockhand check result is included.\n"},
		{TestedOn{Pending: true, CIReleases: "15 and 26"}, "No Dockhand check has finished for this commit. This draft lets MacPorts CI run, which builds on macOS 15 and 26; nothing here covers any other release.\n"},
		{TestedOn{Pending: true}, "No Dockhand check has finished for this commit. This draft lets MacPorts CI run.\n"},
	} {
		owned := Owned(Facts{TestedOn: c.tested})
		require.Contains(t, owned, "###### Tested on\n\n"+c.want)
		require.NotContains(t, owned, "will build and test")
		require.NotContains(t, owned, "before a Dockhand check is complete")
	}
}

// A submission's description whose record was lost: GitHub took the whole
// text, but dockhand's record is still the last one, so the next commit's
// merge read every part as a person's and rewrote none (#157). Settled,
// the record is what landed: whole where GitHub has the whole text, and
// part by part otherwise, a part a person edited staying as recorded, so
// the merge keeps it as theirs (#191).
func TestADescriptionThatLandedIsRecordedAsWritten(t *testing.T) {
	body := func(description, evidence string) string {
		return "#### Description\n\n" + description + "\n\n###### Tested on\n\n" + evidence + "\n"
	}
	a, b, c := body("jq: update to 1.7", "1.7's evidence"), body("jq: update to 1.8", "1.8's evidence"), body("jq: update to 1.8.1", "1.8.1's evidence")

	// #157: the merge after a lost record keeps B as a person's.
	merged, sections := Merge(b, a, c, false)
	require.Equal(t, b, merged, "the failing case: what landed reads as a person's")
	require.Equal(t, Kept, sections.TestedOn)

	recorded := Landed(strings.ReplaceAll(b, "\n", "\r\n"), b, b, a)
	require.Equal(t, b, recorded, "the whole text landed")
	merged, sections = Merge(b, recorded, c, false)
	require.Equal(t, c, merged, "settled, the next commit's text replaces it")
	require.Equal(t, Sections{Description: Refreshed, Types: Absent, TestedOn: Refreshed}, sections)

	// A person edited the Description on GitHub after it landed: Tested on
	// landed, the Description stays as recorded, and the merge keeps the
	// person's edit.
	edited := body("my own words", "1.8's evidence")
	recorded = Landed(edited, b, b, a)
	require.Equal(t, body("jq: update to 1.7", "1.8's evidence"), recorded)
	merged, sections = Merge(edited, recorded, c, false)
	require.Equal(t, body("my own words", "1.8.1's evidence"), merged)
	require.Equal(t, Kept, sections.Description)

	// Nothing landed: the record stays.
	require.Equal(t, a, Landed(a, b, b, a))

	// Nothing recorded before, as a pull request found with no record:
	// what landed is taken part by part all the same. Tested on landed and
	// the Description is a person's, so the record is what dockhand wrote,
	// and the merge keeps the person's part (#157's last case, #191).
	recorded = Landed(edited, b, b, "")
	require.Equal(t, b, recorded)
	merged, sections = Merge(edited, recorded, c, false)
	require.Equal(t, body("my own words", "1.8.1's evidence"), merged)
	require.Equal(t, Kept, sections.Description)
	require.Empty(t, Landed(body("my own words", "their evidence"), b, b, ""), "nothing landed and nothing recorded")
}

// A no-check submission's earlier passing check names every file changed
// since, with what happened to it, in a list a reviewer opens: a sentence
// named four, each "changed", a removed one too (#391). A path with a
// control character is quoted, and a list past GitHub's limit says how
// many it left out and where they are.
func TestAnEarlierPassNamesEveryFileAndWhatHappenedToIt(t *testing.T) {
	t.Parallel()
	earlier := &EarlierPass{Check: "check-799", Commit: "1a2b3c4", Files: []ChangedFile{
		{Path: "textproc/jq/Portfile", Change: FileChanged},
		{Path: "textproc/jq/files/patch-new.diff", Change: FileAdded},
		{Path: "textproc/jq/files/patch-old.diff", Change: FileRemoved},
		{Path: "textproc/jq/files/odd\nname`.diff", Change: FileAdded},
	}}
	owned := Owned(Facts{TestedOn: TestedOn{NoCheck: true, EarlierPass: earlier}})
	require.Contains(t, owned, "Submitted with `dockhand submit --no-check`; no Dockhand check result is included.\n\n"+
		"An earlier commit was checked: check-799 passed for 1a2b3c4. Since then 4 files have changed, which no check here covers; the files submitted here were not checked.\n\n"+
		"<details>\n<summary>Files changed since check-799</summary>\n\n"+
		"- `textproc/jq/Portfile` changed\n"+
		"- `textproc/jq/files/patch-new.diff` added\n"+
		"- `textproc/jq/files/patch-old.diff` removed\n"+
		"- `` \"textproc/jq/files/odd\\nname`.diff\" `` added\n"+
		"\n</details>\n")

	one := Owned(Facts{TestedOn: TestedOn{NoCheck: true, EarlierPass: &EarlierPass{Check: "check-799", Commit: "1a2b3c4", Files: earlier.Files[:1]}}})
	require.Contains(t, one, "Since then 1 file has changed")

	many := &EarlierPass{Check: "check-799", Commit: "1a2b3c4"}
	for i := range 4000 {
		many.Files = append(many.Files, ChangedFile{Path: fmt.Sprintf("textproc/jq/files/patch-%04d-with-a-long-name.diff", i), Change: FileAdded})
	}
	body := Compose(Facts{TestedOn: TestedOn{NoCheck: true, EarlierPass: many}})
	require.True(t, Fits(body))
	require.Contains(t, body, "Since then 4000 files have changed")
	require.Contains(t, body, "- `textproc/jq/files/patch-0000-with-a-long-name.diff` added\n")
	require.Regexp(t, "- [0-9,]+ more files are left out to keep within GitHub's limit on a description\\.\n\n</details>", body)
	require.Equal(t, 4000, len(many.Files), "the facts given aren't trimmed in place")

	// A list not even one row of fits is said in a line (Codex's review of
	// #391).
	long := &EarlierPass{Check: "check-799", Commit: "1a2b3c4", Files: []ChangedFile{{Path: strings.Repeat("p", Limit), Change: FileAdded}}}
	body = Compose(Facts{TestedOn: TestedOn{NoCheck: true, EarlierPass: long}})
	require.True(t, Fits(body))
	require.Contains(t, body, "Since then 1 file has changed, which no check here covers; the files submitted here were not checked.\n\nThe files are left out to keep within GitHub's limit on a description.\n")
	require.NotContains(t, body, "<details>")

	spaced := Owned(Facts{TestedOn: TestedOn{NoCheck: true, EarlierPass: &EarlierPass{Check: "check-799", Commit: "1a2b3c4", Files: []ChangedFile{{Path: " notes.txt ", Change: FileAdded}}}}})
	require.Contains(t, spaced, "- `\" notes.txt \"` added\n")
}

// A source move the one commit's body gives wrapped, as tidy writes it,
// isn't said again as a line of its own, and a note giving it on one line
// repeats the body (#404).
func TestAWrappedBodyLineIsSaidOnce(t *testing.T) {
	line := "Fetches release 2.5.0's mindforger_2.5.0_tarball.tgz, which carries the repository's Git submodules (deps/cmark-gfm), instead of a Git checkout."
	commit := Commit{ID: "abc1234", Message: "mindforger: update to 2.5.0\n\nUpdates from 2.0.0.\nFetches release 2.5.0's mindforger_2.5.0_tarball.tgz, which carries the\nrepository's Git submodules (deps/cmark-gfm), instead of a Git checkout.\n"}
	facts := Facts{Commits: []Commit{commit}, Sources: []HTTPSSwitch{{Port: "mindforger", Line: line}}}
	require.Empty(t, facts.httpsLines())
	require.True(t, NoteRepeatsCommits(Facts{Commits: []Commit{commit}, Note: line}))
}
