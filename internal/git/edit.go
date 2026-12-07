package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/herbygillot/dockhand/internal/subprocess"
)

var ErrFilePrecondition = errors.New("git: file precondition does not match")

type FileState struct {
	Exists bool
	Blob   string
	Mode   uint32
}

type FileEdit struct {
	Path   string
	Before FileState
	After  []byte
	Mode   uint32
	Delete bool
}

func (r *Repository) File(ctx context.Context, tree, name string) (FileState, []byte, error) {
	if !snapshotPath(name) {
		return FileState{}, nil, fmt.Errorf("git: invalid file path %q", name)
	}
	entry, err := r.fileEntry(ctx, tree, strings.Split(name, "/"))
	if err != nil {
		return FileState{}, nil, err
	}
	if entry == nil {
		return FileState{}, nil, nil
	}
	data, err := r.ReadBlob(ctx, entry.Object)
	if err != nil {
		return FileState{}, nil, err
	}
	return FileState{Exists: true, Blob: entry.Object, Mode: entry.Mode}, data, nil
}

func (r *Repository) fileEntry(ctx context.Context, tree string, parts []string) (*TreeEntry, error) {
	entries, err := r.ReadTree(ctx, tree)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name != parts[0] {
			continue
		}
		if len(parts) == 1 {
			if entry.Type != "blob" || !regularMode(entry.Mode) {
				return nil, fmt.Errorf("git: %s is not a regular file", strings.Join(parts, "/"))
			}
			return &entry, nil
		}
		if entry.Type != "tree" {
			return nil, fmt.Errorf("git: %s is not a directory", entry.Name)
		}
		return r.fileEntry(ctx, entry.Object, parts[1:])
	}
	return nil, nil
}

func regularMode(mode uint32) bool { return mode == 0o100644 || mode == 0o100755 }

// EditTree writes new objects without moving refs or touching a worktree/index.
// All preconditions are checked against the same immutable input tree.
func (r *Repository) EditTree(ctx context.Context, tree string, edits []FileEdit) (string, error) {
	typ, err := r.ObjectType(ctx, tree)
	if err != nil {
		return "", err
	}
	if typ != "tree" {
		return "", fmt.Errorf("git: edit input must be a tree")
	}
	ordered := slices.Clone(edits)
	slices.SortFunc(ordered, func(a, b FileEdit) int { return strings.Compare(a.Path, b.Path) })
	paths := make(map[string]bool, len(ordered))
	for _, edit := range ordered {
		if !snapshotPath(edit.Path) || paths[edit.Path] {
			return "", fmt.Errorf("git: invalid or duplicate edit path %q", edit.Path)
		}
		paths[edit.Path] = true
		if edit.Before.Exists {
			if !ValidObjectID(edit.Before.Blob) || !regularMode(edit.Before.Mode) {
				return "", fmt.Errorf("git: invalid precondition for %s", edit.Path)
			}
		} else if edit.Before.Blob != "" || edit.Before.Mode != 0 {
			return "", fmt.Errorf("git: absent file has object/mode preconditions: %s", edit.Path)
		}
		if edit.Delete {
			if !edit.Before.Exists || edit.Mode != 0 || len(edit.After) != 0 {
				return "", fmt.Errorf("git: invalid deletion for %s", edit.Path)
			}
		} else if !regularMode(edit.Mode) {
			return "", fmt.Errorf("git: unsupported edit mode for %s", edit.Path)
		}
	}
	for _, edit := range ordered {
		parts := strings.Split(edit.Path, "/")
		for i := 1; i < len(parts); i++ {
			if paths[strings.Join(parts[:i], "/")] {
				return "", fmt.Errorf("git: overlapping file and directory edits: %s", edit.Path)
			}
		}
		entry, err := r.fileEntry(ctx, tree, parts)
		if err != nil {
			return "", err
		}
		actual := FileState{}
		if entry != nil {
			actual = FileState{Exists: true, Blob: entry.Object, Mode: entry.Mode}
		}
		if actual != edit.Before {
			return "", fmt.Errorf("%w: %s", ErrFilePrecondition, edit.Path)
		}
	}
	if len(ordered) == 0 {
		return tree, ctx.Err()
	}
	return r.editTree(ctx, tree, "", ordered)
}

// editTree edits a tree at prefix, its path from the root ("" or ending
// in a slash), which each blob's attributes are read by.
func (r *Repository) editTree(ctx context.Context, tree, prefix string, edits []FileEdit) (string, error) {
	var entries []TreeEntry
	var err error
	if tree != "" {
		entries, err = r.ReadTree(ctx, tree)
		if err != nil {
			return "", err
		}
	}
	byName := make(map[string]TreeEntry, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	children := map[string][]FileEdit{}
	for _, edit := range edits {
		head, tail, nested := strings.Cut(edit.Path, "/")
		if nested {
			edit.Path = tail
			children[head] = append(children[head], edit)
			continue
		}
		if edit.Delete {
			delete(byName, head)
			continue
		}
		// Written as Git stores a working file at its path: under
		// core.autocrlf, a worktree's CRLF lines are the LF they came
		// from, where a raw write made every line a change (the M1's
		// rerun, F4).
		blob, err := r.writeBlobAt(ctx, edit.After, prefix+head)
		if err != nil {
			return "", err
		}
		byName[head] = TreeEntry{Name: head, Mode: edit.Mode, Type: "blob", Object: blob}
	}
	childNames := make([]string, 0, len(children))
	for name := range children {
		childNames = append(childNames, name)
	}
	slices.Sort(childNames)
	for _, name := range childNames {
		next, err := r.editTree(ctx, byName[name].Object, prefix+name+"/", children[name])
		if err != nil {
			return "", err
		}
		remaining, err := r.ReadTree(ctx, next)
		if err != nil {
			return "", err
		}
		if len(remaining) == 0 {
			delete(byName, name)
		} else {
			byName[name] = TreeEntry{Name: name, Mode: 0o40000, Type: "tree", Object: next}
		}
	}
	entries = entries[:0]
	for _, entry := range byName {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b TreeEntry) int { return strings.Compare(a.Name, b.Name) })
	return r.WriteTree(ctx, entries)
}

// DiffTrees is the patch from one tree to another, narrowed to paths when
// any are given.
func (r *Repository) DiffTrees(ctx context.Context, before, after string, paths ...string) ([]byte, error) {
	types, err := r.objectTypes(ctx, []string{before, after})
	if err != nil {
		return nil, err
	}
	if types[before] != "tree" || types[after] != "tree" {
		return nil, fmt.Errorf("git: diff inputs must be trees")
	}
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color", "--binary", "--src-prefix=a/", "--dst-prefix=b/", before, after, "--"}
	return r.output(ctx, append(args, paths...)...)
}

// ChangedPaths compares immutable commits or trees without rename folding, so
// moving a file exposes both its original and new paths to scope decisions.
func (r *Repository) ChangedPaths(ctx context.Context, before, after string) ([]string, error) {
	if !ValidObjectID(before) || !ValidObjectID(after) {
		return nil, fmt.Errorf("git: changed paths require literal object IDs")
	}
	out, err := r.output(ctx, "diff-tree", "--no-commit-id", "--name-only", "--no-ext-diff", "--no-textconv", "--no-relative", "--ignore-submodules=none", "-r", "-z", "--no-renames", before, after, "--")
	if err != nil || len(out) == 0 {
		return nil, err
	}
	if out[len(out)-1] != 0 {
		return nil, fmt.Errorf("git: unterminated changed path")
	}
	return strings.Split(string(out[:len(out)-1]), "\x00"), nil
}

// Change is what happened to a path between two trees.
type Change int

const (
	// Modified is a path in both trees whose content or mode differs.
	Modified Change = iota
	// Added is a path only the later tree has.
	Added
	// Removed is a path only the earlier tree has.
	Removed
)

// PathChange is a path changed between two trees and what happened to it.
type PathChange struct {
	Path   string
	Change Change
}

// PathChanges is ChangedPaths with what happened to each path, git's
// --name-status: a path only the later tree has is Added, one only the
// earlier has is Removed, and an edit or a type change Modified; any
// other status is an error, not a guess (#391).
func (r *Repository) PathChanges(ctx context.Context, before, after string) ([]PathChange, error) {
	if !ValidObjectID(before) || !ValidObjectID(after) {
		return nil, fmt.Errorf("git: changed paths require literal object IDs")
	}
	out, err := r.output(ctx, "diff-tree", "--no-commit-id", "--name-status", "--no-ext-diff", "--no-textconv", "--no-relative", "--ignore-submodules=none", "-r", "-z", "--no-renames", before, after, "--")
	if err != nil || len(out) == 0 {
		return nil, err
	}
	if out[len(out)-1] != 0 {
		return nil, fmt.Errorf("git: unterminated changed path")
	}
	fields := strings.Split(string(out[:len(out)-1]), "\x00")
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("git: a changed path without its status")
	}
	changes := make([]PathChange, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		var change Change
		switch fields[i] {
		case "A":
			change = Added
		case "D":
			change = Removed
		case "M", "T":
			change = Modified
		default:
			return nil, fmt.Errorf("git: changed path %q has status %q, which isn't an addition, a removal or a change", fields[i+1], fields[i])
		}
		changes = append(changes, PathChange{Path: fields[i+1], Change: change})
	}
	return changes, nil
}

// ChangedPathsOf is ChangedPaths for each pair of trees, in one git
// process: diff-tree reads the pairs on its input, and writes each pair's
// line before its paths. status read each branch's in one of its own
// (Then's item 6).
func (r *Repository) ChangedPathsOf(ctx context.Context, pairs [][2]string) ([][]string, error) {
	changed := make([][]string, len(pairs))
	if len(pairs) == 0 {
		return changed, nil
	}
	var input strings.Builder
	for _, pair := range pairs {
		if !ValidObjectID(pair[0]) || !ValidObjectID(pair[1]) {
			return nil, fmt.Errorf("git: changed paths require literal object IDs")
		}
		fmt.Fprintf(&input, "%s %s\n", pair[0], pair[1])
	}
	out, err := r.run(ctx, []byte(input.String()), nil, "diff-tree", "--stdin", "--no-commit-id", "--name-only", "--no-ext-diff", "--no-textconv", "--no-relative", "--ignore-submodules=none", "-r", "-z", "--no-renames")
	if err != nil {
		return nil, err
	}
	rest := string(out)
	for i, pair := range pairs {
		header := pair[0] + " " + pair[1] + "\n"
		if !strings.HasPrefix(rest, header) {
			return nil, fmt.Errorf("git: diff-tree --stdin didn't give %s's changes where expected", header[:len(header)-1])
		}
		rest = rest[len(header):]
		next := len(rest)
		if i+1 < len(pairs) {
			// The next pair's line follows the last path's terminator.
			following := pairs[i+1][0] + " " + pairs[i+1][1] + "\n"
			if strings.HasPrefix(rest, following) {
				next = 0
			} else if at := strings.Index(rest, "\x00"+following); at >= 0 {
				next = at + 1
			}
		}
		if paths := strings.TrimSuffix(rest[:next], "\x00"); paths != "" {
			changed[i] = strings.Split(paths, "\x00")
		}
		rest = rest[next:]
	}
	return changed, nil
}

// DiffDirectories is the patch from root/a to root/b, two directories
// outside any repository, as git diff --no-index makes it: a/ and b/ paths,
// and binary files named, not encoded.
func (r *Repository) DiffDirectories(ctx context.Context, root string) ([]byte, error) {
	command := r.command(ctx, nil, "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color", "--src-prefix=", "--dst-prefix=", "--", "a", "b")
	result, err := subprocess.Run(ctx, subprocess.Spec{Tool: "git", Command: "diff", Path: command.Path, Args: command.Args[1:], Dir: root, Env: command.Env, WaitDelay: command.WaitDelay})
	// git diff --no-index exits 1 when the directories differ.
	var exit *exec.ExitError
	if err != nil && errors.As(err, &exit) && exit.ExitCode() == 1 {
		return result.Output, nil
	}
	return result.Output, err
}

// ExistingPaths are those of the paths the tree holds, as files or
// directories, found in one listing.
func (r *Repository) ExistingPaths(ctx context.Context, tree string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	for _, name := range paths {
		if !snapshotPath(name) {
			return nil, fmt.Errorf("git: invalid path %q", name)
		}
	}
	out, err := r.output(ctx, append([]string{"ls-tree", "--name-only", "-z", tree, "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" {
			found = append(found, name)
		}
	}
	return found, nil
}

// Entries are the paths of the entries directly in each of dirs the tree
// holds, as dir/name, found in one listing; a directory the tree lacks
// gives none.
func (r *Repository) Entries(ctx context.Context, tree string, dirs []string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	specs := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !snapshotPath(dir) {
			return nil, fmt.Errorf("git: invalid path %q", dir)
		}
		specs = append(specs, dir+"/")
	}
	out, err := r.output(ctx, append([]string{"ls-tree", "--name-only", "-z", tree, "--"}, specs...)...)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" {
			found = append(found, name)
		}
	}
	return found, nil
}

// Add stages new files in a worktree, so the next capture includes them.
func (r *Repository) Add(ctx context.Context, paths ...string) error {
	for _, name := range paths {
		if !snapshotPath(name) {
			return fmt.Errorf("git: invalid path %q", name)
		}
	}
	_, err := r.output(ctx, append([]string{"add", "--sparse", "--"}, paths...)...)
	return err
}

// AddAll stages paths as the working files have them, new, changed, or
// gone, as a directory moved elsewhere in the worktree is.
func (r *Repository) AddAll(ctx context.Context, paths ...string) error {
	for _, name := range paths {
		if !snapshotPath(name) {
			return fmt.Errorf("git: invalid path %q", name)
		}
	}
	_, err := r.output(ctx, append([]string{"add", "--sparse", "--all", "--"}, paths...)...)
	return err
}
