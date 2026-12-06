package distfetch

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
)

// MacPortsMirror is MacPorts' distfiles mirror, which keeps each archive a
// port shipped under the port's dist_subdir, whatever upstream serves now.
const MacPortsMirror = "https://distfiles.macports.org/"

// Shipped is an archive as its Portfile's checksums declare it: the one
// MacPorts shipped.
type Shipped struct {
	Download
	// Mirror is true when upstream no longer served it as declared, and
	// the mirror did.
	Mirror bool
}

// Shipped fetches each archive of a fetch plan as the Portfile's checksums
// declare it. That is from upstream: the first of its locations that
// serves it, in the plan's order, as MacPorts' own fetch takes it. Where
// that serves something else under its name, or none serves it, it is
// from the client's mirror, under the port's dist_subdir: its name, unless
// the Portfile sets one, as a stealth update does to keep the earlier
// archive apart. An archive the Portfile declares no checksums for, or that
// neither has as declared, fails.
func (s *Store) Shipped(ctx context.Context, info macports.PortInfo, plan []macports.Distfile) ([]Shipped, error) {
	declared := Declared(info.Options["checksums"])
	subdir := strings.Trim(info.Options["dist_subdir"], "/")
	if subdir == "" {
		subdir = info.Name
	}
	var shipped []Shipped
	for _, file := range plan {
		if file.Name == "" || !portfile.Literal(file.Name) || file.Name == "." || file.Name == ".." {
			return shipped, portfile.ErrUnsupported.Because("ambiguous distfile %s", file.Name)
		}
		want, ok := declared[file.Name]
		if !ok && len(declared) == 1 && len(plan) == 1 {
			want, ok = declared[""]
		}
		if !ok {
			return shipped, fmt.Errorf("%s has no checksums in the Portfile", file.Name)
		}
		// What went wrong upstream and at the mirror is kept beneath the
		// words, for a caller that asks what kind of failure it was, such
		// as one another try may not meet (refusal.Transient).
		var upstream error
		if len(file.URLs) > 0 {
			download, err := s.FetchFirst(ctx, info, file.Name, file.URLs)
			upstream = err
			if err == nil && !Differs(want, download.Checksum) {
				shipped = append(shipped, Shipped{Download: download})
				continue
			}
			discard(download)
			if ctx.Err() != nil {
				return shipped, ctx.Err()
			}
		}
		if s.client.Mirror == "" {
			return shipped, &unavailable{words: fmt.Sprintf("upstream no longer serves %s as the Portfile's checksums describe it", file.Name), causes: upstream}
		}
		mirrored, err := s.Fetch(ctx, info, Source{Name: file.Name, URL: strings.TrimRight(s.client.Mirror, "/") + "/" + subdir + "/" + url.PathEscape(file.Name)})
		if err != nil || Differs(want, mirrored.Checksum) {
			discard(mirrored)
			return shipped, &unavailable{words: fmt.Sprintf("neither upstream nor MacPorts' mirror has %s as the Portfile's checksums describe it", file.Name), causes: errors.Join(upstream, err)}
		}
		shipped = append(shipped, Shipped{Download: mirrored, Mirror: true})
	}
	return shipped, nil
}

// SharedMirrorCopy reports whether MacPorts' mirror already holds another
// file of a just-fetched archive's name, under a dist_subdir the port
// shares with others, as the golang PortGroup's "go": MacPorts may fetch
// the mirror's first, and the check fails at its checksum. gopls 0.24.0's
// tools-0.24.0.tar.gz met x/tools' own under go/ (field testing at
// f86cec28). A dist_subdir of the port's own, its name or under it, holds
// only its archives, and isn't asked; nor is one the mirror has no copy of.
func (s *Store) SharedMirrorCopy(ctx context.Context, info macports.PortInfo, download Download) (subdir string, differs bool) {
	subdir = strings.Trim(info.Options["dist_subdir"], "/")
	if s.client.Mirror == "" || subdir == "" || subdir == info.Name || strings.HasPrefix(subdir, info.Name+"/") {
		return subdir, false
	}
	mirrored, err := s.Fetch(ctx, info, Source{Name: download.Name, URL: strings.TrimRight(s.client.Mirror, "/") + "/" + subdir + "/" + url.PathEscape(download.Name)})
	defer discard(mirrored)
	if err != nil {
		return subdir, false
	}
	return subdir, Differs(download.Checksum, mirrored.Checksum)
}

// FetchPlan is a fetch plan of sources, each at its locations.
func FetchPlan(sources []Source) []macports.Distfile {
	plan := make([]macports.Distfile, len(sources))
	for i, source := range sources {
		plan[i] = macports.Distfile{Name: source.Name, URLs: source.Locations()}
	}
	return plan
}

// Fetched is the plan downloads were fetched by, each at the location it
// came from, and, for an archive among before that wasn't fetched again,
// as one whose name and locations a new version leaves alone isn't, its
// locations there: where the archives are in hand, MacPorts needn't be
// asked again where they are.
func Fetched(downloads []Download, before []Source) Planned {
	return func() ([]macports.Distfile, error) {
		var plan []macports.Distfile
		for _, download := range downloads {
			plan = append(plan, macports.Distfile{Name: download.Name, URLs: []string{download.URL}})
		}
		for _, source := range before {
			if !slices.ContainsFunc(downloads, func(d Download) bool { return d.Name == source.Name }) {
				plan = append(plan, macports.Distfile{Name: source.Name, URLs: source.Locations()})
			}
		}
		return plan, nil
	}
}

// discard removes a kept archive that isn't the one wanted.
func discard(download Download) {
	if download.Path != "" {
		_ = os.Remove(download.Path)
	}
}

// Declared reads an evaluated checksums option, by distfile: a lone
// archive's may be declared without its name, under "".
func Declared(value string) map[string]portfile.Checksum {
	declared := map[string]portfile.Checksum{}
	name := ""
	words := strings.Fields(value)
	for i := 0; i < len(words); i++ {
		word := words[i]
		if !portfile.IsChecksumKind(word) || i+1 == len(words) {
			name = word
			continue
		}
		i++
		sum := declared[name]
		sum.Name = name
		switch word {
		case "rmd160":
			sum.RMD160 = words[i]
		case "sha256":
			sum.SHA256 = words[i]
		case "size":
			sum.Size, _ = strconv.ParseInt(words[i], 10, 64)
		case "md5":
			sum.MD5 = words[i]
		case "sha1":
			sum.SHA1 = words[i]
		}
		declared[name] = sum
	}
	return declared
}

// Differs reports whether an archive's sums differ from what a Portfile
// declares, in what it declares of sha256, rmd160, and size. Legacy md5 or
// sha1 alone can't tell.
func Differs(declared, sum portfile.Checksum) bool {
	return declared.SHA256 != "" && declared.SHA256 != sum.SHA256 ||
		declared.RMD160 != "" && declared.RMD160 != sum.RMD160 ||
		declared.Size != 0 && declared.Size != sum.Size
}

// unavailable is an archive that couldn't be had, in a person's words,
// with what went wrong beneath them.
type unavailable struct {
	words  string
	causes error
}

func (u *unavailable) Error() string { return u.words }
func (u *unavailable) Unwrap() error { return u.causes }
