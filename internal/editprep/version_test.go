package editprep_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/herbygillot/dockhand/internal/editprep"
	"github.com/herbygillot/dockhand/internal/forge"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports/portsource"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/progress"
	"github.com/herbygillot/dockhand/internal/upstream"
	"github.com/stretchr/testify/require"
)

type releaseTagFunc func(context.Context, string, string) (forge.Tag, error)

func (f releaseTagFunc) Repository(_ string, name string) (forge.Repository, error) {
	return &releaseRepository{name: name, tag: f}, nil
}

type releaseRepository struct {
	forge.Repository
	name string
	tag  releaseTagFunc
}

func (r *releaseRepository) Name() string { return r.name }
func (r *releaseRepository) Tag(ctx context.Context, name string) (forge.Tag, error) {
	return r.tag(ctx, r.name, name)
}

func versionFixture(t *testing.T, style, extra string, handler http.HandlerFunc) (*editprep.Service, editprep.Request) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	service, request := preparationFixture(t, "")
	declaration := "version 1.0\ngithub.setup owner fixture $version v\n"
	if style == "setup" || style == "mirror" {
		declaration = "github.setup owner fixture 1.0 v\n"
	}
	if style == "gitlab-setup" {
		declaration = "gitlab.setup group/subgroup fixture 1.0 v\n"
	}
	if strings.HasPrefix(style, "go-") {
		declaration = "PortGroup dockhand-go 1.0\ngo.setup github.com/owner/fixture 1.0 v\n"
		if style == "go-version" {
			declaration = "PortGroup dockhand-go 1.0\nversion 1.0\ngo.setup github.com/owner/fixture ${version} v\n"
		}
	}
	if style == "calculated" {
		declaration = "version [format %s 1.0]\ngithub.setup owner fixture $version v\n"
	}
	// A commit pin with a version line of its own, as hwatch's github.setup
	// names a commit and its version 0.4.3 follows it.
	if style == "pinned" {
		declaration = "options livecheck.type livecheck.url livecheck.version livecheck.branch\ngithub.setup owner fixture " + pinnedCommit + " \"\"\nversion 1.0\nlivecheck.type git\nlivecheck.url https://github.com/owner/fixture.git\nlivecheck.version ${github.version}\n"
	}
	contents := `PortSystem 1.0
name fixture
categories devel
options github.author github.project github.version github.tag_prefix github.tag_suffix
options gitlab.author gitlab.project gitlab.version gitlab.tag_prefix gitlab.tag_suffix gitlab.instance
options git.branch
proc github.setup {owner project value prefix} {
 github.author $owner
 github.project $project
 github.version $value
 github.tag_prefix $prefix
 github.tag_suffix ""
 version $value
	git.branch ${prefix}${value}
}
proc gitlab.setup {owner project value prefix} {
 gitlab.author $owner
 gitlab.project $project
 gitlab.version $value
 gitlab.tag_prefix $prefix
 gitlab.tag_suffix ""
 gitlab.instance https://gitlab.example
 version $value
 git.branch ${prefix}${value}
}
` + declaration + fmt.Sprintf("revision 3\nmaster_sites %s/releases/${version}\nchecksums rmd160 %s \\\n    sha256 %s \\\n    size 1\n", server.URL, strings.Repeat("0", 40), strings.Repeat("0", 64)) + extra
	var mirrors []git.FileEdit
	if style == "mirror" {
		// A mirror group of the tree's own, as MacPorts reads PyPI's from
		// the ports tree, serving what the direct site does.
		contents += "master_sites fixturemirror:${version}\n"
		group := fmt.Sprintf("namespace eval ::portfetch::mirror_sites {\nvariable sites\nset sites(fixturemirror) {\n    %s/releases/\n}\n}\n", server.URL)
		mirrors = append(mirrors, git.FileEdit{Path: "_resources/port1.0/fetch/mirror_sites.tcl", After: []byte(group), Mode: 0o100644})
	}
	before, _, err := service.Repo.File(t.Context(), string(request.Source.Tree), "devel/fixture/Portfile")
	require.NoError(t, err)
	edits := append([]git.FileEdit{{Path: "devel/fixture/Portfile", Before: before, After: []byte(contents), Mode: before.Mode}}, mirrors...)
	if strings.HasPrefix(style, "go-") {
		group := `options go.package go.domain go.version
proc go.setup {package value {prefix ""} {suffix ""}} {
 go.package $package
 go.domain github.com
 go.version $value
 github.setup owner fixture $value $prefix
}
`
		if style == "go-check" {
			group += `proc go_toolchain.ceiling {} { return 1.27 }
set go.toolchain_unmet ""
pre-fetch {
 global go.toolchain_unmet
 set ceiling [go_toolchain.ceiling]
 if {${ceiling} eq "none"} {
  ui_error "No supported toolchain for ${subport}"
  return -code error "unsupported platform"
 }
 if {${go.toolchain_unmet} ne ""} {
  ui_error "Needs Go ${go.toolchain_unmet}; newest is ${ceiling}"
  return -code error "unsupported toolchain"
 }
}
`
		}
		edits = append(edits, git.FileEdit{Path: "_resources/port1.0/group/dockhand-go-1.0.tcl", After: []byte(group), Mode: 0o100644})
	}
	tree, err := service.Repo.EditTree(t.Context(), string(request.Source.Tree), edits)
	require.NoError(t, err)
	request.Source = model.Source{Tree: model.ObjectID(tree)}
	request.Action = model.EditUpdate
	request.Subject = "" // the revision fixture's reason; a bump takes the editor's default
	request.Version = "2.0"
	resolver := releaseTagFunc(func(_ context.Context, repo, name string) (forge.Tag, error) {
		if name != "v2.0" {
			return forge.Tag{}, forge.ErrNotFound
		}
		return forge.Tag{Name: name, Commit: strings.Repeat("a", 40)}, nil
	})
	service.Upstream = &upstream.Service{Catalogs: map[portsource.Forge]upstream.Catalog{portsource.GitHub: resolver, portsource.GitLab: resolver}}
	release := model.Release{ReleaseSelection: model.ReleaseSelection{Requested: "2.0"}, Version: "2.0", Forge: "github", Instance: "https://github.com", Repository: "owner/fixture", Tag: "v2.0", Commit: strings.Repeat("a", 40)}
	if style == "gitlab-setup" {
		release.Forge = "gitlab"
		release.Instance = "https://gitlab.example"
		release.Repository = "group/subgroup/fixture"
	}
	require.NoError(t, err)
	request.Release = &release
	return service, request
}
func TestVersionPreparationUpdatesSourceAndChecksumsWithFidelity(t *testing.T) {
	t.Parallel()
	for _, style := range []string{"literal", "calculated", "setup", "gitlab-setup", "go-setup", "go-version", "go-check"} {
		t.Run(style, func(t *testing.T) {
			body := "fixture archive bytes"
			var requests atomic.Int64
			service, request := versionFixture(t, style, "", func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/releases/2.0/fixture-2.0.tar.gz" {
					w.WriteHeader(404)
					return
				}
				fmt.Fprint(w, body)
			})
			result, err := service.Prepare(yours(t), request)
			require.NoError(t, err)
			require.Equal(t, int64(1), requests.Load())
			require.NotEmpty(t, result.PreparedTree)
			require.Len(t, result.Commits, 1)
			require.Equal(t, "fixture: update to 2.0", result.Commits[0].Subject)
			require.Equal(t, "2.0", result.Fidelity[1].After.Ports["fixture"].Version)
			require.Zero(t, result.Fidelity[1].After.Ports["fixture"].Revision)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(body))), result.Downloads[0].SHA256)
			require.Contains(t, string(result.Files[0].After), "revision 0")
			require.Contains(t, string(result.Files[0].After), "size 21")
			require.Empty(t, result.Fidelity[0].UnexpectedChanges)
			require.Empty(t, result.Fidelity[1].UnexpectedChanges)
			if strings.HasPrefix(style, "go-") {
				info := result.Fidelity[1].After.Ports["fixture"]
				require.Equal(t, "2.0", info.Options["go.version"])
				require.Equal(t, "1", info.Options["fetch.archive_compatible"])
				require.NotContains(t, info.Options, "fetch_details")
			}
		})
	}
}

// An update of a port that stamps a build date from source_date_epoch
// goes: Base's default is the newest modification time of the port's
// files, which each workspace dockhand writes has its own, so fidelity
// said build.args changed and refused syft (#394, Link Dupont's report and
// test, PR #395). Every evaluation gives the default one fixed value, so
// the epoch raw, as syft's, or formatted, as cloudflared's in build.args,
// reads alike across workspaces written at different times; both cases
// fail without it. uv's build.env isn't an option fidelity reads by name,
// so its case passes either way and stays as a guard: the options
// checksum it moves is tested in the evaluator
// (TestThePortsCodeDoesntMoveWithItsFilesTimes).
func TestVersionPreparationNormalizesSourceDateEpochInBuildArguments(t *testing.T) {
	t.Parallel()
	for name, extra := range map[string]string{
		"raw, in build.args":       `build.args -ldflags \"-X main.buildDate=${source_date_epoch}\"` + "\n",
		"formatted, in build.args": `set build_time [clock format ${source_date_epoch} -format "%Y-%m-%dT%H:%M:%SZ" -gmt 1]` + "\n" + `build.args -ldflags \"-X main.buildTime=${build_time}\"` + "\n",
		"formatted, in build.env":  `build.env-append SOURCE_DATE=[clock format ${source_date_epoch} -format "%Y-%m-%d %H:%M:%S" -gmt 1]` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := "fixture archive bytes"
			service, request := versionFixture(t, "literal", extra, func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(1100 * time.Millisecond)
				fmt.Fprint(w, body)
			})
			result, err := service.Prepare(yours(t), request)
			require.NoError(t, err)
			require.NotEmpty(t, result.PreparedTree)
			require.Empty(t, result.Fidelity[len(result.Fidelity)-1].UnexpectedChanges)
		})
	}
}

func TestVersionPreparationRefusesCollateralChangesBeforeDownloading(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, style, extra string
		expected           error
		subport            string
	}{
		{"dependency", "literal", "if {$version eq {2.0}} {depends_lib port:other}\n", editprep.ErrFidelity, ""},
		// A named subport moves its siblings, here the main port, only with
		// --shared-release; a main port's own subports move with it.
		{"sibling", "setup", "subport fixture-child {}\n", editprep.ErrFidelity, "fixture-child"},
		{"fetch hook", "literal", "pre-fetch {set distfiles other.tar.gz}\n", editprep.ErrUnsupported, ""},
		{"conditional hook", "literal", "if {1} { pre-fetch {set distfiles other.tar.gz} }\n", editprep.ErrUnsupported, ""},
		{"custom hook after Go check", "go-check", "if {1} { pre-fetch {set distfiles other.tar.gz} }\n", editprep.ErrUnsupported, ""},
		{"post-fetch after Go check", "go-check", "if {1} { post-fetch {error custom} }\n", editprep.ErrUnsupported, ""},
		{"Go dependency", "go-check", "if {$version eq {2.0}} {depends_lib port:other}\n", editprep.ErrFidelity, ""},
		{"credentials", "literal", "fetch.password secret-test-value\n", editprep.ErrUnsupported, ""},
		{"credentials after version edit", "literal", "if {$version eq {2.0}} {fetch.password secret-test-value}\n", editprep.ErrUnsupported, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int64
			service, request := versionFixture(t, test.style, test.extra, func(w http.ResponseWriter, r *http.Request) { requests.Add(1); fmt.Fprint(w, "archive") })
			request.Selection.Subport = test.subport
			result, err := service.Prepare(yours(t), request)
			require.ErrorIs(t, err, test.expected)
			require.Empty(t, result.PreparedTree)
			require.Empty(t, result.Commits)
			require.Zero(t, requests.Load())
		})
	}
}
func TestVersionPreparationRejectsTagMutationDuringDownload(t *testing.T) {
	t.Parallel()
	var moved atomic.Bool
	service, request := versionFixture(t, "setup", "", func(w http.ResponseWriter, r *http.Request) { moved.Store(true); fmt.Fprint(w, "archive") })
	service.Upstream.Catalogs[portsource.GitHub] = releaseTagFunc(func(_ context.Context, _ string, name string) (forge.Tag, error) {
		commit := strings.Repeat("a", 40)
		if moved.Load() {
			commit = strings.Repeat("b", 40)
		}
		return forge.Tag{Name: name, Commit: commit}, nil
	})
	result, err := service.Prepare(yours(t), request)
	require.ErrorIs(t, err, upstream.ErrSourceChanged)
	require.Empty(t, result.PreparedTree)
	require.Empty(t, result.Commits)
}

func TestVersionPreparationNamedAndMultipleArchives(t *testing.T) {
	t.Parallel()
	for _, multiple := range []bool{false, true} {
		t.Run(fmt.Sprint(multiple), func(t *testing.T) {
			service, request := versionFixture(t, "literal", "", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.URL.Path) })
			before, body, err := service.Repo.File(t.Context(), string(request.Source.Tree), "devel/fixture/Portfile")
			require.NoError(t, err)
			contents := strings.Replace(string(body), "checksums rmd160", "checksums ${distname}${extract.suffix} rmd160", 1)
			if multiple {
				contents += "distfiles ${distname}${extract.suffix} extra-${version}.tar.gz\n"
				contents = strings.Replace(contents, "size 1\n", "size 1 \\\n extra-${version}.tar.gz sha256 "+strings.Repeat("0", 64)+" size 1\n", 1)
			}
			tree, err := service.Repo.EditTree(t.Context(), string(request.Source.Tree), []git.FileEdit{{Path: "devel/fixture/Portfile", Before: before, After: []byte(contents), Mode: before.Mode}})
			require.NoError(t, err)
			request.Source = model.Source{Tree: model.ObjectID(tree)}
			result, err := service.Prepare(yours(t), request)
			require.NoError(t, err)
			count := 1
			if multiple {
				count = 2
			}
			require.Len(t, result.Downloads, count)
			require.Contains(t, string(result.Files[0].After), "checksums ${distname}${extract.suffix}")
			if multiple {
				require.Contains(t, string(result.Files[0].After), "extra-${version}.tar.gz")
			}
			for _, d := range result.Downloads {
				require.Contains(t, string(result.Files[0].After), d.SHA256)
			}
		})
	}
}

func TestGitLabPreparationPreservesFrozenLocalPatch(t *testing.T) {
	t.Parallel()
	service, request := versionFixture(t, "gitlab-setup", "patchfiles fix.patch\n", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "source archive") })
	tree, err := service.Repo.EditTree(t.Context(), string(request.Source.Tree), []git.FileEdit{{Path: "devel/fixture/files/fix.patch", After: []byte("fixture local patch\n"), Mode: 0o100644}})
	require.NoError(t, err)
	request.Source = model.Source{Tree: model.ObjectID(tree)}
	result, err := service.Prepare(yours(t), request)
	require.NoError(t, err)
	require.Len(t, result.Files, 1)
	require.Contains(t, string(result.Files[0].After), "patchfiles fix.patch")
	_, patch, err := service.Repo.File(t.Context(), string(result.PreparedTree), "devel/fixture/files/fix.patch")
	require.NoError(t, err)
	require.Equal(t, "fixture local patch\n", string(patch))
}

func TestCalendarPreparationEvaluatesPreservedTransformation(t *testing.T) {
	t.Parallel()
	for _, mismatch := range []bool{false, true} {
		t.Run(fmt.Sprint(mismatch), func(t *testing.T) {
			var downloads atomic.Int64
			service, request := versionFixture(t, "setup", "", func(w http.ResponseWriter, r *http.Request) { downloads.Add(1); fmt.Fprint(w, "dated archive") })
			before, data, err := service.Repo.File(t.Context(), string(request.Source.Tree), "devel/fixture/Portfile")
			require.NoError(t, err)
			text := strings.Replace(string(data), "github.setup owner fixture 1.0 v", "github.setup owner fixture 2026-09-07 v\nversion [string map { {-} {} } ${github.version}]", 1)
			if mismatch {
				text += "\nif {${github.version} ne \"2026-09-07\"} {version 99999999}\n"
			}
			tree, err := service.Repo.EditTree(t.Context(), string(request.Source.Tree), []git.FileEdit{{Path: "devel/fixture/Portfile", Before: before, After: []byte(text), Mode: before.Mode}})
			require.NoError(t, err)
			request.Source = model.Source{Tree: model.ObjectID(tree)}
			request.Version, request.Release = "2026-09-14", nil // resolved, not the fixture's
			catalog := releaseTagFunc(func(_ context.Context, _, tag string) (forge.Tag, error) {
				if tag != "v2026-09-14" {
					return forge.Tag{}, forge.ErrNotFound
				}
				return forge.Tag{Name: tag, Commit: strings.Repeat("a", 40)}, nil
			})
			service.Upstream.Catalogs[portsource.GitHub] = catalog
			release, err := service.ResolveRelease(yours(t), request)
			require.NoError(t, err)
			if mismatch {
				release.Version = "20260914"
			}
			request.Release = &release
			result, err := service.Prepare(yours(t), request)
			if mismatch {
				require.ErrorIs(t, err, editprep.ErrFidelity)
				require.Empty(t, result.PreparedTree)
				require.Zero(t, downloads.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "20260914", result.Release.Version)
			require.Contains(t, string(result.Files[0].After), "github.setup owner fixture 2026-09-14 v\nversion [string map { {-} {} } ${github.version}]")
			require.Equal(t, "20260914", result.Fidelity[len(result.Fidelity)-1].After.Ports["fixture"].Version)
			require.Equal(t, int64(1), downloads.Load())
		})
	}
}

// A port fetched from a MacPorts mirror group, as a python port is from
// PyPI's, is compared as any other: its current version's archives come
// from where MacPorts' own fetch plan finds them, the group expanded, as
// the new version's do. They had been refused, so every such update held
// (the hugo exercise's sshuttle run, finding 1).
func TestAnUpdateOfAPortOnAMirrorGroupIsCompared(t *testing.T) {
	t.Parallel()
	shipped, next := "fixture 1.0 as shipped", "fixture 2.0"
	service, request := versionFixture(t, "mirror", "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/1.0/fixture-1.0.tar.gz":
			fmt.Fprint(w, shipped)
		case "/releases/2.0/fixture-2.0.tar.gz":
			fmt.Fprint(w, next)
		default:
			w.WriteHeader(404)
		}
	})
	request.KeepArchives = t.TempDir()
	request.Source = shippedChecksums(t, service, request.Source, []byte(shipped))
	result, err := service.Prepare(yours(t), request)
	require.NoError(t, err)
	require.Equal(t, next, string(fileBytes(t, result.Downloads[0].Path)))
	require.Empty(t, result.PreviousProblem)
	require.Len(t, result.Pairs, 1)
	require.Equal(t, shipped, string(fileBytes(t, result.Pairs[0].Previous.Path)))
	require.Equal(t, next, string(fileBytes(t, result.Pairs[0].Next.Path)))
}

// An update keeping archives to compare keeps the current version's as
// MacPorts shipped it: from upstream while it serves it as the Portfile
// declares, else from MacPorts' mirror, under the port's dist_subdir, and
// else not at all, saying why, and whether another try may fetch it: a
// rate limit may lift, where a changed archive stays changed (the
// architecture review's L2b).
func TestAnUpdateComparesWithTheArchiveMacPortsShipped(t *testing.T) {
	t.Parallel()
	shipped, regenerated, next := "fixture 1.0 as shipped", "fixture 1.0 as regenerated", "fixture 2.0"
	for _, test := range []struct {
		name, upstream, mirror, problem string
		transient                       bool
	}{
		{name: "upstream", upstream: shipped},
		{name: "mirror", upstream: regenerated, mirror: shipped},
		{name: "neither", upstream: regenerated, problem: "upstream no longer serves fixture-1.0.tar.gz as the Portfile's checksums describe it"},
		{name: "rate limited", problem: "fixture-1.0.tar.gz", transient: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			service, request := versionFixture(t, "setup", "dist_subdir fixture/1.0_1\n", func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/releases/1.0/fixture-1.0.tar.gz":
					if test.upstream == "" {
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					fmt.Fprint(w, test.upstream)
				case "/releases/2.0/fixture-2.0.tar.gz":
					fmt.Fprint(w, next)
				default:
					w.WriteHeader(404)
				}
			})
			request.KeepArchives = t.TempDir()
			request.Source = shippedChecksums(t, service, request.Source, []byte(shipped))
			var asked atomic.Value
			if test.mirror != "" {
				mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					asked.Store(r.URL.Path)
					fmt.Fprint(w, test.mirror)
				}))
				t.Cleanup(mirror.Close)
				service.Mirror = mirror.URL + "/"
			}
			result, err := service.Prepare(yours(t), request)
			require.NoError(t, err, "the update goes on whatever the comparison can have")
			require.Equal(t, next, string(fileBytes(t, result.Downloads[0].Path)))
			if test.problem != "" {
				require.Contains(t, result.PreviousProblem, test.problem)
				require.Equal(t, test.transient, result.PreviousKind.Transient(), result.PreviousProblem)
				require.Empty(t, result.Pairs)
				return
			}
			require.Empty(t, result.PreviousProblem)
			require.Equal(t, shipped, string(fileBytes(t, result.Pairs[0].Previous.Path)))
			if test.mirror != "" {
				require.Equal(t, "/fixture/1.0_1/fixture-1.0.tar.gz", asked.Load(), "under the port's dist_subdir")
			}
		})
	}
}

// A release found already, as outdated finds one, is taken as it is
// rather than asked of upstream again, and is checked against the
// Portfile as one found now would be (the code-organization review,
// finding 36).
func TestAReleaseFoundAlreadyIsCheckedNotFoundAgain(t *testing.T) {
	t.Parallel()
	service, request := versionFixture(t, "setup", "", func(w http.ResponseWriter, r *http.Request) {})
	var asked atomic.Int64
	service.Upstream.Catalogs[portsource.GitHub] = releaseTagFunc(func(_ context.Context, _, tag string) (forge.Tag, error) {
		asked.Add(1)
		if tag != "v2.0" {
			return forge.Tag{}, forge.ErrNotFound
		}
		return forge.Tag{Name: tag, Commit: strings.Repeat("a", 40)}, nil
	})
	request.Version, request.Release = "2.0", nil
	found, err := service.ResolveRelease(yours(t), request)
	require.NoError(t, err)
	require.Equal(t, "v2.0", found.Tag)
	before := asked.Load()
	require.NotZero(t, before)

	request.Release = &found
	again, err := service.ResolveRelease(yours(t), request)
	require.NoError(t, err)
	require.Equal(t, found, again)
	require.Equal(t, before, asked.Load(), "upstream isn't asked again")

	moved := found
	moved.Tag = "release-2.0"
	request.Release = &moved
	_, err = service.ResolveRelease(yours(t), request)
	require.ErrorIs(t, err, editprep.ErrFidelity, "a release the Portfile can't name is refused, found now or before")
}

// A release found already for a port whose branch is at it now, as
// outdated finds one against master for a branch an update moved, is the
// current one: ship goes on from the update's stage, where checking it as
// an edit found no version input to select it (field testing's note 109,
// #402). A commit pin moves its commit at the same version, and stays one.
func TestAReleaseFoundAlreadyThatThePortIsAtIsCurrent(t *testing.T) {
	t.Parallel()
	service, request := versionFixture(t, "setup", "", func(w http.ResponseWriter, r *http.Request) {})
	service.Upstream.Catalogs[portsource.GitHub] = releaseTagFunc(func(_ context.Context, _, tag string) (forge.Tag, error) {
		if tag != "v1.0" {
			return forge.Tag{}, forge.ErrNotFound
		}
		return forge.Tag{Name: tag, Commit: strings.Repeat("a", 40)}, nil
	})
	request.Version, request.Release = "1.0", nil
	current, err := service.ResolveRelease(yours(t), request)
	require.NoError(t, err)
	require.True(t, current.NoUpdate, "the fixture's port is at 1.0")

	found := current
	found.NoUpdate, found.CurrentVersion = false, "0.9"
	request.Release = &found
	again, err := service.ResolveRelease(yours(t), request)
	require.NoError(t, err)
	require.True(t, again.NoUpdate)
	require.Equal(t, "1.0", again.CurrentVersion)
	require.Equal(t, found.Tag, again.Tag)
	// The edit then has nothing to write: update says the port is current,
	// and ship goes on to commit and check.
	request.Release, request.Version = &again, again.Requested
	prepared, err := service.Prepare(yours(t), request)
	require.NoError(t, err)
	require.Empty(t, prepared.Files)

	// At the same version, another repository is another source: it is
	// checked as an edit, as before.
	other := found
	other.Repository = "someone/else"
	request.Release = &other
	_, err = service.ResolveRelease(yours(t), request)
	require.Error(t, err, "another repository at the same version isn't the release the port is at")
	pinned := found
	pinned.Pinned = true
	request.Release = &pinned
	again, _ = service.ResolveRelease(yours(t), request)
	require.False(t, again.NoUpdate, "a commit pin moves its commit at the same version")
}

// pinnedCommit is the commit the "pinned" fixture's github.setup names,
// with digits, as a version input has.
var pinnedCommit = strings.Repeat("b1", 20)

// A commit pin's release found already, as an update keeps one on its
// branch, is current where the port, as the branch has it, selects its
// commit at its version from the same repository: ship goes on to commit
// and check, where checking it as an edit found no version input to
// select the commit (hwatch, field testing's 2027-01-01 notes). Another
// commit is checked as an edit, as before.
func TestACommitPinsReleaseThatThePortIsAtIsCurrent(t *testing.T) {
	t.Parallel()
	service, request := versionFixture(t, "pinned", "", func(w http.ResponseWriter, r *http.Request) {})
	found := model.Release{ReleaseSelection: model.ReleaseSelection{Requested: "1.0", CurrentVersion: "0.9"}, Version: "1.0", SourceVersion: pinnedCommit, Pinned: true,
		Forge: "github", Instance: "https://github.com", Repository: "owner/fixture", Tag: pinnedCommit, Commit: pinnedCommit}
	request.Version, request.Release = found.Requested, &found
	current, err := service.ResolveRelease(yours(t), request)
	require.NoError(t, err)
	require.True(t, current.NoUpdate)
	require.Equal(t, "1.0", current.CurrentVersion)
	require.Equal(t, pinnedCommit, current.Commit)
	request.Release = &current
	prepared, err := service.Prepare(yours(t), request)
	require.NoError(t, err)
	require.Empty(t, prepared.Files, "the update has nothing to write")

	// Another commit is checked as an edit, as before: at another version
	// it is moved to, and at the same version it isn't current.
	other := strings.Repeat("c2", 20)
	for _, version := range []string{"1.1", "1.0"} {
		moved := found
		moved.Requested, moved.Version, moved.SourceVersion, moved.Tag, moved.Commit = version, version, other, other, other
		request.Version, request.Release = version, &moved
		again, err := service.ResolveRelease(yours(t), request)
		if version == "1.1" {
			require.NoError(t, err)
		}
		require.False(t, again.NoUpdate, version)
	}
	// The same commit from another repository isn't the source the port
	// is at.
	elsewhere := found
	elsewhere.Repository = "someone/else"
	request.Version, request.Release = elsewhere.Requested, &elsewhere
	again, _ := service.ResolveRelease(yours(t), request)
	require.False(t, again.NoUpdate)
}

// An option that reads the port's build directory, as a PEP 517 port's
// build.pre_args, "--wheel --outdir ${workpath}", does, is the same in the
// two evaluations of an update, each made in a directory of its own:
// pyinfra's update was refused, "pyinfra.build.pre_args changed", which its
// Portfile never sets (field testing at 30eaf4cc).
func TestAnOptionReadingTheBuildDirectoryIsTheSameInEachEvaluation(t *testing.T) {
	t.Parallel()
	release := manifestArchive(t, "README", "fixed\n", "2.0")
	service, request := versionFixture(t, "setup", "build.pre_args --wheel --outdir ${workpath}\n", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(release) })
	result, err := service.Prepare(yours(t), request)
	require.NoError(t, err)
	require.NotEmpty(t, result.Files)
	require.Contains(t, string(result.Files[0].After), "github.setup owner fixture 2.0 v")
	after, ok := result.PortAfter("fixture")
	require.True(t, ok)
	require.Equal(t, "--wheel --outdir <build>/work", after.Options["build.pre_args"])
}

// A patch the new release already holds is dropped, with its file: the
// Portfile's patchfiles loses it, files/ loses the patch, and the result
// says so rather than calling it a patch that no longer applies (the
// roadmap's item 7, files preparation deletes).
func TestAnUpdateDropsAPatchTheReleaseAlreadyHolds(t *testing.T) {
	t.Parallel()
	release := manifestArchive(t, "README", "fixed\n", "2.0")
	service, request := versionFixture(t, "setup", "patchfiles fix.diff\n", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(release) })
	tree, err := service.Repo.EditTree(t.Context(), string(request.Source.Tree), []git.FileEdit{{Path: "devel/fixture/files/fix.diff", After: []byte("--- README\n+++ README\n@@ -1 +1 @@\n-broken\n+fixed\n"), Mode: 0o100644}})
	require.NoError(t, err)
	request.Source = model.Source{Tree: model.ObjectID(tree)}
	result, err := service.Prepare(yours(t), request)
	require.NoError(t, err)
	require.Equal(t, []string{"fix.diff"}, result.Dropped)
	require.Empty(t, result.PatchProblems(), "a patch dropped is no problem")
	require.Equal(t, &model.PatchCheck{Scope: "s", Declared: []model.PatchResult{}}, result.Declared("s"), "the saved list is the final declaration, the dropped patch absent (#194)")
	require.Len(t, result.Files, 2)
	require.NotContains(t, string(result.Files[0].After), "patchfiles")
	require.Equal(t, git.FileEdit{Path: "devel/fixture/files/fix.diff", Before: result.Files[1].Before, Delete: true}, result.Files[1])
	gone, _, err := service.Repo.File(t.Context(), string(result.PreparedTree), "devel/fixture/files/fix.diff")
	require.NoError(t, err)
	require.False(t, gone.Exists, "the patch's file goes with it")
}

// A patch whose removal changes more than the patch list stays, said: a
// setting that reads the list moves with it, which the patch list, the
// version, and the revision alone didn't see (Codex's review of 832f059e,
// high 3).
func TestAPatchWhoseRemovalChangesMoreStays(t *testing.T) {
	t.Parallel()
	release := manifestArchive(t, "README", "fixed\n", "2.0")
	service, request := versionFixture(t, "setup", "patchfiles fix.diff\nif {[info exists patchfiles] && [llength $patchfiles] > 0} { use_configure no }\n", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(release) })
	tree, err := service.Repo.EditTree(t.Context(), string(request.Source.Tree), []git.FileEdit{{Path: "devel/fixture/files/fix.diff", After: []byte("--- README\n+++ README\n@@ -1 +1 @@\n-broken\n+fixed\n"), Mode: 0o100644}})
	require.NoError(t, err)
	request.Source = model.Source{Tree: model.ObjectID(tree)}
	var said []string
	ctx := progress.WithReporter(yours(t), func(update progress.Update) { said = append(said, update.Message) })
	result, err := service.Prepare(ctx, request)
	require.NoError(t, err)
	require.Empty(t, result.Dropped)
	require.Contains(t, string(result.Files[0].After), "patchfiles fix.diff")
	require.Len(t, result.Files, 1, "its file stays")
	require.Equal(t, &model.PatchCheck{Scope: "s", Declared: []model.PatchResult{{Name: "fix.diff", State: model.PatchRejected}}}, result.Declared("s"), "a merged patch kept doesn't apply (#194)")
	require.Contains(t, strings.Join(said, "\n"), "Kept fix.diff, which the new source already holds: dropping it also changes fixture.use_configure changed")
}

// A version update of a port that fetches GitHub's tarball moves it to
// the archive, whose checksums it makes; one the Portfile sets otherwise
// than by one literal stays, for the maintainer (the person's "we should
// have Dockhand do those", 2026-10-27).
func TestAnUpdateMovesGitHubsTarballToTheArchive(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		why, set, path string
		moved          bool
	}{
		{"one literal", "github.tarball_from tarball", "/archive/2.0/fixture-2.0.tar.gz", true},
		{"in an if", "if {1} {\n    github.tarball_from tarball\n}", "/releases/2.0/fixture-2.0.tar.gz", false},
	} {
		extra := "options github.tarball_from\n" + c.set + "\nif {${github.tarball_from} eq \"archive\"} {\n    master_sites [string map {/releases/ /archive/} ${master_sites}]\n}\n"
		service, request := versionFixture(t, "setup", extra, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != c.path {
				w.WriteHeader(404)
				return
			}
			fmt.Fprint(w, "fixture archive bytes")
		})
		result, err := service.Prepare(yours(t), request)
		require.NoError(t, err, c.why)
		require.Equal(t, c.moved, result.SourceMoved != nil, c.why)
		require.Equal(t, c.moved, strings.Contains(string(result.Files[0].After), "github.tarball_from archive"), c.why)
		require.Contains(t, string(result.Files[0].After), "size 21", c.why)
	}
}

// An update to the version the port is at says it's current, as one with
// no version named does: update nvtop 3.4.0 on 3.4.0 evaluated the tag's
// version, found no version input to set, since the literal holds it, and
// refused it as an edit it couldn't make (#165).
func TestAnUpdateToTheCurrentVersionIsCurrent(t *testing.T) {
	t.Parallel()
	for _, style := range []string{"setup", "variable"} {
		t.Run(style, func(t *testing.T) {
			t.Parallel()
			service, request := versionFixture(t, style, "", func(w http.ResponseWriter, r *http.Request) {})
			service.Upstream.Catalogs[portsource.GitHub] = releaseTagFunc(func(_ context.Context, _, tag string) (forge.Tag, error) {
				if tag != "v1.0" {
					return forge.Tag{}, forge.ErrNotFound
				}
				return forge.Tag{Name: tag, Commit: strings.Repeat("a", 40)}, nil
			})
			request.Version, request.Release = "1.0", nil
			release, err := service.ResolveRelease(yours(t), request)
			require.NoError(t, err)
			require.True(t, release.NoUpdate)
			request.Release = &release
			result, err := service.Prepare(yours(t), request)
			require.NoError(t, err)
			require.Empty(t, result.Files, "nothing to change")
		})
	}
}

// A current version reads the family as it stands, so --with-obsolete
// finds the stub beside it: the family was empty there, and it found none
// (#156).
func TestACurrentVersionReadsItsFamily(t *testing.T) {
	t.Parallel()
	service, request := versionFixture(t, "setup", "subport fixture-old {}\n", func(w http.ResponseWriter, r *http.Request) {})
	service.Upstream.Catalogs[portsource.GitHub] = releaseTagFunc(func(_ context.Context, _, tag string) (forge.Tag, error) {
		if tag != "v1.0" {
			return forge.Tag{}, forge.ErrNotFound
		}
		return forge.Tag{Name: tag, Commit: strings.Repeat("a", 40)}, nil
	})
	request.Version, request.Release = "1.0", nil
	release, err := service.ResolveRelease(yours(t), request)
	require.NoError(t, err)
	request.Release = &release
	result, err := service.Prepare(yours(t), request)
	require.NoError(t, err)
	require.Empty(t, result.Files)
	require.NotEmpty(t, result.Fidelity)
	require.Contains(t, result.Fidelity[0].Before.Ports, "fixture-old")
}

// An update to the version the port already evaluates to says so, where
// it said no version input could select it: watchman, its version set by
// hand, then updated to it (#229).
func TestAnUpdateToTheVersionThePortIsAtSaysSo(t *testing.T) {
	t.Parallel()
	for _, style := range []string{"literal", "setup"} {
		t.Run(style, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int64
			service, request := versionFixture(t, style, "", func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				fmt.Fprint(w, "fixture archive bytes")
			})
			request.Version = "1.0"
			resolver := releaseTagFunc(func(_ context.Context, repo, name string) (forge.Tag, error) {
				return forge.Tag{Name: name, Commit: strings.Repeat("a", 40)}, nil
			})
			service.Upstream = &upstream.Service{Catalogs: map[portsource.Forge]upstream.Catalog{portsource.GitHub: resolver}}
			release := *request.Release
			release.Requested, release.Version, release.Tag = "1.0", "1.0", "v1.0"
			request.Release = &release
			_, err := service.Prepare(yours(t), request)
			require.ErrorContains(t, err, "fixture is already at 1.0")
			require.NotContains(t, err.Error(), "no version input")
			require.Zero(t, requests.Load(), "nothing is fetched")
		})
	}
}
