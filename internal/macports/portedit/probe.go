package portedit

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/portsource"
	"github.com/herbygillot/dockhand/internal/macports/workspace"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/progress"
)

// ProbeSource selects a port in a workspace. Probing evaluates candidates
// as overlays of the workspace and never writes into it; it does not fetch
// archives.
type ProbeSource struct {
	model.EditIntent
	Source    model.Source
	Workspace *workspace.Workspace
	Selection macports.Selection
	Platform  model.Platform
}

// VersionProbe binds source metadata and candidate evaluation to one workspace.
// Callers must keep the workspace alive and use the probe sequentially.
type VersionProbe struct {
	editor   *Service
	request  Request
	input    *sourceInput
	carriers versionInputs
}

func (s *Service) Probe(ctx context.Context, source ProbeSource) (*VersionProbe, error) {
	request := Request{EditIntent: source.EditIntent, Source: source.Source, Workspace: source.Workspace, Selection: source.Selection, Platform: source.Platform}
	input, err := s.load(ctx, &request)
	if err != nil {
		return nil, err
	}
	return &VersionProbe{editor: s, request: request, input: input}, nil
}

// Agrees checks that the probe evaluated the port an index named, for a
// caller that selected ports by their indexed names. A stub is the one
// legitimate difference: the index names the stub, py-black, and the probe
// redirects to the subport carrying its release, py313-black, so that is
// the port evaluated. Any other difference means evaluation settled on a
// port the index didn't name, which isn't one the caller can vouch for.
func (p *VersionProbe) Agrees(indexed string) error {
	return indexAgreement(indexed, p.input.info.Name, p.request.Stub)
}

func indexAgreement(indexed, evaluated, stub string) error {
	if indexed == evaluated || (stub != "" && stub == indexed) {
		return nil
	}
	return ErrUnsupported.Because("indexed subport %s; evaluation selected a different port %s", indexed, evaluated)
}

func (p *VersionProbe) Port() macports.PortInfo {
	info := p.input.info
	info.Options = maps.Clone(info.Options)
	info.OptionErrors = maps.Clone(info.OptionErrors)
	info.Dependencies = slices.Clone(info.Dependencies)
	return info
}

// Observations observes the port as committed in each context an
// assessment observes its archives in, with its declarations, and hands
// each context's observation, or why it couldn't be had, to observed; the
// assessment reuses them. A survey records them (tools/survey). Without
// the contexts, it says why.
func (p *VersionProbe) Observations(ctx context.Context, observed func(model.Platform, macports.Observation, error)) error {
	session := p.input.observe
	profiles, err := session.Profiles(ctx, p.input.data)
	if err != nil {
		return err
	}
	for _, profile := range profiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		observation, err := session.One(ctx, p.input.data, macports.ObservationRequest{Platform: profile, Declarations: true}, true)
		observed(profile, observation, err)
	}
	return nil
}

func (p *VersionProbe) prepare(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.carriers != nil {
		return nil
	}
	progress.DebugReport(ctx, "Probing editable version inputs for %s", p.input.target.Name)
	carriers, err := p.editor.versionCarriers(ctx, p.request, p.input)
	if err != nil {
		return err
	}
	p.carriers = carriers
	return nil
}

// EvaluateVersion reports the calculated port version without requiring that the
// candidate is suitable for an automatic edit. Editing fidelity is checked separately.
func (p *VersionProbe) EvaluateVersion(ctx context.Context, value string) (string, error) {
	if err := p.prepare(ctx); err != nil {
		return "", err
	}
	_, snapshot, err := p.editor.evaluateVersion(ctx, p.input.native(ctx, p.editor.Ports), p.request, p.input, p.carriers, value, false, false)
	if err != nil {
		return "", err
	}
	return snapshot.Ports[p.input.target.Name].Version, nil
}

// Versions compares versions in the probe's interpreter, where it has
// one that can (macports.VersionBatch), so a discovery bound to the probe
// starts none of its own; nil otherwise. The probe's Close ends it.
func (p *VersionProbe) Versions() macports.VersionSession {
	if batch, ok := p.input.session.batch.(macports.VersionBatch); ok {
		return batch.Versions()
	}
	return nil
}

// Close ends the probe's interpreter session. Callers close a probe when
// they are done with it, as they close the workspace it was bound to.
func (p *VersionProbe) Close() error {
	if p == nil {
		return nil
	}
	return p.input.Close()
}

// EvaluateVersions reports the calculated port version for each source version
// in order, through the probe's shared interpreter session; the evaluation
// itself is unchanged. An error names the value that failed.
func (p *VersionProbe) EvaluateVersions(ctx context.Context, values []string) ([]string, error) {
	if err := p.prepare(ctx); err != nil {
		return nil, err
	}
	reader := p.input.native(ctx, p.editor.Ports)
	results := make([]string, len(values))
	for i, value := range values {
		_, snapshot, err := p.editor.evaluateVersion(ctx, reader, p.request, p.input, p.carriers, value, false, false)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", value, err)
		}
		results[i] = snapshot.Ports[p.input.target.Name].Version
	}
	return results, nil
}

// AtRelease reports whether the port, as this probe reads it, is at a
// release found already: its version and its source, the tag or the
// archive's spelling, in the same repository. Equal versions alone could
// hide another source, v2.0 and v2_0 evaluating to one 2.0 (Codex's review
// of #402). A commit pin is at its release where the port pins the
// release's commit, at its version, in the same repository; another
// commit, at the same version too, is checked as an edit (hwatch, field
// testing's 2027-01-01 notes).
func (p *VersionProbe) AtRelease(release model.Release) bool {
	port := p.input.info
	if release.Version != port.Version {
		return false
	}
	spec, err := portsource.Interpret(port, portsource.Edit)
	if err != nil {
		return false
	}
	if release.Pinned {
		return spec.Forge != "" && release.Forge == string(spec.Forge) && release.Instance == spec.Instance && release.Repository == spec.Repository &&
			release.Commit == spec.SourceVersion && release.Tag == release.Commit
	}
	if spec.Forge == "" {
		return release.Forge == "" && release.SourceSpelling() == cmp.Or(spec.SourceVersion, port.Version)
	}
	source, ok := spec.Pattern.Version(release.Tag)
	return ok && release.Forge == string(spec.Forge) && release.Instance == spec.Instance && release.Repository == spec.Repository && source == spec.SourceVersion
}

// CheckRelease applies the stricter edit-fidelity checks after release selection.
func (p *VersionProbe) CheckRelease(ctx context.Context, release model.Release) error {
	if release.NoUpdate {
		return nil
	}
	if err := p.prepare(ctx); err != nil {
		return err
	}
	// A PortGroup's table of checksums has no row for a new version that
	// a Portfile edit could add; it's said before anything else.
	if err := p.editor.portGroupChecksums(ctx, p.input); err != nil {
		return err
	}
	spec, err := portsource.Interpret(p.input.info, portsource.Edit)
	if err != nil {
		return err
	}
	raw, ok := spec.Pattern.Version(release.Tag)
	if spec.Forge == "" {
		raw, ok = release.SourceSpelling(), release.Forge == ""
	}
	if !ok {
		return ErrFidelity.Because("selected tag no longer matches source convention")
	}
	// The release goes with the request, as a commit pin's version does.
	request := p.request
	request.Release = &release
	_, snapshot, err := p.editor.probeVersion(ctx, request, p.input, p.carriers, raw)
	if err != nil {
		return err
	}
	if snapshot.Ports[p.input.target.Name].Version != release.Version {
		return ErrFidelity.Because("selected version changed during evaluation")
	}
	return nil
}
