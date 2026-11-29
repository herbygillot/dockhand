package clean

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/herbygillot/dockhand/internal/command/branchflags"
	"github.com/herbygillot/dockhand/internal/command/settings"
	"github.com/herbygillot/dockhand/internal/command/view"
	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/term"
	"github.com/spf13/cobra"
)

func ArchiveCommand(s *settings.Settings, streams term.Streams) *cobra.Command {
	var undo, keep, discard bool
	var where branchflags.BranchFlags
	cmd := &cobra.Command{
		Use:        "archive [branch]",
		SuggestFor: []string{"abandon"},
		Short:      "Set aside a branch you are not working on",
		Long: `Sets a branch aside so status leaves it out. Removes its worktree when
it has no uncommitted edits or untracked files. Keeps the Git branch,
your fork's branch, checkpoints, record, and pull request. --undo restores
it to open work; a command needing its worktree checks it out again.
status --all includes archived branches.

A worktree with uncommitted edits or untracked files is asked about on a
terminal: commit them, as tidy would, where its plan needs no words from
you; discard them; or keep the worktree. A script keeps it and says so;
--discard removes it, edits and all, and --keep-worktree keeps any worktree.
--yes is accepted for scripts but never chooses what to do with edits.
A pull request still open is said, with how to close it: archive never
closes it. To forget an archived branch for good, run dockhand clean --delete -b
BRANCH; add --plan to see what it will remove first.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			e, err := s.Open(ctx)
			if err != nil {
				return err
			}
			defer e.Close()
			if len(args) == 1 {
				if where.Explicit() {
					return errors.New("name the branch once: as the argument, or with -b, -p, or --pr")
				}
				where.Branch = args[0]
			}
			branch, err := where.Resolve(ctx, e, streams)
			if err != nil {
				return err
			}
			request := engine.ArchiveRequest{Branch: branch, Undo: undo, KeepWorktree: keep, Discard: discard}
			archived, err := e.ArchiveBranch(ctx, request)
			if err != nil {
				return err
			}
			if archived.Kept != "" && streams.Terminal() {
				if archived, err = commitOrDiscard(ctx, e, streams, request, archived); err != nil {
					return err
				}
			}
			branch = archived.Branch
			streams.Emit(map[string]any{"branch": branch.ShortName(), "state": branch.State, "worktree_removed": archived.Removed != "", "worktree_kept": archived.Kept,
				"ignored_removed": view.NonNil(archived.IgnoredRemoved)})
			out := streams.Prose()
			if undo {
				fmt.Fprintf(out, "%s is back among your open branches.\n", branch.ShortName())
				return nil
			}
			switch {
			case archived.Removed != "":
				remains := "The Git branch remains."
				if branch.PullRequest != nil {
					remains = "The Git branch and pull request remain."
				}
				fmt.Fprintf(out, "Archived %s and removed its worktree. %s Run dockhand archive --undo -b %s to restore the archived branch.\n", branch.ShortName(), remains, branch.ShortName())
				// What Git ignores goes with the worktree, and no branch
				// keeps it: said, as nothing else lists it.
				if ignored := archived.IgnoredRemoved; len(ignored) > 0 {
					fmt.Fprintf(out, "Its ignored files went with it: %s\n", prose.Few(ignored, 5, "file"))
				}
			case archived.Kept != "":
				fmt.Fprintf(out, "Archived %s; its worktree was kept because %s. dockhand archive --discard -b %s removes the worktree and its edits.\n", branch.ShortName(), archived.Kept, branch.ShortName())
			default:
				remains := "its files and Git branch are unchanged"
				if branch.PullRequest != nil {
					remains = "its files, Git branch, and pull request are unchanged"
				}
				fmt.Fprintf(out, "Archived %s; %s. Run dockhand archive --undo -b %s to restore the archived branch.\n", branch.ShortName(), remains, branch.ShortName())
			}
			if pr := branch.PullRequest; pr != nil && archived.PullRequestOpen {
				fmt.Fprintf(out, "Pull request #%d is still open; archiving does not close it. Close it on GitHub or run: gh pr close %d --repo %s\n", pr.Number, pr.Number, pr.Repository)
			}
			// Throwing it away is said where it's asked: archive keeps the
			// Git branch for --undo (the outdated-ports session's note 24).
			fmt.Fprintf(out, "%s.\n", engine.ForgetWords(branch))
			return nil
		},
	}
	cmd.Flags().BoolP("yes", "y", false, "accepted for scripts; does not answer prompts")
	cmd.Flags().BoolVar(&undo, "undo", false, "bring an archived branch back")
	cmd.Flags().BoolVar(&keep, "keep-worktree", false, "keep the worktree")
	cmd.Flags().BoolVar(&discard, "discard", false, "remove the worktree, including any uncommitted edits and untracked files")
	cmd.MarkFlagsMutuallyExclusive("keep-worktree", "discard")
	where.Register(cmd, s, "archive")
	settings.SupportsJSON(cmd)
	return cmd
}

// commitOrDiscard asks what to do with the edits a worktree being
// archived holds: commit them, where tidy's plan needs no words from the
// person; discard them; or keep the worktree.
func commitOrDiscard(ctx context.Context, e *engine.Engine, streams term.Streams, request engine.ArchiveRequest, archived engine.Archived) (engine.Archived, error) {
	fmt.Fprintf(streams.Err, "%s's worktree stays for now: %s.\n", archived.Branch.ShortName(), archived.Kept)
	answer, err := streams.Ask("? commit them, discard them, or keep the worktree? [c]ommit / [d]iscard / [K]eep ")
	if err != nil {
		return archived, err
	}
	request.Branch = archived.Branch
	switch strings.ToLower(answer) {
	case "c", "commit":
		request.Commit = true
		again, err := e.ArchiveBranch(ctx, request)
		if err == nil && again.NeedsWords {
			fmt.Fprintf(streams.Err, "Its commits need your words; dockhand tidy -b %s shapes them, and archive takes the worktree after.\n", archived.Branch.ShortName())
			return archived, nil
		}
		return again, err
	case "d", "discard":
		request.Discard = true
		return e.ArchiveBranch(ctx, request)
	}
	return archived, nil
}
