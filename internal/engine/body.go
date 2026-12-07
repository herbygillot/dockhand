package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/herbygillot/dockhand/internal/buildinfo"
	"github.com/herbygillot/dockhand/internal/checks"
	"github.com/herbygillot/dockhand/internal/forge"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports/prdescription"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/store"
)

// The pull request's description is prdescription's (the architecture
// review's finding 5): the engine establishes what it can claim, in its
// own words where they're its own, and publishes what it composes. What
// submitting again does to each part keeps its names here, for the
// commands that say it.
type (
	DescriptionSections = prdescription.Sections
	NewPort             = prdescription.NewPort
)

const (
	SectionRefreshed = prdescription.Refreshed
	SectionCurrent   = prdescription.Current
	SectionKept      = prdescription.Kept
	SectionAbsent    = prdescription.Absent
)

// bodyFacts is what the description can claim, each from evidence.
type bodyFacts struct {
	Commits  []git.HistoryCommit
	Evidence *Evidence
	NoCheck  bool
	// EarlierPass is, with NoCheck, the branch's last passing check of an
	// earlier commit and the files changed since (earlierPass).
	EarlierPass *prdescription.EarlierPass
	// Accepted are the failed ports accepted, each with why
	// (SubmitPlan.Accepted).
	Accepted map[string]AcceptedFailure
	Types    []string
	// Updated is true when dockhand wrote every commit and one is an
	// update it made: a new release, which the template calls an
	// enhancement unless Types says otherwise.
	Updated bool
	// RulesPassed and Squashed come from the commit rules.
	RulesPassed, Squashed bool
	// Searched is true when other open pull requests were looked for;
	// Others are what was found.
	Searched bool
	Others   []forge.PullRequestSummary
	// TestedBinaries and TestedVariants are the person's own statements.
	TestedBinaries, TestedVariants bool
	SkipNotification               bool
	// NewPorts are the ports the branch adds, as its Portfiles say them,
	// for a reviewer who has never heard of one.
	NewPorts []NewPort
	// Reviewed are the person's acceptances of what held the submission,
	// as DecisionWords says each (the person's voice).
	Reviewed []string
	// Note is the person's own note (model.Branch.Note), which the
	// Description gives after what dockhand wrote there.
	Note string
	// UncoveredCI are the releases MacPorts' CI builds on that no check
	// built on, and CIReleases those it builds on, which a submission with
	// no finished check names (#204).
	UncoveredCI, CIReleases []string
	// HandEdits are the branch's hand edits, as its submitted tree has
	// them (Engine.handEdits).
	HandEdits []HandEdit
	// LeftOut are the dependents each rebuild left out with --except
	// (leftOut).
	LeftOut []string
	// HTTPS are the links each port's edits switched to https
	// (httpsSwitches).
	HTTPS []prdescription.HTTPSSwitch
	// Sources are each port's source move (sourceMoves).
	Sources []prdescription.HTTPSSwitch
	// Installed are the check's install findings as lines, with the
	// dependents the branch rebuilds (InstallFinding.Lines).
	Installed []string
}

// leftOut are the lines naming the dependents each rebuild of the
// branch's edits left out with --except, a line a rebuild, as its
// revision bumps recorded them: "Left out of the rebuild for jq 1.8.1
// with `--except`: **gron**." Only the terminal said them before (the
// docs dig's I41).
func leftOut(edits []model.Edit) []string {
	var lines []string
	said := map[string]bool{}
	for _, edit := range edits {
		if len(edit.Excepted) == 0 {
			continue
		}
		// A bump's subject names its rebuild; an update's own edit keeps
		// them where every dependent was left out, "jq: update to 1.8.1".
		_, rebuild, _ := strings.Cut(edit.Subject, ": ")
		if edit.Kind == model.EditUpdate {
			rebuild = "rebuild for " + edit.Port + " " + strings.TrimPrefix(rebuild, "update to ")
		}
		if said[rebuild] {
			continue
		}
		said[rebuild] = true
		var names []string
		for _, name := range edit.Excepted {
			names = append(names, "**"+name+"**")
		}
		lines = append(lines, fmt.Sprintf("Left out of the %s with `--except`: %s.", rebuild, prose.And(names)))
	}
	return lines
}

// httpsSwitches are the plain-HTTP links each directory's edits switched to
// https, as tidy's commit body says them (httpsLine), named by the port.
func httpsSwitches(edits []model.Edit) []prdescription.HTTPSSwitch {
	var switches []prdescription.HTTPSSwitch
	var said []string
	for _, edit := range edits {
		if len(edit.HTTPS) == 0 || slices.Contains(said, edit.Directory) {
			continue
		}
		said = append(said, edit.Directory)
		switches = append(switches, prdescription.HTTPSSwitch{Port: edit.Port, Line: httpsLine(edits, edit.Directory)})
	}
	return switches
}

// sourceMoves are each directory's move of its GitHub source, as tidy's
// commit body says it (sourceLine), named by the port.
func sourceMoves(edits []model.Edit) []prdescription.HTTPSSwitch {
	var moves []prdescription.HTTPSSwitch
	var said []string
	for _, edit := range edits {
		if slices.Contains(said, edit.Directory) {
			continue
		}
		if line := sourceLine(edits, edit.Directory); line != "" {
			said = append(said, edit.Directory)
			moves = append(moves, prdescription.HTTPSSwitch{Port: edit.Port, Line: line})
		}
	}
	return moves
}

// description is what the facts let the description claim, as
// prdescription composes it: the evidence's reports and table, in the
// engine's words, and the checklist's answers.
func (facts bodyFacts) description() prdescription.Facts {
	described := prdescription.Facts{Note: facts.Note, Reviewed: facts.Reviewed, Types: facts.Types, Updated: facts.Updated, NewPorts: facts.NewPorts, LeftOut: facts.LeftOut, HTTPS: facts.HTTPS, Sources: facts.Sources,
		SkipNotification: facts.SkipNotification, Version: buildinfo.Current().Tag()}
	for _, hand := range facts.HandEdits {
		described.HandEdits = append(described.HandEdits, "**"+hand.Directory+"**: "+hand.Line())
	}
	for _, commit := range facts.Commits {
		described.Commits = append(described.Commits, prdescription.Commit{ID: commit.ID, Message: commit.Message})
	}
	evidence := facts.Evidence
	switch {
	case facts.NoCheck:
		described.TestedOn.NoCheck = true
		described.TestedOn.CIReleases = prose.And(facts.CIReleases)
		described.TestedOn.EarlierPass = facts.EarlierPass
	case evidence == nil:
		described.TestedOn.Pending = true
		described.TestedOn.CIReleases = prose.And(facts.CIReleases)
	default:
		described.TestedOn.UncoveredCI = prose.And(facts.UncoveredCI)
		described.TestedOn.Installed = facts.Installed
		described.TestedOn.Carried = CarriedLines(*evidence)
		checks := evidence.Checks()
		// An environment where nothing was built or reused, as one where
		// every port is excluded, has no report, and isn't named: it
		// wasn't tested, and the table says why.
		for i, environment := range evidence.Plan.Environments {
			for _, observation := range evidence.Observations(i) {
				built, reusedIn := evidence.Built(i, observation.Runs)
				described.TestedOn.Reports = append(described.TestedOn.Reports, report(environment, observation.Observed, built, checks, reusedIn))
			}
		}
		described.TestedOn.Reports = sharedRuns(described.TestedOn.Reports)
		shown := evidence.Shown()
		for _, i := range shown {
			described.TestedOn.Columns = append(described.TestedOn.Columns, EnvironmentHeading(evidence.Plan.Environments[i], evidence.Plan.Environments))
		}
		for _, target := range evidence.Targets {
			row := prdescription.Row{Port: string(target.Target.ID)}
			for _, i := range shown {
				result := target.Outcomes[i]
				row.Cells = append(row.Cells, prdescription.Cell{Words: EvidenceWords(*evidence, target, i, acceptedFor(facts, evidence.AcceptName(target))), Reason: result.Reason()})
			}
			described.TestedOn.Rows = append(described.TestedOn.Rows, row)
		}
	}
	built := evidence != nil && !facts.NoCheck && allBuilt(*evidence, facts.Accepted)
	answers := prdescription.Verification{RulesPassed: facts.RulesPassed, Squashed: facts.Squashed, Searched: facts.Searched, Built: built,
		AsksTests: evidence == nil || testsDeclared(evidence), TestedBinaries: facts.TestedBinaries, Variants: facts.TestedVariants}
	answers.TestsPassed = built && testsPassed(*evidence)
	for _, pr := range facts.Others {
		answers.Others = append(answers.Others, pr.Number)
	}
	// Variant builds of the changed ports that all passed, from any check
	// of the files, answer the variants item, and the note says which it
	// built; one that failed leaves it the person's statement, the note
	// saying which failed (field testing's note 10 from the curl fix).
	if evidence != nil && !facts.NoCheck {
		if builds := evidence.VariantBuilds(); len(builds) > 0 {
			answers.VariantsNote = VariantsNote(builds, evidence.Plan.EachVariant)
			answers.Variants = answers.Variants || evidence.VariantsAnswered()
		}
	}
	described.Verification = answers
	return described
}

// pullRequestBody writes the description in the template's sections,
// ticking only what the facts establish.
func pullRequestBody(facts bodyFacts) string {
	return prdescription.Compose(facts.description())
}

// report is one environment's report as the description gives it: what
// it observed, the release and tools the environment states, for what it
// didn't report, who built it, and the runs behind it, each with its
// check.
func report(environment model.Environment, observed model.Observed, runs []model.GuestExecution, runNames map[model.RunID]string, reusedIn map[model.ExecutionID]string) prdescription.Report {
	described := prdescription.Report{Observed: observed, Architecture: environment.Platform.Architecture, Tools: environment.DeveloperTools, Provider: providerWords(environment, observed)}
	if environment.Platform != (model.Platform{}) {
		described.Release = strings.TrimPrefix(checks.DescribePlace(model.Environment{Platform: environment.Platform}), " ")
	}
	for _, run := range runs {
		described.Runs = append(described.Runs, prdescription.Run{ID: string(run.ID), Ref: run.ProviderRef, Check: runNames[run.Run], ReusedIn: reusedIn[run.ID]})
	}
	return described
}

// sharedRuns are the reports with those of one provider run that built
// several environments as one, as a GitHub workflow run builds each
// release of its matrix: the releases its runners reported together,
// "macOS 14, 15", with the run named once.
func sharedRuns(reports []prdescription.Report) []prdescription.Report {
	refs := func(report prdescription.Report) []string {
		var refs []string
		for _, run := range report.Runs {
			if run.Ref != "" && !slices.Contains(refs, run.Ref) {
				refs = append(refs, run.Ref)
			}
		}
		slices.Sort(refs)
		return refs
	}
	shared := func(a, b prdescription.Report) bool {
		return a.Provider == b.Provider && a.Tools == b.Tools && a.Observed.MacOS == "" && b.Observed.MacOS == "" &&
			len(a.Observed.Builders) > 0 && len(b.Observed.Builders) > 0 && len(refs(a)) > 0 && slices.Equal(refs(a), refs(b))
	}
	var merged []prdescription.Report
	for _, report := range reports {
		i := slices.IndexFunc(merged, func(m prdescription.Report) bool { return shared(m, report) })
		if i < 0 {
			merged = append(merged, report)
			continue
		}
		merged[i].Observed.Builders = append(slices.Clone(merged[i].Observed.Builders), report.Observed.Builders...)
		merged[i].Runs = append(slices.Clone(merged[i].Runs), report.Runs...)
	}
	return merged
}

// allBuilt reports whether every target passed or was accepted.
func allBuilt(evidence Evidence, accepted map[string]AcceptedFailure) bool {
	for _, target := range evidence.Failed() {
		if _, ok := accepted[evidence.AcceptName(target)]; !ok {
			return false
		}
	}
	return len(evidence.Targets) > 0
}

func testsDeclared(evidence *Evidence) bool {
	if evidence == nil {
		return false
	}
	for _, target := range evidence.Targets {
		for _, result := range target.Outcomes {
			switch result.Tests {
			case model.TestsPassed, model.TestsFailed, model.TestsTimedOut:
				return true
			}
		}
	}
	return false
}

func testsPassed(evidence Evidence) bool {
	for _, target := range evidence.Targets {
		for _, result := range target.Outcomes {
			if result.Tests == model.TestsFailed || result.Tests == model.TestsTimedOut {
				return false
			}
		}
	}
	return true
}

// acceptedFor is why a port's failure was accepted, as its cells say it
// (SubmitPlan.Accepted); the zero value where it wasn't accepted.
func acceptedFor(facts bodyFacts, port string) AcceptedFailure {
	return facts.Accepted[port]
}

// VariantsNote is the variants item's note, naming each variant build and
// its checks: "(Dockhand built curl with +gnutls +sectrust and with +ssl
// +sectrust added to the default variants, in check-772 and check-773)",
// or, each having been built by --variants each, "(Dockhand built curl
// with each of +gnutls, +ssl added to the default variants)"; where one
// failed, "(Dockhand built curl with +gnutls +sectrust, which passed, and
// with +ssl +sectrust, which failed in check-775)".
func VariantsNote(builds []VariantBuild, each bool) string {
	return "(" + VariantsWords(builds, each) + ")"
}

// VariantsWords are VariantsNote's words without its parentheses, which
// submit's preview says beneath its Checks row.
func VariantsWords(builds []VariantBuild, each bool) string {
	var ports []string
	byPort := map[string][]VariantBuild{}
	for _, build := range builds {
		if _, seen := byPort[build.Port]; !seen {
			ports = append(ports, build.Port)
		}
		byPort[build.Port] = append(byPort[build.Port], build)
	}
	failed := slices.ContainsFunc(builds, func(b VariantBuild) bool { return len(b.Failed) > 0 })
	var parts []string
	var checks []string
	for _, port := range ports {
		var specs []string
		for _, build := range byPort[port] {
			for _, name := range build.Checks {
				if !slices.Contains(checks, name) {
					checks = append(checks, name)
				}
			}
			switch {
			case failed && len(build.Failed) > 0:
				specs = append(specs, "with "+build.Spec+", which failed in "+prose.And(build.Failed))
			case failed:
				specs = append(specs, "with "+build.Spec+", which passed")
			default:
				specs = append(specs, build.Spec)
			}
		}
		switch {
		case failed:
			// Each with its own clause, set off by commas: "with +a,
			// which passed, and with +b, which failed in check-775".
			joined := specs[len(specs)-1]
			if len(specs) > 1 {
				joined = strings.Join(specs[:len(specs)-1], ", ") + ", and " + joined
			}
			parts = append(parts, port+" "+joined)
		case each:
			parts = append(parts, port+" with each of "+strings.Join(specs, ", ")+" added to the default variants")
		default:
			withs := make([]string, len(specs))
			for i, spec := range specs {
				withs[i] = "with " + spec
			}
			parts = append(parts, port+" "+strings.Join(withs, " and ")+" added to the default variants")
		}
	}
	words := "Dockhand built " + strings.Join(parts, "; ")
	if !failed && !each {
		words += ", in " + prose.And(checks)
	}
	return words
}

// earlierPass is a no-check submission's word on the branch's last check
// that passed on an earlier commit: its name and commit, and every file
// changed since, with what happened to it, so a reviewer sees how near the
// submitted files are to ones that passed (#246, #391). Only files the
// branch itself changes, at the check or now, are named: a branch rebased
// since compares trees across master's move, which listed every file
// master changed, and the sentence says master moved (architecture's read
// of #391). A check with no base recorded is compared by the branch's
// files now. Nil where no such check stands, or it was of these same
// files.
func (e *Engine) earlierPass(ctx context.Context, branch model.BranchID, base, tree model.ObjectID) *prdescription.EarlierPass {
	var run model.Run
	var revision model.Revision
	err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		runs, err := r.Runs(store.RunFilter{Branch: branch, States: []model.RunState{model.RunPassed}, NoBaselines: true, Limit: 1})
		if err != nil || len(runs) == 0 {
			return err
		}
		run = runs[0]
		revision, err = r.Revision(run.Revision)
		return err
	})
	// A check of uncommitted files has no commit to call earlier (Codex's
	// review of #391).
	if err != nil || run.ID == "" || revision.Source.Tree == "" || revision.Source.Commit == "" || revision.Source.Tree == tree {
		return nil
	}
	changes, err := e.Repo.PathChanges(ctx, string(revision.Source.Tree), string(tree))
	if err != nil || len(changes) == 0 {
		return nil
	}
	own := map[string]bool{}
	for _, pair := range [][2]model.ObjectID{{revision.Source.Base, revision.Source.Tree}, {base, tree}} {
		if pair[0] == "" {
			continue
		}
		paths, err := e.Repo.ChangedPaths(ctx, string(pair[0]), string(pair[1]))
		if err != nil {
			return nil
		}
		for _, path := range paths {
			own[path] = true
		}
	}
	var files []prdescription.ChangedFile
	for _, change := range changes {
		if own[change.Path] {
			files = append(files, prdescription.ChangedFile{Path: change.Path, Change: fileChange(change.Change)})
		}
	}
	moved := revision.Source.Base != "" && base != "" && revision.Source.Base != base
	return &prdescription.EarlierPass{Check: run.Name(), Commit: revision.Source.Commit.Short(), Files: files, MasterMoved: moved}
}

// fileChange is git's word for what happened to a path as the
// description says it.
func fileChange(change git.Change) prdescription.FileChange {
	switch change {
	case git.Added:
		return prdescription.FileAdded
	case git.Removed:
		return prdescription.FileRemoved
	default:
		return prdescription.FileChanged
	}
}
