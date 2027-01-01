package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/herbygillot/dockhand/internal/branchstate"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/history"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/commitmsg"
	"github.com/herbygillot/dockhand/internal/macports/commitrules"
	"github.com/herbygillot/dockhand/internal/macports/portfile"
	"github.com/herbygillot/dockhand/internal/macports/workspace"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/prose"
	"github.com/herbygillot/dockhand/internal/store"
)

// TidyRequest asks what a branch's commits should be (Design v3 §8).
type TidyRequest struct {
	Branch model.Branch
	// Attended is a tidy plan made while a person is present, as the
	// command's terminal stream says.
	Attended bool
	// Squash makes one commit of the whole branch, with Message.
	Squash  bool
	Message string
	// Author attributes a commit that combines several people's commits,
	// as "Name <email>".
	Author string
	// Restyle restyles whole each Portfile the branch changes, in a
	// commit of its own, last (restyleTidy).
	Restyle bool
}

// TidyGroup is one proposed commit.
type TidyGroup struct {
	// Directory is the port directory the commit changes; empty for files
	// outside any port, or for a squash.
	Directory string
	// MovedFrom is the base's directory of a port the commit moves to
	// Directory, whose removal the commit carries too.
	MovedFrom string
	// RenamedFrom is the old name of the port the commit renames, its
	// first: as its change record says (macports.PortTransition), or else
	// the name of the directory it moves from, where that differs.
	RenamedFrom string
	Ports       []string
	Paths       []string
	Message     string
	// Combines are the branch's existing commits it takes changes from.
	Combines []git.HistoryCommit
	// Working is true when it includes edits not yet committed.
	Working bool
	Author  git.Signature
	// FromEdits is true when its files are exactly what dockhand's
	// authoring commands wrote, and its subject the one they wrote.
	FromEdits bool
	// From is the tree the commit's files are taken from, where they
	// aren't the working files': an update step's, one of several
	// updates in a directory made a commit each (updateSteps). Empty for
	// the rest.
	From string
	// Created is a new port this branch's create wrote, edited by hand
	// since, as create asks: its edits are the port's, and create's
	// subject still names the commit, though it isn't dockhand's alone.
	Created bool
	// Notes say why it needs a person's review.
	Notes []string
	// HandEdit is the hand edit's line where the commit holds one, which
	// Notes says too (branchstate.Group.HandEdit).
	HandEdit string
	// Blocking are what must be settled before it can be applied.
	Blocking []string
	// noSubject is the entry of Blocking a missing subject made, which
	// SetSubject settles.
	noSubject string
}

// Subject is the proposed message's first line.
func (g TidyGroup) Subject() string {
	subject, _, _ := strings.Cut(g.Message, "\n")
	return subject
}

// SetSubject replaces the commit's subject, keeping the rest of its
// message, and settles what a missing subject blocked; the message is a
// person's now, not dockhand's authoring commands'.
func (g *TidyGroup) SetSubject(subject string) {
	_, rest, _ := strings.Cut(g.Message, "\n")
	g.Message = subject + "\n" + rest
	if g.noSubject != "" {
		g.Blocking = slices.DeleteFunc(g.Blocking, func(blocking string) bool { return blocking == g.noSubject })
		g.noSubject = ""
	}
	g.FromEdits = false
}

// needsSubject blocks the commit for want of a subject, saying why.
func (g *TidyGroup) needsSubject(why string) {
	g.noSubject = why
	g.Blocking = append(g.Blocking, why)
}

// TidyPlan is a proposed series of commits for a branch, bound to the
// branch head and working files it was made from.
type TidyPlan struct {
	Branch model.Branch
	// Attended is a tidy a person runs at a terminal, who takes as their
	// own the files of an edit recorded before them that changed since
	// (#194, "Settling").
	Attended bool
	// Base and Head are commits; Final is the tree the series ends at,
	// the working files as they were captured, and BaseTree the base's.
	Base, Head, Final, BaseTree string
	// Index is the index's tree when the plan was made. Applying refuses
	// if it has changed, since something was staged that the plan never
	// saw, and the checkpoint keeps it (Design v3 §8).
	Index   string
	History []git.HistoryCommit
	Groups  []TidyGroup
	// Keep is true when the history already has a good shape and nothing
	// is uncommitted.
	Keep bool
	// Findings are problems in the files that the plan leaves for the
	// person to fix.
	Findings []commitrules.Finding
	// Warnings are what MacPorts' commit rules warn of in the commits as
	// they are, as submit says them: a plan that would keep the commits
	// can still be saved, for their messages to be rewritten.
	Warnings []commitrules.Finding
	// Taken are the untracked files a changed port's patchfiles names,
	// which the plan commits with the port; LeftOut the other untracked
	// files in a changed port's directory, which it doesn't; Ignored the
	// files patchfiles names that Git ignores, left out as git add leaves
	// them (tidyWorkingFiles).
	Taken, LeftOut, Ignored []string
	// Fixed are the lint findings the plan fixes on the lines the branch
	// adds or alters, and the final newline an attended tidy adds, each
	// with its Portfile (tidyWorkingFiles); applying commits them and
	// writes them into the working files.
	Fixed []string
	// Declare is the commit after the groups that declares what the
	// branch's passed check found its builds link and not declare
	// (declareTidy), Declared the tree it ends at, and Declarations its
	// lines; nil where it declares nothing. NotDeclared say the findings
	// it leaves to the person, and why.
	Declare      *TidyGroup
	Declared     string
	Declarations []Declaration
	NotDeclared  []string
	// declared are the declaration's edits of the working files.
	declared []git.FileEdit
	// Restyle is the commit --restyle makes after the groups, of the
	// Portfiles it restyles, and Restyled the tree it ends at, Final's
	// with them; nil where nothing is restyled. NotRestyled say the
	// Portfiles it leaves as they are, and why.
	Restyle     *TidyGroup
	Restyled    string
	NotRestyled []string
	// restyled are the restyle's edits of the working files.
	restyled []git.FileEdit
	// PathStyle is --restyle's commit after Restyle, of the port:
	// dependencies it writes path-style, and PathStyled the tree it ends
	// at; nil where it writes none. pathStyled are its edits of the
	// working files, restyled.
	PathStyle  *TidyGroup
	PathStyled string
	pathStyled []git.FileEdit
}

// Series are the plan's commits in the order applying it writes them:
// its groups, its declaration, then --restyle's whitespace and path-style
// commits.
func (p TidyPlan) Series() []TidyGroup {
	groups := p.Groups
	for _, last := range []*TidyGroup{p.Declare, p.Restyle, p.PathStyle} {
		if last != nil {
			groups = append(slices.Clone(groups), *last)
		}
	}
	return groups
}

// Subjects are the subjects the branch is committed with once the plan
// is applied: its commits' where it keeps them, else its groups'.
func (p TidyPlan) Subjects() []string {
	var subjects []string
	if p.Keep {
		for _, commit := range p.History {
			subjects = append(subjects, commit.Subject())
		}
		return subjects
	}
	for _, group := range p.Groups {
		subjects = append(subjects, group.Subject())
	}
	return subjects
}

// Gate is the plan as the verdict on committing it reads it
// (branchstate.Plan), where the plan judged itself.
func (p TidyPlan) Gate() branchstate.Plan {
	gate := branchstate.Plan{Branch: p.Branch.ShortName(), Keep: p.Keep}
	for _, g := range p.Groups {
		gate.Groups = append(gate.Groups, branchstate.Group{Directory: g.Directory, FromEdits: g.FromEdits, Created: g.Created, Notes: g.Notes, Blocking: g.Blocking, HandEdit: g.HandEdit})
	}
	return gate
}

// Unambiguous reports whether the plan may be applied without review
// (branchstate.Plan.Unambiguous).
func (p TidyPlan) Unambiguous() bool { return p.Gate().Unambiguous() }

// Blocking lists what must be settled before the plan can be applied.
func (p TidyPlan) Blocking() []string { return p.Gate().Blocking() }

// PlanTidy proposes the commits a branch should have: one per port
// directory by default, one per update where dockhand's edits updated
// several of a directory's ports (updateSteps), with the subject dockhand's authoring commands
// wrote or the one the branch's own commits give, and every edit not yet
// committed included. Nothing is changed.
func (e *Engine) PlanTidy(ctx context.Context, request TidyRequest) (TidyPlan, error) {
	// Every step evaluates the branch's Portfiles, declaring and
	// restyling as planning does, as their owner's (#162).
	ctx, err := e.evaluating(ctx, request.Branch)
	if err != nil {
		return TidyPlan{}, err
	}
	plan, err := e.planTidy(ctx, request)
	if err != nil {
		return plan, err
	}
	if err := e.declareTidy(ctx, &plan); err != nil {
		return plan, err
	}
	if !request.Restyle {
		return plan, nil
	}
	if err := e.restyleTidy(ctx, &plan); err != nil {
		return plan, err
	}
	return plan, e.pathStyleTidy(ctx, &plan)
}

func (e *Engine) planTidy(ctx context.Context, request TidyRequest) (TidyPlan, error) {
	branch := request.Branch
	// The plan evaluates the branch's Portfiles: another's go through the
	// door only where the person allowed them.
	ctx, err := e.evaluating(ctx, branch)
	if err != nil {
		return TidyPlan{}, err
	}
	// What an earlier tidy left unfinished is finished first, where its
	// commits were made: the index reset, and its checkpoint recorded as
	// applied. A tidy whose git reset failed left both, and tidy again
	// found nothing to do and never reached the history lock, which
	// finishes them (the fault sweep, #207).
	if err := e.history().With(ctx, branch, func(context.Context) error { return nil }); err != nil {
		return TidyPlan{}, err
	}
	worktree, err := e.worktree(ctx, branch)
	if err != nil {
		return TidyPlan{}, err
	}
	head, final, err := worktree.WorkingTree(ctx)
	if err != nil {
		return TidyPlan{}, err
	}
	index, err := worktree.IndexTree(ctx)
	if err != nil {
		return TidyPlan{}, err
	}
	base := string(branch.Base)
	if above, err := worktree.IsAncestor(ctx, base, head); err != nil {
		return TidyPlan{}, err
	} else if !above {
		return TidyPlan{}, fmt.Errorf("%s does not descend from its recorded base %s; rebase it onto master first", branch.Name, branch.Base.Short())
	}
	history, err := worktree.History(ctx, base, head)
	if err != nil {
		return TidyPlan{}, err
	}
	if err := e.commitsAreOwn(ctx, worktree, branch, base, head, len(history), "tidied"); err != nil {
		return TidyPlan{}, err
	}
	for _, commit := range history {
		if commit.Merge() {
			return TidyPlan{}, fmt.Errorf("%s has a merge commit, %s; tidy never flattens a merge by itself. Rebase onto master (git rebase %s), then tidy", branch.Name, model.ObjectID(commit.ID).Short(), branch.Base.Short())
		}
	}
	trees, err := worktree.CommitTrees(ctx, []string{base, head})
	if err != nil {
		return TidyPlan{}, err
	}
	files, err := tidyWorkingFiles(ctx, worktree, trees[base], final, request.Attended)
	if err != nil {
		return TidyPlan{}, err
	}
	final = files.final
	plan := TidyPlan{Branch: branch, Attended: request.Attended, Base: base, Head: head, Final: final, BaseTree: trees[base], History: history, Index: index,
		Taken: files.taken, LeftOut: files.leftOut, Ignored: files.ignored, Fixed: files.words}
	changed, err := worktree.ChangedPaths(ctx, trees[base], final)
	if err != nil {
		return TidyPlan{}, err
	}
	// A directory holding a hand edit's attempt says why it's the
	// person's, in the refusal's words (Then's item 3).
	handEdits, err := e.handEdits(ctx, branch.ID, trees[base], final)
	if err != nil {
		return TidyPlan{}, err
	}
	if len(changed) == 0 {
		return TidyPlan{}, fmt.Errorf("%s changes nothing yet; there is nothing to tidy", branch.Name)
	}
	if plan.Findings, err = e.portfileFindings(ctx, worktree, trees[base], final, changed); err != nil {
		return TidyPlan{}, err
	}
	var working []string
	if trees[head] != final {
		if working, err = worktree.ChangedPaths(ctx, trees[head], final); err != nil {
			return TidyPlan{}, err
		}
	}
	// Commits that break no rule are kept, but a warning is said, as
	// submit says it, with their plan to rewrite the message from: tidy
	// said "nothing to tidy" where submit warned of a body line over 72
	// characters, and saved no plan to fix it in (the rust and cargo run).
	rules := commitrules.CheckCommits(e.ruleCommits(ctx, model.Source{Commit: model.ObjectID(base), Base: model.ObjectID(base), Tree: model.ObjectID(trees[base])},
		model.Source{Commit: model.ObjectID(head), Base: model.ObjectID(base), Tree: model.ObjectID(trees[head])}, history))
	if len(working) == 0 && !request.Squash && !commitrules.Errors(rules) {
		plan.Keep = true
		if len(rules) == 0 {
			return plan, nil
		}
		plan.Warnings = rules
	}

	var edits []model.Edit
	if err := e.Store.View(ctx, e.Repository, func(r store.Reader) error {
		edits, err = r.Edits(branch.ID)
		return err
	}); err != nil {
		return TidyPlan{}, err
	}
	person, err := worktree.Author(ctx)
	if err != nil {
		return TidyPlan{}, errors.New("git has no identity to commit as; set one with git config --global user.name \"Your Name\" and git config --global user.email you@example.org")
	}
	person.When = e.now()
	author, err := parseAuthor(request.Author, person.When)
	if err != nil {
		return TidyPlan{}, err
	}

	byDirectory := map[string][]string{}
	var order []string
	for _, commit := range history {
		for _, path := range commit.Paths {
			if directory := groupOf(path); !slices.Contains(order, directory) && slices.Contains(changed, path) {
				order = append(order, directory)
			}
		}
	}
	// Then the directories dockhand edited, an update's before the rest,
	// each in the order edited: the rebuilds --revbump-dependents makes
	// follow the library they rebuild for, where the names' order put
	// games/taisei before textproc/libunibreak (field testing, batch 12).
	changes := func(directory string) bool {
		return slices.ContainsFunc(changed, func(path string) bool { return groupOf(path) == directory })
	}
	for _, updates := range []bool{true, false} {
		for _, edit := range edits {
			if (edit.Kind == model.EditUpdate) != updates || edit.Directory == "" || slices.Contains(order, edit.Directory) || !changes(edit.Directory) {
				continue
			}
			// A rebuild follows the port it rebuilds for, whoever changed
			// it, as a library its person updated by hand, where every
			// directory dockhand edited came first (taisei and
			// libunibreak, field testing, after batch 84).
			if port, ok := commitmsg.RebuildFor(edit.Subject); ok && edit.Kind == model.EditRevbump {
				if directory, found := e.PortDirectory(ctx, port); found && changes(directory) && !slices.Contains(order, directory) {
					order = append(order, directory)
				}
			}
			order = append(order, edit.Directory)
		}
	}
	// A port the branch moves is one commit, its removal from the old
	// directory with it, as git reads the move as a rename (field
	// testing's move of dockhand to macports, 2026-10-29).
	analysis, err := e.analyze(ctx, model.ObjectID(base), model.ObjectID(final))
	if err != nil {
		return TidyPlan{}, err
	}
	movedTo := map[string]string{}
	for _, move := range analysis.Scope.Moved {
		movedTo[move.From] = move.To
	}
	for _, path := range changed {
		directory := groupOf(path)
		if to, ok := movedTo[directory]; ok {
			directory = to
		}
		if !slices.Contains(order, directory) {
			order = append(order, directory)
		}
		byDirectory[directory] = append(byDirectory[directory], path)
	}
	order = slices.DeleteFunc(order, func(directory string) bool { _, moved := movedTo[directory]; return moved })
	// Files outside any port, such as a PortGroup, come first: the ports
	// that load them are built on them.
	if i := slices.Index(order, ""); i > 0 {
		order = append([]string{""}, slices.Delete(order, i, i+1)...)
	}

	// A directory's commit names the subports its change record says the
	// files change, terraform-1.16 where the directory is terraform's.
	records, err := e.revisionChanges(ctx, branch.ID, model.ObjectID(base), model.ObjectID(final), true)
	if err != nil {
		return TidyPlan{}, err
	}
	for _, directory := range order {
		paths := byDirectory[directory]
		group := TidyGroup{Directory: directory, Paths: paths, Working: slices.ContainsFunc(paths, func(p string) bool { return slices.Contains(working, p) })}
		if from := analysis.Scope.MovedFrom(directory); from != directory && directory != "" {
			group.MovedFrom = from
		}
		if directory != "" {
			group.Ports, _ = recordedPorts([]string{directory}, records)
			group.RenamedFrom = renamedFrom(group, records[directory])
		}
		for _, commit := range history {
			if slices.ContainsFunc(commit.Paths, func(p string) bool { return slices.Contains(paths, p) }) {
				group.Combines = append(group.Combines, commit)
				if others := otherGroups(commit.Paths, directory); len(others) > 0 {
					group.Notes = append(group.Notes, fmt.Sprintf("commit %s %q also changes %s; its changes are split between commits", model.ObjectID(commit.ID).Short(), commit.Subject(), strings.Join(others, ", ")))
				}
			}
		}
		chained, subject, err := fromEdits(ctx, worktree, trees[base], final, directory, paths, edits)
		if err != nil {
			return TidyPlan{}, err
		}
		group.FromEdits = chained
		// The person's own message for dockhand's edits, as tidy --squash
		// --message gave it, is kept as they wrote it: ship rewrote
		// kubectl's four subports' "kubectl-1.34, kubectl-1.35, …" commit
		// as "kubectl-1.34: update to 1.34.13", the last update's subject
		// (field testing on v0.5.0).
		// A squash's commit carries Generated-By too, so one whose subject
		// isn't dockhand's for the edits is the person's as well.
		own := chained && len(group.Combines) == 1 && (!commitmsg.Attributed(group.Combines[0].Message) || group.Combines[0].Subject() != subject)
		// Several of the directory's ports' updates, dockhand's alone, are
		// a commit each.
		if chained && !own && !request.Squash {
			steps, err := updateSteps(ctx, worktree, trees[base], directory, edits)
			if err != nil {
				return TidyPlan{}, err
			}
			if len(steps) > 1 {
				groups, err := stepGroups(steps, group, working, closesFor(branch, edits, directory), person, author)
				if err != nil {
					return TidyPlan{}, err
				}
				plan.Groups = append(plan.Groups, groups...)
				continue
			}
		}
		// A new port create wrote, and the person has edited since, as
		// create asks ("Next: dockhand edit txt"), is the port: the plan
		// stands, with create's subject, where it had wanted the same
		// words typed (the txt run's finding 3). It's no longer only what
		// dockhand wrote, so it carries no attribution.
		if !chained && directory != "" {
			if subject, group.Created, err = createdPort(ctx, worktree, trees[base], directory, edits); err != nil {
				return TidyPlan{}, err
			}
		}
		if chained && !own {
			for _, commit := range group.Combines {
				if commitmsg.Body(commit.Message) != "" {
					group.Notes = append(group.Notes, fmt.Sprintf("commit %s %q has a message body that this commit would not keep", model.ObjectID(commit.ID).Short(), commit.Subject()))
				}
			}
		} else if directory != "" && !group.Created {
			group.Notes = append(group.Notes, "has changes dockhand's commands did not make; review them")
		}
		if hand, ok := handEdits[directory]; ok {
			group.Notes, group.HandEdit = append(group.Notes, hand.Line()), hand.Line()
		}
		var chosen *git.HistoryCommit
		if own {
			chosen, subject = &group.Combines[0], group.Combines[0].Subject()
			group.Notes = append(group.Notes, fmt.Sprintf("message from your commit %s", model.ObjectID(chosen.ID).Short()))
		}
		if subject == "" {
			for i, commit := range group.Combines {
				if directory == "" || strings.HasPrefix(commit.Subject(), group.Ports[0]+":") || strings.HasPrefix(commit.Subject(), group.Ports[0]+",") {
					chosen, subject = &group.Combines[i], commit.Subject()
					break
				}
			}
			standing := ""
			if chosen == nil {
				if standing, err = standingSubject(ctx, worktree, final, directory, edits); err != nil {
					return TidyPlan{}, err
				}
			}
			if chosen != nil {
				whose := "your"
				if commitmsg.Attributed(chosen.Message) {
					whose = "dockhand's"
				}
				group.Notes = append(group.Notes, fmt.Sprintf("subject from %s commit %s", whose, model.ObjectID(chosen.ID).Short()))
			} else if standing != "" {
				subject = standing
				group.Notes = append(group.Notes, "subject from dockhand's edits, which the other changes leave standing")
			} else if subject, err = derivedSubject(ctx, worktree, trees[base], final, group); err != nil {
				return TidyPlan{}, err
			} else if subject != "" {
				group.Notes = append(group.Notes, "subject from the change to its Portfile")
			} else {
				what := "the files outside any port"
				if directory != "" {
					what = directory
				}
				group.needsSubject(fmt.Sprintf("the commit for %s needs a subject: name it with --message, or edit it", what))
			}
		}
		chosenBody := ""
		if chosen != nil {
			chosenBody = commitmsg.Body(chosen.Message)
		} else if chained {
			chosenBody = chainBody(edits, directory)
		}
		group.Message = commitmsg.Compose(subject, chosenBody, commitMessages(group.Combines), closesFor(branch, edits, directory), chained)
		if own {
			group.Message = chosen.Message
		}
		group.Author, err = groupAuthor(group, person, author)
		if err != nil {
			return TidyPlan{}, err
		}
		if group.Author.Name == "" {
			group.Blocking = append(group.Blocking, fmt.Sprintf("the commit for %s combines commits by %s; choose the attribution with --author", describeDirectory(directory), strings.Join(authorsOf(group.Combines), " and ")))
		}
		plan.Groups = append(plan.Groups, group)
	}
	// Kept for its warnings, the plan is the commits as they are, to save
	// and rewrite a message in; one that would change them is a proposal.
	if plan.Keep && !reproduces(plan.Groups, history) {
		plan.Keep = false
	}

	if request.Squash {
		plan.Groups = []TidyGroup{squash(plan.Groups, changed, history, request.Message, branch.Closes, person, author)}
	}
	return plan, nil
}

// reproduces reports whether a plan's commits are the branch's own, one
// for one, under the same messages.
func reproduces(groups []TidyGroup, history []git.HistoryCommit) bool {
	if len(groups) != len(history) {
		return false
	}
	for i, group := range groups {
		if len(group.Combines) != 1 || group.Combines[0].ID != history[i].ID || group.Message != history[i].Message {
			return false
		}
	}
	return true
}

// closesFor are the tickets a branch closes, for the commit of the
// directory its version update changed: --closes names what the update
// fixes (the docs dig's I41). With no update edit, the branch's first
// directory's commit takes them.
func closesFor(branch model.Branch, edits []model.Edit, directory string) []string {
	if len(branch.Closes) == 0 {
		return nil
	}
	updated := ""
	for _, edit := range edits {
		if edit.Kind == model.EditUpdate {
			updated = edit.Directory
			break
		}
	}
	if updated == "" && len(edits) > 0 {
		updated = edits[0].Directory
	}
	if directory != updated {
		return nil
	}
	return branch.Closes
}

// Body is the commit's body as proposed, less its trailer paragraph,
// which Trailers says.
func (g TidyGroup) Body() string {
	return commitmsg.Body(g.Message)
}

// Trailers are the lines of a group's message's trailer paragraph
// (commitmsg.SplitTrailers): those it keeps, Closes:, See:, and the
// attribution trailers a person wrote, and dockhand's own Generated-By,
// which it adds, or keeps where a commit it combines carried it.
func (g TidyGroup) Trailers() (keeps, adds []string) {
	_, rest, ok := strings.Cut(strings.TrimSpace(g.Message), "\n")
	if !ok {
		return nil, nil
	}
	_, trailers := commitmsg.SplitTrailers(strings.TrimSpace(rest))
	carried := slices.ContainsFunc(g.Combines, func(commit git.HistoryCommit) bool { return commitmsg.Attributed(commit.Message) })
	for _, line := range trailers {
		if commitmsg.IsAttribution(line) && !carried {
			adds = append(adds, line)
			continue
		}
		keeps = append(keeps, line)
	}
	return keeps, adds
}

// squash makes one commit of the whole branch. It carries Generated-By
// where any commit it combines carried it, or any group it combines is
// dockhand's edits, with or without a message, since the commit still
// holds what dockhand wrote; one of hand edits alone carries none. A
// squash of ship's update and a hand line dropped the trailer
// (field testing's atuin and fd, 2026-11-04), as tidy --squash --message
// over dockhand's update had (the curl fix's note 11), whose rule this
// replaces.
func squash(groups []TidyGroup, changed []string, history []git.HistoryCommit, message string, tickets []string, person, author git.Signature) TidyGroup {
	group := TidyGroup{Paths: changed, Combines: history}
	for _, g := range groups {
		group.Ports = append(group.Ports, g.Ports...)
		group.Working = group.Working || g.Working
	}
	generated := slices.ContainsFunc(groups, func(g TidyGroup) bool { return g.FromEdits }) ||
		slices.ContainsFunc(history, func(commit git.HistoryCommit) bool { return commitmsg.Attributed(commit.Message) })
	switch {
	case strings.TrimSpace(message) != "":
		subject, rest, _ := strings.Cut(strings.TrimSpace(message), "\n")
		group.Message = commitmsg.Compose(subject, strings.TrimSpace(rest), commitMessages(history), tickets, generated)
	case len(groups) == 1 && len(groups[0].Blocking) == 0:
		group.Message = groups[0].Message
		if generated && !commitmsg.Attributed(group.Message) {
			subject, rest, _ := strings.Cut(strings.TrimSpace(group.Message), "\n")
			group.Message = commitmsg.Compose(subject, strings.TrimSpace(rest), nil, nil, true)
		}
		group.Notes = append(group.Notes, "subject from the only commit it proposes")
	default:
		group.Blocking = append(group.Blocking, "a squash needs its message: --message \"port: what changed\"")
	}
	group.Author, _ = groupAuthor(group, person, author)
	if group.Author.Name == "" {
		group.Blocking = append(group.Blocking, fmt.Sprintf("the squash combines commits by %s; choose the attribution with --author", strings.Join(authorsOf(history), " and ")))
	}
	return group
}

// renamedFrom is the old name of the port a group renames, its first: as
// the directory's change record says, which knows a port renamed in its
// own directory and one whose directory isn't named for it; else the name
// of the directory the group moves from, where it isn't the directory's
// now; else none.
func renamedFrom(group TidyGroup, record model.ChangeRecord) string {
	if len(group.Ports) > 0 {
		if from, ok := record.RenamedFrom(group.Ports[0]); ok {
			return from
		}
	}
	if group.MovedFrom != "" && path.Base(group.MovedFrom) != path.Base(group.Directory) {
		return path.Base(group.MovedFrom)
	}
	return ""
}

// derivedSubject is the subject §8 gives a port's change that its files
// show plainly: a new Portfile is a new port, and a changed version an
// update to it. Anything else has none.
func derivedSubject(ctx context.Context, repo *git.Repository, before, after string, group TidyGroup) (string, error) {
	if group.Directory == "" {
		return "", nil
	}
	file := group.Directory + "/Portfile"
	if !slices.Contains(group.Paths, file) {
		return "", nil
	}
	was := file
	if group.MovedFrom != "" {
		was = group.MovedFrom + "/Portfile"
	}
	old, oldText, err := repo.File(ctx, before, was)
	if err != nil {
		return "", nil
	}
	current, text, err := repo.File(ctx, after, file)
	if err != nil || !current.Exists {
		return "", nil
	}
	if !old.Exists {
		return group.Ports[0] + ": new port", nil
	}
	// A moved port's subject says the move, "dockhand: move to
	// macports", as MacPorts' commits say one, with its update where it
	// has one; a renamed one's says the rename first, "xgo: rename from
	// goplus, update to 1.7.5", as field testing's hand rename was.
	move := ""
	if group.MovedFrom != "" {
		move = "move to " + strings.SplitN(group.Directory, "/", 2)[0]
	}
	renamed := group.RenamedFrom != ""
	// The version the port declares, as its Portfile proves it: the
	// group's first port, which is the directory's own or one of its
	// subports, read in the base under its old name where it's renamed.
	// A renamed directory's own port is still its own, renamed where it
	// is too.
	subport, oldSubport := "", ""
	if group.Ports[0] != path.Base(group.Directory) {
		subport = group.Ports[0]
	}
	if oldName := cmp.Or(group.RenamedFrom, group.Ports[0]); oldName != path.Base(cmp.Or(group.MovedFrom, group.Directory)) {
		oldSubport = oldName
	}
	if renamed && oldSubport == "" {
		subport = ""
	}
	from, known := portfile.DeclaredVersion(oldText, oldSubport)
	to, ok := portfile.DeclaredVersion(text, subport)
	switch {
	case renamed && ok && (!known || from != to):
		return group.Ports[0] + ": rename from " + group.RenamedFrom + ", update to " + to, nil
	case renamed:
		return group.Ports[0] + ": rename from " + group.RenamedFrom, nil
	case ok && (!known || from != to) && move != "":
		return group.Ports[0] + ": update to " + to + ", " + move, nil
	case ok && (!known || from != to):
		return group.Ports[0] + ": update to " + to, nil
	case move != "":
		return group.Ports[0] + ": " + move, nil
	}
	return "", nil
}

// groupOf is the port directory a path belongs to, or "" for a file
// outside any port.
// tidyFiles are a tidy's working files: final, the working tree with the
// untracked files it takes, and what it takes and leaves out.
type tidyFiles struct {
	final                   string
	taken, leftOut, ignored []string
	// fixed are the Portfiles' lint fixes, as edits of the working files,
	// and words what each fixed.
	fixed []git.FileEdit
	words []string
}

// tidyWorkingFiles takes into final the untracked files a changed port's
// patchfiles names, as git add would, and only those: tidy committed
// net-snmp's patchfiles line without the patch it named, which wasn't
// git added, and the check 404'd fetching it (field testing, check-469).
// Any other untracked file in a changed port's directory is left out, and
// said; a named file Git ignores is left out as git add leaves it. The
// plan and its application each make it, so a file added or removed
// between them makes the plan stale.
func tidyWorkingFiles(ctx context.Context, worktree *git.Repository, baseTree, final string, attended bool) (tidyFiles, error) {
	files := tidyFiles{final: final}
	changed, err := worktree.ChangedPaths(ctx, baseTree, final)
	if err != nil {
		return tidyFiles{}, err
	}
	var directories []string
	for _, path := range changed {
		if directory := groupOf(path); directory != "" && !slices.Contains(directories, directory) {
			directories = append(directories, directory)
		}
	}
	if len(directories) == 0 {
		return files, nil
	}
	untracked, err := worktree.Untracked(ctx)
	if err != nil {
		return tidyFiles{}, err
	}
	untracked = slices.DeleteFunc(untracked, editorFile)
	patches, err := untrackedPatches(ctx, worktree, final, directories, untracked)
	if err != nil {
		return tidyFiles{}, err
	}
	for _, directory := range directories {
		files.taken = append(files.taken, patches[directory]...)
	}
	for _, path := range untracked {
		if !slices.Contains(files.taken, path) && slices.ContainsFunc(directories, func(d string) bool { return strings.HasPrefix(path, d+"/") }) {
			files.leftOut = append(files.leftOut, path)
		}
	}
	ignored, err := ignoredPatches(ctx, worktree, final, directories, untracked)
	if err != nil {
		return tidyFiles{}, err
	}
	for _, directory := range directories {
		files.ignored = append(files.ignored, ignored[directory]...)
	}
	if len(files.taken) > 0 {
		if files.final, err = worktree.WithFiles(ctx, final, files.taken); err != nil {
			return tidyFiles{}, err
		}
	}
	return files, tidyLintFixes(ctx, worktree, baseTree, &files, attended)
}

// tidyLintFixes fixes, in each Portfile the branch changes, the lint
// findings dockhand fixes itself on the lines the branch adds or alters
// since its base, as dockhand's own edits (lintFixes): a hand edit's
// trailing spaces and swallowing \ are committed fixed, their untouched
// neighbours as they were.
func tidyLintFixes(ctx context.Context, worktree *git.Repository, baseTree string, files *tidyFiles, attended bool) error {
	var err error
	if files.fixed, files.words, err = lintFixes(ctx, worktree, baseTree, files.final); err != nil {
		return err
	}
	if len(files.fixed) > 0 {
		files.final, err = worktree.EditTree(ctx, files.final, files.fixed)
		if err != nil {
			return err
		}
	}
	if attended {
		newlines, words, err := tidyFinalNewlineFixes(ctx, worktree, baseTree, files.final)
		if err != nil {
			return err
		}
		files.fixed = append(files.fixed, newlines...)
		files.words = append(files.words, words...)
		if len(newlines) > 0 {
			files.final, err = worktree.EditTree(ctx, files.final, newlines)
		}
		return err
	}
	return nil
}

// tidyFinalNewlineFixes adds a missing final newline to each changed
// Portfile tidy will commit, as tidy's own rewrite and report.
func tidyFinalNewlineFixes(ctx context.Context, worktree *git.Repository, baseTree, tree string) ([]git.FileEdit, []string, error) {
	changed, err := worktree.ChangedPaths(ctx, baseTree, tree)
	if err != nil {
		return nil, nil, err
	}
	var edits []git.FileEdit
	var words []string
	for _, name := range changed {
		if path.Base(name) != "Portfile" {
			continue
		}
		state, data, err := worktree.File(ctx, tree, name)
		if err != nil {
			return nil, nil, err
		}
		if !state.Exists || len(data) == 0 || data[len(data)-1] == '\n' {
			continue
		}
		edits = append(edits, git.FileEdit{Path: name, Before: state, After: append(data, '\n'), Mode: state.Mode})
		words = append(words, name+": added the final newline")
	}
	return edits, words, nil
}

// lintFixes are the fixes, as edits of tree's files, of the lint findings
// dockhand fixes itself on the lines each Portfile tree changes since
// baseTree adds or alters (portfile.FixTouched, the person's "we should
// have Dockhand do those", 2026-10-27), and what each fixed, with its
// Portfile. tidy's plan and check's capture make the same ones, so a
// check of the working files builds what tidy commits. Line 1 is left as
// it was, as tidy leaves the modeline.
func lintFixes(ctx context.Context, worktree *git.Repository, baseTree, tree string) ([]git.FileEdit, []string, error) {
	changed, err := worktree.ChangedPaths(ctx, baseTree, tree)
	if err != nil {
		return nil, nil, err
	}
	var edits []git.FileEdit
	var words []string
	for _, name := range changed {
		if path.Base(name) != "Portfile" {
			continue
		}
		state, after, err := worktree.File(ctx, tree, name)
		if err != nil {
			return nil, nil, err
		}
		if !state.Exists {
			continue
		}
		_, before, err := worktree.File(ctx, baseTree, name)
		if err != nil {
			return nil, nil, err
		}
		fixed, fixes := portfile.FixTouched(before, after)
		if len(fixes) == 0 {
			continue
		}
		edits = append(edits, git.FileEdit{Path: name, Before: state, After: fixed, Mode: state.Mode})
		for _, fix := range fixes {
			words = append(words, name+": "+fix.Words())
		}
	}
	return edits, words, nil
}

func groupOf(path string) string {
	directory, _ := macports.PortDirectoryOf(path)
	return directory
}

func otherGroups(paths []string, directory string) []string {
	var others []string
	for _, path := range paths {
		if g := groupOf(path); g != directory && !slices.Contains(others, describeDirectory(g)) {
			others = append(others, describeDirectory(g))
		}
	}
	return others
}

func describeDirectory(directory string) string {
	if directory == "" {
		return "files outside any port"
	}
	return directory
}

// fromEdits reports whether a port directory's changes are exactly what
// dockhand's authoring commands wrote there, one after another from the
// base, with nothing changed in between; and if so, the subject they wrote:
// the last update's, else the last edit's.
// chainSubject is the subject a chain of dockhand's edits of one directory
// gives: a new port's names it new, and an update's names the version,
// whatever edits followed them.
func chainSubject(mine []model.Edit) string {
	// Updates of several subports of one directory name each, as
	// "kubectl-1.34, kubectl-1.35: update to 1.34.13, 1.35.7", where the
	// last update's subject named one alone (field testing on v0.5.0).
	if !slices.ContainsFunc(mine, func(edit model.Edit) bool { return edit.Kind == model.EditCreate }) {
		versions := map[string]string{}
		for _, edit := range mine {
			if version, ok := strings.CutPrefix(edit.Subject, edit.Port+": update to "); edit.Kind == model.EditUpdate && ok {
				versions[edit.Port] = version
			}
		}
		if len(versions) > 1 {
			ports := slices.SortedFunc(maps.Keys(versions), macports.ComparePortNames)
			var to []string
			for _, port := range ports {
				if !slices.Contains(to, versions[port]) {
					to = append(to, versions[port])
				}
			}
			return strings.Join(ports, ", ") + ": update to " + strings.Join(to, ", ")
		}
	}
	// A rename or a move with an update after it says both, as tidy's
	// subject from the files would: "xgo: rename from goplus, update to
	// 1.7.5", "dockhand: update to 0.7.0, move to macports".
	if i := slices.IndexFunc(mine, func(edit model.Edit) bool { return edit.Kind == model.EditRename || edit.Kind == model.EditMove }); i >= 0 {
		placed := mine[i]
		for _, edit := range slices.Backward(mine[i+1:]) {
			version, ok := strings.CutPrefix(edit.Subject, edit.Port+": update to ")
			switch {
			case !ok || edit.Kind != model.EditUpdate:
				continue
			case placed.Kind == model.EditRename:
				return placed.Subject + ", update to " + version
			default:
				return placed.Port + ": update to " + version + ", " + strings.TrimPrefix(placed.Subject, placed.Port+": ")
			}
		}
		return placed.Subject
	}
	for _, kind := range []model.EditKind{model.EditCreate, model.EditUpdate} {
		for _, edit := range slices.Backward(mine) {
			if edit.Kind == kind {
				return edit.Subject
			}
		}
	}
	return mine[len(mine)-1].Subject
}

// chainBody is what the newest update of a directory's edits says of its
// release, for the commit's body: the version it updates from and its
// release's page or compare link, as far as they're known
// (model.Release.CommitBody), then the links its edits switched to HTTPS
// (httpsLine); empty where nothing is.
func chainBody(edits []model.Edit, directory string) string {
	var lines []string
	for _, edit := range slices.Backward(edits) {
		if edit.Directory == directory && edit.Kind == model.EditUpdate && edit.Release != nil {
			if body := edit.Release.CommitBody(); body != "" {
				lines = append(lines, body)
			}
			break
		}
	}
	if line := sourceLine(edits, directory); line != "" {
		lines = append(lines, line)
	}
	if line := httpsLine(edits, directory); line != "" {
		lines = append(lines, line)
	}
	// Wrapped as the commit rules ask: a source line runs past the
	// width (#404).
	return commitrules.Wrap(strings.Join(lines, "\n"))
}

// sourceLine says the move of a GitHub port's source a directory's newest
// update made, in place of a Portfile comment (the roadmap's D3):
// "Fetches release 2.5.0's mindforger_2.5.0_tarball.tgz, which carries
// the repository's Git submodules (deps/cmark-gfm), instead of a Git
// checkout."; empty where it made none. A later update, which finds the
// source moved already, makes none, so the first one's is said.
func sourceLine(edits []model.Edit, directory string) string {
	for _, edit := range slices.Backward(edits) {
		if edit.Directory == directory && edit.Source != nil {
			return edit.Source.Words()
		}
	}
	return ""
}

// httpsLine says the options whose plain-HTTP links a directory's edits
// switched to https, each once: "Switches homepage and master_sites to
// HTTPS."; empty where they switched none.
func httpsLine(edits []model.Edit, directory string) string {
	var options []string
	for _, edit := range edits {
		for _, link := range edit.HTTPS {
			if edit.Directory == directory && !slices.Contains(options, link.Option) {
				options = append(options, link.Option)
			}
		}
	}
	if len(options) == 0 {
		return ""
	}
	return "Switches " + prose.And(options) + " to HTTPS."
}

// standingSubject is the subject dockhand's edits of a directory give,
// while every line they wrote still stands in the final files: a person's
// changes beside them, as to the same Portfile, leave the update what the
// commit does. Once a line they wrote is gone, as when the person took the
// version back, it gives none.
func standingSubject(ctx context.Context, repo *git.Repository, final, directory string, edits []model.Edit) (string, error) {
	var mine []model.Edit
	for _, edit := range edits {
		if edit.Directory == directory {
			mine = append(mine, edit)
		}
	}
	if directory == "" || len(mine) == 0 {
		return "", nil
	}
	first, last := map[string]model.ObjectID{}, map[string]model.ObjectID{}
	var paths []string
	for _, edit := range mine {
		for _, file := range edit.Files {
			if _, seen := first[file.Path]; !seen {
				first[file.Path] = file.Before
				paths = append(paths, file.Path)
			}
			last[file.Path] = file.After
		}
	}
	finals, err := repo.FileBlobs(ctx, final, paths)
	if err != nil {
		return "", err
	}
	lines := func(blob model.ObjectID) (map[string]bool, error) {
		found := map[string]bool{}
		if blob == "" {
			return found, nil
		}
		data, err := repo.ReadBlob(ctx, string(blob))
		for _, line := range strings.Split(string(data), "\n") {
			found[line] = true
		}
		return found, err
	}
	for _, path := range paths {
		before, err := lines(first[path])
		if err != nil {
			return "", err
		}
		written, err := lines(last[path])
		if err != nil {
			return "", err
		}
		now, err := lines(model.ObjectID(finals[path]))
		if err != nil {
			return "", err
		}
		for line := range written {
			if !before[line] && !now[line] {
				return "", nil
			}
		}
	}
	return chainSubject(mine), nil
}

// treeFile is a file's blob and mode in a tree.
type treeFile struct {
	blob model.ObjectID
	mode string
}

// plainFileMode is Git's mode for a plain file.
const plainFileMode = "100644"

// filesWithModes are paths' blobs and modes in tree; a path it lacks is absent.
func filesWithModes(ctx context.Context, repo *git.Repository, tree string, paths []string) (map[string]treeFile, error) {
	files := map[string]treeFile{}
	for _, path := range paths {
		file, _, err := repo.File(ctx, tree, path)
		if err != nil {
			return nil, err
		}
		if file.Exists {
			files[path] = treeFile{blob: model.ObjectID(file.Blob), mode: fmt.Sprintf("%o", file.Mode)}
		}
	}
	return files, nil
}

// createdPort is the subject of a port this branch's create wrote, where
// its directory is one create recorded writing and its Portfile isn't in
// the base: a new port, whoever has edited it since.
func createdPort(ctx context.Context, repo *git.Repository, baseTree, directory string, edits []model.Edit) (string, bool, error) {
	i := slices.IndexFunc(edits, func(edit model.Edit) bool { return edit.Kind == model.EditCreate && edit.Directory == directory })
	if i < 0 {
		return "", false, nil
	}
	file, _, err := repo.File(ctx, baseTree, directory+"/Portfile")
	if err != nil || file.Exists {
		return "", false, err
	}
	return edits[i].Subject, true, nil
}

func fromEdits(ctx context.Context, repo *git.Repository, baseTree, final, directory string, paths []string, edits []model.Edit) (bool, string, error) {
	var mine []model.Edit
	for _, edit := range edits {
		if edit.Directory == directory {
			mine = append(mine, edit)
		}
	}
	if directory == "" || len(mine) == 0 {
		return false, "", nil
	}
	var touched []string
	for _, edit := range mine {
		for _, file := range edit.Files {
			if !slices.Contains(touched, file.Path) {
				touched = append(touched, file.Path)
			}
		}
	}
	for _, path := range paths {
		if !slices.Contains(touched, path) {
			return false, "", nil
		}
	}
	// The chain carries each file's mode with its blob, so a person's
	// change of a mode breaks it as a change of content does (#194). A
	// file an edit from before modes were kept wrote keeps the mode it
	// had, or a plain file's where it had none.
	state, err := filesWithModes(ctx, repo, baseTree, touched)
	if err != nil {
		return false, "", err
	}
	for _, edit := range mine {
		for _, file := range edit.Files {
			if was := state[file.Path]; was.blob != file.Before || file.BeforeMode != "" && was.mode != file.BeforeMode {
				return false, "", nil
			}
		}
		for _, file := range edit.Files {
			if file.After == "" {
				delete(state, file.Path)
				continue
			}
			mode := file.AfterMode
			if mode == "" {
				if mode = state[file.Path].mode; mode == "" {
					mode = plainFileMode
				}
			}
			state[file.Path] = treeFile{blob: file.After, mode: mode}
		}
	}
	head, err := filesWithModes(ctx, repo, final, touched)
	if err != nil {
		return false, "", err
	}
	for _, path := range touched {
		if state[path] != head[path] {
			return false, "", nil
		}
	}
	subject := chainSubject(mine)
	return true, subject, nil
}

// groupAuthor is who a proposed commit is attributed to: the person, for
// edits not yet committed; the author of the commits it combines, when
// there is one; or the one chosen. An empty name means a choice is needed.
func groupAuthor(group TidyGroup, person, chosen git.Signature) (git.Signature, error) {
	authors := authorsOf(group.Combines)
	switch {
	case len(authors) == 0:
		return person, nil
	case len(authors) == 1:
		last := group.Combines[len(group.Combines)-1].Author
		for _, commit := range group.Combines {
			if commit.Author.When.After(last.When) {
				last.When = commit.Author.When
			}
		}
		return last, nil
	case chosen.Name != "":
		return chosen, nil
	}
	return git.Signature{}, nil
}

func authorsOf(commits []git.HistoryCommit) []string {
	var authors []string
	for _, commit := range commits {
		name := commit.Author.Name + " <" + commit.Author.Email + ">"
		if !slices.Contains(authors, name) {
			authors = append(authors, name)
		}
	}
	return authors
}

func parseAuthor(value string, when time.Time) (git.Signature, error) {
	if value == "" {
		return git.Signature{}, nil
	}
	name, rest, ok := strings.Cut(value, "<")
	email, _, closed := strings.Cut(rest, ">")
	if !ok || !closed || strings.TrimSpace(name) == "" || !strings.Contains(email, "@") {
		return git.Signature{}, fmt.Errorf("--author %q should be \"Name <email>\"", value)
	}
	return git.Signature{Name: strings.TrimSpace(name), Email: strings.TrimSpace(email), When: when}, nil
}

// ruleCommits are a branch's commits as the commit rules read them, each
// with the ports its directories define at base or at head, as each
// one's index names them, so a subject may name the subport it changes
// or adds.
func (e *Engine) ruleCommits(ctx context.Context, base, head model.Source, history []git.HistoryCommit) []commitrules.Commit {
	return e.commitsDefining(ctx, base, &head, history)
}

// commitsDefining is ruleCommits, with the ports head defines where head
// is given; where it isn't, as a text-only review evaluates nothing of
// the head, a commit that changes a port directory isn't judged by the
// port its subject names, which a subport only the head defines would
// misfire (#162).
func (e *Engine) commitsDefining(ctx context.Context, base model.Source, head *model.Source, history []git.HistoryCommit) []commitrules.Commit {
	var directories []string
	for _, commit := range history {
		for _, directory := range macports.ScopeOf(commit.Paths).Ports {
			if !slices.Contains(directories, directory) {
				directories = append(directories, directory)
			}
		}
	}
	// A port the branch adds, as a subport, is one its subject may name
	// (I21): terraform-1.17's commit adding it names its port. The base is
	// MacPorts' tree (#162).
	defined := e.portsDefined(workspace.MacPorts(ctx), base, directories)
	var headDefined map[string][]string
	if head != nil {
		headDefined = e.portsDefined(ctx, *head, directories)
	}
	for directory, names := range headDefined {
		for _, name := range names {
			if !slices.Contains(defined[directory], name) {
				if defined == nil {
					defined = map[string][]string{}
				}
				defined[directory] = append(defined[directory], name)
			}
		}
	}
	var commits []commitrules.Commit
	for _, commit := range history {
		scope := macports.ScopeOf(commit.Paths)
		var names []string
		for _, directory := range scope.Ports {
			names = append(names, defined[directory]...)
		}
		commits = append(commits, commitrules.Commit{ID: commit.ID, Message: commit.Message, Merge: commit.Merge(), Ports: scope.PortNames(), Defined: names, Unread: head == nil && len(scope.Ports) > 0})
	}
	return commits
}

// portfileFindings applies the content rules to the Portfiles a branch
// changes, ordering versions as MacPorts' vercmp does (versionOrder),
// restated's and path-style's rules evaluating them.
func (e *Engine) portfileFindings(ctx context.Context, repo *git.Repository, before, after string, changed []string) ([]commitrules.Finding, error) {
	portfiles, err := portfileTexts(ctx, repo, before, after, changed)
	if err != nil {
		return nil, err
	}
	findings := commitrules.CheckPortfiles(portfiles, e.versionOrder(ctx))
	findings = append(findings, commitrules.CheckNotices(portfiles)...)
	findings = append(findings, commitrules.CheckDependencies(portfiles, e.providers(ctx, after))...)
	return append(findings, commitrules.CheckRestated(portfiles, e.evaluateText(ctx, repo, after))...), nil
}

// textFindings are the content rules that read a change's Portfiles as
// text alone, evaluating none: a text-only review's (#162). Restated
// values and path-style dependencies, which evaluate, are left out.
func (e *Engine) textFindings(ctx context.Context, repo *git.Repository, before, after string, changed []string) ([]commitrules.Finding, error) {
	portfiles, err := portfileTexts(ctx, repo, before, after, changed)
	if err != nil {
		return nil, err
	}
	return append(commitrules.CheckPortfiles(portfiles, e.versionOrder(ctx)), commitrules.CheckNotices(portfiles)...), nil
}

// portfileTexts are the Portfiles a change makes, each before and after,
// with the files it adds under the port's files/.
func portfileTexts(ctx context.Context, repo *git.Repository, before, after string, changed []string) ([]commitrules.Portfile, error) {
	// A moved port's Portfile is weighed against the base's at the
	// directory it moved from, and its removal there is no finding.
	scope, err := placedScope(ctx, repo, before, after, changed)
	if err != nil {
		return nil, err
	}
	var portfiles []commitrules.Portfile
	for _, path := range changed {
		if !strings.HasSuffix(path, "/Portfile") {
			continue
		}
		directory := strings.TrimSuffix(path, "/Portfile")
		// A rename's stub is a Portfile of its own, weighed as one.
		if slices.ContainsFunc(scope.Moved, func(m macports.Move) bool { return m.From == directory && !m.Stub }) {
			continue
		}
		from := scope.MovedFrom(directory)
		_, old, err := repo.File(ctx, before, from+"/Portfile")
		if err != nil {
			continue
		}
		_, current, err := repo.File(ctx, after, path)
		if err != nil {
			continue
		}
		// The files the change adds under the port's files/, for the
		// notice of one nothing names.
		var added []string
		files := strings.TrimSuffix(path, "Portfile") + "files/"
		for _, other := range changed {
			if name, ok := strings.CutPrefix(other, files); ok {
				if state, _, err := repo.File(ctx, before, from+"/files/"+name); err == nil && !state.Exists {
					if now, _, err := repo.File(ctx, after, other); err == nil && now.Exists {
						added = append(added, name)
					}
				}
			}
		}
		portfiles = append(portfiles, commitrules.Portfile{Path: path, Before: string(old), After: string(current), Files: added})
	}
	return portfiles, nil
}

// evaluateText evaluates a text of a Portfile in tree, as the tree with
// that file replaced, for the restated rule's alternative: the main port
// as MacPorts reads it on this Mac; nil where ports can't be read.
func (e *Engine) evaluateText(ctx context.Context, repo *git.Repository, tree string) commitrules.Evaluate {
	reader, err := e.portReader()
	if err != nil {
		return nil
	}
	return func(file string, text []byte) (macports.PortInfo, bool) {
		state, current, err := repo.File(ctx, tree, file)
		if err != nil || !state.Exists {
			return macports.PortInfo{}, false
		}
		edited := tree
		if string(current) != string(text) {
			if edited, err = repo.EditTree(ctx, tree, []git.FileEdit{{Path: file, Before: state, After: text, Mode: state.Mode}}); err != nil {
				return macports.PortInfo{}, false
			}
		}
		infos, err := reader.Ports(ctx, model.Source{Tree: model.ObjectID(edited)}, path.Dir(file), model.Environment{}, nil)
		if err != nil || len(infos) == 0 {
			return macports.PortInfo{}, false
		}
		return infos[0], true
	}
}

// otherProviders are the ports, beside a port's -devel sibling, the review
// survey found able to satisfy a dependency on it (§5).
var otherProviders = map[string][]string{"pkgconfig": {"pkgconf"}}

// providers are, for the path-style rule, the ports in tree that can
// satisfy a dependency on a port: its -devel sibling and the survey's
// others, each kept where MacPorts evaluates its conflicts as naming the
// port, as one installing the same files does; with the path-style spec
// the tree writes most for it (treeSpec); nil where ports can't be read.
// Each port is asked once.
func (e *Engine) providers(ctx context.Context, tree string) commitrules.Providers {
	reader, err := e.portReader()
	if err != nil {
		return nil
	}
	type answer struct {
		others []string
		spec   string
	}
	asked := map[string]answer{}
	return func(port string) ([]string, string) {
		if found, ok := asked[port]; ok {
			return found.others, found.spec
		}
		spec := e.treeSpec(ctx, tree, port)
		if spec == "" {
			asked[port] = answer{}
			return nil, ""
		}
		var found []string
		for _, candidate := range append([]string{port + "-devel"}, otherProviders[port]...) {
			directory, err := e.findDirectory(ctx, tree, candidate)
			if err != nil {
				continue
			}
			infos, err := reader.Ports(ctx, model.Source{Tree: model.ObjectID(tree)}, directory, model.Environment{}, nil)
			if err != nil {
				continue
			}
			for _, info := range infos {
				if info.Name == candidate && slices.Contains(strings.Fields(info.Options["conflicts"]), port) {
					found = append(found, candidate)
				}
			}
		}
		asked[port] = answer{found, spec}
		return found, spec
	}
}

// treeSpec is the path-style dependency on a port the tree's Portfiles
// write most, read from up to 20 of them; empty where none writes one.
func (e *Engine) treeSpec(ctx context.Context, tree, port string) string {
	quoted := regexp.QuoteMeta(port)
	paths, err := e.Repo.GrepTree(ctx, tree, `path:[^[:space:]]+:`+quoted+`([[:space:]]|$)`, "*/*/Portfile")
	if err != nil || len(paths) == 0 {
		return ""
	}
	files, err := e.Repo.ReadFiles(ctx, tree, paths[:min(len(paths), 20)])
	if err != nil {
		return ""
	}
	spec := regexp.MustCompile(`path:\S+:` + quoted + `(?:\s|$)`)
	counts := map[string]int{}
	for _, data := range files {
		for _, found := range spec.FindAllString(string(data), -1) {
			counts[strings.TrimSpace(found)]++
		}
	}
	most := ""
	for found, n := range counts {
		if n > counts[most] || n == counts[most] && found < most {
			most = found
		}
	}
	return most
}

// versionOrder orders versions with MacPorts' own vercmp, for the commit
// rules; nil where the evaluator can't be had, which leaves the order
// unchecked.
func (e *Engine) versionOrder(ctx context.Context) commitrules.Order {
	reader, err := e.selectionReader()
	if err != nil {
		return nil
	}
	return func(a, b string) (int, bool) {
		order, err := reader.CompareVersions(ctx, a, b)
		return order, err == nil
	}
}

// TidyResult is what applying a plan did.
type TidyResult struct {
	Checkpoint model.Checkpoint
	Commits    []string
	// Kept is how many of the leading commits are the branch's own, as
	// they were, since tidy wouldn't change them.
	Kept int
	// Narrowed are the directories a worktree dockhand made was narrowed
	// to leave out again, once nothing of the branch's is in them.
	Narrowed []string
}

// OlderBuilds are the builds the branch's commits name in Generated-By
// other than this one: a commit tidy leaves as it is keeps its line, and
// one it writes names this build.
func (p TidyPlan) OlderBuilds() []string {
	var messages []string
	for _, commit := range p.History {
		messages = append(messages, commit.Message)
	}
	return commitmsg.OtherBuilds(messages)
}

// ModifiedBuild reports whether the plan's commits name, in Generated-By,
// a dockhand built from uncommitted source, which nobody else can find.
func (p TidyPlan) ModifiedBuild() bool {
	return slices.ContainsFunc(p.Groups, func(group TidyGroup) bool { return commitmsg.ModifiedBuild(group.Message) })
}

// ErrStalePlan reports a plan whose branch or files changed since it was
// made.
var ErrStalePlan = errors.New("the branch changed since this plan was made")

// ApplyTidy writes the plan's commits and moves the branch to them, after
// saving a checkpoint of the old history. The final tree is the working
// files as they were planned, so every file stays as it is; the index is
// reset to the new head.
func (e *Engine) ApplyTidy(ctx context.Context, plan TidyPlan) (TidyResult, error) {
	if plan.Keep || len(plan.Series()) == 0 {
		return TidyResult{}, errors.New("the plan changes nothing")
	}
	if blocking := plan.Blocking(); len(blocking) > 0 {
		return TidyResult{}, fmt.Errorf("the plan can't be applied yet: %s", strings.Join(blocking, "; "))
	}
	// Nothing commits past an action the branch's request refused, whoever
	// is there: the commit is where every path to a check goes through
	// (#195, "Readiness").
	if err := e.refusedGate(ctx, plan.Branch); err != nil {
		return TidyResult{}, err
	}
	var result TidyResult
	err := e.history().With(ctx, plan.Branch, func(ctx context.Context) error {
		var err error
		result, err = e.applyTidy(ctx, plan)
		return err
	})
	return result, err
}

// applyTidy makes a tidy's commits and moves the branch to them, holding
// the branch's history lock (withHistory).
func (e *Engine) applyTidy(ctx context.Context, plan TidyPlan) (TidyResult, error) {
	// The branch's unwritten edits are settled first, under the lock this
	// holds: one whose files changed since stops the tidy, but a person's
	// at a terminal, which commits them as theirs and removes the edit.
	settler := SettlerOther
	if plan.Attended {
		settler = SettlerTidyAttended
	}
	settled, err := e.settleUnwritten(ctx, plan.Branch, SettlerFor(settler))
	if err != nil {
		return TidyResult{}, err
	}
	result, err := e.commitTidy(ctx, plan)
	if err != nil {
		return result, err
	}
	for _, done := range settled {
		if done.Settling.Action == SettleTheirs {
			if err := e.Store.Update(ctx, e.Repository, func(tx store.Tx) error { return tx.RemoveUnwritten(done.Edit.ID) }); err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

// commitTidy makes the plan's commits, its branch's edits settled.
func (e *Engine) commitTidy(ctx context.Context, plan TidyPlan) (TidyResult, error) {
	worktree, err := e.worktree(ctx, plan.Branch)
	if err != nil {
		return TidyResult{}, err
	}
	head, final, err := worktree.WorkingTree(ctx)
	if err != nil {
		return TidyResult{}, err
	}
	trees, err := worktree.CommitTrees(ctx, []string{plan.Base})
	if err != nil {
		return TidyResult{}, err
	}
	files, err := tidyWorkingFiles(ctx, worktree, trees[plan.Base], final, plan.Attended)
	if err != nil {
		return TidyResult{}, err
	}
	final = files.final
	current, err := e.Branch(ctx, plan.Branch.ID)
	if err != nil {
		return TidyResult{}, err
	}
	if head != plan.Head || final != plan.Final || string(current.Base) != plan.Base {
		return TidyResult{}, fmt.Errorf("%w; run dockhand tidy again", ErrStalePlan)
	}
	index, err := worktree.IndexTree(ctx)
	if err != nil {
		return TidyResult{}, err
	}
	if index != plan.Index {
		return TidyResult{}, fmt.Errorf("%w: something was staged since the plan was made; run dockhand tidy again", ErrStalePlan)
	}
	committer, err := worktree.Author(ctx)
	if err != nil {
		return TidyResult{}, err
	}
	committer.When = e.now()
	// The index is kept, reachable, before anything moves: it can hold
	// staged content neither the old head nor the working files have.
	keptIndex, err := worktree.WriteCommit(ctx, git.Commit{Tree: index, Parents: []string{plan.Head}, Message: "dockhand: the index before tidy\n", Author: committer, Committer: committer})
	if err != nil {
		return TidyResult{}, err
	}
	parent, tree := plan.Base, trees[plan.Base]
	// A branch whose commits stand, with only tidy's own commits after
	// them, as a declaration, keeps them all.
	if len(plan.Groups) == 0 {
		parent, tree = plan.Head, plan.Final
	}
	var result TidyResult
	// A commit the branch has already, at the same place, from the same
	// parent, with the same tree, author, and message (commitmsg.Unchanged),
	// stays as it is: written again, it has another committer time, so a
	// re-submit replaced the pull request's history rather than adding a
	// commit to it (#35044, adding py-flatbuffers, finding 3). Once one is
	// made anew, the rest are, their parents being new.
	keeping := true
	for i, group := range plan.Groups {
		if tree, err = worktree.ComposeTree(ctx, tree, cmp.Or(group.From, plan.Final), group.Paths); err != nil {
			return TidyResult{}, err
		}
		if keeping && i < len(plan.History) && unchangedCommit(plan.History[i], parent, tree, group) {
			parent = plan.History[i].ID
			result.Commits = append(result.Commits, parent)
			result.Kept++
			continue
		}
		keeping = false
		if parent, err = worktree.WriteCommit(ctx, git.Commit{Tree: tree, Parents: []string{parent}, Message: group.Message, Author: group.Author, Committer: committer}); err != nil {
			return TidyResult{}, err
		}
		result.Commits = append(result.Commits, parent)
	}
	if tree != plan.Final {
		return TidyResult{}, fmt.Errorf("engine: the tidied commits end at tree %s, not the working files' %s; nothing was changed", tree, plan.Final)
	}
	if declare := plan.Declare; declare != nil {
		if parent, err = worktree.WriteCommit(ctx, git.Commit{Tree: plan.Declared, Parents: []string{parent}, Message: declare.Message, Author: declare.Author, Committer: committer}); err != nil {
			return TidyResult{}, err
		}
		result.Commits = append(result.Commits, parent)
	}
	if restyle := plan.Restyle; restyle != nil {
		if parent, err = worktree.WriteCommit(ctx, git.Commit{Tree: plan.Restyled, Parents: []string{parent}, Message: restyle.Message, Author: restyle.Author, Committer: committer}); err != nil {
			return TidyResult{}, err
		}
		result.Commits = append(result.Commits, parent)
	}
	if pathStyle := plan.PathStyle; pathStyle != nil {
		if parent, err = worktree.WriteCommit(ctx, git.Commit{Tree: plan.PathStyled, Parents: []string{parent}, Message: pathStyle.Message, Author: pathStyle.Author, Committer: committer}); err != nil {
			return TidyResult{}, err
		}
		result.Commits = append(result.Commits, parent)
	}

	// The checkpoint is recorded before the branch moves, the refs move
	// together, and the checkpoint is settled after.
	checkpoint := model.Checkpoint{Kind: model.CheckpointTidy, Branch: plan.Branch.ID, Before: model.ObjectID(plan.Head), After: model.ObjectID(parent),
		BaseBefore: model.ObjectID(plan.Base), BaseAfter: model.ObjectID(plan.Base), Index: model.ObjectID(index), At: e.now()}
	err = e.history().Make(ctx, &checkpoint, history.Change{Failpoint: "tidy.prepared", Made: "the commits are made",
		Move: func(ctx context.Context) error {
			if err := worktree.UpdateRefs(ctx, []git.RefChange{
				{Name: checkpoint.Ref(), Desired: git.RefValue{Exists: true, Object: plan.Head}},
				{Name: checkpoint.IndexRef(), Desired: git.RefValue{Exists: true, Object: keptIndex}},
				{Name: "refs/heads/" + plan.Branch.Name, Expected: git.RefValue{Exists: true, Object: plan.Head}, Desired: git.RefValue{Exists: true, Object: parent}},
			}); err != nil {
				// An update whose outcome is unknown is read back: the
				// branch at the tidied commit is the change made, which was
				// recorded as abandoned and left the index stale (#207).
				if errors.Is(err, git.ErrRefUpdateUncertain) {
					if moved, readErr := worktree.ReadRef(ctx, "refs/heads/"+plan.Branch.Name); readErr == nil && moved.Exists && moved.Object == parent {
						return nil
					}
				}
				if taken := history.TakenName(checkpoint, err); taken != nil {
					return taken
				}
				return fmt.Errorf("%w; nothing was changed: %w", ErrStalePlan, err)
			}
			return nil
		},
		After: func(ctx context.Context) (string, error) {
			if err := worktree.ResetIndex(ctx); err != nil {
				return "", fmt.Errorf("commits were created, but the staging area could not be reset: %w; run git reset to align it with the new commits", err)
			}
			// The lint fixes the commits made go into the working files,
			// which would otherwise read as undoing them.
			if err := worktree.ApplyToWorkingFiles(ctx, files.fixed); err != nil {
				return "", fmt.Errorf("commits were created, but the lint fixes couldn't be written into the working files: %w; git checkout -- %s takes them from the commits", err, strings.Join(fixedPaths(files.fixed), " "))
			}
			if err := worktree.ApplyToWorkingFiles(ctx, plan.declared); err != nil {
				return "", fmt.Errorf("commits were created, but the declared dependencies couldn't be written into the working files: %w; git checkout -- %s takes them from the commits", err, strings.Join(fixedPaths(plan.declared), " "))
			}
			if err := worktree.ApplyToWorkingFiles(ctx, plan.restyled); err != nil {
				return "", fmt.Errorf("commits were created, but the restyled Portfiles couldn't be written into the working files: %w; git checkout -- %s takes them from the commits", err, strings.Join(fixedPaths(plan.restyled), " "))
			}
			if err := worktree.ApplyToWorkingFiles(ctx, plan.pathStyled); err != nil {
				return "", fmt.Errorf("commits were created, but the path-style dependencies couldn't be written into the working files: %w; git checkout -- %s takes them from the commits", err, strings.Join(fixedPaths(plan.pathStyled), " "))
			}
			// A narrowing that fails leaves the worktree as wide as it was.
			if narrowed, err := e.narrow(ctx, worktree, plan.Branch, plan.Base, plan.Final); err == nil {
				result.Narrowed = narrowed
			}
			return fmt.Sprintf("tidied %s into %s (checkpoint %s)", prose.Plural(len(plan.History), "commit"), prose.Plural(len(result.Commits), "commit"), checkpoint.Name()), nil
		}})
	if checkpoint.State == model.CheckpointApplied {
		result.Checkpoint = checkpoint
		return result, err
	}
	return TidyResult{}, err
}

func fixedPaths(edits []git.FileEdit) []string {
	paths := make([]string, len(edits))
	for i, edit := range edits {
		paths[i] = edit.Path
	}
	return paths
}

// narrow leaves out of a worktree dockhand made the directories the branch
// doesn't change, once its work is committed: edit jq widened the ov
// branch's worktree with sysutils/jq for good (the ov run's finding 6). Its
// cone is _resources and the ports the branch changes, as start and
// checkOutAgain make it. A worktree the person made is theirs, as wide as
// they made it, and one that isn't sparse is whole; nothing's narrowed
// before the work is committed, when an edit may be under way.
func (e *Engine) narrow(ctx context.Context, worktree *git.Repository, branch model.Branch, base, final string) ([]string, error) {
	if !branch.Managed {
		return nil, nil
	}
	cone, err := worktree.SparseCone(ctx)
	if err != nil || len(cone) == 0 {
		return nil, err
	}
	trees, err := worktree.CommitTrees(ctx, []string{base})
	if err != nil {
		return nil, err
	}
	changed, err := worktree.ChangedPaths(ctx, trees[base], final)
	if err != nil {
		return nil, err
	}
	want := append([]string{macports.ResourcesDirectory}, macports.ScopeOf(changed).Ports...)
	// A cone entry holding a wanted directory, as a category a moved port
	// went into, narrows to it and isn't left out: tidy said "Removed
	// macports from the sparse checkout" and kept macports/dockhand (field
	// testing's move of dockhand to macports, 2026-10-29).
	var left []string
	for _, directory := range cone {
		if !slices.Contains(want, directory) && !slices.ContainsFunc(want, func(w string) bool { return strings.HasPrefix(w, directory+"/") }) {
			left = append(left, directory)
		}
	}
	if len(left) == 0 {
		return nil, nil
	}
	return left, worktree.NarrowSparse(ctx, want)
}

// unchangedCommit reports whether a branch's commit can stand for the one a
// group would write on parent with tree.
func unchangedCommit(had git.HistoryCommit, parent, tree string, group TidyGroup) bool {
	return len(had.Parents) == 1 && had.Parents[0] == parent && had.Tree == tree &&
		had.Author.Name == group.Author.Name && had.Author.Email == group.Author.Email && had.Author.When.Equal(group.Author.When) &&
		commitmsg.Unchanged(had.Message, group.Message)
}

// commitMessages are commits' messages, as commitmsg composes from them.
func commitMessages(commits []git.HistoryCommit) []string {
	messages := make([]string, len(commits))
	for i, commit := range commits {
		messages[i] = commit.Message
	}
	return messages
}
