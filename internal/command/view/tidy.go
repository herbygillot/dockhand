package view

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/macports/commitrules"
	"github.com/herbygillot/dockhand/internal/prose"
)

func DescribeWork(plan engine.TidyPlan) string {
	work := prose.Plural(len(plan.History), "commit")
	uncommitted := false
	for _, group := range plan.Groups {
		uncommitted = uncommitted || group.Working
	}
	switch {
	case uncommitted && len(plan.History) == 0:
		return "edits not yet committed"
	case uncommitted:
		return work + " and edits not yet committed"
	}
	return work
}

// writeTidyPlan lists a tidy plan's commits: as proposed, with what each
// combines, keeps, and notes; or, saved, what applying it writes, each
// commit's whole message as it may have been edited, with its author.
// What the commits themselves say, a body's lines and a trailer, goes to
// raw, standard output as it is; the plan's own words to out (#94).
func WriteTidyPlan(out, raw io.Writer, plan engine.TidyPlan, saved bool) {
	// --restyle's commits come last, after the series they restyle.
	groups := plan.Series()
	title := map[bool]string{false: "Proposed commit", true: "Commit to write"}[saved]
	if len(groups) > 1 {
		title = map[bool]string{false: "Proposed series", true: "Commits to write"}[saved]
	}
	fmt.Fprintf(out, "\n%s\n", title)
	for i, group := range groups {
		subject, body, _ := strings.Cut(strings.TrimSpace(group.Message), "\n")
		if !saved {
			// A proposal's first line is its subject, empty or not.
			subject = group.Subject()
		}
		if subject == "" {
			subject = "(needs a subject)"
		}
		fmt.Fprintf(out, "  %d  %s\n", i+1, subject)
		if len(group.Combines) > 0 && !saved {
			var subjects []string
			for _, commit := range group.Combines {
				subjects = append(subjects, strconv.Quote(commit.Subject()))
			}
			fmt.Fprintf(out, "       combines %s\n", strings.Join(subjects, ", "))
		}
		if group.Working {
			fmt.Fprintln(out, "       includes edits not yet committed")
		}
		if group.Created && !saved {
			fmt.Fprintln(out, "       new port from dockhand create, including your later edits")
		}
		fmt.Fprintf(out, "       files: %s\n", strings.Join(group.Paths, ", "))
		// Every line of the message's trailer paragraph is said, a
		// Co-authored-by: among them, and dockhand's own Generated-By as
		// what it adds: the curl fix's Co-authored-by: went unsaid, the
		// preview naming Closes: and See: alone (field testing's notes
		// from the curl fix, note 12).
		if !saved {
			keeps, adds := group.Trailers()
			// The trailer lines are the commit's own text, payload, written
			// raw (#94, Codex's read).
			for _, line := range keeps {
				fmt.Fprintf(raw, "       keeps: %s\n", line)
			}
			for _, line := range adds {
				fmt.Fprintf(raw, "       adds: %s\n", line)
			}
		}
		if group.Author.Name != "" && (saved || len(group.Combines) > 0) {
			fmt.Fprintf(out, "       author: %s <%s>\n", group.Author.Name, group.Author.Email)
		}
		// A proposal's body is said as well, the one its edits give it or
		// the commit's it keeps: field testing took a proposal with none
		// shown to have none, and wrote the update's "Updates from" line
		// by hand (hwatch, #417).
		if !saved {
			// Its trailers are said above, as what it keeps and adds.
			body = group.Body()
		}
		if body = strings.TrimSpace(body); body != "" {
			fmt.Fprintln(out, "       body:")
			for _, line := range strings.Split(body, "\n") {
				if strings.TrimSpace(line) == "" {
					fmt.Fprintln(raw)
					continue
				}
				// The person's own body, payload, written raw (#94).
				fmt.Fprintf(raw, "         %s\n", line)
			}
		}
		if !saved {
			for _, note := range group.Notes {
				fmt.Fprintf(out, "       · %s\n", note)
			}
		}
		for _, blocking := range group.Blocking {
			fmt.Fprintf(out, "       ✗ %s\n", blocking)
		}
	}
	for _, left := range plan.NotDeclared {
		fmt.Fprintf(out, "    Not declared: %s\n", left)
	}
	for _, left := range plan.NotRestyled {
		fmt.Fprintf(out, "    Not restyled: %s\n", left)
	}
	if builds := plan.OlderBuilds(); len(builds) > 0 && !saved {
		fmt.Fprintf(out, "    These commits name an older Dockhand build in Generated-By: %s. Commits left unchanged keep that value; rewritten commits name this build.\n", strings.Join(builds, ", "))
	}
	WriteFindings(out, plan)
	fmt.Fprintln(out)
}

// WriteBeforeBuilding says the Portfile findings submit would, which a
// check says before it builds.
func WriteBeforeBuilding(out io.Writer, findings []commitrules.Finding) {
	if len(findings) == 0 {
		return
	}
	fmt.Fprintln(out, "Before building:")
	for _, finding := range findings {
		fmt.Fprintf(out, "  %s\n", finding)
	}
	fmt.Fprintln(out, "  dockhand tidy fixes what it can; the rest are edits a reviewer would ask for, best made before the build.")
}

// WithPortfileFindings is a check's result with the Portfile findings it
// said before building.
func (c CheckJSON) WithPortfileFindings(findings []commitrules.Finding) CheckJSON {
	if len(findings) > 0 {
		c.PortfileFindings = findingsView(findings)
	}
	return c
}

func WriteFindings(out io.Writer, plan engine.TidyPlan) {
	writeUntracked(out, plan)
	if len(plan.Findings) == 0 {
		return
	}
	fmt.Fprintln(out, "Issues to resolve by hand in these files:")
	for _, finding := range plan.Findings {
		fmt.Fprintf(out, "  %s\n", finding)
	}
}

// writeUntracked says the untracked files a plan takes in and leaves out,
// and the lint fixes it makes.
func writeUntracked(out io.Writer, plan engine.TidyPlan) {
	if len(plan.Taken) > 0 {
		fmt.Fprintf(out, "Included untracked files named in patchfiles: %s\n", strings.Join(plan.Taken, ", "))
	}
	if len(plan.LeftOut) > 0 {
		fmt.Fprintf(out, "Excluded untracked files: %s. Use git add to include them.\n", strings.Join(plan.LeftOut, ", "))
	}
	for _, path := range plan.Ignored {
		fmt.Fprintf(out, "Excluded ignored file named in patchfiles: %s. Run git check-ignore -v %s to see the rule.\n", path, path)
	}
	for _, fixed := range plan.Fixed {
		fmt.Fprintf(out, "Fixes: %s\n", fixed)
	}
}

// modifiedBuildWarning says, for a tidy whose commits name a dockhand
// built from uncommitted source, how to name one anybody can find before
// they're submitted.
func ModifiedBuildWarning(plan engine.TidyPlan, checkpoint string) string {
	if !plan.ModifiedBuild() {
		return ""
	}
	return fmt.Sprintf("! This Dockhand build contains uncommitted source, so the Generated-By reference cannot be reproduced from a published commit. Before submitting, run dockhand undo %s, then run dockhand tidy with a build from a pushed commit.", checkpoint)
}
