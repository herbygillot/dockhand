// Package prdescription is the description of a pull request against
// macports/macports-ports, as MacPorts' template has it
// (.github/PULL_REQUEST_TEMPLATE.md): its headings and Type(s), what each
// part claims, from facts the engine establishes, and how submitting again
// updates a description, keeping what a person edited (the architecture
// review's finding 5). It composes and merges a document without a store,
// a repository, a provider, or the engine: the engine supplies the facts,
// in words where they're its own, observes the description as it stands,
// and publishes it.
package prdescription

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/herbygillot/dockhand/internal/buildinfo"
	"github.com/herbygillot/dockhand/internal/macports/commitmsg"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/prose"
)

// The MacPorts pull request template's headings.
const (
	descriptionHeading  = "#### Description"
	typesHeading        = "###### Type(s)"
	testedOnHeading     = "###### Tested on"
	verificationHeading = "###### Verification"
)

// types are the template's Type(s) choices.
var types = []string{"bugfix", "enhancement", "security fix"}

// Types are the template's Type(s) choices, in its order.
func Types() []string { return slices.Clone(types) }

// IsType reports one of the template's Type(s) choices.
func IsType(kind string) bool { return slices.Contains(types, kind) }

var cve = regexp.MustCompile(`\bCVE-\d{4}-\d{4,}\b`)

// Facts are what a description can claim, each established by the
// engine: the commits, the ports the branch adds, the person's note and
// Type(s), what the checks found (TestedOn), and the checklist's answers
// (Verification).
type Facts struct {
	Commits  []Commit
	NewPorts []NewPort
	// Reviewed are the person's decisions on what held the submission,
	// each "jq license-changed: acceptable because …", which the
	// Description gives after the note, quoted as it is (the person's
	// voice, Then's item 13).
	Reviewed []string
	// Note is the person's own note, which the Description gives after
	// what dockhand wrote there.
	Note string
	// HandEdits are the ports edited by hand from dockhand's attempt at an
	// update it refused, each a line with the refusal (update --hand-edit),
	// which the Description gives before the note.
	HandEdits []string
	// LeftOut are the dependents a rebuild left out with --except, each a
	// line naming the rebuild and them, which the Description gives with
	// the hand edits, so a reviewer can disagree (the docs dig's I41).
	LeftOut []string
	// HTTPS are the links each port's edits switched to https, which the
	// Description says beside the hand edits where it doesn't give the one
	// commit's body that says so.
	HTTPS []HTTPSSwitch
	// Sources are each port's move of its GitHub source, the line tidy's
	// commit body gives (model.SourceMove.Words), said as HTTPS is.
	Sources []HTTPSSwitch
	// CommitsLeftOut is how many commits' rows the commits' table leaves
	// out to keep the description within GitHub's limit (Compose).
	CommitsLeftOut int
	// Types are the Type(s) the person named; Updated is true when
	// dockhand wrote every commit and one is an update it made, a new
	// release, which the template calls an enhancement unless Types says
	// otherwise. A commit citing a CVE is a security fix.
	Types   []string
	Updated bool
	// TestedOn is what the checks found, and Verification the checklist.
	TestedOn         TestedOn
	Verification     Verification
	SkipNotification bool
	// Version is dockhand's release, which the last line gives; empty
	// where the build doesn't know it.
	Version string
}

// Commit is one commit the pull request carries.
type Commit struct {
	ID, Message string
}

// subject is a commit's first line.
func (c Commit) subject() string {
	subject, _, _ := strings.Cut(strings.TrimSpace(c.Message), "\n")
	return subject
}

// EarlierPass is a no-check submission's last passing check of an earlier
// commit: its name, check-799, its commit, short, and every file changed
// since, with what happened to it (#391), only those the branch itself
// changes. MasterMoved says the branch's master commit is another than
// the check's, by a rebase or its undo. FilesLeftOut counts those left out to keep the
// description within GitHub's limit (Compose).
type EarlierPass struct {
	Check, Commit string
	Files         []ChangedFile
	FilesLeftOut  int
	MasterMoved   bool
}

// ChangedFile is a file changed since an earlier check, and how.
type ChangedFile struct {
	Path   string
	Change FileChange
}

// FileChange is what happened to a file: changed, added, or removed.
type FileChange int

const (
	FileChanged FileChange = iota
	FileAdded
	FileRemoved
)

func (c FileChange) String() string {
	switch c {
	case FileAdded:
		return "added"
	case FileRemoved:
		return "removed"
	default:
		return "changed"
	}
}

// NewPort is a port a branch adds: its name and version, its one line,
// its homepage, and its license in a person's words.
type NewPort struct {
	Name, Version, Description, Homepage, License string
}

// TestedOn is what the checks found: nothing, where the submission has no
// check (NoCheck) or none has finished (Pending); otherwise what each
// environment reported (Reports), and the table of each port's result in
// each environment (Columns, Rows).
type TestedOn struct {
	NoCheck, Pending bool
	// EarlierPass is, with NoCheck, the branch's last check that passed on
	// an earlier commit and the files changed since (#246); nil where none
	// stands.
	EarlierPass *EarlierPass
	Reports     []Report
	Columns     []string
	Rows        []Row
	// Carried are the sentences under the table that say where a check
	// reused an earlier check's builds over a change that builds nothing
	// differently, what changed since: "check-767 reused check-766's
	// builds (commit 3f2a1c9): since then only omnidiff's maintainers
	// changed, which builds nothing differently, and lint ran again on
	// this Portfile".
	Carried []string
	// UncoveredCI are the macOS releases MacPorts' CI builds on that no
	// check here built on, in words, "14 and 15", which a note under the
	// table says.
	UncoveredCI string
	// CIReleases are the macOS releases MacPorts' CI builds on, in words,
	// "15 and 26", which a submission with no finished check names, and
	// claims nothing for the others; empty where they couldn't be read
	// (#204).
	CIReleases string
	// Installed are what the check's builds installed and configure found
	// against the port's earlier build, a line each, as the check's
	// report says them (Then's item 9): a moved library with its
	// dependents and which of them the branch rebuilds.
	Installed []string
	// RowsLeftOut and RunsLeftOut are how many of the table's rows, and
	// of the reports' run names, are left out to keep the description
	// within GitHub's limit (Compose).
	RowsLeftOut, RunsLeftOut int
}

// HTTPSSwitch is a port's plain-HTTP links its edits switched to https:
// the line tidy's commit body gives, "Switches homepage and master_sites
// to HTTPS.".
type HTTPSSwitch struct {
	Port, Line string
}

// httpsLines are the source moves and HTTPS switches the Description
// says, each a line naming its port: those the one commit's body, which
// it gives, doesn't.
func (facts Facts) httpsLines() []string {
	var lines []string
	for _, switched := range append(slices.Clone(facts.Sources), facts.HTTPS...) {
		// Compared as words: tidy wraps the body the line is in (#404).
		if len(facts.Commits) == 1 && strings.Contains(comparable(commitBody(facts.Commits[0].Message)), comparable(switched.Line)) {
			continue
		}
		lines = append(lines, "**"+switched.Port+"**: "+switched.Line)
	}
	return lines
}

// Limit is the most characters GitHub takes in a pull request's body: one
// longer is refused, so the push succeeds and no pull request opens.
const Limit = 65536

// more is a count of more of a noun, with its verb: "1 more port is",
// "508 more ports are".
func more(n int, noun string) string {
	_, nouns, _ := strings.Cut(prose.Plural(n, noun), " ")
	return fmt.Sprintf("%s more %s %s", prose.Count(n), nouns, isAre(n))
}

// isAre is the verb for a count of things.
func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// Fits reports a body within Limit, counted in characters: Compose's
// always is, and a merged one may not be, where a person's own part is
// long.
func Fits(body string) bool { return utf8.RuneCountInString(body) <= Limit }

// Report is one environment's report: what it observed of itself, its
// architecture and its release and tools as the environment states them,
// for what it didn't report, who built it, in words, and the runs behind
// it.
type Report struct {
	Observed model.Observed
	// Architecture is the environment's, where its report names none;
	// Release is its release and architecture as the environment states
	// them, "macOS 26 (Tahoe) arm64", for a report that names no macOS.
	Architecture, Release string
	Tools                 model.DeveloperTools
	// Provider is who built it, in words: "tart: built in a clean VM".
	Provider string
	Runs     []Run
}

// Run is a provider run behind a report: dockhand's ID, the provider's
// reference, the check it was in, and the check that reused what it
// built.
type Run struct {
	ID, Ref, Check, ReusedIn string
}

// Row is one port's results, a cell for each column.
type Row struct {
	Port  string
	Cells []Cell
}

// Cell is one result in words, and the reason it gave for not wholly
// passing, which a note under the table says.
type Cell struct {
	Words, Reason string
}

// Verification are the checklist's answers: which items the facts tick,
// and what a note beside an item says.
type Verification struct {
	RulesPassed, Squashed bool
	// Searched is true where other open pull requests were looked for,
	// and Others the numbers of those found.
	Searched bool
	Others   []int
	// Built is true where every port passed or was accepted; AsksTests
	// where the tests item is asked, and TestsPassed where it's ticked.
	Built, AsksTests, TestsPassed bool
	// TestedBinaries and Variants are ticked by the person's statements,
	// or Variants by a check of each variant, which VariantsNote says.
	TestedBinaries, Variants bool
	VariantsNote             string
}

// Compose writes the description in the template's sections, ticking only
// what the facts establish. One past GitHub's Limit, as a large revbump
// checked on six releases can be, is trimmed under it, the generated parts
// first and each saying what it left out and where the rest is: the
// table's rows, then the reports' run names, then the commits' rows.
func Compose(facts Facts) string {
	body := compose(facts)
	if Fits(body) {
		return body
	}
	tested := &facts.TestedOn
	if earlier := tested.EarlierPass; earlier != nil && len(earlier.Files) > 0 {
		trimmed := *earlier
		tested.EarlierPass = &trimmed
		all, files := earlier.Files, len(earlier.Files)
		kept := keepWithin(files, func(n int) bool {
			trimmed.Files, trimmed.FilesLeftOut = all[:n], earlier.FilesLeftOut+files-n
			return Fits(compose(facts))
		})
		trimmed.Files, trimmed.FilesLeftOut = all[:kept], earlier.FilesLeftOut+files-kept
		if body = compose(facts); Fits(body) {
			return body
		}
	}
	if rows := len(tested.Rows); rows > 0 {
		all := tested.Rows
		kept := keepWithin(rows, func(n int) bool {
			tested.Rows, tested.RowsLeftOut = all[:n], rows-n
			return Fits(compose(facts))
		})
		tested.Rows, tested.RowsLeftOut = all[:kept], rows-kept
		if body = compose(facts); Fits(body) {
			return body
		}
	}
	for i := range tested.Reports {
		tested.RunsLeftOut += len(tested.Reports[i].Runs)
		tested.Reports[i].Runs = nil
	}
	if body = compose(facts); Fits(body) || len(facts.Commits) < 2 {
		return body
	}
	all := facts.Commits
	kept := keepWithin(len(all), func(n int) bool {
		facts.Commits, facts.CommitsLeftOut = all[:n], len(all)-n
		return Fits(compose(facts))
	})
	// The table stays a table, a commit in it at least.
	kept = max(kept, 2)
	facts.Commits, facts.CommitsLeftOut = all[:kept], len(all)-kept
	return compose(facts)
}

// keepWithin is the most of n things kept that within reports fits, by
// halving; none where even none doesn't.
func keepWithin(n int, within func(int) bool) int {
	low, high := 0, n
	for low < high {
		mid := (low + high + 1) / 2
		if within(mid) {
			low = mid
		} else {
			high = mid - 1
		}
	}
	return low
}

func compose(facts Facts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s\n\n", submittedBy, descriptionHeading)
	// A new port is said as its Portfile says it, for a reviewer who has
	// never heard of it (the txt run's finding 4). Its Type(s) stay as
	// they are: MacPorts' automation labels a new Portfile a submission.
	for _, port := range facts.NewPorts {
		fmt.Fprintf(&b, "New port **%s** %s", port.Name, port.Version)
		if port.Description != "" {
			fmt.Fprintf(&b, ": %s", port.Description)
		}
		b.WriteString("\n")
		if port.Homepage != "" {
			fmt.Fprintf(&b, "\n- homepage: %s", port.Homepage)
		}
		if port.License != "" {
			fmt.Fprintf(&b, "\n- license: %s", port.License)
		}
		b.WriteString("\n\n")
	}
	// Where nothing else would be said, the note is the Description
	// itself, unquoted (field testing, 2026-10-20).
	https := facts.httpsLines()
	alone := facts.Note != "" && len(facts.Reviewed) == 0 && len(facts.NewPorts) == 0 && len(facts.HandEdits) == 0 && len(https) == 0 && len(facts.Commits) == 1 && commitBody(facts.Commits[0].Message) == ""
	if len(facts.Commits) == 1 {
		if text := commitBody(facts.Commits[0].Message); text != "" {
			fmt.Fprintf(&b, "%s\n\n", text)
		}
	} else {
		fmt.Fprintln(&b, "| Commit | Port | Change |")
		fmt.Fprintln(&b, "| --- | --- | --- |")
		for _, commit := range facts.Commits {
			ports, change, ok := strings.Cut(commit.subject(), ":")
			if !ok {
				ports, change = "", commit.subject()
			}
			fmt.Fprintf(&b, "| %s | %s | %s |\n", model.ObjectID(commit.ID).Short(), escape(ports), escape(change))
		}
		fmt.Fprintln(&b)
		if facts.CommitsLeftOut > 0 {
			fmt.Fprintf(&b, "%s left out of this table to keep within GitHub's limit on a description; the Commits tab lists every one.\n\n", more(facts.CommitsLeftOut, "commit"))
		}
	}
	for _, line := range facts.HandEdits {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	for _, line := range facts.LeftOut {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	for _, line := range https {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	if len(facts.HandEdits)+len(facts.LeftOut)+len(https) > 0 {
		b.WriteString("\n")
	}
	switch {
	case alone:
		b.WriteString(plainNote(facts.Note))
	case facts.Note != "":
		b.WriteString(noteWords(facts.Note))
	}
	b.WriteString(reviewedWords(facts.Reviewed))
	ticked := slices.Clone(facts.Types)
	if len(ticked) == 0 && facts.Updated {
		ticked = append(ticked, "enhancement")
	}
	for _, commit := range facts.Commits {
		if cve.MatchString(commit.Message) && !slices.Contains(ticked, "security fix") {
			ticked = append(ticked, "security fix")
		}
	}
	b.WriteString(typesSection(ticked))
	b.WriteString(Owned(facts))
	return b.String()
}

// noteWords is a person's note as the Description gives it, a quote led
// by "Author's note:", so a reviewer tells it from what dockhand wrote. A
// quote also keeps any of its lines from beginning a heading, which would
// end the Description there (sectionSpan), and submitting again would
// read the rest of the note as a part dockhand doesn't write.
func noteWords(note string) string {
	var b strings.Builder
	for i, line := range strings.Split(note, "\n") {
		if i == 0 {
			line = "**Author's note:** " + line
		}
		fmt.Fprintln(&b, strings.TrimRight("> "+line, " \t"))
	}
	b.WriteString("\n")
	return b.String()
}

// reviewedWords are the person's decisions on what held the submission, a
// quote led by "Reviewed:", as the note is, so a reviewer reads them as
// the person's and none of their lines begins a heading; nothing where
// there are none.
func reviewedWords(reviewed []string) string {
	if len(reviewed) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("> **Reviewed:**\n")
	for _, line := range reviewed {
		fmt.Fprintf(&b, "> - %s\n", strings.ReplaceAll(strings.TrimSpace(line), "\n", " "))
	}
	b.WriteString("\n")
	return b.String()
}

// plainNote is a person's note as the whole Description, where nothing
// else is said. A line that would begin a heading has its leading #s
// written as &#35;, which reads the same, so it ends no part
// (sectionSpan) and names none (ownedSpan), and submitting again reads the
// note as dockhand's own.
func plainNote(note string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(note, "\n"), "\n") {
		rest := strings.TrimLeft(line, " ")
		if indent := len(line) - len(rest); indent < 4 && strings.HasPrefix(rest, "#") {
			hashes := len(rest) - len(strings.TrimLeft(rest, "#"))
			line = line[:indent] + strings.Repeat("&#35;", hashes) + rest[hashes:]
		}
		fmt.Fprintln(&b, strings.TrimRight(line, " \t"))
	}
	b.WriteString("\n")
	return b.String()
}

// typesSection is a description's Type(s), with these ticked.
func typesSection(ticked []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", typesHeading)
	for _, kind := range types {
		fmt.Fprintf(&b, "- [%s] %s\n", tick(slices.Contains(ticked, kind)), kind)
	}
	b.WriteString("\n")
	return b.String()
}

// tickedTypes are the Type(s) a Type(s) part as dockhand writes it ticks.
func tickedTypes(section string) []string {
	var ticked []string
	for _, line := range strings.Split(section, "\n") {
		for _, kind := range types {
			if strings.TrimSpace(line) == "- [x] "+kind {
				ticked = append(ticked, kind)
			}
		}
	}
	return ticked
}

// earlierPass says a no-check submission's earlier passing check, where
// there is one, how many files changed since, and that the files now
// submitted were not checked; every file is named under it, with what
// happened to it, in a list a reviewer opens (#391), where a sentence had
// named four, each "changed", a removed one too.
func earlierPass(b *strings.Builder, tested TestedOn) {
	earlier := tested.EarlierPass
	if earlier == nil {
		return
	}
	count := len(earlier.Files) + earlier.FilesLeftOut
	verb := "have"
	if count == 1 {
		verb = "has"
	}
	if count == 0 {
		since := "none of the files the branch changes differ"
		if earlier.MasterMoved {
			since = "the branch has moved to another master commit, and none of the files it changes differ"
		}
		fmt.Fprintf(b, "\nAn earlier commit was checked: %s passed for %s. Since then %s; the files submitted here were not checked.\n", earlier.Check, earlier.Commit, since)
		return
	}
	moved := ""
	if earlier.MasterMoved {
		moved = " The branch has moved to another master commit since; only files the branch changes, then or now, are counted."
	}
	fmt.Fprintf(b, "\nAn earlier commit was checked: %s passed for %s. Since then %s %s changed, which no check here covers; the files submitted here were not checked.%s\n",
		earlier.Check, earlier.Commit, prose.Plural(count, "file"), verb, moved)
	// Neither the Files changed tab nor a git diff from the check's commit
	// is this list, so none is named for the rest (Codex's reviews of
	// #391).
	leftOut := "left out to keep within GitHub's limit on a description."
	if len(earlier.Files) == 0 {
		fmt.Fprintf(b, "\nThe files are %s\n", leftOut)
		return
	}
	fmt.Fprintf(b, "\n<details>\n<summary>Files changed since %s</summary>\n\n", earlier.Check)
	for _, file := range earlier.Files {
		fmt.Fprintf(b, "- %s %s\n", codeSpan(filePath(file.Path)), file.Change)
	}
	if earlier.FilesLeftOut > 0 {
		fmt.Fprintf(b, "- %s %s\n", more(earlier.FilesLeftOut, "file"), leftOut)
	}
	fmt.Fprint(b, "\n</details>\n")
}

// filePath is a path as one line of Markdown: a path with a control
// character, as git allows, is said quoted, so it can't end its item, and
// so is one with a space at each end, which a code span would drop.
func filePath(path string) string {
	if strings.ContainsFunc(path, unicode.IsControl) || strings.HasPrefix(path, " ") && strings.HasSuffix(path, " ") {
		return strconv.Quote(path)
	}
	return path
}

// Owned is the part of the description dockhand keeps up to date: Tested
// on through Verification.
func Owned(facts Facts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", testedOnHeading)
	tested := facts.TestedOn
	switch {
	// What's said is what was read, MacPorts CI's releases, and nothing is
	// promised of the change: "MacPorts CI will build and test this change"
	// went out for a fix only macOS 12 builds, where CI builds on 15 and 26
	// (#204, in architecture's words).
	case tested.NoCheck && tested.CIReleases != "":
		fmt.Fprintf(&b, "Submitted with `dockhand submit --no-check`; no Dockhand check result is included. MacPorts CI builds on macOS %s; nothing here covers any other release.\n", tested.CIReleases)
		earlierPass(&b, tested)
	case tested.NoCheck:
		fmt.Fprintln(&b, "Submitted with `dockhand submit --no-check`; no Dockhand check result is included.")
		earlierPass(&b, tested)
	case tested.Pending && tested.CIReleases != "":
		fmt.Fprintf(&b, "No Dockhand check has finished for this commit. This draft lets MacPorts CI run, which builds on macOS %s; nothing here covers any other release.\n", tested.CIReleases)
	case tested.Pending:
		fmt.Fprintln(&b, "No Dockhand check has finished for this commit. This draft lets MacPorts CI run.")
	default:
		for _, report := range tested.Reports {
			b.WriteString(report.lines())
		}
		fmt.Fprint(&b, "| Port |")
		for _, column := range tested.Columns {
			fmt.Fprintf(&b, " %s |", escape(column))
		}
		fmt.Fprint(&b, "\n| --- |")
		for range tested.Columns {
			fmt.Fprint(&b, " --- |")
		}
		fmt.Fprintln(&b)
		var notes reasonNotes
		for _, row := range tested.Rows {
			fmt.Fprintf(&b, "| %s |", row.Port)
			for i, cell := range row.Cells {
				words := cell.Words
				if cell.Reason != "" && i < len(tested.Columns) {
					words += notes.mark(cell.Reason, row.Port, tested.Columns[i])
				}
				fmt.Fprintf(&b, " %s |", words)
			}
			fmt.Fprintln(&b)
		}
		if tested.RowsLeftOut > 0 {
			fmt.Fprintf(&b, "| %s left out to keep within GitHub's limit on a description |%s\n", more(tested.RowsLeftOut, "port"), strings.Repeat(" |", len(tested.Columns)))
		}
		b.WriteString(notes.String())
		if tested.RunsLeftOut > 0 {
			fmt.Fprintf(&b, "\n%s behind these results %s left out to keep within GitHub's limit on a description; the author's `dockhand logs` has them.\n", prose.Plural(tested.RunsLeftOut, "run"), isAre(tested.RunsLeftOut))
		}
		for _, line := range tested.Carried {
			fmt.Fprintf(&b, "\n%s.\n", escape(line))
		}
		if tested.UncoveredCI != "" {
			fmt.Fprintf(&b, "\nMacPorts CI also builds on macOS %s, which was not covered by these checks.\n", tested.UncoveredCI)
		}
		if len(tested.Installed) > 0 {
			fmt.Fprint(&b, "\nAgainst the port's earlier build:\n\n")
			for _, line := range tested.Installed {
				fmt.Fprintf(&b, "- %s\n", escape(line))
			}
		}
	}
	answers := facts.Verification
	fmt.Fprintf(&b, "\n%s\n\nHave you\n\n", verificationHeading)
	item := func(done bool, text, note string) {
		if note != "" {
			text += " " + note
		}
		fmt.Fprintf(&b, "- [%s] %s\n", tick(done), text)
	}
	item(answers.RulesPassed, "followed our [Commit Message Guidelines](https://trac.macports.org/wiki/CommitMessages)?", "")
	item(answers.Squashed, "squashed and [minimized your commits](https://guide.macports.org/#project.github)?", "")
	others := ""
	if !answers.Searched {
		others = "(dockhand could not search)"
	} else if len(answers.Others) > 0 {
		var links []string
		for _, number := range answers.Others {
			links = append(links, fmt.Sprintf("#%d", number))
		}
		others = "(open for the same ports: " + strings.Join(links, ", ") + ")"
	}
	item(answers.Searched && len(answers.Others) == 0, "checked that there aren't other open [pull requests](https://github.com/macports/macports-ports/pulls) for the same change?", others)
	item(citesTickets(facts.Commits), "referenced existing tickets on [Trac](https://trac.macports.org/wiki/Tickets) with full URL in commit message?", "")
	item(answers.Built, "checked your Portfile with `port lint`?", "")
	if answers.AsksTests {
		item(answers.TestsPassed, "tried existing tests with `sudo port test`?", "")
	}
	item(answers.Built, "tried a full install with `sudo port -vst install`?", installNote(answers.Built))
	item(answers.TestedBinaries, "tested basic functionality of all binary files?", "")
	item(answers.Variants, "checked that the Portfile's most important [variants](https://trac.macports.org/wiki/Variants) haven't been broken?", answers.VariantsNote)
	if facts.SkipNotification {
		fmt.Fprint(&b, "\n[skip notification]\n")
	}
	// A comment, which GitHub doesn't show, ends the checklist's list:
	// Markdown would take dockhand's line, a list item after a blank line,
	// for the checklist's last item, and space the checklist out for it.
	fmt.Fprintf(&b, "\n%s\n\n%s\n", listEnd, signature(facts.Version))
	return b.String()
}

// installNote says how dockhand built, beside the install item it ticks.
func installNote(built bool) string {
	if !built {
		return ""
	}
	return "(Dockhand builds from source, as MacPorts CI does, without trace mode)"
}

// lines are one environment's lines under Tested on, as MacPorts'
// template has them: the macOS version, build, and architecture, then
// Xcode's version and build or the Command Line Tools', as the environment
// reported them, then who built it, and in which runs of which checks. An
// environment of several builders, as MacPorts' workflow has, gives the
// releases they reported, "macOS 14, 15, 26", or, where a builder
// reported its tools, a line for each builder, named. What it didn't
// report is said by the release's name and the tools the environment
// stated, and never by the Darwin version, which isn't macOS's.
func (r Report) lines() string {
	var b strings.Builder
	observed := r.Observed
	if slices.ContainsFunc(observed.Builders, model.BuilderObserved.ToolsKnown) {
		for _, builder := range observed.Builders {
			fmt.Fprintln(&b, builderLine(builder))
		}
		fmt.Fprintf(&b, "%s%s\n\n", r.Provider, runWords(r.Runs))
		return b.String()
	}
	var releases []string
	for _, builder := range observed.Builders {
		if builder.MacOS != "" && !slices.Contains(releases, builder.MacOS) {
			releases = append(releases, builder.MacOS)
		}
	}
	switch {
	case observed.MacOS != "":
		fmt.Fprintln(&b, strings.Join(nonEmpty("macOS", observed.MacOS, observed.Build, cmp.Or(observed.Architecture, r.Architecture)), " "))
	case len(releases) > 0:
		fmt.Fprintln(&b, "macOS "+strings.Join(releases, ", "))
	case r.Release != "":
		fmt.Fprintln(&b, r.Release)
	}
	var tools string
	switch {
	case observed.Xcode != "":
		tools = strings.Join(nonEmpty("Xcode", observed.Xcode, observed.XcodeBuild), " ")
	case observed.Tools != "":
		tools = "Command Line Tools " + observed.Tools
	case r.Tools == model.DeveloperToolsXcode:
		tools = "Xcode version not recorded"
	case r.Tools == model.DeveloperToolsCommandLine:
		tools = "Command Line Tools version not recorded"
	default:
		tools = "Developer tools not recorded"
	}
	if observed.MacPorts != "" {
		tools += " · MacPorts " + observed.MacPorts
	}
	fmt.Fprintf(&b, "%s · %s%s\n\n", tools, r.Provider, runWords(r.Runs))
	return b.String()
}

// builderLine is one builder's line, as a GitHub runner reported itself:
// "macOS 15.8.2 arm64 · Xcode 16.4 · MacPorts 2.12.7 (macos-15)".
func builderLine(builder model.BuilderObserved) string {
	var words []string
	if release := cmp.Or(builder.Version, builder.MacOS); release != "" {
		words = append(words, strings.Join(nonEmpty("macOS", release, builder.Architecture), " "))
	}
	switch {
	case builder.Xcode != "":
		words = append(words, "Xcode "+builder.Xcode)
	case builder.Tools != "":
		words = append(words, "Command Line Tools "+builder.Tools)
	default:
		words = append(words, "Developer tools not recorded")
	}
	if builder.MacPorts != "" {
		words = append(words, "MacPorts "+builder.MacPorts)
	}
	return strings.Join(words, " · ") + " (" + builder.Builder + ")"
}

func nonEmpty(values ...string) []string {
	return slices.DeleteFunc(values, func(value string) bool { return value == "" })
}

// submittedBy is the description's first line, naming dockhand in bold,
// whose version the last line gives. plainSubmittedBy is the line as
// dockhand wrote it before it was bold, which a description it wrote
// then, and nobody changed, is given in its place.
var (
	submittedBy      = "Submitted by **[dockhand](" + buildinfo.ProjectURL + ")**"
	plainSubmittedBy = "Submitted by [dockhand](" + buildinfo.ProjectURL + ")"
)

// listEnd ends the Verification checklist before dockhand's last line.
const listEnd = "<!-- dockhand -->"

// signature is the description's last line, dockhand with its version, or
// dockhand alone when the build doesn't know its version.
func signature(tag string) string {
	line := "- [dockhand](" + buildinfo.ProjectURL + ")"
	if tag = strings.TrimSpace(tag); tag != "" {
		line += " ver. " + tag
	}
	return line
}

func escape(text string) string {
	return strings.ReplaceAll(strings.TrimSpace(text), "|", `\|`)
}

func tick(done bool) string {
	if done {
		return "x"
	}
	return " "
}

// reasonNotes are the notes under the Tested on table: one for each reason
// a result gave for not wholly passing (Cell.Reason), naming each port and
// environment that gave it, whose cells carry the note's mark. The rust
// run, #35084, read "tests failed (advisory)" on both its releases, and
// nothing said that its bootstrap had panicked before any test ran: a
// reviewer, who can't read the logs on the author's Mac, has only what the
// pull request says. A note rather than the reason in the cell keeps the
// table readable, and a reason given in several places is said once.
type reasonNotes struct {
	reasons []string
	places  [][]notePlace
}

// notePlace is a port that gave a note's reason, and the environments
// where it did.
type notePlace struct {
	target       string
	environments []string
}

// mark records a reason a target gave in an environment, and returns the
// mark its cell carries: ¹ for the first reason, ² for the next.
func (n *reasonNotes) mark(reason, target, environment string) string {
	reason = strings.Join(strings.Fields(reason), " ")
	i := slices.Index(n.reasons, reason)
	if i < 0 {
		n.reasons, n.places = append(n.reasons, reason), append(n.places, nil)
		i = len(n.reasons) - 1
	}
	if j := slices.IndexFunc(n.places[i], func(place notePlace) bool { return place.target == target }); j >= 0 {
		n.places[i][j].environments = append(n.places[i][j].environments, environment)
	} else {
		n.places[i] = append(n.places[i], notePlace{target: target, environments: []string{environment}})
	}
	return superscript(i + 1)
}

// String is the notes, a line each after a blank line, which ends the
// table: "¹ rust on macOS 15, macOS 26: `tests: Failed to test rust:
// command execution failed`". The reason is quoted as code, as the
// provider's words, which Markdown would otherwise read for emphasis or
// HTML.
func (n reasonNotes) String() string {
	if len(n.reasons) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n")
	for i, reason := range n.reasons {
		var where []string
		for _, place := range n.places[i] {
			where = append(where, place.target+" on "+strings.Join(place.environments, ", "))
		}
		fmt.Fprintf(&b, "%s %s: %s\n", superscript(i+1), strings.Join(where, "; "), codeSpan(reason))
	}
	return b.String()
}

// superscript writes a number in superscript digits, a note's mark.
func superscript(number int) string {
	digits := []rune("⁰¹²³⁴⁵⁶⁷⁸⁹")
	var b strings.Builder
	for _, digit := range strconv.Itoa(number) {
		b.WriteRune(digits[digit-'0'])
	}
	return b.String()
}

// codeSpan quotes text as Markdown code, in a run of backticks longer
// than any the text holds, as CommonMark has a code span hold them.
func codeSpan(text string) string {
	fence := "`"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	if len(fence) > 1 {
		return fence + " " + text + " " + fence
	}
	return fence + text + fence
}

// commitBody is a commit message's text after the subject, without its
// attribution trailers (commitmsg.IsAttributionTrailer): a Description
// held a commit's Assisted-by alone, above the note (field testing,
// 2026-10-20). A reference trailer, as Closes:, stays.
func commitBody(message string) string {
	_, rest, _ := strings.Cut(strings.TrimSpace(message), "\n")
	var kept []string
	for _, line := range strings.Split(strings.TrimSpace(rest), "\n") {
		if !commitmsg.IsAttributionTrailer(line) {
			kept = append(kept, line)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// trailer is a Git trailer's line, "Assisted-By: Claude Code".
var trailer = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*: \S`)

// SaysNothing reports a Description that would say nothing of the change:
// no new port, no note, and one commit whose body is empty, or only
// trailers, as a MacPorts update's subject-only commit is (the Vx port's
// field testing, 2026-10-04: py-coremltools' Description held its
// Assisted-by trailer alone).
func SaysNothing(facts Facts) bool {
	if len(facts.NewPorts) > 0 || facts.Note != "" || len(facts.Reviewed) > 0 || len(facts.HandEdits) > 0 || len(facts.httpsLines()) > 0 || len(facts.Commits) != 1 {
		return false
	}
	for _, line := range strings.Split(commitBody(facts.Commits[0].Message), "\n") {
		if line = strings.TrimSpace(line); line != "" && !trailer.MatchString(line) {
			return false
		}
	}
	return true
}

// NoteRepeatsCommits reports a note that mostly says again what the
// commits' bodies say, which the Description gives above it: half its
// lines or more, list marks and case aside, are lines of a body. A note
// given before a commit was amended to carry a body read twice in the
// Description (field testing, grafana 13.2.4, #35488).
func NoteRepeatsCommits(facts Facts) bool {
	said := map[string]bool{}
	var paragraphs []string
	for _, commit := range facts.Commits {
		// A body's lines, and its paragraphs read whole: a sentence
		// dockhand wrapped is said again by a note line giving it on one
		// (#404).
		var paragraph []string
		for _, line := range append(strings.Split(commitBody(commit.Message), "\n"), "") {
			if line = comparable(line); line != "" && !trailer.MatchString(line) {
				said[line] = true
				paragraph = append(paragraph, line)
			} else if len(paragraph) > 0 {
				paragraphs = append(paragraphs, " "+strings.Join(paragraph, " ")+" ")
				paragraph = nil
			}
		}
	}
	lines, repeated := 0, 0
	for _, line := range strings.Split(facts.Note, "\n") {
		if line = comparable(line); line != "" {
			lines++
			// A line within a paragraph is one sentence or more of it, not
			// a word or two that happen to be there too.
			within := len(strings.Fields(line)) >= 5 && slices.ContainsFunc(paragraphs, func(p string) bool { return strings.Contains(p, " "+line+" ") })
			if said[line] || within {
				repeated++
			}
		}
	}
	return repeated > 0 && 2*repeated >= lines
}

// comparable is a line as NoteRepeatsCommits compares it: without a list
// mark, spacing, or case.
func comparable(line string) string {
	line = strings.TrimSpace(line)
	line = strings.TrimLeft(line, "-*• ")
	return strings.ToLower(strings.Join(strings.Fields(line), " "))
}

// citesTickets reports a commit citing a Trac ticket by its URL.
func citesTickets(commits []Commit) bool {
	return slices.ContainsFunc(commits, func(c Commit) bool {
		return strings.Contains(c.Message, "https://trac.macports.org/ticket/")
	})
}

// runWords name the provider runs behind an environment's results, each
// with the check it was in: "(Run ID: tart_7y62p4sigena6xlr - checked in
// check-11)". A run is named by its provider's own reference where that is
// a link anyone can follow, such as a workflow run's URL, and by dockhand's
// ID otherwise, which the author's dockhand logs finds the evidence by.
func runWords(runs []Run) string {
	var named []string
	for _, run := range runs {
		name := run.ID
		if strings.HasPrefix(run.Ref, "https://") {
			name = run.Ref
		}
		if run.Check != "" {
			name += " - checked in " + run.Check
		}
		if run.ReusedIn != "" {
			name += ", reused in " + run.ReusedIn
		}
		if !slices.Contains(named, name) {
			named = append(named, name)
		}
	}
	switch len(named) {
	case 0:
		return ""
	case 1:
		return " (Run ID: " + named[0] + ")"
	}
	return " (Run IDs: " + strings.Join(named, "; ") + ")"
}

// ownedSpan locates the part of a description dockhand keeps up to date,
// from the Tested on heading to the end.
func ownedSpan(body string) (int, bool) {
	at := strings.Index(body, testedOnHeading)
	return at, at >= 0
}

// typesSpan locates a description's Type(s). A description may leave them
// out, as one a person edited, or wrote from another template, can.
func typesSpan(body string) (int, int, bool) { return sectionSpan(body, typesHeading) }

// sectionSpan locates a part of a description, from its heading to the
// next heading.
func sectionSpan(body, heading string) (int, int, bool) {
	start := strings.Index(body, heading)
	if start < 0 {
		return 0, 0, false
	}
	end := len(body)
	if next := strings.Index(body[start+len(heading):], "\n#"); next >= 0 {
		end = start + len(heading) + next + 1
	}
	return start, end, true
}

// Outcome is what submitting again does to a part of an existing
// pull request's description that dockhand writes.
type Outcome string

const (
	// Refreshed is rewritten, and reads differently for it.
	Refreshed Outcome = "refreshed"
	// Current is dockhand's, and already as it would write it.
	Current Outcome = "current"
	// Kept is someone's own: edited since dockhand wrote it, or
	// never dockhand's, and kept as it is.
	Kept Outcome = "kept"
	// Absent is left out of the description, and stays out.
	Absent Outcome = "absent"
)

// Sections are what submitting again does to each part of an existing
// pull request's description that dockhand writes: its Description, its
// Type(s), and everything from Tested on down.
type Sections struct {
	Description, Types, TestedOn Outcome
}

// Merge updates an existing description, and says what it did to each
// part dockhand writes. Each is rewritten only while it is still exactly
// what dockhand last wrote there, so a person's edits are kept: the
// Description, which is the commit's body or the commits' table, the
// Type(s), and everything from Tested on down. The Type(s) only gain ticks
// that way: what dockhand ticked stays ticked, though a person's change
// folded in since means it wouldn't tick it now. Types the person named
// (named) replace the Type(s) however they read, or go before Tested on in
// a description that leaves them out; unnamed, such a description stays
// without them.
func Merge(existing, lastWritten, fresh string, named bool) (string, Sections) {
	body, testedOn := mergeTestedOn(existing, lastWritten, fresh)
	body, types := mergeTypes(body, lastWritten, fresh, named)
	body, description := mergeDescription(body, lastWritten, fresh)
	return submittedFirst(body, lastWritten, fresh, testedOn), Sections{Description: description, Types: types, TestedOn: testedOn}
}

// Written is what dockhand has written of a merged description, to
// record as what it last wrote: the merged description, but each part
// Merge kept as someone's own carries dockhand's last text of it instead.
// Recorded merged, a person's edit read as dockhand's on the next submit,
// which replaced it: an edited Description survived one re-submit, and
// an un-ticked Type was ticked again (the architecture re-synthesis, L1).
func Written(merged, lastWritten string, sections Sections) string {
	if sections.TestedOn == Kept {
		if at, ok := ownedSpan(merged); ok {
			if last, ok := ownedSpan(lastWritten); ok {
				merged = merged[:at] + lastWritten[last:]
			}
		}
	}
	replace := func(span func(string) (int, int, bool)) {
		from, to, found := span(merged)
		was, wasEnd, written := span(lastWritten)
		if found && written {
			merged = merged[:from] + lastWritten[was:wasEnd] + merged[to:]
		}
	}
	if sections.Types == Kept {
		replace(typesSpan)
	}
	if sections.Description == Kept {
		replace(func(body string) (int, int, bool) { return sectionSpan(body, descriptionHeading) })
	}
	return merged
}

// submittedFirst gives a description dockhand wrote before its first line
// named dockhand the line fresh begins with, where rewriting everything
// from Tested on down took away the last line that named dockhand. One
// that begins otherwise, or whose first line a person took out, stays as
// it is.
func submittedFirst(body, lastWritten, fresh string, testedOn Outcome) string {
	if rest, ok := strings.CutPrefix(body, plainSubmittedBy+"\n"); ok && strings.HasPrefix(lastWritten, plainSubmittedBy+"\n") && strings.HasPrefix(fresh, submittedBy) {
		return submittedBy + "\n" + rest
	}
	switch {
	case testedOn != Refreshed && testedOn != Current:
		return body
	case !strings.HasPrefix(fresh, submittedBy) || strings.HasPrefix(lastWritten, submittedBy) || !strings.HasPrefix(body, descriptionHeading):
		return body
	}
	return submittedBy + "\n\n" + body
}

// mergeDescription rewrites the Description while it is still exactly what
// dockhand last wrote there, so a commit's body written since the pull
// request opened reaches it; one a person edited, or left out, stays so.
func mergeDescription(body, lastWritten, fresh string) (string, Outcome) {
	from, to, found := sectionSpan(body, descriptionHeading)
	if !found {
		return body, Absent
	}
	was, wasEnd, written := sectionSpan(lastWritten, descriptionHeading)
	start, end, ok := sectionSpan(fresh, descriptionHeading)
	// One that already reads as dockhand writes it now is dockhand's,
	// whatever was last recorded: a submit whose record failed after
	// GitHub took the description, or whose reply was lost, left the
	// record a submit behind, and its own text read as a person's (#127).
	if written && ok && normalize(body[from:to]) == normalize(fresh[start:end]) {
		return body, Current
	}
	if !written || !ok || normalize(body[from:to]) != normalize(lastWritten[was:wasEnd]) {
		return body, Kept
	}
	section := fresh[start:end]
	return body[:from] + section + body[to:], rewritten(body[from:to], section)
}

// rewritten is a part's outcome once dockhand writes it: refreshed, or
// current where its text stays the same.
func rewritten(was, is string) Outcome {
	if normalize(was) == normalize(is) {
		return Current
	}
	return Refreshed
}

func mergeTestedOn(existing, lastWritten, fresh string) (string, Outcome) {
	at, ok := ownedSpan(existing)
	if !ok {
		return existing, Absent
	}
	last, lastOK := ownedSpan(lastWritten)
	next, nextOK := ownedSpan(fresh)
	if lastOK && nextOK && normalize(existing[at:]) == normalize(fresh[next:]) {
		return existing, Current
	}
	if !lastOK || !nextOK || normalize(existing[at:]) != normalize(lastWritten[last:]) {
		return existing, Kept
	}
	return existing[:at] + fresh[next:], rewritten(existing[at:], fresh[next:])
}

func mergeTypes(body, lastWritten, fresh string, named bool) (string, Outcome) {
	from, to, found := typesSpan(body)
	start, end, ok := typesSpan(fresh)
	switch {
	case !ok && found:
		return body, Kept
	case !ok:
		return body, Absent
	}
	types := fresh[start:end]
	if found {
		was, wasEnd, written := typesSpan(lastWritten)
		switch {
		case named:
			return body[:from] + types + body[to:], rewritten(body[from:to], types)
		case written && normalize(body[from:to]) == normalize(lastWritten[was:wasEnd]):
			section := typesSection(append(tickedTypes(body[from:to]), tickedTypes(types)...))
			return body[:from] + section + body[to:], rewritten(body[from:to], section)
		case written && normalize(body[from:to]) == normalize(typesSection(append(tickedTypes(lastWritten[was:wasEnd]), tickedTypes(types)...))):
			// As dockhand would have written them from its last record.
			return body, Current
		}
		return body, Kept
	}
	if at, owned := ownedSpan(body); owned && named {
		return body[:at] + types + body[at:], Refreshed
	}
	return body, Absent
}

// normalize ignores the line endings GitHub's editor may change.
func normalize(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
}

// Landed is what dockhand has written of a pull request's description
// after a submission whose outcome wasn't recorded: what GitHub's
// description (observed) took of the text it set out to send (sent), whose
// own parts are written, given what dockhand last recorded (recorded).
// Where GitHub's whole description is sent, the write landed whole and
// written is what dockhand wrote. Otherwise each part dockhand writes, the
// Description, the Type(s), and everything from Tested on down, landed
// where GitHub's part reads as written's, and is recorded's where it reads
// otherwise. Merge then keeps a person's edit, made to the old text or the
// new, as their own: #157's lost record read a part GitHub took as a
// person's (docs/designs/publication-record.md at 0e0ad767, "The description").
func Landed(observed, sent, written, recorded string) string {
	// GitHub gives a description back with its line endings, which
	// aren't a person's edit.
	observed = strings.ReplaceAll(observed, "\r\n", "\n")
	if observed == sent {
		return written
	}
	landed := recorded
	took := false
	take := func(span func(string) (int, int, bool)) {
		from, to, found := span(observed)
		wrote, wroteEnd, inWritten := span(written)
		at, atEnd, inRecorded := span(landed)
		if !found || !inWritten || observed[from:to] != written[wrote:wroteEnd] {
			return
		}
		took = true
		if inRecorded {
			landed = landed[:at] + written[wrote:wroteEnd] + landed[atEnd:]
		}
	}
	take(func(body string) (int, int, bool) { return sectionSpan(body, descriptionHeading) })
	take(typesSpan)
	if at, ok := ownedSpan(observed); ok {
		if wrote, ok := ownedSpan(written); ok && observed[at:] == written[wrote:] {
			took = true
			if was, ok := ownedSpan(landed); ok {
				landed = landed[:was] + written[wrote:]
			}
		}
	}
	// Nothing recorded before, as for a pull request found with no record:
	// where any part landed, the record is what dockhand wrote. A part that
	// landed then reads as dockhand's, and one GitHub holds otherwise as a
	// person's, which the merge keeps (#157's last case).
	if recorded == "" && took {
		return written
	}
	return landed
}
