# From a working change to its pull request

Use this page when the port's files are ready and you want to shape the commits,
understand what was checked, and publish or update a pull request. It also
explains the different meanings of a failed-build acceptance, an upstream
concern, and a draft.

The examples assume a tracked branch named `jq-update` in your ports checkout.
Substitute the name dockhand reports for your change. Run
`dockhand usage branches` if you need to find or adopt it, and `dockhand usage`
for initial setup, a fork remote, or a GitHub login. Every example uses `-b` so
it works from the main ports checkout as well as the branch's worktree.

## The deliberate path

```sh
dockhand status -b jq-update
dockhand diff -b jq-update
dockhand tidy -b jq-update --plan
dockhand tidy -b jq-update
dockhand check -b jq-update --head
dockhand submit -b jq-update --plan -v
dockhand submit -b jq-update
```

Read each result before taking the next step. Tidy prepares local commits. Check
builds the committed files in this example. Submit's preview explains what would
be pushed, where, as which account, with what evidence and description. The
final command pushes and opens or updates the pull request.

This sequence gives you separate places to inspect the files, history, build
results, and publication. Dockhand can also carry an update through the stages:
`dockhand ship jq` or `dockhand bump jq`. Read `dockhand usage unattended` for
the holds and resumption rules of that path.

## Shape the commits a reviewer will read

Tidy considers all the branch's changes, including uncommitted edits. By default
it proposes one commit per port directory; when dockhand made several successive
updates within one Portfile and the recorded edit chain still stands, it can
preserve a commit for each update. It uses the subjects its authoring commands
recorded or the messages in your existing commits.

```sh
dockhand tidy -b jq-update --plan
```

This shows the proposal without applying it. Read the grouping, subjects,
bodies, findings, and any explanation that a change needs your review. An
update's commit carries a body of its own: the version it updates from and, where
the release's page or tags are known, a link to it. A finding's
bracketed code can be explained with `dockhand explain <code>` using the code
printed in your output.

Tidy usually preserves the final files, but it also fixes deterministic lint
findings on lines your branch changes and, when run attended, adds a missing
final newline to a Portfile; it reports those fixes. Check makes the same
deterministic lint fixes before capturing files, but does not add a missing
final newline. Whole-file formatting is separate:
`tidy --restyle` makes up to two final commits of their own: `<port>:
whitespace`, for the Portfiles it can restyle whole, and `<port>: path-style
dependencies`, writing each `port:` dependency the tree writes path-style as
the tree does, `path:bin/pkg-config:pkgconfig` for pkgconfig, where the port
evaluates the same, depending on the same ports. Keep that choice out of a
change when you only want its functional edits.

Tidy also declares what the branch's passed check found its builds link and
not declare, `depends_lib-append port:libiconv`, written as the tree writes a
dependency on that port, in its own commit `<port>: declare libiconv` after the
branch's and before `--restyle`'s, with the check's evidence in its body. A
finding on a subport of a Portfile with several ports or on a variant build,
and libiconv where the port sets `rust.system_libiconv yes`, is left to you and
said under the plan's notes.

On a terminal, tidy lets you review the diff, rearrange groups, edit subjects,
and apply or cancel. For one commit with a message you supply:

```sh
dockhand tidy -b jq-update --squash --message "jq: update to 1.8.1"
```

Use a subject that describes your actual change, starting with the port it
changes, the ports separated by commas, or several subports in the bracket
form MacPorts' commit-message page allows, `kubectl-1.3[5-7]: update to
1.35.11, 1.36.7, 1.37.3`; submit refuses a pattern that names a port the commit
doesn't change, saying which. `--group "2 1+3"` means
proposed commit 2 first, then one commit combining 1 and 3. Numbers refer to the
current proposal, not Git commit IDs. If you combine work by different authors,
`--author "Name <email>"` supplies the attribution for the combined commit.

For a reviewable file you can inspect outside the terminal menu:

```sh
dockhand tidy -b jq-update --plan --out jq-plan.toml
# Review the TOML and edit the proposed messages if needed.
dockhand tidy --apply jq-plan.toml
```

The saved plan identifies the branch and binds its base, commits, and files.
Applying it refuses if those changed meanwhile; generate a new plan instead of
treating an old file as current. `--restyle` is not saved with this form: apply
the plan without it and run restyle separately if wanted.

Without a terminal, a plan containing only dockhand's own unambiguous edits can
apply without asking. Standalone `tidy --yes` explicitly applies the displayed
proposal, including a proposal involving hand edits. The implicit tidy stage in
a nonterminal `ship` or `submit` is more limited: their consent to proceed does
not approve an unseen hand-edit commit plan. Run tidy explicitly when that stage
asks for review.

Tidy keeps a checkpoint before changing history, and retains an existing commit
when there is nothing to rewrite about it. An existing pull request does not
change until you submit. `dockhand usage branches` explains `undo` and what it
restores.

## Know which files the evidence belongs to

A check builds files, not a commit message. A passing snapshot can therefore
cover the commits tidy makes if their files and required inputs still match.
Conversely, having a green check somewhere on the branch is insufficient if you
edited files afterward, changed an environment, or left a required target
unbuilt.

In the recipe above, `--head` makes the choice unambiguous: check the committed
tip. For checking work before committing, read `dockhand usage checks`; captures
of working files, the index, and untracked files have different uses.

A narrowed check adds evidence for the targets and environments it actually
built. It does not erase the need to check the other changed targets. Submission
combines applicable results for the same files: every build those checks made,
a port's variant builds beside its default build, each a row of Tested on
naming the check behind each cell; a variant build beside the default build is
required nowhere and shows where it ran. The newest result of a build in an
environment stands, so a check that fails a build an earlier check passed
replaces the pass. Submission evaluates the required
environments: those the newest check covering every changed port was asked to
build on with `--on` or `--build`, or, where it named none, its own and
`build.default`'s. The preview names missing, outdated, or failed results instead of
assuming a narrowed pass covers the whole change. Build-environment identity and
fetched Git commits can also make an earlier result no longer stand. Recheck
when the output asks for it; reuse can spare the builds whose inputs remain
unchanged.

`ship` binds the commit it prepared to the check it carries through to
submission. If that branch moves while the check runs, it stops rather than
publishing a different commit. A standalone `submit --plan` is a preview of the
state it reads; a later `submit` constructs its plan again. It is not a saved
authorization token or a promise to publish files you subsequently changed.

## Read the publication preview

```sh
dockhand submit -b jq-update --plan -v
```

Check four things in its output:

1. **Destination:** the branch, commits, fork, GitHub account, and existing pull
   request if any. Where several remotes could be the destination, choose one
   with `--remote <remote-name>`.
2. **Evidence:** what built, where, with what test policy, and anything still
   missing or accepted, with the variant builds that answer the template's
   variants item, from any check of the files. A local pass and MacPorts' later pull request CI are
   separate observations. A build a shell entered before it finished isn't
   evidence.
3. **Review findings:** commit rules, what upstream changed, other pull
   requests, and concerns a passing build cannot settle. `!` marks what wants
   your look, a line that would hold an unattended submission says `held`,
   and a line for your information carries no mark. A concern with a standing
   acceptance is listed as accepted with its reason; a finding named by
   `holds.allow` is listed as `allowed by holds.allow`. Neither counts among
   findings that hold serve or `ship --yes`. The plan's JSON reports an accepted
   finding with `hold: false` and its reason in `accepted`; a `holds.allow`
   finding has `hold: false` and `allowed: true`. For a Rust port, the
   Upstream list names the native libraries the crates Cargo.lock pins link,
   leaving out the -sys crates the check didn't compile, said once as `the
   check compiled none of libgit2-sys, libsqlite3-sys, which Cargo.lock pins
   for features or targets this build doesn't use`; before any check, the
   crates a default build on macOS can't reach are set apart, `pinned for
   features or targets the port's build on macOS doesn't take`. Beside the
   hold on a library linked and not declared, a `Notice` names a library
   declared in `depends_lib` that nothing the build installed links.
4. **Title and description:** what a reviewer will actually receive, including
   limitations. `-v` shows the full proposed description where the ordinary
   preview shortens it.

A preview can read upstream information and fetch archives to assess the change.
It does not make the proposed commits, push, or publish a pull request. If your
edits are uncommitted, `submit --plan` first shows the tidy proposal and stops
there. Commit the chosen plan, then preview submission again to see the actual
destination and description.

Ordinary `submit` also offers to make the tidy commits first where it encounters
uncommitted work. To publish the existing committed tip and deliberately leave
local edits out, use `submit --head`; the preview lists what is left out. This
is useful when a later experiment is in the worktree and should not enter the
pull request.

## Publish, and say what you personally tested

```sh
dockhand submit -b jq-update
```

At a terminal, submit offers a description preview or edit and asks for the
final submission. Without a terminal, `--yes` is required. A direct submission
shows concerns for you to weigh; the automatic path used by bump and serve holds
on those concerns. One exception applies to `submit --no-check`: a hold whose
rule states that the build fails, `patch-rejected` or `cargo-lock-stale`, refuses
the submission until you decide the hold or allow its rule with `holds.allow`.
`cargo-lock-stale` applies while Cargo's build keeps `--frozen` or `--locked`;
unknown build arguments retain the cargo PortGroup's `--frozen` assumption.
When the Portfile explicitly drops both flags, the finding is quiet; `--offline`
alone still allows Cargo to update the lock. A missing `worksrcpath` directory
remains a review concern because the Portfile may use it conditionally.
The `--plan` preview names the hold and both ways to let it go. A hold that asks
for judgment, such as a changed license or a patch that applies only with fuzz,
still lets your own submit proceed. A source that moved after its check does not:
where a GitHub tag (`tag-moved`) or a `git.branch` (`source-moved`) names another
commit now than when the check built the port, the check built a source the
pull request would no longer ship, so its checksums and its tested-on table
would be wrong. Submit refuses, with or without `--yes`, and names the ways on:
a new check, after `dockhand checksums <port>` for a tag's archive, or, where
you know the move is harmless, `dockhand decide tag-moved -p <port> --because
"…"` (or `source-moved`), which answers for those two commits. `holds.allow` does not let a moved source go. Structural
blocks, such as missing required evidence, someone else's intervening push, or
an explicit waiting decision, still need resolving.

The command pushes your committed branch to the selected fork and opens a pull
request against `macports/macports-ports`, or updates the pull request already
associated with it. It does not merge it. When a rewritten history needs
publishing, the push is conditional on the remote branch still being where
dockhand observed it, so someone else's newer push is not overwritten.

Just before it pushes, every submission fetches master: `submit`, `ship`,
and serve's alike. Where master changed a port directory the branch changes
since the branch's base, nothing is pushed and no pull request is opened or
updated. If master has the same files there as the branch, the changes are
already on master, as another person's commit of the same update leaves it:

```text
jq-update's changes are already on master 4e1f0a2. This run started no check and submitted nothing.
```

If master changed them another way, review the rebase before continuing:

```text
master changed textproc/jq since this branch's base (9b3c5d1 → 4e1f0a2). This run started no check and submitted nothing. Review dockhand rebase -b jq-update --plan before continuing.
```

`ship` of a branch already prepared, `--to check` included, fetches master the
same way before it queues a check, so it builds nothing for changes already on
master. Where master changes during a check that `ship` ran, the middle sentence
is "The check ran; nothing was pushed or submitted." A change master made only
in other directories stops nothing.

Use `--note` for context the generated evidence cannot express:

```sh
dockhand submit -b jq-update \
  --note "Tested the command against our existing query corpus."
```

The note stays with the branch for later submissions. A new `--note` replaces
it; `--no-note` removes it. An empty `--note` is refused. `--title` explicitly
sets the title, including an existing pull request's title. Without it, the title is the commits': one
commit's subject; for one port, the subject of its commit that names the
version the branch moves it to, else its first; for an update beside the
rebuilds it causes, the update's; and for commits that each update one port
to the same version, `ace, tao: update to 8.0.8`. Any other branch of several
ports needs `--title`. An existing pull request keeps a title you edited on
GitHub, and an adopted one keeps its author's; a title that is still the one
Dockhand took from the commits it last pushed follows the commits, and the
plan says so ("retitles #36310 to 'croc: update to 11.6.2'"). The branch
keeps its name.

`--tested-binaries` and `--tested-variants` state that you made the
corresponding manual checks; do not infer them from an install alone. They
are kept with the branch, as `--note` is, so a later `submit`, `ship`, or
`bump` of it says them without being told again; `ship --to commit` or
`--to check` keeps them for the submit that follows. A statement is about
the files you made it for, each port directory the branch changes: any change
under one, a comment in the Portfile included, or a new port joining the
branch, unticks it, and the plan says your statement was about an earlier
state of the files and names the flag that says it again; on a terminal,
submit asks again. A new commit message, a squash or a rebase that leaves those
directories as they were, or a new title or note keeps it. The statement isn't
lost: it stands again if the files return to what it was about.
`--tested-binaries=false` or `--tested-variants=false` withdraws it. A passing
variant build of a changed port answers the variants item from what was built:
`check --variants each`, or chosen variants, in any finished check of the same
files; the item's note names each build and its check, `(Dockhand built curl
with +gnutls +sectrust and with +ssl +sectrust added to the default variants, in
check-772 and check-773)`. A variant build that failed and stands leaves the
item unticked and the note says which failed. The generated Tested on section describes recorded environments and
outcomes and gives the check/provider references a reviewer can follow. Where
a check reused an earlier check's builds over a change that builds nothing
differently, a sentence under the table says what changed since: `check-767
reused check-766's builds (commit 3f2a1c9): since then only omnidiff's
maintainers changed, which builds nothing differently, and lint ran again on
this Portfile`. A reviewer cannot read logs stored on your Mac, so keep the
explanation of any accepted failure useful in the description or note.

Descriptions edited on GitHub are preserved where they are no longer dockhand's
unchanged text. Subsequent submissions refresh the sections dockhand still owns.
`--rewrite-description` explicitly replaces the full description with dockhand's
version, preserving your stored note; inspect that preview before choosing it.
For someone else's adopted pull request, their description stays theirs.
Just before it updates the title or description, submit reads both once more;
where either changed on GitHub during the submission, it leaves them as they
are, says which changed, and the next `dockhand submit` plans against the new
text.

Before its first push, submit records what it sets out to do: the commit, the
fork's branch and the pull request, the title and description it writes, and
each step it still owes, in order. Each step comes off that record when its
result is recorded. If the command ends during publication, or a step fails,
`dockhand status -b jq-update` shows the submission as unfinished, with what is
still owed, and its next step is `dockhand submit`. That submit first reads the
fork and GitHub to see what each owed step left: a push that landed, a pull
request GitHub opened whose reply was lost, a description GitHub took. It
records what it finds, then plans as usual. It writes nothing to GitHub until a
read shows a step isn't done. What you asked of the earlier submit for the same
commit stands: a `--ready` still owed, and your answer about the reviewers.
The plan says what the earlier submit did and what it carries, and where the
pull request was found open rather than opened by dockhand. `--draft`,
`--no-check`, `--type` and `--skip-notification` the earlier submit was given
carry too, each this one leaves out, and the plan says which: a flag given,
false included, is this run's own, so `--draft=false` makes it ready. Those a
ship or bump kept on the branch are read where this submit isn't given them,
and said: `Taken from what the branch's request kept: --draft, --type bugfix`;
an earlier submit's stand over them. `--draft` and `--no-check` are one choice,
so either given replaces the other kept, and the plan says so: `Given over
what the branch's request kept: --no-check replaces the kept --draft`. Where GitHub refused a ship's or serve's
submission, what it asked stays with the branch for the next attempt. Do
not create a replacement branch merely because the final confirmation did not
print. Another submission of the same fork branch, from another terminal, is
refused while one runs, and names the process; if it hangs, stop that process.
`--json` lists what is still owed under `pending`, each with why: it failed, it
awaits your answer, it may have been sent, GitHub refused it, or it couldn't be
read.

## Choose the right way through an incomplete or failed check

These choices answer different questions:

- `submit --draft`: Share work while checks are incomplete or failing. The pull
  request is a draft and shows its evidence. One already open and ready for
  review is returned to draft before anything is pushed to it; where GitHub
  refuses that, nothing is pushed, and `gh pr ready <number> --undo` does it.
- `submit --no-check`: Publish without a check. The description says it was
  submitted with `dockhand submit --no-check` and includes no check result.
  It names the releases MacPorts CI builds on and says nothing covers any
  other, so a change for another release goes out unbuilt unless a check
  built it there. It cannot be combined with `--draft`, `--accept`, or
  `--standing`.
  Where a check of the branch passed on an earlier commit, it names that check
  and its commit, says how many files changed since and that the files
  submitted were not checked, and lists every one of those files, each marked
  added, changed or removed, in a collapsed list under that sentence. Only
  files the branch itself changes are counted, and where the branch was
  moved to another master commit since the check, it says so.
- `submit --accept <port>`: Accept an eligible recorded failure, or a new port's
  lint warnings, for this commit.
- `submit --accept '<port> +variant'`: Accept a variant build's failure, or a
  new port's lint warnings in that build, by the name the table gives it,
  whatever the port's other builds did; `--accept <port>` is the port's
  default build. Where a port has only variant builds, `--accept <port>` also
  takes the one build with a failure or, where none failed, lint warnings to
  accept; where several have, it is refused and names each build to accept.
  Where one build failed and another has lint warnings, `--accept <port>`
  takes the failure, and the lint warnings need their own
  `--accept '<port> +variant'`.
  Such a port is named by its build, as `jq +docs`, wherever dockhand says
  what blocks a submission or what to accept. The submission records the
  build the name took, so a later check of the same commit that fails
  another build needs that build accepted in turn.
- `submit --accept <port> --standing`: Accept a specifically identified
  dependency-install failure across branches until its dependency version or
  image changes.
- `decide <rule> ... --because ...`: Record why an automatic-submission concern
  is acceptable for these port files. It is not build evidence.

For a failing changed port, an ordinary `--accept` needs a baseline reproducing
the same failure at the same phase in the relevant environments, for that
build: a baseline failing one variant build says nothing of another. A failed extra
from `--also` or a revision-only target can be accepted without establishing
that baseline, and a variant build beside the port's default build is an extra
too; the pull request says the cause was not established. A port that
was never built has no build failure to accept. Read the exact refusal rather
than using acceptance to stand in for missing required coverage.

A baseline is the base of the check you are explaining, not whatever master
happens to be now:

```sh
dockhand check -b jq-update --baseline
dockhand submit -b jq-update --accept jq --plan
```

Inspect the comparison before applying the same acceptance in an actual
submission. `--standing` has a narrower meaning: every relevant failure must
identify a dependency that failed to install, its version, and the environment
identity. It cannot accept an arbitrary recurring compiler or test failure. The
output explains eligibility and records what was accepted.

For a concern such as an upstream license change, use its printed rule and a
reason:

```sh
dockhand decide license-changed -p jq \
  --because "The new license is acceptable and the Portfile declares it."
```

A change that makes a port non-distributable holds as `not-distributable`, in
the words of MacPorts' own checker, the one MacPorts' builders run: `"wasi-sdk"
is not distributable because its license "llvm-exception" is not known to be
distributable, so the builders keep no binary archive of it`. Answer it the
same way, with `dockhand decide not-distributable -p wasi-sdk --because "…"`,
or fix the license line it names. One that stays non-distributable, as on
master, is a notice.

Or record what must happen before proceeding with
`--waiting "upstream's clarification"`. That waiting decision blocks ordinary
submission until replaced. Decisions lapse when the port's own files change;
editing a different port does not by itself lapse them. A concern decision does
not accept a failed build, and a failure acceptance does not explain a license
or source change. `dockhand usage unattended` develops these decisions;
`dockhand usage recovery` helps diagnose the failure first.

To share incomplete work and later request review:

```sh
dockhand submit -b jq-update --draft
# Make the remaining changes, then tidy and check them.
dockhand submit -b jq-update --ready
```

`--draft` and `--ready` are separate invocations. Ready submission requires the
evidence ordinary submit requires. The pull request is marked ready after the
push, before any reviewers are asked to review again. If GitHub's organization policy refuses
dockhand's app, dockhand can use an installed GitHub CLI signed in as the same
account to mark it ready, or prints the remaining action when it cannot.
Marking ready and asking the reviewers again are for the commit submitted:
just before each, submit reads the pull request's head, and where someone has
pushed another commit to the branch since, neither is done and submit says so.

## Continue after a reviewer responds

```sh
dockhand status --refresh -b jq-update
dockhand open -b jq-update
```

Refresh reads current review and CI observations; open shows the pull request in
the browser. A comment by someone other than you that is the conversation's
latest human word is said as a reviewer waiting, `#36300
@reneeotten commented; awaiting your response`, and puts the branch under Needs attention.
GitHub counts no review for that comment. Bots do not hide it, and your own
later comment or a later push recorded by dockhand clears the line. Edit the same tracked branch,
inspect the diff, tidy and check the new work, and submit again. The existing pull request is updated. Where a
reviewer requested changes, submit asks whether to request their review again
with the plan, before it pushes, and makes the request as the submission's last
step, after marking the pull request ready where `--ready` asked.
`submit.rerequest_review` controls that behavior; see
`dockhand usage configuration`. With nobody at the terminal to answer, the
question stays owed: status says so, nobody is asked, and the next `submit`
you run puts it to you. A no is kept, and that push isn't asked about again. If the request fails after the push, the next
`submit` of the same commit makes it, even though it pushes nothing. A request
that got no answer may have been sent, so it is never sent again; status says
which reviewers were asked and which may not have been. Each reviewer is asked
on their own, so GitHub refusing one leaves the others asked, and status gives
GitHub's words for the refusal. Your answer is for each reviewer's latest review
when you gave it: one who has reviewed again since isn't asked, and submit says
so.

While the pull request is open, status says when it may be merged under
MacPorts' maintainer policy (the MacPorts Guide, section 7.4.1). The branch's
row adds when the 72-hour maintainer timeout ends, as in `#34880 approved, CI
✓, maintainer timeout ends in 41h`, or that it has passed. `status -b` adds a
Merge section listing each port's maintainers and openmaintainer or
nomaintainer, the people mentioned in the description, the reviewers who
approved, and the timeout's end. Mentions are all status reads of who was
notified: MacPorts' bot also notifies the maintainers when the pull request
opens, in a comment status doesn't read. The timeout is counted from when the
pull request was opened. A port waits on the timeout unless it is nomaintainer,
one of its maintainers opened the pull request, or one of them approved it.
Openmaintainer does not shorten the wait for a pull request. A draft says
`draft` where the timeout would be, since no one merges a draft; once it is
ready for review, the timeout is again counted from when it was opened. That
is an approximation: the MacPorts Guide predates drafts, and status doesn't
read when a draft became ready.

Maintainers are the ones MacPorts has now: for a port master already has,
status has two readings of master, the change record a check or submission
made, which keeps the maintainers of master where the branch started or was
last rebased, and master's port index, if one is cached from an earlier
check or lookup, and it takes the newer of the two by their commits' dates;
status never builds or fetches an index for this. Where the record's is the
newer, or no index is cached, the port's line says so, as in `maintainers as
of master, 2026-10-28`. A new port's maintainers come from its change record
alone, `maintainers declared by this new port`. Where neither has them, status
says they're not read yet, and for your own branch, that
`dockhand check --plan` reads them; an adopted pull request's Portfiles
aren't evaluated for this. `status --json` gives the same facts under
`pull_request.merge`, and the detail's lines under `detail.merge`.

If the branch needs a newer master, rebase it, follow status's check advice, and
submit the result. A check on your machine is distinct from the pull request's
MacPorts CI; `retry --ci` reruns eligible failed GitHub jobs and requires the
necessary repository access. Diagnose it with `dockhand usage recovery` rather
than rerunning a local check to try to change GitHub's CI status.

After merge, use `dockhand status --refresh`, then `dockhand clean --plan`.
Cleaning, archiving unfinished work, and starting a follow-up from commits past
a merge are covered in `dockhand usage branches`.
