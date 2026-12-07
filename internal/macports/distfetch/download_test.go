package distfetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/fetch"
)

func archiveInfo(site string) macports.PortInfo {
	return macports.PortInfo{Options: map[string]string{"master_sites": site, "distfiles": "source-2.tar.gz", "fetch.type": "standard", "fetch.has_credentials": "0", "fetch.archive_compatible": "1", "fetch.ignore_sslcert": "no"}}
}
func TestDownloadHashesExactBodyAndFollowsArchiveRedirect(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("archive bytes\x00", 200)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			w.WriteHeader(400)
			return
		}
		if r.URL.Path == "/source-2.tar.gz" {
			http.Redirect(w, r, "/asset", 302)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	service := Client{}
	result, err := service.fetchOne(t.Context(), archiveInfo(server.URL))
	require.NoError(t, err)
	require.Equal(t, int64(len(body)), result.Size)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(body))), result.SHA256)
	require.Len(t, result.RMD160, 40)
	// RIPEMD-160's published abc vector independently checks the legacy digest.
	abc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "abc") }))
	defer abc.Close()
	result, err = service.fetchOne(t.Context(), archiveInfo(abc.URL))
	require.NoError(t, err)
	require.Equal(t, "8eb208f7e05d987a9b044a8e98c6b087f15a0bfc", result.RMD160)
}
func TestDownloadRejectsErrorBodiesAndSizeOverflow(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, body string
		status     int
		chunked    bool
		header     http.Header
		wording    []string
	}{
		{"HTML", "<!doctype html><title>error</title>", 200, false, nil, []string{"downloading source-2.tar.gz from ", "the server sent an HTML page instead of the file"}},
		{"empty", "", 200, false, nil, []string{"the server sent an empty file"}},
		{"not found", "missing", 404, false, nil, []string{"downloading source-2.tar.gz: fetch: HTTP 404 for ", ": missing; the master site has no file at that address"}},
		{"size header", strings.Repeat("x", 1025), 200, false, nil, []string{"larger than the 1 KB limit"}},
		{"size stream", strings.Repeat("x", 1025), 200, true, nil, []string{"larger than the 1 KB limit"}},
		{"encoded", "x", 200, false, http.Header{"Content-Encoding": {"gzip"}}, []string{"the server sent gzip-encoded content instead of the file"}},
		{"truncated", "ten bytes!", 200, false, http.Header{"Content-Length": {"100"}}, []string{"transfer stopped after 10 bytes: unexpected EOF"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for key, values := range test.header {
					w.Header()[key] = values
				}
				w.WriteHeader(test.status)
				if test.chunked {
					w.(http.Flusher).Flush()
				}
				fmt.Fprint(w, test.body)
			}))
			defer server.Close()
			service := Client{MaxBytes: 1024}
			result, err := service.fetchOne(t.Context(), archiveInfo(server.URL))
			require.Error(t, err)
			require.Empty(t, result.SHA256)
			for _, wording := range test.wording {
				require.ErrorContains(t, err, wording)
			}
			require.Equal(t, 1, strings.Count(err.Error(), server.URL+"/source-2.tar.gz"), "the URL is named once: %s", err)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (Client{}).fetchOne(ctx, archiveInfo("http://localhost"))
	require.ErrorIs(t, err, context.Canceled)

	// A download that stalls is given up, said as such, with the URL and the
	// file; one that keeps sending goes on past the bound, whatever its
	// size, which nothing bounds (the person's word, 2026-10-01).
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer slow.Close()
	_, err = (Client{Stall: 50 * time.Millisecond}).fetchOne(t.Context(), archiveInfo(slow.URL))
	require.ErrorIs(t, err, fetch.ErrStalled)
	require.ErrorContains(t, err, "downloading source-2.tar.gz from "+slow.URL+"/source-2.tar.gz: fetch: no data arrived for 50ms, so dockhand gave up on it")
	trickle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 16 {
			_, _ = w.Write(bytes.Repeat([]byte{0x1f}, 32))
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer trickle.Close()
	// The bound is wide of the 50 ms between writes, and short of the
	// 800 ms in all: 50 ms beside writes 20 ms apart, a loaded CI runner's
	// scheduling stalled it once (the Intel job at 60894bc0).
	result, err := (Client{Stall: 300 * time.Millisecond}).fetchOne(t.Context(), archiveInfo(trickle.URL))
	require.NoError(t, err, "800 ms in all, but never 300 without a byte")
	require.Equal(t, int64(512), result.Size)

	// A transport failure names the cause without repeating the URL.
	_, err = (Client{}).fetchOne(t.Context(), archiveInfo("http://127.0.0.1:1"))
	require.ErrorContains(t, err, "downloading source-2.tar.gz from http://127.0.0.1:1/source-2.tar.gz: dial tcp")
	require.Equal(t, 1, strings.Count(err.Error(), "http://127.0.0.1:1/source-2.tar.gz"), "%s", err)
}
func TestDownloadSourceDeclinesUnsupportedFetchConventions(t *testing.T) {
	t.Parallel()
	for key, value := range map[string]string{"distfiles": "one.tar.gz two.tar.gz", "master_sites": "https://example.invalid/site:tag", "fetch.type": "git", "fetch.archive_compatible": "0", "patchfiles": "remote.patch", "fetch.has_credentials": "1", "cargo.crates_github": "vendor", "go.vendors": "vendor", "fetch.ignore_sslcert": "yes"} {
		info := archiveInfo("https://example.invalid")
		info.Options[key] = value
		_, _, err := downloadSource(info)
		require.ErrorIs(t, err, portfile.ErrUnsupported, key)
	}
}

func TestMultipleSourcesUseExplicitMasterSiteTags(t *testing.T) {
	t.Parallel()
	info := archiveInfo("https://example.invalid/main:source https://example.invalid/assets:extras")
	info.Options["distfiles"] = "main.tar.gz:source extra.tar.gz:extras"
	sources, err := Sources(info, "", nil)
	require.NoError(t, err)
	require.Equal(t, []Source{{Name: "main.tar.gz", URL: "https://example.invalid/main/main.tar.gz"}, {Name: "extra.tar.gz", URL: "https://example.invalid/assets/extra.tar.gz"}}, sources)
	for _, files := range []string{"main.tar.gz:missing", "main.tar.gz:source main.tar.gz:extras", "../main.tar.gz:source", "main.tar.gz:source,extras"} {
		info.Options["distfiles"] = files
		_, err = Sources(info, "", nil)
		require.ErrorIs(t, err, portfile.ErrUnsupported)
	}
}

func TestSourcesRefusalsNameMasterSiteValues(t *testing.T) {
	t.Parallel()

	t.Run("unsupported entry", func(t *testing.T) {
		t.Parallel()
		const rejected = "file:///private/archive"
		info := archiveInfo("https://example.invalid/ file:///private/archive")

		_, err := Sources(info, "", nil)

		require.ErrorIs(t, err, portfile.ErrUnsupported)
		require.ErrorContains(t, err, rejected)
	})

	t.Run("missing entries", func(t *testing.T) {
		t.Parallel()
		info := archiveInfo("")

		_, err := Sources(info, "", nil)

		require.ErrorIs(t, err, portfile.ErrUnsupported)
		require.ErrorContains(t, err, `master_sites value ""`)
	})

	t.Run("invalid tag", func(t *testing.T) {
		t.Parallel()
		const invalid = "https://example.invalid/:bad/tag"
		info := archiveInfo(invalid)

		_, err := Sources(info, "", nil)

		require.ErrorIs(t, err, portfile.ErrUnsupported)
		require.ErrorContains(t, err, invalid)
	})
}

// A distfile a mirror group serves, as PyPI's serves py-cbor2's, is
// fetched from where MacPorts' plan says, which only MacPorts can expand:
// its direct locations, in its order. Without a plan the group is refused
// by name (#298).
func TestAMirrorGroupsDistfileIsWhereMacPortsPlanSays(t *testing.T) {
	t.Parallel()
	info := archiveInfo("pypi:c/cbor2 https://example.invalid/vendor:vendor")
	info.Options["distfiles"] = "cbor2-6.3.0.tar.gz vendor.tar.gz:vendor"
	asked := 0
	planned := func() ([]macports.Distfile, error) {
		asked++
		return []macports.Distfile{
			{Name: "cbor2-6.3.0.tar.gz", URLs: []string{"https://files.pythonhosted.org/packages/source/c/cbor2/cbor2-6.3.0.tar.gz", "file:///opt/local/var/macports/distfiles/cbor2-6.3.0.tar.gz", "https://distfiles.macports.org/py-cbor2/cbor2-6.3.0.tar.gz"}},
			{Name: "vendor.tar.gz", URLs: []string{"https://example.invalid/vendor/vendor.tar.gz"}},
		}, nil
	}
	sources, err := Sources(info, "", planned)
	require.NoError(t, err)
	require.Equal(t, []Source{
		{Name: "cbor2-6.3.0.tar.gz", URL: "https://files.pythonhosted.org/packages/source/c/cbor2/cbor2-6.3.0.tar.gz", Also: []string{"https://distfiles.macports.org/py-cbor2/cbor2-6.3.0.tar.gz"}},
		{Name: "vendor.tar.gz", URL: "https://example.invalid/vendor/vendor.tar.gz"},
	}, sources)
	require.Equal(t, 1, asked)
	require.Equal(t, []macports.Distfile{
		{Name: "cbor2-6.3.0.tar.gz", URLs: []string{"https://files.pythonhosted.org/packages/source/c/cbor2/cbor2-6.3.0.tar.gz", "https://distfiles.macports.org/py-cbor2/cbor2-6.3.0.tar.gz"}},
		{Name: "vendor.tar.gz", URLs: []string{"https://example.invalid/vendor/vendor.tar.gz"}},
	}, FetchPlan(sources))

	// A port of direct sites alone doesn't ask.
	direct := archiveInfo("https://example.invalid/dist")
	_, err = Sources(direct, "", planned)
	require.NoError(t, err)
	require.Equal(t, 1, asked)

	_, err = Sources(info, "", nil)
	require.ErrorIs(t, err, portfile.ErrUnsupported)
	require.ErrorContains(t, err, `master_sites value "pypi:c/cbor2": a mirror group, which only MacPorts' fetch plan expands`)

	_, err = Sources(info, "", func() ([]macports.Distfile, error) { return nil, nil })
	require.ErrorIs(t, err, portfile.ErrUnsupported)
	require.ErrorContains(t, err, "distfile cbor2-6.3.0.tar.gz: MacPorts' fetch plan names no location for it")

	failed := errors.New("evaluation failed")
	_, err = Sources(info, "", func() ([]macports.Distfile, error) { return nil, failed })
	require.ErrorIs(t, err, failed)
}

// A local file:// site with a tag, as rust_build adds for a bootstrap
// transition, is left out where no distfile selects its tag, and refused,
// naming the distfile, where one does: dockhand doesn't read this Mac's
// paths (#298, cargo and rust 1.100).
func TestATaggedLocalSiteIsLeftOutUnlessADistfileSelectsIt(t *testing.T) {
	t.Parallel()
	const local = "file:///opt/local/libexec/rust-bootstrap:transition_vendor"
	info := archiveInfo("https://static.rust-lang.org/dist " + local)
	info.Options["distfiles"] = "rustc-1.100.0-src.tar.gz"
	sources, err := Sources(info, "", nil)
	require.NoError(t, err)
	require.Equal(t, []Source{{Name: "rustc-1.100.0-src.tar.gz", URL: "https://static.rust-lang.org/dist/rustc-1.100.0-src.tar.gz"}}, sources)

	info.Options["distfiles"] = "rustc-1.100.0-src.tar.gz rust-std-1.99.1.tar.gz:transition_vendor"
	_, err = Sources(info, "", nil)
	require.ErrorIs(t, err, portfile.ErrUnsupported)
	require.ErrorContains(t, err, "distfile rust-std-1.99.1.tar.gz comes from "+local+", a path on this Mac, which dockhand doesn't read")

	// Served by another site too, it's still refused: MacPorts may take
	// it from the path.
	for _, also := range []string{"https://example.invalid/vendor:transition_vendor", "fixturemirror::transition_vendor"} {
		info.Options["master_sites"] = "https://static.rust-lang.org/dist " + local + " " + also
		_, err = Sources(info, "", func() ([]macports.Distfile, error) { return nil, nil })
		require.ErrorContains(t, err, "distfile rust-std-1.99.1.tar.gz comes from "+local, also)
	}
}

// An empty master_sites entry, as Tcl's {} reads, is refused, never a
// panic; a location MacPorts' plan gives with credentials or a fragment
// isn't fetched (#298).
func TestOddSitesAreRefused(t *testing.T) {
	t.Parallel()
	info := archiveInfo("{} https://example.invalid/dist")
	_, err := Sources(info, "", nil)
	require.ErrorIs(t, err, portfile.ErrUnsupported)
	require.ErrorContains(t, err, `master_sites value "": only direct HTTP(S) or FTP master sites are supported`)

	info = archiveInfo("fixturemirror")
	sources, err := Sources(info, "", func() ([]macports.Distfile, error) {
		return []macports.Distfile{{Name: "source-2.tar.gz", URLs: []string{"https://user:secret@example.invalid/source-2.tar.gz", "https://example.invalid/#/source-2.tar.gz", "https://example.invalid/source-2.tar.gz"}}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, []Source{{Name: "source-2.tar.gz", URL: "https://example.invalid/source-2.tar.gz", Also: []string{}}}, sources)
}

// The plan of archives in hand is where each was fetched from, and, for
// one the new version didn't fetch again, where the current version's
// sources have it (#298).
func TestFetchedPlansWhatWasntFetchedAgainAsBefore(t *testing.T) {
	t.Parallel()
	downloads := []Download{{URL: "https://example.invalid/2.0/source.tar.gz", Checksum: portfile.Checksum{Name: "source.tar.gz"}}}
	before := []Source{{Name: "source.tar.gz", URL: "https://example.invalid/1.0/source.tar.gz"}, {Name: "pinned.gz", URL: "https://example.invalid/pinned.gz", Also: []string{"https://mirror.invalid/pinned.gz"}}}
	plan, err := Fetched(downloads, before)()
	require.NoError(t, err)
	require.Equal(t, []macports.Distfile{
		{Name: "source.tar.gz", URLs: []string{"https://example.invalid/2.0/source.tar.gz"}},
		{Name: "pinned.gz", URLs: []string{"https://example.invalid/pinned.gz", "https://mirror.invalid/pinned.gz"}},
	}, plan)
}

func TestCredentialsStopPreparationBeforeDownload(t *testing.T) {
	t.Parallel()
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; fmt.Fprint(w, "archive") }))
	defer server.Close()
	for _, unknown := range []bool{false, true} {
		info := archiveInfo(server.URL)
		info.Options["fetch.has_credentials"] = "1"
		if unknown {
			info.OptionErrors = map[string]string{"fetch.has_credentials": "cannot determine applicable fetch credentials"}
		}
		_, err := (Client{}).fetchOne(t.Context(), info)
		require.ErrorIs(t, err, portfile.ErrUnsupported)
		require.ErrorContains(t, err, "fetch this port's sources with MacPorts instead")
	}
	require.Zero(t, requests)
}

func TestFetchCompatibilityDiagnosisSurvivesPreparationBoundary(t *testing.T) {
	t.Parallel()
	info := archiveInfo("https://example.invalid")
	info.OptionErrors = map[string]string{"fetch.archive_compatible": "MacPorts Base 99.0: fetch target record is unavailable; prepare this port manually"}
	_, err := Sources(info, t.TempDir(), nil)
	require.ErrorIs(t, err, portfile.ErrUnsupported)
	require.ErrorContains(t, err, "MacPorts Base 99.0")
	require.ErrorContains(t, err, "prepare this port manually")
}

// Test-only conveniences over the single-archive path.
func downloadSource(info macports.PortInfo) (string, string, error) {
	files, err := Sources(info, "", nil)
	if err != nil {
		return "", "", err
	}
	if len(files) != 1 {
		return "", "", portfile.ErrUnsupported.Because("expected one distfile")
	}
	return files[0].Name, files[0].URL, nil
}

func (c Client) fetchOne(ctx context.Context, info macports.PortInfo) (Download, error) {
	name, address, err := downloadSource(info)
	if err != nil {
		return Download{}, err
	}
	return c.Store("").Fetch(ctx, info, Source{Name: name, URL: address})
}

// fetch.ignore_sslcert is read as Tcl reads a boolean: any spelling of
// false passes, any of true is refused, and so is a value that is none, or
// one that was never evaluated.
func TestCheckPolicyReadsIgnoreSSLCertAsTclBoolean(t *testing.T) {
	t.Parallel()
	for value, allowed := range map[string]bool{"no": true, "Off": true, "false": true, "0": true, "yes": false, "ON": false, "1": false, "sometimes": false} {
		info := archiveInfo("https://example.invalid/")
		info.Options["fetch.ignore_sslcert"] = value
		err := CheckPolicy(info, t.TempDir())
		if allowed {
			require.NoError(t, err, value)
		} else {
			require.ErrorIs(t, err, portfile.ErrUnsupported, value)
		}
	}
	info := archiveInfo("https://example.invalid/")
	delete(info.Options, "fetch.ignore_sslcert")
	require.ErrorIs(t, CheckPolicy(info, t.TempDir()), portfile.ErrUnsupported, "an unevaluated option is not assumed false")
}

// A patch in a subdirectory of files is local, as perl5's
// 5.16/clean-up-paths.patch is; a path out of files, or one with a site
// tag, isn't (field testing, 2026-10-02).
func TestALocalPatchMayBeInASubdirectoryOfFiles(t *testing.T) {
	portdir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(portdir, "files", "5.16"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(portdir, "files", "5.16", "clean-up-paths.patch"), []byte("--- a\n"), 0o644))
	port := func(patches string) macports.PortInfo {
		return macports.PortInfo{Name: "perl5.16", Options: map[string]string{"patchfiles": patches}}
	}
	require.NoError(t, LocalPatches(port("5.16/clean-up-paths.patch"), portdir))
	for _, patches := range []string{"../escape.patch", "5.16/../../escape.patch", "remote.patch:patches", "/etc/passwd"} {
		require.ErrorContains(t, LocalPatches(port(patches), portdir), "is not in the port's files directory", patches)
	}
}

// A local patch's name may hold a comma or an equals sign, as py-meson's
// patch-meson-remove-Wl,-no_weak_imports.diff and audacity2's
// patch-implement-progdial=beep.diff do: only a :tag makes a patch
// fetched (#390). A quote, a space, a tilde or a leading ./ stays refused
// (Codex's review of #390).
func TestALocalPatchNameMayHoldACommaOrAnEqualsSign(t *testing.T) {
	portdir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(portdir, "files"), 0o755))
	for _, name := range []string{"patch-meson-remove-Wl,-no_weak_imports.diff", "patch-implement-progdial=beep.diff"} {
		require.NoError(t, os.WriteFile(filepath.Join(portdir, "files", name), []byte("--- a\n"), 0o644))
	}
	port := func(patches string) macports.PortInfo {
		return macports.PortInfo{Name: "py-meson", Options: map[string]string{"patchfiles": patches}}
	}
	require.NoError(t, LocalPatches(port("patch-meson-remove-Wl,-no_weak_imports.diff patch-implement-progdial=beep.diff"), portdir))
	for _, patches := range []string{"patch-meson-remove-Wl,-no_weak_imports.diff:patches", "name,with:tag", "a\\b.diff", "patch-it's.diff", "~/patch.diff", "./patch-implement-progdial=beep.diff", "patch-a.diff/.", ",", "=", "/patch,a.diff", "sub//patch,a.diff"} {
		require.ErrorContains(t, LocalPatches(port(patches), portdir), "is not in the port's files directory", patches)
	}

	// In a subdirectory too; one not there is said as untracked, not
	// downloaded, and a link under such a name is still refused.
	require.NoError(t, os.MkdirAll(filepath.Join(portdir, "files", "1.2"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(portdir, "files", "1.2", "patch-a,b=c.diff"), []byte("--- a\n"), 0o644))
	require.NoError(t, LocalPatches(port("1.2/patch-a,b=c.diff"), portdir))
	for _, missing := range []string{"patch-gone,1.diff", "1.2/patch-gone=2.diff"} {
		require.ErrorContains(t, LocalPatches(port(missing), portdir), "isn't among the files Git tracks", missing)
	}
	require.NoError(t, os.Symlink("patch-implement-progdial=beep.diff", filepath.Join(portdir, "files", "patch-link,1.diff")))
	require.ErrorContains(t, LocalPatches(port("patch-link,1.diff"), portdir), "is not a frozen regular file")
}

// A files directory or a patch that isn't in the files evaluated, as a
// new port's files/ not yet added to Git, says so and what adds it:
// shader-slang's checksums read "local patch directory is unavailable"
// (field testing, #65).
func TestAPatchNotTrackedSaysToAddIt(t *testing.T) {
	portdir := t.TempDir()
	port := macports.PortInfo{Name: "shader-slang", Options: map[string]string{"patchfiles": "patch-cmake.diff"}}
	require.ErrorContains(t, LocalPatches(port, portdir), "the port's files directory isn't among the files Git tracks, which dockhand reads; git add it")
	require.NoError(t, os.MkdirAll(filepath.Join(portdir, "files"), 0o755))
	require.ErrorContains(t, LocalPatches(port, portdir), "patchfile patch-cmake.diff isn't among the files Git tracks")
}

// A 404 says what it means where it was asked: a GitHub release's asset a
// tag alone doesn't publish; on a port of the github PortGroup, GitHub's
// archive of the tag instead (libxkbcommon's dead ${homepage}/download/,
// field testing at 6dd7745c); and elsewhere, a site without the file.
func TestA404SaysWhatItMeansWhereItWasAsked(t *testing.T) {
	t.Parallel()
	plain := macports.PortInfo{Options: map[string]string{}}
	github := macports.PortInfo{Options: map[string]string{"github.author": "xkbcommon"}}
	require.Contains(t, notFoundWords(plain, "https://github.com/a/b/releases/download/v1/b-1.tar.gz"), "a release tag alone does not publish its assets")
	require.Contains(t, notFoundWords(github, "https://xkbcommon.org/download/libxkbcommon-1.9.0.tar.xz"), "github.tarball_from archive fetches GitHub's archive of the tag instead")
	require.Contains(t, notFoundWords(plain, "https://example.org/download/x-1.tar.gz"), "the release may not be there yet, or the site has moved")
}
