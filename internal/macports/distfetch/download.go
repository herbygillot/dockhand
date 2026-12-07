package distfetch

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/herbygillot/dockhand/internal/fetch"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/refusal"
	"github.com/herbygillot/dockhand/internal/tcl/syntax"
	"golang.org/x/crypto/ripemd160" //nolint:staticcheck // MacPorts checksums are rmd160, among others.
)

// Download is one fetched archive: what its bytes hashed to, under the
// archive's name, and the path of the kept bytes when the store kept them.
type Download struct {
	// Path is the kept file, empty when only the hashes were wanted.
	Path string
	URL  string
	portfile.Checksum
}

// Source is one declared distfile and where it is fetched from: its
// direct location, and, for a distfile a mirror group serves, the further
// locations MacPorts' fetch plan lists after it, tried in order.
type Source struct {
	Name, URL string
	Also      []string
}

// Locations are the source's locations in the order they're tried.
func (s Source) Locations() []string { return append([]string{s.URL}, s.Also...) }

// Planned gives MacPorts' own fetch plan for the port, its mirror groups
// expanded; Sources asks for it only where a distfile's site is a group.
type Planned func() ([]macports.Distfile, error)

// Client fetches archives, each of any size, as long as data keeps
// arriving; the zero value uses dockhand's download client and a stall of
// three minutes, the person's choice (2026-10-01). A download's size is unbounded at the person's word (2026-10-01):
// rustc's 566 MB source passed the 512 MiB it had, and the two minutes.
type Client struct {
	HTTP *http.Client
	// MaxBytes bounds each archive; none when unset.
	MaxBytes int64
	// Stall bounds how long a download may go without a byte, the wait
	// for a response included; three minutes when unset.
	Stall time.Duration
	// Mirror is where Shipped looks for an archive upstream no longer
	// serves as declared, MacPortsMirror in use; none when empty, as in
	// tests.
	Mirror string
}

// LocalPatches checks that every declared patch file is a frozen regular
// file inside the port directory.
func LocalPatches(info macports.PortInfo, portdir string) error {
	files, errs := syntax.ListValues(info.Options["patchfiles"])
	if len(errs) > 0 {
		return portfile.ErrUnsupported.Because("invalid patchfiles")
	}
	if len(files) == 0 {
		return nil
	}
	if portdir == "" {
		return portfile.ErrUnsupported.Because("patchfiles require a frozen local files directory")
	}
	root := info.Options["filespath"]
	if root == "" {
		root = filepath.Join(portdir, "files")
	}
	// The port is evaluated from the files Git tracks, so a files/ not yet
	// added, as a new port's is, isn't there: shader-slang's checksums read
	// "local patch directory is unavailable" (field testing, #65).
	resolved, err := filepath.EvalSymlinks(root)
	if errors.Is(err, fs.ErrNotExist) {
		return portfile.ErrUnsupported.Because("the port's files directory isn't among the files Git tracks, which dockhand reads; git add it, with its patches")
	}
	if err != nil {
		return portfile.ErrUnsupported.Because("local patch directory is unavailable")
	}
	base, err := filepath.EvalSymlinks(portdir)
	if err != nil {
		return portfile.ErrUnsupported.Because("frozen port directory is unavailable")
	}
	relative, err := filepath.Rel(base, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return portfile.ErrUnsupported.Because("patches must be inside the frozen port directory; filespath %s is outside %s", resolved, base)
	}
	for _, name := range files {
		// A patch in a subdirectory of files, as perl5's
		// 5.16/clean-up-paths.patch, is local too (field testing,
		// 2026-10-02); each segment is a plain name, so the path stays
		// inside files. One with a site tag, name:tag, is fetched.
		if !localPatchName(name) {
			return portfile.ErrUnsupported.Because("patchfile %s is not in the port's files directory; checking downloaded patches is not supported", name)
		}
		stat, err := os.Lstat(filepath.Join(resolved, name))
		if errors.Is(err, fs.ErrNotExist) {
			return portfile.ErrUnsupported.Because("patchfile %s isn't among the files Git tracks, which dockhand reads; git add it", name)
		}
		if err != nil || !stat.Mode().IsRegular() {
			return portfile.ErrUnsupported.Because("patchfile %s is not a frozen regular file", name)
		}
	}
	return nil
}

// Sources maps the evaluated distfiles to their locations after the
// archive policy checks: a distfile's one direct master site, or, where a
// mirror group serves it, as PyPI's serves every py- port, the locations
// planned gives for it, which only MacPorts can expand. A local file://
// site with a tag, as rust_build's for a bootstrap transition, is left out
// where no distfile selects it, and refused naming the distfile that does
// (#298).
func Sources(info macports.PortInfo, portdir string, planned Planned) ([]Source, error) {
	if err := CheckPolicy(info, portdir); err != nil {
		return nil, err
	}
	files, errs := syntax.ListValues(info.Options["distfiles"])
	if len(errs) > 0 || len(files) == 0 {
		return nil, portfile.ErrUnsupported.Because("source distfiles are required")
	}
	sites, errs := syntax.ListValues(info.Options["master_sites"])
	if len(errs) > 0 || len(sites) == 0 {
		return nil, portfile.ErrUnsupported.Because("master_sites value %q: direct master sites are required", info.Options["master_sites"])
	}
	locations, groups, local := map[string][]string{}, map[string][]string{}, map[string]string{}
	for _, raw := range sites {
		if group, _, tag, ok := macports.MirrorGroup(raw); ok {
			if group == "" || (tag != "" && !portfile.Literal(tag)) {
				return nil, portfile.ErrUnsupported.Because("master_sites value %q: invalid mirror group", raw)
			}
			groups[tag] = append(groups[tag], raw)
			continue
		}
		address, scheme, tag, err := directSite(raw)
		if err != nil {
			return nil, err
		}
		if scheme == "file" {
			local[tag] = raw
			continue
		}
		locations[tag] = append(locations[tag], address)
	}
	var plan map[string][]string
	seen := map[string]bool{}
	var result []Source
	for _, file := range files {
		name, tag := macports.DistfileTag(file)
		if name == "" || !portfile.Literal(name) || name == "." || name == ".." || seen[name] || (tag != "" && !portfile.Literal(tag)) {
			return nil, portfile.ErrUnsupported.Because("ambiguous distfile %s", file)
		}
		seen[name] = true
		// A distfile a local site serves is refused, though another site
		// serves it too: MacPorts may take it from the path, which
		// dockhand doesn't read.
		if local[tag] != "" {
			return nil, portfile.ErrUnsupported.Because("distfile %s comes from %s, a path on this Mac, which dockhand doesn't read", name, local[tag])
		}
		choices := locations[tag]
		if len(groups[tag]) > 0 {
			if plan == nil {
				var err error
				if plan, err = plannedLocations(planned, groups[tag][0]); err != nil {
					return nil, err
				}
			}
			urls := plan[name]
			if len(urls) == 0 {
				return nil, portfile.ErrUnsupported.Because("distfile %s: MacPorts' fetch plan names no location for it", name)
			}
			result = append(result, Source{Name: name, URL: urls[0], Also: urls[1:]})
			continue
		}
		if len(choices) != 1 {
			return nil, portfile.ErrUnsupported.Because("distfile %s must select exactly one direct master site", file)
		}
		result = append(result, Source{Name: name, URL: strings.TrimRight(choices[0], "/") + "/" + url.PathEscape(name)})
	}
	return result, nil
}

// directSite reads a master site that is a URL: its address, its scheme,
// and the tag after its path naming the distfiles it serves, empty where
// it has none. A local file:// site with a tag is read too, for Sources to
// leave out where nothing selects it; an untagged one would serve every
// untagged distfile. Anything else but a direct HTTP(S) or FTP site is
// refused.
func directSite(raw string) (address, scheme, tag string, err error) {
	refused := portfile.ErrUnsupported.Because("master_sites value %q: only direct HTTP(S) or FTP master sites are supported", raw)
	authority := strings.Index(raw, "://")
	if authority < 0 {
		return "", "", "", refused
	}
	authority += 3
	address = raw
	// A tag follows the path, so a port after the host isn't read as one.
	if pathStart := strings.Index(raw[authority:], "/"); pathStart >= 0 {
		if cut := strings.LastIndex(raw, ":"); cut > authority+pathStart {
			address, tag = raw[:cut], raw[cut+1:]
			if tag == "" || !portfile.Literal(tag) || strings.Contains(tag, ",") {
				return "", "", "", portfile.ErrUnsupported.Because("master_sites value %q: invalid master-site tag", raw)
			}
		}
	}
	site, parseErr := url.Parse(address)
	if parseErr != nil || site.User != nil || site.Fragment != "" {
		return "", "", "", refused
	}
	local := site.Scheme == "file" && site.Host == "" && tag != ""
	if !local && (!fetch.Scheme(site.Scheme) || site.Host == "") {
		return "", "", "", refused
	}
	return address, site.Scheme, tag, nil
}

// plannedLocations are the locations MacPorts' fetch plan gives each
// distfile, by name, for the mirror group site names; refused, naming the
// site, where there's no plan to ask.
func plannedLocations(planned Planned, site string) (map[string][]string, error) {
	if planned == nil {
		return nil, portfile.ErrUnsupported.Because("master_sites value %q: a mirror group, which only MacPorts' fetch plan expands", site)
	}
	plan, err := planned()
	if err != nil {
		return nil, err
	}
	byName := map[string][]string{}
	for _, file := range plan {
		for _, address := range file.URLs {
			if parsed, err := url.Parse(address); err == nil && fetch.Scheme(parsed.Scheme) && parsed.Host != "" && parsed.User == nil && parsed.Fragment == "" {
				byName[file.Name] = append(byName[file.Name], address)
			}
		}
	}
	return byName, nil
}

func (c Client) download(ctx context.Context, info macports.PortInfo, source Source, output io.Writer) (Download, error) {
	name, address := source.Name, source.URL
	bound := c.Stall
	if bound <= 0 {
		bound = 3 * time.Minute
	}
	limit := c.MaxBytes
	if limit <= 0 {
		limit = math.MaxInt64
	}
	parent := ctx
	ctx, stall := fetch.NewStall(ctx, bound)
	defer stall.Stop()
	// fail words a failure with the file, the URL it was asked from, and the
	// cause, so the job's detail says where and why without the log.
	fail := func(err error) error {
		if errors.Is(context.Cause(ctx), fetch.ErrStalled) {
			err = fmt.Errorf("%w for %s, so dockhand gave up on it: %w", fetch.ErrStalled, bound, err)
		}
		return downloadError(parent, info, name, address, limit, err)
	}
	var reader io.ReadCloser
	if strings.HasPrefix(address, "ftp://") {
		// An anonymous FTP fetch, which about a hundred ports' only master
		// sites offer; the body is hashed and sniffed like an HTTP one.
		body, err := fetch.OpenFTP(ctx, address, limit)
		if err != nil {
			return Download{}, fail(err)
		}
		reader = body
	} else {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return Download{}, fail(err)
		}
		request.Header.Set("Accept-Encoding", "identity")
		agent := info.Options["fetch.user_agent"]
		if agent == "" {
			agent = fetch.UserAgent
		}
		request.Header.Set("User-Agent", agent)
		client := c.HTTP
		if client == nil {
			client = fetch.DownloadClient
		}
		response, err := fetch.Open(client, request, limit)
		if err != nil {
			return Download{}, fail(err)
		}
		if encoding := response.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
			response.Body.Close()
			return Download{}, fail(fmt.Errorf("the server sent %s-encoded content instead of the file", encoding))
		}
		if strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/html") {
			response.Body.Close()
			return Download{}, fail(errHTMLPage)
		}
		reader = response.Body
	}
	defer reader.Close()
	body := stall.Reader(reader)
	prefix := make([]byte, 512)
	n, err := io.ReadFull(body, prefix)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return Download{}, fail(fmt.Errorf("transfer stopped after %d bytes: %w", n, err))
	}
	prefix = prefix[:n]
	if strings.Contains(http.DetectContentType(prefix), "text/html") {
		return Download{}, fail(errHTMLPage)
	}
	sha, rmd, md, sha1sum := sha256.New(), ripemd160.New(), md5.New(), sha1.New()
	writers := []io.Writer{sha, rmd, md, sha1sum}
	if output != nil {
		writers = append(writers, output)
	}
	hashes := io.MultiWriter(writers...)
	if _, err = hashes.Write(prefix); err != nil {
		return Download{}, err
	}
	remaining, err := io.Copy(hashes, body)
	if err != nil {
		return Download{}, fail(fmt.Errorf("transfer stopped after %d bytes: %w", int64(n)+remaining, err))
	}
	size := int64(n) + remaining
	if size == 0 {
		return Download{}, fail(errors.New("the server sent an empty file"))
	}
	return Download{URL: address, Checksum: portfile.Checksum{Name: name, SHA256: fmt.Sprintf("%x", sha.Sum(nil)), RMD160: fmt.Sprintf("%x", rmd.Sum(nil)), MD5: fmt.Sprintf("%x", md.Sum(nil)), SHA1: fmt.Sprintf("%x", sha1sum.Sum(nil)), Size: size}}, nil
}

// errHTMLPage is a download the server answered with an HTML page instead
// of the file, as a mirror does for one it doesn't carry.
var errHTMLPage = errors.New("the server sent an HTML page instead of the file")

// downloadError words one archive's failure: the file, the URL it was asked
// from, and the cause. A refusal keeps its status, the redirect that led to
// it, and what the server said; a size limit is named as such, since the
// bare error says neither the number nor whose limit it was, and a stall
// says itself; a transport error drops the URL it repeats. The parent
// context's own cancellation passes through unworded, and every cause stays
// reachable with errors.Is and errors.As.
func downloadError(parent context.Context, info macports.PortInfo, name, address string, limit int64, err error) error {
	if parent.Err() != nil {
		return fmt.Errorf("archives: downloading %s from %s: %w", name, address, parent.Err())
	}
	var status *fetch.StatusError
	var transport *url.Error
	switch {
	case errors.As(err, &status):
		if status.Status == http.StatusNotFound {
			// Not where the Portfile says: what moves it on depends on
			// the branch, the engine's to say (refusal.UpstreamMissing).
			return refusal.Wrap(refusal.UpstreamMissing, err, "archives: downloading %s: %v%s", name, err, notFoundWords(info, address))
		}
		return fmt.Errorf("archives: downloading %s: %w", name, err)
	case errors.Is(err, fetch.ErrTooLarge):
		return fmt.Errorf("archives: downloading %s from %s: larger than the %s limit: %w", name, address, prose.Bytes(limit), err)
	case errors.Is(err, fetch.ErrStalled):
		return fmt.Errorf("archives: downloading %s from %s: %w", name, address, err)
	case errors.As(err, &transport):
		return fmt.Errorf("archives: downloading %s from %s: %w", name, address, transport.Err)
	}
	return fmt.Errorf("archives: downloading %s from %s: %w", name, address, err)
}

// notFoundWords say what a 404 for an archive means where it was asked: a
// GitHub release's asset isn't published by its tag alone; another site has
// no file there, and a port on the github PortGroup can fetch GitHub's
// archive of the tag instead. libxkbcommon's ${homepage}/download/ was gone
// whole, and "no archive is published at that location yet" read as wait
// for upstream, where github.tarball_from archive was the fix (field
// testing at 6dd7745c).
func notFoundWords(info macports.PortInfo, address string) string {
	if site, err := url.Parse(address); err == nil && site.Host == "github.com" && strings.Contains(site.Path, "/releases/download/") {
		return "; no archive is published at that location yet, and a release tag alone does not publish its assets"
	}
	if info.Options["github.author"] != "" && info.Options["github.tarball_from"] != "archive" {
		return "; the master site has no file at that address, and the port is on the github PortGroup: github.tarball_from archive fetches GitHub's archive of the tag instead"
	}
	return "; the master site has no file at that address: the release may not be there yet, or the site has moved"
}

// CheckFetchCredentials refuses a port whose downloads need MacPorts
// credentials, which the direct downloader does not carry.
func CheckFetchCredentials(info macports.PortInfo) error {
	credentials, err := info.FetchCredentials()
	if err != nil {
		return portfile.ErrUnsupported.Because("cannot determine applicable MacPorts fetch credentials; fetch this port's sources with MacPorts instead")
	}
	if credentials {
		return portfile.ErrUnsupported.Because("MacPorts credentials apply to the selected source downloads; authenticated fetching is not supported by the direct downloader; fetch this port's sources with MacPorts instead")
	}
	return nil
}

// CheckPolicy refuses a port whose archives the direct downloader cannot
// fetch as MacPorts would: credentials, an incompatible fetch, customized
// fetching, vendored sources, or patches outside the port directory.
func CheckPolicy(info macports.PortInfo, portdir string) error {
	if err := CheckFetchCredentials(info); err != nil {
		return err
	}
	compatible, problem, err := info.ArchiveCompatible()
	switch {
	case err != nil:
		return portfile.ErrUnsupported.Because("%v", err)
	case !compatible:
		return portfile.ErrUnsupported.Because("%s; prepare this port manually", problem)
	}
	for _, key := range []string{"distfiles", "master_sites", "checksums", "fetch.type", "fetch.archive_compatible", "patchfiles", "filespath", "fetch.ignore_sslcert", "go.vendors", "cargo.crates", "cargo.crates_github"} {
		if info.OptionErrors[key] != "" {
			return portfile.ErrUnsupported.Because("cannot evaluate %s", key)
		}
	}
	// fetch.ignore_sslcert is read as Tcl reads a boolean, and must have
	// been evaluated and be false.
	_, evaluated := info.Options["fetch.ignore_sslcert"]
	ignoreCertificate, err := info.Bool("fetch.ignore_sslcert")
	if info.Options["fetch.type"] != "standard" || !evaluated || err != nil || ignoreCertificate || info.Options["go.vendors"] != "" || info.Options["cargo.crates"] != "" || info.Options["cargo.crates_github"] != "" {
		return portfile.ErrUnsupported.Because("custom fetching or vendored source cannot be prepared automatically here; fetch this port's sources with MacPorts instead")
	}
	if err := LocalPatches(info, portdir); err != nil {
		return err
	}

	return nil
}

// localPatchName reports a patchfile named as a path under files: plain
// segments, none "." or "..", of letters, digits and ._-+ as a version
// is, and the comma and the equals sign: MacPorts reads a patchfile as
// fetched only where it ends in :tag (getdisttag), so py-meson's
// patch-meson-remove-Wl,-no_weak_imports.diff is local (#390). A quote,
// a space or a tilde stays refused, as MacPorts quotes a patch's name into
// a shell command and Tcl reads ~ as a home directory (Codex's review of
// #390); so does "./", which other readers would compare as spelled.
func localPatchName(name string) bool {
	for segment := range strings.SplitSeq(name, "/") {
		if segment == "." || segment == ".." || !portfile.Literal(strings.NewReplacer(",", "", "=", "").Replace(segment)) {
			return false
		}
	}
	return true
}
