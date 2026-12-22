package editprep

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"

	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/depblock"
	"github.com/herbygillot/dockhand/internal/macports/distfetch"
	"github.com/herbygillot/dockhand/internal/macports/distfiles"
	"github.com/herbygillot/dockhand/internal/macports/fidelity"
	"github.com/herbygillot/dockhand/internal/macports/patchcheck"
	"github.com/herbygillot/dockhand/internal/macports/portedit"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
	"github.com/herbygillot/dockhand/internal/macports/workspace"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/refusal"
	"github.com/herbygillot/dockhand/internal/upstream"
)

type Request = portedit.Request
type CommitIntent = portedit.CommitIntent
type ArchivePair = portedit.ArchivePair
type ChecksumsToWrite = portedit.ChecksumsToWrite
type Unlocated = distfiles.Unlocated
type GoToolchain = portedit.GoToolchain
type Regenerated = portedit.Regenerated

// Override is a crate a Portfile pinned over its lock, which an update
// dropped once the new lock moved past it.
type Override = portedit.Override
type GoToolchainOutcome = portedit.GoToolchainOutcome
type Stealth = portedit.Stealth

// SourceMode is what a version update does about a GitHub port's source;
// MovedSource is the move it made.
type SourceMode = portedit.SourceMode
type MovedSource = portedit.MovedSource

// ChecksumLeft is what a checksum refresh left as it was, with why.
type ChecksumLeft = portedit.ChecksumLeft

// MirrorConflict is an archive MacPorts' mirror holds another file of.
type MirrorConflict = portedit.MirrorConflict
type StealthDistfile = portedit.StealthDistfile
type StealthRequest = portedit.StealthRequest

const (
	GoToolchainCovered    = portedit.GoToolchainCovered
	GoToolchainRaised     = portedit.GoToolchainRaised
	GoToolchainUndeclared = portedit.GoToolchainUndeclared
	GoToolchainByHand     = portedit.GoToolchainByHand
	GoToolchainUnchecked  = portedit.GoToolchainUnchecked
)

var ErrUnsupported = portedit.ErrUnsupported

// SourceRefused is the source action's refusal, a --source the port's
// preparation can't carry out.
type SourceRefused = portedit.SourceRefused

var ErrFidelity = portedit.ErrFidelity

// Result is the editor's result, carried whole, with its files as Git
// edits of the source tree and the tree they make. Prepared is bound to
// the committed tree's source identity once the candidate is written, and
// Commits wait for the second upstream check.
type Result struct {
	portedit.Result
	PreparedTree model.ObjectID
	Files        []git.FileEdit
	// HTTPS are the port's plain-HTTP links the edit switched to https,
	// which answered there (Request.HTTPS).
	HTTPS []macports.PlainURL
}

// UncheckedPatches names the declared patches no check reached before the
// build, which applies them: a git-fetched port's, whose source isn't
// extracted here, or ones outside the source directory.
func (r Result) UncheckedPatches() []string {
	var names []string
	for _, patch := range r.Patches {
		if !patch.Checked {
			names = append(names, patch.Name+": "+patch.Detail)
		}
	}
	return names
}

// MissingWorksrcdir is the worksrcdir the candidate source doesn't hold,
// which its patches were checked without; empty where it holds it.
func (r Result) MissingWorksrcdir() string { return patchcheck.MissingWorksrcdir(r.Patches) }

// PatchesApplied counts the declared patches that apply to the candidate
// source, checked: fluent-bit's six applied, and nothing said so, so the
// person dry-ran them by hand (the fluent-bit run, batch 23).
func (r Result) PatchesApplied() int {
	applied := 0
	for _, patch := range r.Patches {
		if patch.Checked && patch.Applies {
			applied++
		}
	}
	return applied
}

// PatchProblems names the declared patches that no longer apply to the candidate source.
func (r Result) PatchProblems() []string {
	var problems []string
	for _, patch := range patchcheck.Rejected(r.Patches) {
		// A patch the update dropped, since the source holds it, is no
		// problem.
		if slices.Contains(r.Dropped, patch.Name) {
			continue
		}
		problems = append(problems, patch.Name+": "+patch.Detail)
	}
	return problems
}

type Service struct {
	Repo            *git.Repository
	Ports           macports.Evaluator
	Upstream        *upstream.Service
	DependencyTools depblock.Tools
	// PatchTools are the diff and patch a port's patches are checked with.
	PatchTools patchcheck.Tools
	HTTP       *http.Client
	// Mirror is where an archive upstream no longer serves as its Portfile
	// declares it is fetched from, archives.MacPortsMirror in use; none
	// when empty.
	Mirror string
	// Workspaces hands out one projection per source; nil opens one per
	// preparation.
	Workspaces *workspace.Registry
}

func (s *Service) editor() *portedit.Service {
	editor := &portedit.Service{Ports: s.Ports, DependencyTools: s.DependencyTools, PatchTools: s.PatchTools, Archives: distfetch.Client{HTTP: s.HTTP, Mirror: s.Mirror}}
	if s.Upstream != nil {
		editor.Manifests, editor.Releases = s.Upstream, s.Upstream
	}
	return editor
}

// open projects the request's source: a workspace that materializes the
// selected port's directory and _resources when the editor resolves the
// target, and the whole tree only if a consumer asks for it.
func (s *Service) open(ctx context.Context, request Request) (*workspace.Workspace, func() error, error) {
	if s == nil || s.Repo == nil {
		return nil, nil, fmt.Errorf("preparation: Git repository is required")
	}
	if request.Source.Commit != "" {
		trees, err := s.Repo.CommitTrees(ctx, []string{string(request.Source.Commit)})
		if err != nil {
			return nil, nil, err
		}
		if trees[string(request.Source.Commit)] != string(request.Source.Tree) {
			return nil, nil, fmt.Errorf("preparation: source commit and tree disagree")
		}
	}
	if request.Source.Base != "" {
		if _, err := s.Repo.CommitTrees(ctx, []string{string(request.Source.Base)}); err != nil {
			return nil, nil, err
		}
	}
	return s.Workspaces.Acquire(ctx, s.Repo, request.Source)
}
func (s *Service) ResolveRelease(ctx context.Context, request Request) (_ model.Release, err error) {
	files, done, err := s.open(ctx, request)
	if err != nil {
		return model.Release{}, err
	}
	defer func() { err = errors.Join(err, done()) }()
	request.Workspace = files
	probe, err := s.editor().Probe(ctx, probeSource(request))
	if err != nil {
		return model.Release{}, err
	}
	defer func() { err = errors.Join(err, probe.Close()) }()
	// A release already found upstream, as outdated finds one, is taken as
	// it is rather than asked for again, and is checked as any is.
	// One the port is at here, as outdated found it against master for a
	// branch an update moved since, is the current one, as a version named
	// at it is (#165): checked as an edit, it found no version input to
	// select it, and ship stopped at the update stage it had completed
	// (field testing's note 109, #402). A commit pin moves its commit at
	// the same version.
	if request.Release != nil {
		// The move it was found for is gone: it lowers nothing now.
		release := *request.Release
		if !release.NoUpdate && probe.AtRelease(release) {
			release.NoUpdate, release.CurrentVersion, release.Lowers = true, release.Version, false
		}
		return release, probe.CheckRelease(ctx, release)
	}
	discovery, err := s.Upstream.Bind(probe)
	if err != nil {
		return model.Release{}, err
	}
	release, err := discovery.Resolve(ctx, request.Version)
	if err != nil {
		return model.Release{}, err
	}
	return release, probe.CheckRelease(ctx, release)
}
func (s *Service) Prepare(ctx context.Context, request Request) (_ Result, err error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := request.Validate(); err != nil {
		return Result{}, err
	}
	files, done, err := s.open(ctx, request)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = errors.Join(err, done()) }()
	request.Workspace = files
	var original macports.PortInfo
	if request.Action == model.EditUpdate {
		if s.Upstream == nil {
			return Result{}, fmt.Errorf("preparation: upstream source checker required")
		}
		probe, err := s.editor().Probe(ctx, probeSource(request))
		if err != nil {
			return Result{}, err
		}
		original = probe.Port()
		if err := probe.Close(); err != nil {
			return Result{}, err
		}
		// The port's plain-HTTP links are asked from the port as it is,
		// beside the download, the long step, and awaited only as the edit
		// is written (the architecture thread, 2026-10-29).
		if request.HTTPS != nil {
			for _, url := range original.PlainHTTP() {
				if url.Ask != "" {
					request.HTTPS.Ask(ctx, url.Ask)
				}
			}
		}
		if err := s.Upstream.Check(ctx, original, *request.Release); err != nil {
			return Result{}, err
		}
	}
	edited, err := s.editor().Prepare(ctx, request)
	// A distfile not found for a version read from the start of a
	// prerelease's name says the name, which is likely why (the
	// outdated-ports session's note 19).
	if err != nil && refusal.KindOf(err) == refusal.UpstreamMissing && request.Release != nil {
		if words := request.Release.CapturedWords(); words != "" {
			err = fmt.Errorf("%w; %s", err, words)
		}
	}
	// An edit dockhand doesn't make, asked to be attempted, is written as
	// well as it can be for the person to finish, as theirs (update
	// --hand-edit, Then's item 3); one it couldn't attempt is refused as it
	// was.
	if err != nil && request.HandEdit && refusal.KindOf(err) == refusal.Unsupported {
		if attempt, attemptErr := s.editor().HandAttempt(ctx, request, edited); attemptErr == nil {
			attempt.Refused = err
			edited, err = attempt, nil
		}
	}
	result := Result{Result: edited}
	result.Result.Files, result.Commits = nil, nil
	if err != nil {
		return result, err
	}
	if request.Action == model.EditUpdate {
		if err := s.Upstream.Check(ctx, original, *request.Release); err != nil {
			return result, err
		}
	}
	result.Commits = edited.Commits
	for _, edit := range edited.Files {
		before, _, err := s.Repo.File(ctx, string(request.Source.Tree), edit.Path)
		if err != nil {
			return result, err
		}
		if edit.Delete {
			result.Files = append(result.Files, git.FileEdit{Path: edit.Path, Before: before, Delete: true})
			continue
		}
		result.Files = append(result.Files, git.FileEdit{Path: edit.Path, Before: before, After: edit.After, Mode: before.Mode})
	}
	if len(result.Files) == 0 {
		result.PreparedTree = request.Source.Tree
		return result, nil
	}
	var switched []string
	if edited.Refused == nil {
		switched = s.switchHTTPS(ctx, request, &result)
	}
	tree, err := s.Repo.EditTree(ctx, string(request.Source.Tree), result.Files)
	if err != nil {
		return result, err
	}
	// A hand edit's attempt proves nothing of itself: it's the person's.
	if edited.Refused != nil {
		result.PreparedTree = model.ObjectID(tree)
		return result, nil
	}
	// The committed candidate is evaluated once more from git, in a
	// projection of its own tree holding the target's directory, to prove
	// the stored tree evaluates as the prepared overlay did, but for the
	// links it switched to https (macports.Snapshot.AsPlainHTTP), so the
	// switch costs no evaluation of its own (W5's one finalize).
	expected := result.Prepared
	source := model.Source{Tree: model.ObjectID(tree), Base: request.Source.Base}
	candidate, err := workspace.Open(ctx, s.Repo, source)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, candidate.Close()) }()
	if err = candidate.EnsurePort(ctx, expected.Target); err != nil {
		return result, err
	}
	bound, err := candidate.Context(expected.Target, expected.Platform)
	if err != nil {
		return result, err
	}
	snapshot, err := s.Ports.Evaluate(ctx, bound)
	if err != nil {
		return result, err
	}
	if snapshot.Source != source {
		return result, ErrFidelity.Because("stored candidate source identity differs")
	}
	if err = fidelity.Equivalent(expected.AsPlainHTTP(switched), snapshot.AsPlainHTTP(switched)); err != nil {
		return result, err
	}
	// The committed candidate is the prepared result, and the last report
	// records it as evidence.
	result.Prepared = snapshot
	result.Fidelity[len(result.Fidelity)-1].After = snapshot
	result.PreparedTree = model.ObjectID(tree)
	return result, nil
}

// switchHTTPS writes https in the edit's Portfile for each of the port's
// plain-HTTP links, as it evaluates after the edit, whose https form
// answers, and says the URLs it switched. A link the Portfile writes
// otherwise than as a literal is left, and said as plain still.
func (s *Service) switchHTTPS(ctx context.Context, request Request, result *Result) []string {
	if request.HTTPS == nil || (request.Action != model.EditUpdate && request.Action != model.EditChecksums) {
		return nil
	}
	port, ok := result.PortAfter(result.Prepared.Target.Name)
	if !ok {
		return nil
	}
	links := port.PlainHTTP()
	for _, url := range links {
		if url.Ask != "" {
			request.HTTPS.Ask(ctx, url.Ask)
		}
	}
	var answering []macports.PlainURL
	for _, url := range links {
		if url.Ask != "" && request.HTTPS.Answers(ctx, url.Ask) {
			answering = append(answering, url)
		}
	}
	if len(answering) == 0 {
		return nil
	}
	for i, file := range result.Files {
		if file.Delete || path.Base(file.Path) != "Portfile" || path.Dir(file.Path) != path.Dir(result.Prepared.Target.Portfile) {
			continue
		}
		switchedText, switched := portfile.SwitchHTTPS(file.After, answering)
		if len(switched) == 0 {
			return nil
		}
		result.Files[i].After, result.HTTPS = switchedText, switched
		var urls []string
		for _, url := range switched {
			if !slices.Contains(urls, url.URL) {
				urls = append(urls, url.URL)
			}
		}
		return urls
	}
	return nil
}

func probeSource(request Request) portedit.ProbeSource {
	return portedit.ProbeSource{EditIntent: request.EditIntent, Source: request.Source, Workspace: request.Workspace, Selection: request.Selection, Platform: request.Platform}
}
