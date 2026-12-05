package portindex_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/herbygillot/dockhand/internal/macports/portindex"
	"github.com/stretchr/testify/require"
)

func TestMetadataSelection(t *testing.T) {
	t.Parallel()
	index, err := portindex.Open(writeIndex(t, []indexRecord{
		{"alpha", "name alpha portdir devel/alpha maintainers {{example.org:owner @contributor} openmaintainer} categories {devel net}"},
		{"alpha-child", "name alpha-child portdir devel/alpha maintainers @contributor categories net"},
		{"beta", "name beta portdir sysutils/beta maintainers {other@example.org macporter} categories sysutils"},
		{"gamma", "name gamma portdir sysutils/gamma maintainers nomaintainer categories sysutils"},
	}, nil))
	require.NoError(t, err)
	for _, test := range []struct {
		name   string
		filter portindex.Filter
		want   []string
	}{
		{"all", portindex.Filter{All: true}, []string{"alpha", "alpha-child", "beta", "gamma"}},
		{"open class", portindex.Filter{Maintainers: []string{"openmaintainer"}}, []string{"alpha"}},
		{"no maintainer class", portindex.Filter{Maintainers: []string{"NoMaintainer"}}, []string{"gamma"}},
		{"either class", portindex.Filter{Maintainers: []string{"openmaintainer", "nomaintainer"}}, []string{"alpha", "gamma"}},
		{"open but not mine", portindex.Filter{Maintainers: []string{"openmaintainer"}, NotMaintainers: []string{"contributor@github"}}, nil},
		{"all but mine", portindex.Filter{All: true, NotMaintainers: []string{"@contributor", "macporter"}}, []string{"gamma"}},
		{"github", portindex.Filter{Maintainers: []string{"contributor@github"}}, []string{"alpha", "alpha-child"}},
		{"MacPorts email", portindex.Filter{Maintainers: []string{"macporter@macports.org"}}, []string{"beta"}},
		{"email", portindex.Filter{Maintainers: []string{"owner@example.org"}}, []string{"alpha"}},
		{"intersection", portindex.Filter{Maintainers: []string{"@CONTRIBUTOR"}, Categories: []string{"devel"}}, []string{"alpha"}},
		{"no maintainer in a category", portindex.Filter{Maintainers: []string{"nomaintainer"}, Categories: []string{"sysutils"}}, []string{"gamma"}},
		{"no maintainer in another", portindex.Filter{Maintainers: []string{"nomaintainer"}, Categories: []string{"devel"}}, nil},
		{"alternatives", portindex.Filter{Categories: []string{"net", "sysutils"}}, []string{"alpha", "alpha-child", "beta", "gamma"}},
		{"exact", portindex.Filter{Maintainers: []string{"@contrib"}}, nil},
		// A bare login names its GitHub login and its MacPorts handle
		// alike, as a person typing one means either (#386).
		{"bare GitHub login", portindex.Filter{Maintainers: []string{"Contributor"}}, []string{"alpha", "alpha-child"}},
		{"bare MacPorts handle", portindex.Filter{Maintainers: []string{"macporter"}}, []string{"beta"}},
		{"bare login left out", portindex.Filter{All: true, NotMaintainers: []string{"contributor"}}, []string{"beta", "gamma"}},
		{"a bare login is whole", portindex.Filter{Maintainers: []string{"contrib"}}, nil},
		{"an address is one identity", portindex.Filter{Maintainers: []string{"example.org:contributor"}}, nil},
		{"none", portindex.Filter{Categories: []string{"missing"}}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := index.Select(t.Context(), test.filter)
			require.NoError(t, err)
			require.Empty(t, result.Problems)
			var names []string
			for _, entry := range result.Entries {
				names = append(names, entry.Name)
			}
			require.Equal(t, test.want, names)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = index.Select(ctx, portindex.Filter{Categories: []string{"net"}})
	require.ErrorIs(t, err, context.Canceled)
}

// A bare name typed to select ports takes in both the port its MacPorts
// handle keeps and the port its GitHub login keeps, as inclusion and as
// exclusion alike; written with its @, or as the handle's address, as
// --mine gives a bare handle (config.File.Maintainers), it is one of them
// (#386).
func TestABareNameSelectsTheHandleAndTheLoginAlike(t *testing.T) {
	t.Parallel()
	index, err := portindex.Open(writeIndex(t, []indexRecord{
		{"byhandle", "name byhandle portdir devel/byhandle maintainers ada categories devel"},
		{"bylogin", "name bylogin portdir devel/bylogin maintainers @ada categories devel"},
		{"other", "name other portdir devel/other maintainers @bo categories devel"},
	}, nil))
	require.NoError(t, err)
	for _, test := range []struct {
		name   string
		filter portindex.Filter
		want   []string
	}{
		{"bare", portindex.Filter{Maintainers: []string{"ada"}}, []string{"byhandle", "bylogin"}},
		{"bare left out", portindex.Filter{All: true, NotMaintainers: []string{"ada"}}, []string{"other"}},
		{"login", portindex.Filter{Maintainers: []string{"@ada"}}, []string{"bylogin"}},
		{"handle's address, as --mine gives it", portindex.Filter{Maintainers: []string{"ada@macports.org"}}, []string{"byhandle"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := index.Select(t.Context(), test.filter)
			require.NoError(t, err)
			var names []string
			for _, entry := range result.Entries {
				names = append(names, entry.Name)
			}
			require.Equal(t, test.want, names)
		})
	}
}

func TestSelectionExposesOmittedPortfilesAndSubports(t *testing.T) {
	t.Parallel()
	root := writeIndex(t, []indexRecord{{"alpha", "name alpha portdir devel/alpha categories devel subports {alpha child}"}}, nil)
	missing := filepath.Join(root, "other", "broken", "Portfile")
	require.NoError(t, os.MkdirAll(filepath.Dir(missing), 0700))
	require.NoError(t, os.WriteFile(missing, []byte("error broken"), 0600))
	index, err := portindex.Open(root)
	require.NoError(t, err)
	result, err := index.Select(t.Context(), portindex.Filter{Categories: []string{"devel"}})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	require.Len(t, result.Problems, 2)
	require.Equal(t, "child", result.Problems[0].Port)
	require.Equal(t, "other/broken/Portfile", result.Problems[1].Port)
}

func TestSelectionPreservesMalformedMetadata(t *testing.T) {
	t.Parallel()
	root := writeIndex(t, []indexRecord{{"broken", `name broken portdir devel/broken maintainers \{ categories devel`}, {"good", "name good portdir devel/good maintainers @contributor categories devel"}}, nil)
	index, err := portindex.Open(root)
	require.NoError(t, err)
	result, err := index.Select(t.Context(), portindex.Filter{Maintainers: []string{"@contributor"}})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	require.Len(t, result.Problems, 1)
	require.Equal(t, "broken", result.Problems[0].Port)
}

func TestAllSelectionRequiresAnExplicitMode(t *testing.T) {
	t.Parallel()
	require.Error(t, (portindex.Filter{}).Validate())
	require.Error(t, (portindex.Filter{All: true, Categories: []string{"devel"}}).Validate())
	require.NoError(t, (portindex.Filter{All: true}).Validate())
}

// A port indexed with no categories, an obsolete port or an R port, is
// placed by its directory rather than reported as of unknown membership,
// so --category and --all agree on it; a maintainer selection of the same
// port still cannot be answered.
func TestCategorySelectionPlacesAnUncategorizedPortByItsDirectory(t *testing.T) {
	t.Parallel()
	root := writeIndex(t, []indexRecord{
		{"legacy", "name legacy portdir gnome/legacy maintainers nomaintainer"},
		{"present", "name present portdir gnome/present maintainers nomaintainer categories {gnome x11}"},
	}, nil)
	index, err := portindex.Open(root)
	require.NoError(t, err)
	selection, err := index.Select(t.Context(), portindex.Filter{Categories: []string{"gnome"}})
	require.NoError(t, err)
	names := make([]string, 0, len(selection.Entries))
	for _, entry := range selection.Entries {
		names = append(names, entry.Name)
	}
	require.ElementsMatch(t, []string{"legacy", "present"}, names)
	require.Empty(t, selection.Problems)
	selection, err = index.Select(t.Context(), portindex.Filter{Categories: []string{"x11"}})
	require.NoError(t, err)
	require.Len(t, selection.Entries, 1)
	require.Equal(t, "present", selection.Entries[0].Name)
	require.Empty(t, selection.Problems, "the directory places the port in one category, not out of the others")
	selection, err = index.Select(t.Context(), portindex.Filter{Categories: []string{"gnome"}, Maintainers: []string{"nomaintainer"}})
	require.NoError(t, err)
	require.Len(t, selection.Entries, 2)
}
