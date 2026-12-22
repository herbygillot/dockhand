package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/macports/commitmsg"
	"github.com/herbygillot/dockhand/internal/macports/commitrules"
	"github.com/herbygillot/dockhand/internal/model"
)

// Every commit message dockhand writes passes the commit rules submit
// checks, of each kind tidy and the edits write: tidy's "nushell: declare
// curl" ran its evidence past 72 characters, and submit --plan flagged
// dockhand's own commit (field testing's note 108, #404). The kinds are the
// functions that compose a message; a new one fails
// TestEveryComposedMessageIsAKindChecked until it is added here.
func TestEveryGeneratedCommitMessagePassesTheCommitRules(t *testing.T) {
	t.Parallel()
	release := model.Release{ReleaseSelection: model.ReleaseSelection{CurrentVersion: "0.117.0"}, Version: "0.118.0", Forge: "github", Instance: "https://github.com",
		Repository: "nushell/nushell", FromTag: "0.117.0", Tag: "0.118.0"}
	paged := release
	paged.Page = "https://github.com/nushell/nushell/releases/tag/0.118.0-with-a-long-release-page-name"
	update := model.Edit{Directory: "shells/nushell", Kind: model.EditUpdate, Release: &release,
		Source: &model.SourceMove{From: "git", To: "releases", Release: "0.118.0", Asset: "nushell-0.118.0-with-submodules.tar.gz", Submodules: []string{"deps/reedline", "deps/nu-ansi-term"}},
		HTTPS:  []model.HTTPSLink{{Option: "homepage"}, {Option: "master_sites"}, {Option: "livecheck.url"}}}
	for kind, tc := range generatedKinds(release, paged, update) {
		findings := commitrules.CheckCommits([]commitrules.Commit{{ID: "abc1234", Message: tc.message, Ports: []string{"nushell"}}})
		require.Empty(t, findings, "%s:\n%s", kind, tc.message)
	}
}

type generatedKind struct{ message string }

// generatedKinds are the messages of each kind, keyed by the function that
// composes it, each built by the function that writes its body.
func generatedKinds(release, paged model.Release, update model.Edit) map[string]generatedKind {
	return map[string]generatedKind{
		"declareMessage": {declareMessage([]string{"nushell"}, []string{"curl", "openssl"}, []string{
			"check-1204's builds of nushell on macOS 26 (arm64) and macOS 15 (arm64) link libcurl.4.dylib from curl, which the Portfile didn't declare.",
			"check-1204's builds of nushell on macOS 26 (arm64) link libssl.3.dylib from openssl, which the Portfile didn't declare.",
		})},
		"whitespaceMessage": {whitespaceMessage([]string{"nushell"})},
		"pathStyleMessage":  {pathStyleMessage([]string{"nushell"}, []string{"path:lib/libcurl.dylib:curl for port:curl", "path:lib/libssl.dylib:openssl for port:openssl", "path:bin/cmake:cmake for port:cmake"})},
		"planTidy": {commitmsg.Compose("nushell: update to 0.118.0", chainBody([]model.Edit{update}, "shells/nushell"), nil,
			[]string{"https://trac.macports.org/ticket/71234"}, true)},
		"stepGroups": {commitmsg.Compose("nushell: update to 0.118.0", stepBody(model.Edit{Release: &paged}), nil, nil, true)},
	}
}

// The functions in the engine that compose a commit's message are the
// kinds the test above checks, or write a person's own words, which
// dockhand doesn't rewrap.
func TestEveryComposedMessageIsAKindChecked(t *testing.T) {
	t.Parallel()
	// Those that write no body of dockhand's own: they keep what a person
	// or an earlier commit wrote.
	kept := map[string]string{"squash": "a person's --message, or one commit's message, kept"}
	checked := generatedKinds(model.Release{}, model.Release{}, model.Edit{})
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	var found []string
	set := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(set, name, nil, 0)
		require.NoError(t, err)
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(function, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				if selector, ok := call.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "Compose" {
					if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == "commitmsg" && !slices.Contains(found, function.Name.Name) {
						found = append(found, function.Name.Name)
					}
				}
				return true
			})
		}
	}
	for _, name := range found {
		_, ok := checked[name]
		require.True(t, ok || kept[name] != "", "%s composes a commit message: add it to generatedKinds", name)
	}
	for name := range checked {
		require.Contains(t, found, name, "%s no longer composes a message", name)
	}
	for name := range kept {
		require.Contains(t, found, name, "%s no longer composes a message", name)
	}
}
