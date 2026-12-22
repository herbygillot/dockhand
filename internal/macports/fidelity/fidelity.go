package fidelity

import (
	"fmt"
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/refusal"
	"github.com/herbygillot/dockhand/internal/tcl/syntax"
)

// ErrMismatch means an evaluation does not match the intended change.
// It's an edit dockhand doesn't make by itself, which a person makes by
// hand (refusal.Unsupported).
var ErrMismatch = refusal.New(refusal.Unsupported, "fidelity: evaluation does not match the intended change")

// Report is what an evaluated edit was expected to change and what it changed
// beyond that. Any unexpected change refuses the edit.
type Report struct {
	Before            macports.Snapshot
	After             macports.Snapshot
	ExpectedChanges   []string
	UnexpectedChanges []string
	// Observed are the unexpected changes, each of its kind, where a
	// prediction was observed (Prediction.Observe).
	Observed []Observed
}

// Err is the report's unexpected changes as one ErrMismatch, said once and
// joined: printed as a list, they read "[fidelity: …: rust-src has …]"
// inside another "fidelity: …" (the rust and cargo run).
func (r Report) Err() error {
	return ErrMismatch.Because("%s", strings.Join(r.UnexpectedChanges, "; "))
}

// CheckSnapshot requires an evaluation to describe its bound source, target,
// and platform completely.
func CheckSnapshot(snapshot macports.Snapshot, bound macports.Context) error {
	platform := snapshot.Platform
	if snapshot.Source != bound.Source() || !reflect.DeepEqual(snapshot.Target, bound.Target()) || platform.OS == "" || platform.Version == "" || platform.Architecture == "" || (bound.Platform().OS != "" && platform != bound.Platform()) {
		return ErrMismatch.Because("evaluation does not match its bound source, target, or platform")
	}
	if len(snapshot.Ports) == 0 {
		return ErrMismatch.Because("evaluation contains no ports")
	}
	for name, port := range snapshot.Ports {
		if name != port.Name || port.Version == "" || port.Revision < 0 || port.Epoch < 0 {
			return ErrMismatch.Because("invalid evaluated port %s", name)
		}
	}
	return nil
}

// Revision expects the selected port's revision to advance by one, and
// each sibling's that shares its revision line: the ports the edited
// literal reaches, as the python PortGroup's subports share their stub's,
// which the editor observes by writing a sentinel there (Sharing), where
// a sibling that rose by one alongside was taken to share it.
func Revision(before, after macports.Snapshot, selected string, sharing []string) Report {
	prediction := Predict(before)
	prediction.Expected = []string{selected + ".revision +1"}
	for _, name := range slices.Sorted(maps.Keys(before.Ports)) {
		shared := name != selected && slices.Contains(sharing, name)
		if name != selected && !shared {
			continue
		}
		port := prediction.Port(name)
		port.Revision++
		if shared {
			prediction.Expect(name, port, name+".revision +1, shared")
		} else {
			prediction.Expect(name, port)
		}
	}
	return prediction.Observe(before, after)
}

// Sharing are the ports a literal reaches: those whose field, by want,
// differs between an evaluation with the literal as before and one with a
// sentinel written in its place, as the editor observes them. A port a
// literal reaches moves with it; one it doesn't stays as it was.
func Sharing(before, sentinel macports.Snapshot, moved func(old, next macports.PortInfo) bool) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(before.Ports)) {
		if next, ok := sentinel.Ports[name]; ok && moved(before.Ports[name], next) {
			names = append(names, name)
		}
	}
	return names
}

// ComparablePort normalizes a port for comparison: the revision is compared
// separately, the port's code is left out, source_date_epoch and its
// expansions in build arguments are unstable, and the workspace root the
// port was evaluated in is replaced so relocated snapshots compare equal.
// An empty root, as a snapshot read back from a record has, leaves values
// as they are.
func ComparablePort(port macports.PortInfo, root string) macports.PortInfo {
	port.Options = maps.Clone(port.Options)
	delete(port.Options, "revision")
	sourceDateEpoch := codeValue(port.Options[codeOption], "unstable:source_date_epoch")
	delete(port.Options, "source_date_epoch")
	if len(sourceDateEpoch) >= 9 {
		if _, err := strconv.ParseInt(sourceDateEpoch, 10, 64); err == nil {
			for _, option := range []string{"build.args", "build.pre_args"} {
				port.Options[option] = strings.ReplaceAll(port.Options[option], sourceDateEpoch, "<source_date_epoch>")
			}
		}
	}
	// What's read for check --plan -v alone names ${workpath}, named for
	// where the Portfile was evaluated, which no root replaced below
	// reaches, as belowSource reaches only the source directory.
	for _, option := range macports.EvaluationOnlyOptions {
		delete(port.Options, option)
		delete(port.OptionErrors, option)
	}
	// The port's code is a change record's to compare (Changes), and part
	// of it moves without an edit.
	delete(port.Options, codeOption)
	// The PortGroups' files are compared by their place, not their blobs:
	// a PortGroup's code that moved is _resources' change, said once for
	// every port it moves (ResourceChanges), and a port moves by what the
	// code changed in it, not by its loading it.
	if groups, known := port.LoadedPortGroups(); known {
		for i := range groups {
			groups[i].Blob = ""
		}
		port = port.WithPortGroups(groups)
	}
	port.OptionErrors = maps.Clone(port.OptionErrors)
	if root == "" {
		return port
	}
	for key, value := range port.Options {
		port.Options[key] = strings.ReplaceAll(value, root, "<source>")
	}
	for key, value := range port.OptionErrors {
		port.OptionErrors[key] = strings.ReplaceAll(value, root, "<source>")
	}
	return port
}

func codeValue(code, field string) string {
	fields := strings.Fields(code)
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == field {
			return fields[i+1]
		}
	}
	return ""
}

// Compare lists the metadata differences between two normalized ports.
func Compare(name string, old, next macports.PortInfo) []string {
	var changed []string
	for _, change := range differences(old, next) {
		changed = append(changed, name+"."+change.Field+" changed")
	}
	return changed
}

// Changes are the evaluated fields that moved between two evaluations of
// a port, each normalized by the root it was evaluated in: the revision,
// and every field Compare compares. A change record is made of them.
func Changes(old, next macports.PortInfo, oldRoot, nextRoot string) []model.FieldChange {
	var changes []model.FieldChange
	if old.Revision != next.Revision {
		changes = append(changes, model.FieldChange{Field: "revision", From: strconv.Itoa(old.Revision), To: strconv.Itoa(next.Revision)})
	}
	changes = append(changes, differences(ComparablePort(old, oldRoot), ComparablePort(next, nextRoot))...)
	return append(changes, codeChanges(old.Options[codeOption], next.Options[codeOption])...)
}

// codeOption is the evaluator's name/value list for a port's hook and
// variant bodies and its other procedures, which no option shows: a phase's
// body changed, a variant's, or a procedure the Portfile defines. Its
// unstable:source_date_epoch value is raw so ComparablePort can normalize
// build arguments that expand it.
const codeOption = "dockhand.code"

// unstableCode starts the field of a part of a port's code known to move
// without an edit, such as source_date_epoch, the Portfile's modification
// time: said in a change record, but no change.
const unstableCode = "code unstable:"

// codeChanges are the parts of a port's code whose checksums moved
// between two evaluations, each as the field "code <part>": a hook's is
// Base's name for it, such as userproc-post-org.macports.destroot-
// destroot-0, a variant's variant-<name>, the rest of its procedures'
// together "procedures", every option's value together "options", a
// patch it applies patch:<name>, and an option known to move without an
// edit unstable:<name>, whose value is kept as it was.
func codeChanges(old, next string) []model.FieldChange {
	pairs := func(value string) map[string]string {
		fields := strings.Fields(value)
		sums := map[string]string{}
		for i := 0; i+1 < len(fields); i += 2 {
			sums[fields[i]] = fields[i+1]
		}
		return sums
	}
	before, after := pairs(old), pairs(next)
	names := slices.Sorted(maps.Keys(before))
	for name := range after {
		if _, ok := before[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var changes []model.FieldChange
	for _, name := range names {
		if before[name] != after[name] {
			changes = append(changes, model.FieldChange{Field: "code " + name, From: before[name], To: after[name]})
		}
	}
	return changes
}

// differences are the fields that moved between two normalized ports:
// the name, version, epoch, dependencies, and fetch's kind, then the
// options in order, then the options' errors.
func differences(old, next macports.PortInfo) []model.FieldChange {
	var changes []model.FieldChange
	field := func(name, from, to string) {
		if from != to {
			changes = append(changes, model.FieldChange{Field: name, From: from, To: to})
		}
	}
	field("name", old.Name, next.Name)
	field("version", old.Version, next.Version)
	field("epoch", strconv.Itoa(old.Epoch), strconv.Itoa(next.Epoch))
	if !reflect.DeepEqual(old.Dependencies, next.Dependencies) {
		changes = append(changes, model.FieldChange{Field: "dependencies", From: dependencyWords(old.Dependencies), To: dependencyWords(next.Dependencies)})
	}
	// The fetch is compared by its kind, which the options' compatible
	// flag doesn't tell apart among the kinds a direct download repeats.
	field("fetch", fetchKind(old), fetchKind(next))
	keys := slices.Sorted(maps.Keys(old.Options))
	for key := range next.Options {
		if _, ok := old.Options[key]; !ok {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		// The name, version, and epoch are the port's own fields, compared
		// above; their options say them again. The port's code is a
		// change record's to compare (Changes), not an edit's.
		if key == "name" || key == "version" || key == "epoch" || key == codeOption {
			continue
		}
		a, aok := old.Options[key]
		b, bok := next.Options[key]
		// A path below the source directory is the same path in two
		// evaluations: qemu's configure.cmd is ${worksrcpath}/configure,
		// whose build directory is named for where the Portfile was
		// evaluated and whose source directory for the version, and it
		// read as a change, so update, --outdated, and checksums each
		// refused qemu (field testing, 2026-10-02).
		if key != "worksrcdir" {
			a, b = belowSource(a), belowSource(b)
		}
		if aok != bok || a != b {
			changes = append(changes, model.FieldChange{Field: key, From: a, To: b})
		}
	}
	if !maps.Equal(old.OptionErrors, next.OptionErrors) {
		changes = append(changes, model.FieldChange{Field: "option-errors", From: errorWords(old.OptionErrors), To: errorWords(next.OptionErrors)})
	}
	return changes
}

// dependencyWords are dependencies as one line, each phase:port.
func dependencyWords(dependencies []macports.Dependency) string {
	words := make([]string, 0, len(dependencies))
	for _, d := range dependencies {
		words = append(words, d.Phase+":"+d.Spec)
	}
	return strings.Join(words, " ")
}

// errorWords are options' errors as one line, by option.
func errorWords(errs map[string]string) string {
	var words []string
	for _, key := range slices.Sorted(maps.Keys(errs)) {
		words = append(words, key+": "+errs[key])
	}
	return strings.Join(words, "; ")
}

// workPath is a path below a port's source directory as MacPorts lays
// it out: ${portdbpath}/build/<the port's directory, hashed>/work/
// <worksrcdir>.
var workPath = regexp.MustCompile(`/build/[^/\s]+/work/[^/\s"'}]+`)

// belowSource is value with each path to a port's source directory
// written as one placeholder, so a path below it reads alike wherever,
// and at whichever version, the port was evaluated.
func belowSource(value string) string {
	return workPath.ReplaceAllString(value, "/<worksrcpath>")
}

func fetchKind(port macports.PortInfo) string {
	if port.Fetch == nil {
		return ""
	}
	return port.Fetch.Kind
}

// Equivalent requires two evaluations of the same context to agree on every
// port and every compared field, each normalized by its own root.
func Equivalent(expected, actual macports.Snapshot) error {
	if expected.Platform != actual.Platform || !reflect.DeepEqual(expected.Target, actual.Target) {
		return ErrMismatch.Because("candidate evaluation changed evaluation context")
	}
	if len(expected.Ports) != len(actual.Ports) {
		return ErrMismatch.Because("candidate evaluation changed port set")
	}
	for name, old := range expected.Ports {
		next, ok := actual.Ports[name]
		switch {
		case !ok:
			return ErrMismatch.Because("candidate evaluation lost %s", name)
		case old.Revision != next.Revision:
			return ErrMismatch.Because("candidate evaluation changed %s's revision from %d to %d", name, old.Revision, next.Revision)
		}
		if changes := Compare(name, ComparablePort(old, expected.Root), ComparablePort(next, actual.Root)); len(changes) > 0 {
			return ErrMismatch.Because("candidate evaluation: %v", changes)
		}
	}
	return nil
}

// GitVersion is the version expectation for a port fetched with git: the
// version moves, the revision resets, nothing is downloaded, and git.branch
// lands on branch, the resolved tag or the resolved commit. An empty branch
// leaves git.branch unchecked, for a source whose tag is not known.
func GitVersion(shared bool, before, after macports.Snapshot, selected string, release model.Release, branch string) Report {
	release.Tag = branch
	report := ScopedVersion(shared, before, after, selected, release, "")
	for i, change := range report.ExpectedChanges {
		if change == selected+".distfiles and checksums" {
			report.ExpectedChanges[i] = selected + ".git.branch -> " + branch
			if branch == "" {
				report.ExpectedChanges[i] = selected + ".git.branch follows the version"
			}
		}
	}
	return report
}

// Checksums expects only the selected port's checksums to change.
func Checksums(before, after macports.Snapshot, selected, checksums string) Report {
	prediction := Predict(before)
	port := prediction.Port(selected)
	port.Options["checksums"] = checksums
	prediction.Expect(selected, port, selected+".checksums")
	// A sibling of the same version whose checksums were the selected
	// port's, and are its new ones now, shares its declaration, as a python
	// stub and its subports share one, and moves with it. A sibling that
	// keeps its own is left as it was.
	shared := before.Ports[selected]
	for _, name := range slices.Sorted(maps.Keys(before.Ports)) {
		sibling := before.Ports[name]
		if name == selected || sibling.Version != shared.Version || sibling.Options["checksums"] != shared.Options["checksums"] || after.Ports[name].Options["checksums"] != checksums {
			continue
		}
		port := prediction.Port(name)
		port.Options["checksums"] = checksums
		prediction.Expect(name, port, name+".checksums, shared")
	}
	// The selected port's checksums are its list's values, however the
	// list is written.
	normalized := after
	normalized.Ports = maps.Clone(after.Ports)
	var problems []string
	if next, ok := normalized.Ports[selected]; ok {
		next.Options = maps.Clone(next.Options)
		values, errs := syntax.ListValues(next.Options["checksums"])
		wanted, wantedErrs := syntax.ListValues(checksums)
		if len(errs) > 0 || len(wantedErrs) > 0 || !slices.Equal(values, wanted) {
			problems = append(problems, selected+".checksums differ from intended values")
		}
		next.Options["checksums"] = checksums
		normalized.Ports[selected] = next
	}
	prediction.leaveFetchless(before, after, selected)
	report := prediction.Observe(before, normalized)
	report.After = after
	report.UnexpectedChanges = append(report.UnexpectedChanges, problems...)
	slices.Sort(report.UnexpectedChanges)
	return report
}

// ReleaseScope partitions sibling ports into those a release changes and those
// it must protect, and refuses what no answer takes (Findings): a sibling
// that moves without shared authorization, one that keeps a version of its
// own, or one that fetches a source of its own.
func ReleaseScope(before, after macports.Snapshot, selected string, authorized bool) (*macports.ReleaseScope, error) {
	scope, findings, err := Scope(before, after, selected)
	if err != nil {
		return nil, err
	}
	for _, finding := range findings {
		if !finding.AnsweredBy(authorized) {
			return nil, ErrMismatch.Because("%s", finding)
		}
	}
	return scope, nil
}

// ScopeKind is the kind of what partitioning a release found of a sibling.
type ScopeKind string

const (
	// SiblingMoves is a sibling that moves with the selected port's
	// release, which --shared-release, the person's decision, answers.
	SiblingMoves ScopeKind = "sibling-moves"
	// SiblingOwnVersion is a sibling that moves to a version of its own,
	// which updating the selected port can't take.
	SiblingOwnVersion ScopeKind = "sibling-own-version"
	// SiblingOwnSource is a sibling at the release's version that fetches
	// a source of its own, as xapian-core's bindings do.
	SiblingOwnSource ScopeKind = "sibling-own-source"
)

// ScopeFinding is what partitioning a release found of one sibling: a
// finding with a kind, where it was a sentence that refused (strict
// fidelity, architecture's point 4).
type ScopeFinding struct {
	Kind ScopeKind
	Port string
	// Field is what a sibling of its own source differs from the selected
	// port's in: git.branch, distfiles, master_sites, or checksums.
	Field    string
	Selected string
}

// String is the finding as a person reads it: what they see of the
// Portfile, not how the release is prepared, where "rust-src has
// independent distfiles; shared-source preparation is required" said
// neither what nor why (the rust and cargo run).
func (f ScopeFinding) String() string {
	switch f.Kind {
	case SiblingMoves:
		return fmt.Sprintf("%s, another port of the same Portfile, moves with %s's release; --shared-release moves both, and --plan shows what that changes first", f.Port, f.Selected)
	case SiblingOwnVersion:
		return fmt.Sprintf("%s, another port of the same Portfile, keeps a version of its own, which updating %s doesn't move", f.Port, f.Selected)
	}
	return fmt.Sprintf("%s, another port of the same Portfile, fetches its own source (its %s differ from %s's), which updating %s doesn't move", f.Port, f.Field, f.Selected, f.Selected)
}

// AnsweredBy reports whether a finding is answered: a sibling moving, or
// one that fetches archives of its own at the release's version, which
// the update fetches and whose checksums it writes, as xapian-core's
// bindings', by shared authorization; one of its own Git source or its
// own version, by nothing yet.
func (f ScopeFinding) AnsweredBy(shared bool) bool {
	return shared && (f.Kind == SiblingMoves || f.Kind == SiblingOwnSource && f.Field != "git.branch")
}

// Scope partitions sibling ports into those a release changes and those it
// must protect, with what it found of each that moves: whether it moves
// with the release, keeps a version of its own, or fetches a source of its
// own. An obsolete follower, which builds nothing and is replaced by the
// selected port, moves with it and asks no answer.
func Scope(before, after macports.Snapshot, selected string) (*macports.ReleaseScope, []ScopeFinding, error) {
	scope := &macports.ReleaseScope{}
	var findings []ScopeFinding
	oldRoot, nextRoot := before.Ports[selected], after.Ports[selected]
	if len(before.Ports) != len(after.Ports) {
		return nil, nil, ErrMismatch.Because("release changes the port set")
	}
	for _, name := range slices.Sorted(maps.Keys(before.Ports)) {
		old := before.Ports[name]
		next, ok := after.Ports[name]
		if !ok {
			return nil, nil, ErrMismatch.Because("sibling disappeared")
		}
		target := before.Target
		target.Name = name
		target.Subport = ""
		if name != before.Target.Name {
			target.Subport = name
		}
		needsXcode, err := next.Bool("use_xcode")
		if err != nil {
			return nil, nil, err
		}
		metadataOnly, err := next.MetadataOnly()
		if err != nil {
			return nil, nil, err
		}
		member := macports.ReleaseMember{Target: target, Before: macports.ReleaseStateOf(old), After: macports.ReleaseStateOf(next), NeedsXcode: needsXcode, MetadataOnly: metadataOnly}
		if old.Version == next.Version {
			scope.Protected = append(scope.Protected, member)
			continue
		}
		member.Follower = followsObsolete(name, selected, old, next, oldRoot, nextRoot)
		if member.NeedsAuthorization(selected) {
			findings = append(findings, ScopeFinding{Kind: SiblingMoves, Port: name, Selected: selected})
		}
		switch {
		case old.Version != oldRoot.Version || next.Version != nextRoot.Version:
			findings = append(findings, ScopeFinding{Kind: SiblingOwnVersion, Port: name, Selected: selected})
		// A shared input must describe the same source, not just
		// coincident versions. A member with no source, one that builds
		// nothing or fetches nothing, as libgcc14 beside gcc14, has none
		// to get wrong.
		case !member.MetadataOnly && !fetchesNothing(old, next):
			for _, key := range []string{"git.branch", "distfiles", "master_sites", "checksums"} {
				if old.Options[key] != oldRoot.Options[key] || next.Options[key] != nextRoot.Options[key] {
					findings = append(findings, ScopeFinding{Kind: SiblingOwnSource, Port: name, Field: key, Selected: selected})
					break
				}
			}
		}
		scope.Affected = append(scope.Affected, member)
	}
	slices.SortFunc(scope.Affected, func(a, b macports.ReleaseMember) int { return model.CompareTargets(a.Target, b.Target) })
	slices.SortFunc(scope.Protected, func(a, b macports.ReleaseMember) int { return model.CompareTargets(a.Target, b.Target) })
	return scope, findings, nil
}

// fetchesNothing reports a port with nothing to download, before the
// release and after.
func fetchesNothing(old, next macports.PortInfo) bool {
	before, err := old.FetchesNothing()
	if err != nil || !before {
		return false
	}
	after, err := next.FetchesNothing()
	return err == nil && after
}

// followsObsolete reports whether name is an obsolete follower of the selected
// port: replaced by it, carrying its version before and after, and building
// nothing. Such a sibling moves with the selected port without shared-release
// authorization, since it has no source of its own to get wrong.
func followsObsolete(name, selected string, old, next, oldRoot, nextRoot macports.PortInfo) bool {
	obsolete, err := next.Obsolete()
	replacement, replacementErr := next.ReplacedBy()
	return name != selected && err == nil && replacementErr == nil && obsolete && replacement == selected &&
		old.Version == oldRoot.Version && next.Version == nextRoot.Version
}

// ScopedVersion is the version step's prediction, observed: each member
// of the release the evaluation moved (ReleaseScope) at the release's
// version, its revision reset, and git.branch on the release's tag where
// it fetches its own source, the selected port with the checksums
// intended, and every protected sibling as it was. What the version's own
// evaluation changes in a member that moves is the version's: its
// archives, paths, and descriptions follow it however the Portfile derives
// them, where a fixed list of options that followed it refused what it
// didn't name (strict fidelity, as architecture settled it, 2026-10-22).
// Its dependencies are the exception, as what a version-conditional
// Portfile adds there is a change for a person to make, not the version's.
// Without shared authorization the members are the selected port and its
// obsolete followers.
func ScopedVersion(shared bool, before, after macports.Snapshot, selected string, release model.Release, checksums string) Report {
	return scopedVersion(shared, before, after, selected, release, checksums, false)
}

// ScopedSourceMove is ScopedVersion for an update that also moved the
// selected port's source (portfile.MoveSource): its own options moving
// with the version, as ScopedVersion has them, and its fetch and extract
// dependencies too, as a clone's git and a compressor's xz come and go
// with the fetch. Anything else moving is still unexpected.
func ScopedSourceMove(shared bool, before, after macports.Snapshot, selected string, release model.Release, checksums string) Report {
	return scopedVersion(shared, before, after, selected, release, checksums, true)
}

// sourcePhases are the dependency phases a source move changes.
var sourcePhases = []string{"fetch", "extract"}

func scopedVersion(shared bool, before, after macports.Snapshot, selected string, release model.Release, checksums string, sourceMoved bool) Report {
	scope, err := ReleaseScope(before, after, selected, shared)
	if err != nil {
		return Report{Before: before, After: after, UnexpectedChanges: []string{refusal.WordsOf(err)}}
	}
	prediction := Predict(before)
	prediction.Expected = []string{selected + ".version -> " + release.Version, selected + ".revision -> 0", selected + ".distfiles and checksums"}
	var problems []string
	for _, member := range scope.Affected {
		name := member.Target.Name
		next := ComparablePort(after.Ports[name], after.Root)
		if next.Version != release.Version {
			problems = append(problems, fmt.Sprintf("%s.version: expected %s, got %s", name, release.Version, next.Version))
		}
		if release.Tag != "" && !member.MetadataOnly && next.Options["git.branch"] != release.Tag {
			problems = append(problems, name+".git.branch differs from selected tag")
		}
		if name == selected {
			actual, errs := syntax.ListValues(next.Options["checksums"])
			expected, expectedErrs := syntax.ListValues(checksums)
			if len(errs) > 0 || len(expectedErrs) > 0 || !slices.Equal(actual, expected) {
				problems = append(problems, name+".checksums differ from intended values")
			}
		} else {
			prediction.Expected = append(prediction.Expected, name+" moves with "+selected)
		}
		dependencies := prediction.Ports[name].Dependencies
		if sourceMoved && name == selected {
			prediction.Expected = append(prediction.Expected, selected+".source moves, with its fetch and extract dependencies")
			others := func(all []macports.Dependency) []macports.Dependency {
				return slices.DeleteFunc(slices.Clone(all), func(d macports.Dependency) bool { return slices.Contains(sourcePhases, d.Phase) })
			}
			if slices.Equal(others(dependencies), others(next.Dependencies)) {
				dependencies = next.Dependencies
			}
		}
		next.Revision, next.Dependencies = 0, dependencies
		prediction.Ports[name] = next
	}
	prediction.leaveFetchless(before, after, selected)
	prediction.predictObsoleteMetadata(before, after, selected)
	report := prediction.Observe(before, after)
	report.UnexpectedChanges = append(report.UnexpectedChanges, problems...)
	slices.Sort(report.UnexpectedChanges)
	return report
}

// ScopedChecksums applies Checksums across the affected members of a scope.
func ScopedChecksums(scope *macports.ReleaseScope, before, after macports.Snapshot, selected, checksums string) Report {
	if scope == nil {
		return Checksums(before, after, selected, checksums)
	}
	return ScopedChecksumsOf(scope, before, after, map[string]string{selected: checksums})
}

// ScopedChecksumsOf predicts the checksums each member that owns some
// writes, by port, and every affected member that shares a writer's
// checksums before taking them with it; nothing else moves. A release whose
// members each fetch their own archives, as xapian-core's, names each.
func ScopedChecksumsOf(scope *macports.ReleaseScope, before, after macports.Snapshot, wanted map[string]string) Report {
	prediction := Predict(before)
	for _, member := range scope.Affected {
		name := member.Target.Name
		info := before.Ports[name]
		checksums, writes := wanted[name]
		if !writes {
			for _, owner := range slices.Sorted(maps.Keys(wanted)) {
				if info.Version == member.After.Version && info.Options["checksums"] == before.Ports[owner].Options["checksums"] {
					checksums, writes = wanted[owner], true
					break
				}
			}
		}
		if !writes || info.Version != member.After.Version {
			continue
		}
		port := prediction.Port(name)
		port.Options["checksums"] = checksums
		prediction.Expect(name, port, name+".checksums")
	}
	prediction.leaveFetchless(before, after, slices.Collect(maps.Keys(wanted))...)
	return prediction.Observe(before, after)
}

// SubportChanges are what moved in each subport of a directory between
// its evaluation at a base and at a revision, each side normalized by its
// own root: the main port first, the one the directory is named for, then
// the rest in MacPorts' order. A nil side is a directory the base or the
// revision doesn't have, whose subports are all added or all removed. A
// subport transitions say is renamed is compared with the base's port of
// its old name, its name a field that moved, where it read as added beside
// that port removed (the roadmap's "A port's identity across a move or
// rename").
func SubportChanges(directory string, base, revision *macports.Snapshot, transitions []macports.PortTransition) []model.SubportChange {
	// renamed is the base's name of each subport renamed, and carried the
	// base's names a rename carries on, which are no subports of their own.
	renamed, carried := map[string]string{}, map[string]bool{}
	for _, transition := range transitions {
		if transition.Kind == macports.TransitionRenamed {
			renamed[transition.After.Name] = transition.Before.Name
			carried[transition.Before.Name] = true
		}
	}
	var names []string
	main := path.Base(directory)
	for _, side := range []*macports.Snapshot{revision, base} {
		if side == nil {
			continue
		}
		for name := range side.Ports {
			if !slices.Contains(names, name) && (side != base || !carried[name]) {
				names = append(names, name)
			}
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		switch {
		case a == main:
			return -1
		case b == main:
			return 1
		}
		return macports.ComparePortNames(a, b)
	})
	changes := make([]model.SubportChange, 0, len(names))
	for _, name := range names {
		var old, next macports.PortInfo
		had, has := false, false
		was, isRenamed := renamed[name]
		if !isRenamed {
			was = name
		}
		if base != nil {
			old, had = base.Ports[was]
		}
		if revision != nil {
			next, has = revision.Ports[name]
		}
		change := model.SubportChange{Port: name}
		switch {
		case !had:
			change.Kind = model.SubportAdded
		case !has:
			change.Kind = model.SubportRemoved
		default:
			for _, field := range Changes(old, next, base.Root, revision.Root) {
				if strings.HasPrefix(field.Field, unstableCode) {
					change.Unstable = append(change.Unstable, field)
				} else {
					change.Fields = append(change.Fields, field)
				}
			}
			change.Kind = model.SubportUnchanged
			if len(change.Fields) > 0 {
				change.Kind = model.SubportChanged
			}
		}
		// Its maintainers as the base evaluates them, the revision's only
		// for a subport it adds, kept so status reads them without
		// evaluating: MacPorts' maintainer timeout waits on the maintainers
		// a port has now, not those the revision would give it.
		change.Maintainers = old.Options[macports.MaintainersOption]
		if !had {
			change.Maintainers = next.Options[macports.MaintainersOption]
		}
		changes = append(changes, change)
	}
	return changes
}

// codeOptions is the field of a change record that says the checksum of
// every option's value the evaluator doesn't read by name moved
// (codeChanges): maintainers and long_description are among those values,
// so an inert change moves it too.
const codeOptions = "code options"

// InertBetween reports whether the change records of a port directory at
// two revisions, the one a build read (then) and the one a check reads
// now, find nothing moved between them but inert options
// (macports.InertOption) and the checksum of every option's value
// (codeOptions), for each subport of the directory: each field of each
// subport either inert or the same in both, a subport added in one added
// in the other, and none in one only. A field one record has and the
// other doesn't moved between them, or moved against another base; either
// way it isn't known to be the same. Fields known to move without an edit
// (Unstable) are left out, as the records leave them. A record that
// couldn't be made says nothing, and isn't inert. It confirms what the
// lines found (portfile.InertChanges): decision 28's inert difference
// reuses a build only where both say so.
//
// A subport both records add has no fields to compare, against a base
// without it, so the directory's evaluations at the two revisions, which
// families gives, then's first, are compared as the records compare a
// port's (inertFamilies), each at its record's directory: the same
// strength the records give a port the base has, since they're made from
// such evaluations (architecture's ruling of 2026-11-02). Where families
// is nil or can't evaluate either, nothing is confirmed.
func InertBetween(then, now model.ChangeRecord, families func() (then, now macports.Snapshot, err error)) bool {
	if then.Problem != "" || now.Problem != "" || len(then.Ports) != len(now.Ports) || then.Policy != ChangePolicy || now.Policy != ChangePolicy {
		return false
	}
	added := false
	for _, before := range then.Ports {
		i := slices.IndexFunc(now.Ports, func(p model.SubportChange) bool { return p.Port == before.Port })
		if i < 0 {
			return false
		}
		after := now.Ports[i]
		if (before.Kind == model.SubportAdded) != (after.Kind == model.SubportAdded) || (before.Kind == model.SubportRemoved) != (after.Kind == model.SubportRemoved) {
			return false
		}
		added = added || after.Kind == model.SubportAdded
		fields := map[string][2]*model.FieldChange{}
		for side, changes := range [2][]model.FieldChange{before.Fields, after.Fields} {
			for j := range changes {
				pair := fields[changes[j].Field]
				pair[side] = &changes[j]
				fields[changes[j].Field] = pair
			}
		}
		for field, pair := range fields {
			if inertField(field) {
				continue
			}
			if pair[0] == nil || pair[1] == nil || pair[0].To != pair[1].To {
				return false
			}
		}
	}
	if !added {
		return true
	}
	if families == nil {
		return false
	}
	old, next, err := families()
	return err == nil && inertFamilies(old, next, then.Directory, now.Directory)
}

// DeclaredBetween reports whether two evaluations of a port directory's
// family, which families gives, then's first, find nothing moved between
// them but dependencies, the inert options, and the checksum of every
// option's value, as inertFamilies compares them: what a change that only
// declares dependencies moves, which the lines found
// (portfile.DeclaredChanges). It reads evaluations, not change records, so
// a port the branch adds, as a new Rust port, is judged as one it
// changes. Where families is nil or can't evaluate either, nothing is
// confirmed.
func DeclaredBetween(families func() (then, now macports.Snapshot, err error), directory string) bool {
	if families == nil {
		return false
	}
	then, now, err := families()
	if err != nil || len(then.Ports) == 0 || len(then.Ports) != len(now.Ports) {
		return false
	}
	for name, old := range then.Ports {
		next, ok := now.Ports[name]
		if !ok {
			return false
		}
		for _, field := range Changes(atPortpath(old, then.Root, directory), atPortpath(next, now.Root, directory), then.Root, now.Root) {
			switch {
			case strings.HasPrefix(field.Field, unstableCode), inertField(field.Field), field.Field == "dependencies",
				strings.HasPrefix(field.Field, "depends_"), strings.HasPrefix(field.Field, "code depends_"):
			default:
				return false
			}
		}
	}
	return true
}

// inertField is a field of a change that moves nothing a build reads: an
// inert option, or the checksum of every option's value, which those
// options are among.
func inertField(field string) bool {
	return field == codeOptions || macports.InertOption(field)
}

// inertFamilies reports whether two evaluations of a port directory's
// family, then's at thenDirectory and now's at nowDirectory, find nothing
// moved between them but inert options and the checksum of every option's
// value, as a change record finds a port's fields (Changes): the same
// subports in both, each with nothing else moved, fields known to move
// without an edit left out, as the records leave them. Each side is
// normalized by its root and by its directory, written <portpath> where
// filespath and the paths built from it name it, so a port that moved
// between the two reads alike where it's the same (atPortpath).
func inertFamilies(then, now macports.Snapshot, thenDirectory, nowDirectory string) bool {
	if len(then.Ports) == 0 || len(then.Ports) != len(now.Ports) {
		return false
	}
	for name, old := range then.Ports {
		next, ok := now.Ports[name]
		if !ok {
			return false
		}
		for _, field := range Changes(atPortpath(old, then.Root, thenDirectory), atPortpath(next, now.Root, nowDirectory), then.Root, now.Root) {
			if !strings.HasPrefix(field.Field, unstableCode) && !inertField(field.Field) {
				return false
			}
		}
	}
	return true
}

// atPortpath is a port with its directory, as the evaluation's root and
// the directory below it name it, or <source> and the directory as the
// evaluator writes a tree's root, written <portpath> in its options and
// their errors: filespath and every path below the directory, which
// ComparablePort's root alone leaves apart for a port evaluated in two
// directories. The port's code is left as it is, checksums naming no
// path. A path that only starts with the directory's name, as
// devel/omnidiff2 does devel/omnidiff's, is left too.
func atPortpath(port macports.PortInfo, root, directory string) macports.PortInfo {
	if directory == "" {
		return port
	}
	prefixes := []string{regexp.QuoteMeta("<source>/" + directory)}
	if root != "" {
		prefixes = append(prefixes, regexp.QuoteMeta(path.Join(root, directory)))
	}
	at := regexp.MustCompile(`(?:` + strings.Join(prefixes, "|") + `)(/|$|[\s"'}\]])`)
	rewrite := func(values map[string]string) map[string]string {
		values = maps.Clone(values)
		for key, value := range values {
			if key != codeOption {
				values[key] = at.ReplaceAllString(value, "<portpath>$1")
			}
		}
		return values
	}
	port.Options, port.OptionErrors = rewrite(port.Options), rewrite(port.OptionErrors)
	return port
}

// ResourceChanges are the PortGroup files of _resources whose blobs differ
// between a directory's evaluation at a base and at a revision, each with
// the ports changes find moved that load it, in the revision's evaluation
// or, for a port it removes, the base's: the shared code's change, said
// once before the ports it moves (the roadmap's "PortGroup change made
// visible"). A file either side read no blob of says nothing.
func ResourceChanges(changes []model.SubportChange, base, revision *macports.Snapshot) []model.ResourceChange {
	blobs := func(side *macports.Snapshot) (map[string]string, map[string][]string) {
		files, loaders := map[string]string{}, map[string][]string{}
		if side == nil {
			return files, loaders
		}
		for name, port := range side.Ports {
			groups, _ := port.LoadedPortGroups()
			for _, group := range groups {
				if file := group.File(); file != "" && group.Blob != "" {
					files[file] = group.Blob
					loaders[file] = append(loaders[file], name)
				}
			}
		}
		return files, loaders
	}
	before, wasLoaded := blobs(base)
	after, loaded := blobs(revision)
	var resources []model.ResourceChange
	for _, file := range slices.Sorted(maps.Keys(after)) {
		from, ok := before[file]
		if !ok || from == after[file] {
			continue
		}
		change := model.ResourceChange{File: file, From: model.ObjectID(from), To: model.ObjectID(after[file])}
		for _, port := range changes {
			if port.Kind == model.SubportUnchanged {
				continue
			}
			if slices.Contains(loaded[file], port.Port) || (port.Kind == model.SubportRemoved && slices.Contains(wasLoaded[file], port.Port)) {
				change.Ports = append(change.Ports, port.Port)
			}
		}
		resources = append(resources, change)
	}
	return resources
}

// fileSpec is a dependency's word written path-style, as lib:, bin:, or
// path:, with the port it names.
var fileSpec = regexp.MustCompile(`\b(?:lib|bin|path):[^\s{}]+:([-._A-Za-z0-9]+)`)

// DependenciesByPort is a snapshot whose dependencies read by phase and
// port alone, path:bin/pkg-config:pkgconfig as port:pkgconfig, in each
// port's dependency list and its depends_ options, for comparing a
// Portfile written port-style with one written path-style (tidy
// --restyle's path-style commit); nil for nil. The checksums of every
// option's value together and of each variant's body are left out, since
// a dependency's word moves them: the options are compared one by one,
// and a variant body's other words aren't the rewrite's to change.
func DependenciesByPort(snapshot *macports.Snapshot) *macports.Snapshot {
	if snapshot == nil {
		return nil
	}
	read := *snapshot
	read.Ports = make(map[string]macports.PortInfo, len(snapshot.Ports))
	for name, info := range snapshot.Ports {
		dependencies := make([]macports.Dependency, len(info.Dependencies))
		for i, dependency := range info.Dependencies {
			dependency.Spec = "port:" + dependency.Port
			dependencies[i] = dependency
		}
		info.Dependencies = dependencies
		options := maps.Clone(info.Options)
		for key, value := range options {
			if strings.HasPrefix(key, "depends_") {
				options[key] = fileSpec.ReplaceAllString(value, "port:$1")
			}
		}
		if code, ok := options[codeOption]; ok {
			fields := strings.Fields(code)
			var kept []string
			for i := 0; i+1 < len(fields); i += 2 {
				if fields[i] != "options" && !strings.HasPrefix(fields[i], "variant-") {
					kept = append(kept, fields[i], fields[i+1])
				}
			}
			options[codeOption] = strings.Join(kept, " ")
		}
		info.Options = options
		read.Ports[name] = info
	}
	return &read
}

// SourceMove expects the selected port's source to move at the version it
// is at, as --source asked of a port already current (#121, #195): its
// fetch fields, checksums and fetch and extract dependencies follow the
// move, and its version, epoch, revision and every other port stay.
func SourceMove(before, after macports.Snapshot, selected, checksums string) Report {
	prediction := Predict(before)
	old := prediction.Port(selected)
	next := ComparablePort(after.Ports[selected], after.Root)
	next.Version, next.Epoch, next.Revision = old.Version, old.Epoch, old.Revision
	others := func(all []macports.Dependency) []macports.Dependency {
		return slices.DeleteFunc(slices.Clone(all), func(d macports.Dependency) bool { return slices.Contains(sourcePhases, d.Phase) })
	}
	if !slices.Equal(others(old.Dependencies), others(next.Dependencies)) {
		next.Dependencies = old.Dependencies
	}
	prediction.Expect(selected, next, selected+".source moves, with its fetch and extract dependencies", selected+".distfiles and checksums")
	prediction.leaveFetchless(before, after, selected)
	report := prediction.Observe(before, after)
	actual, errs := syntax.ListValues(after.Ports[selected].Options["checksums"])
	expected, expectedErrs := syntax.ListValues(checksums)
	if len(errs) > 0 || len(expectedErrs) > 0 || !slices.Equal(actual, expected) {
		report.UnexpectedChanges = append(report.UnexpectedChanges, selected+".checksums differ from intended values")
	}
	slices.Sort(report.UnexpectedChanges)
	return report
}
