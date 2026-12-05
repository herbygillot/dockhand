# From first run to a pull request

Dockhand prepares MacPorts changes, checks them, and opens or updates their pull
requests. Use this page for the first run and the ordinary path from an upstream
release to a PR. The guide is embedded in the binary: `dockhand usage <topic>`
prints a complete workflow. `dockhand <command> --help` gives that command's
flags.

If you are an agent starting with only the binary, read `dockhand usage agents`
before changing an existing workspace. It explains invocation context,
machine-readable results, and unattended behavior.

## Know what Dockhand manages

Dockhand works in a clone of `macports/macports-ports`. Each change has an
ordinary Git branch, usually `dockhand/<name>`, and a separate working directory
called a worktree. A branch can change several ports and has at most one pull
request. Dockhand records its edits and checks alongside Git; the database does
not replace the files or commits.

The usual sequence is:

| Stage | What it leaves |
| --- | --- |
| `update` | Edited Portfiles, checksums, and supported dependency lists; no commit |
| `tidy` | Commits suitable for MacPorts review |
| `check` | Build results for captured files in selected environments |
| `submit` | A push to your fork and a pull request on MacPorts |

`ship` runs those stages together. A preview uses `--plan`; it does not perform
the proposed edit, build, or submission. It can still read the network and local
records to prepare the preview.

## Set up a checkout once

You need Git 2.40 or newer, a MacPorts installation, and a ports checkout. To
publish, you also need a fork of `macports/macports-ports` and a GitHub login
that can push to it. Dockhand does not install MacPorts for you.

If you already work on MacPorts, enter that checkout and keep its existing
remotes. Otherwise, fork the repository on GitHub, replace `YOUR_GITHUB_LOGIN`
below, and clone your fork:

```sh
git clone https://github.com/YOUR_GITHUB_LOGIN/macports-ports.git \
  ~/Source/macports-ports
cd ~/Source/macports-ports
git remote add upstream https://github.com/macports/macports-ports.git
dockhand setup
```

`setup` checks the tools, registers the checkout, and reports the GitHub login
and build environments it can use. When signed in, it also checks your fork's
workflow and reports whether Actions can run checks there. It finds
`port-tclsh`, `tart`, `go2port`, and
`cargo2port` on `PATH`, then in `/opt/local/bin`, so a shell whose `PATH` lacks
MacPorts' prefix, as one over SSH can, still finds them, unless `--tool`, a
variable, or `[tools]` names one: `--tool go2port=…`, `GO2PORT_BIN`, or
`go2port = "…"`. The report says which chose each. On a terminal it offers
missing setup steps. You can decline each offer. Creating a Tart image downloads
macOS and is a separate choice. `dockhand setup -y` skips the offers; it does
not silently complete every missing dependency.

Branch worktrees go under `~/Source/macports-branches` by default. To choose
another location during setup:

```sh
dockhand setup --worktrees ~/Source/port-work
```

Commands use `--tree`, then `MACPORTS_TREE`, then the current directory to find
the ports checkout. Inside one of its worktrees, Dockhand also knows which
branch is checked out. `dockhand usage branches` explains branch selection in
detail.

## Sign in and choose somewhere to build

If setup did not establish a login:

```sh
dockhand setup github
```

It uses a browser code and stores Dockhand's login in the macOS Keychain.
`--no-browser` prints the address instead. `GH_TOKEN` or `GITHUB_TOKEN` takes
precedence over a stored login; an available GitHub CLI login is another
fallback. `dockhand setup` shows the account and credential source. Git pushing
must also work through the fork's configured Git transport.

The stored login and Tart's VMs both need the login Keychain, which is locked
over SSH with nobody at the screen. `security unlock-keychain` in the same shell
unlocks it; `dockhand setup` says when it is locked, and a check whose VM is
refused for it says so once, making no further attempt.

Choose a build environment before the first real change:

- **Tart on Apple silicon:** install Tart 2.41.1 or newer if needed, then run
  `dockhand setup tart`. An older Tart is refused, at setup and before a
  check starts a VM, with how to upgrade it; `dockhand setup` says so in its
  Tart line, naming the Tart it found, as an older one earlier on `PATH`
  is the usual cause. This prepares an image of this Mac's release. The
  default `minmax` build profile uses Tart guests, this Mac's release alone
  until `dockhand setup tart <release>` adds others; it does not install the
  port into your everyday prefix. The first time, macOS asks whether your
  terminal app may find devices on the local network. Allow it: Tart's
  guests are on that network, and dockhand can't reach them otherwise. If
  you declined, turn it on for that app in System Settings › Privacy &
  Security › Local Network.
- **GitHub Actions:** enable Actions in your fork. `--on github` pushes a
  temporary branch of the check's own, `dockhand-check/<commit>-<check ID>`,
  and runs MacPorts' workflow there. Each check of a commit has its own
  branch. Dockhand removes it once the run is read or the check's attempts
  end, including a finished cancel. `dockhand clean` and the daily cleanup
  retry a settled check's removal if it was interrupted or refused; a
  branch moved since its recorded push stays.
- **A MacPorts prefix on this Mac:** `--on local` builds among the active ports
  in the configured prefix, `/opt/local` by default. It changes that
  installation during the check and restores its active versions afterward. Read
  `dockhand usage checks` before choosing it.

For a persistent default other than Tart, define a profile. For example, add
this to `~/.dockhand/config.toml` to use your fork's Actions:

```toml
[build]
default = "fork-ci"
unattended = "fork-ci"

[build.profiles]
fork-ci = { provider = "github" }
```

Merge examples into an existing file rather than repeating TOML table headers.
`dockhand config` shows the settings it read. See `dockhand usage configuration`
for profiles, paths, and other defaults.

## Take an existing port through the whole workflow

From your registered checkout, choose a port with a newer upstream release.
These examples use `jq`; substitute your port.

```sh
dockhand status
dockhand ship jq --plan
dockhand ship jq
```

The plan identifies the change and branch. The real run updates the port, shapes
its commits, checks it, then pushes and opens or updates its PR. On a terminal,
`ship` asks once before proceeding. Without a terminal, invoking `ship` is
consent to proceed under its unattended holds; `--yes` has that behavior too.

Watch the stage results. A hold, failed build, or unsupported edit can stop the
branch before submission. Completed work is retained. Inspect the named branch
with `dockhand status -b BRANCH`, follow its printed next action, and use
`dockhand usage recovery` when the reason is unfamiliar. A second
`ship -b BRANCH` resumes that branch instead of starting its work again.

Use `--to commit` or `--to check` when you want `ship` to stop before
publishing. If you explicitly choose a provider, for example
`dockhand ship jq --on github`, its check builds there.

## Inspect each stage yourself

For a change you want to review before committing, use the stages directly:

```sh
dockhand update jq --new
dockhand path -p jq
```

The update prints the exact branch name and changed files. Enter its worktree;
when several branches involve jq, use the exact printed name with
`dockhand path BRANCH` instead of `-p jq`:

```sh
cd "$(dockhand path -p jq)"
dockhand diff
dockhand impact
dockhand tidy --plan
dockhand tidy
dockhand check --head
dockhand submit --plan
dockhand submit
```

For a port on the github PortGroup, the update leaves its source as it is,
except that a port on GitHub's tarball moves to GitHub's archive of the tag.
Where the release carries its own source archive, one that holds what the
repository has at the tag (its build files, the paths the Portfile names, and
for a port cloned with Git, every submodule), the update says so, a notice
that holds nothing: "release 2.5.0's mindforger_2.5.0_tarball.tgz carries the
source, doc, and deps/cmark-gfm; update --source releases, run instead of this
update, fetches it". The move belongs to the update that changes the version:
once the port is at that version, `--source releases` doesn't move it yet.
`--source releases` makes that move, refusing where the release's archive
doesn't qualify, and `--source choose` takes it where it qualifies, else
GitHub's archive for a port on GitHub's tarball, a port cloned for its
submodules staying on its clone. The update says a move, and the commit's
body and the pull request say it too. `--source keep` moves nothing, and
`--source archive` asks for GitHub's archive; `[update] source` sets any of
these for every update.

For a port that lists its crates (`cargo.crates`) or Go modules
(`go.vendors`), the update regenerates the list from the new source's
`Cargo.lock` or `go.sum`. Where the new version's source ships no `Cargo.lock`
and `cargo.update` is off, the update still writes the version, checksums and
patches, leaves `cargo.crates` and `cargo.crates_github` as they were, byte for
byte, and holds as `crates-unlocked`: the list may not match the new version.
The finding names the directories holding a `Cargo.toml` and, where the list is
declared in a variant's body, the variant and whether the default variants
include it, since a check builds only those. Regenerate the list by hand before
submitting. With `cargo.update` on, or with a `Cargo.lock` only somewhere other
than worksrcdir or above it, the update refuses, naming each lock it found. An
update to the version the port is already at says so: `jq is already at 1.8.1`.

When the new source has a `Cargo.lock`, update also holds if a local package's
locked version differs from the version in its `Cargo.toml`; a version inherited
from `[workspace.package]` is resolved. A patchfile that touches `Cargo.lock`
suppresses this hold and is reported as a patched lock. This check catches a
lock stale in a package's own version, not one stale only in dependency
requirements.

`diff` shows the change; `impact` shows the changed ports and dependents worth
checking, and, where ports.macports.org answers, whether MacPorts' builders
built each changed port on each macOS release. `tidy` makes the commits.
`check --head` checks those committed files. `submit --plan` now previews the
actual submission, including the check evidence and holds. `submit` performs
the push and PR operation. If you edit files after checking, check the
resulting files again; eligible unchanged builds can be reused.

This worktree context matters: a plain `check` there captures working files,
whereas naming a branch from elsewhere can select its committed head or require
an explicit capture choice. See `dockhand usage checks` for working, staged, and
committed captures.

## Follow the PR and finish the branch

```sh
dockhand status --refresh
dockhand open -p jq
```

Status shows reviews, CI, and what needs you, and, while the PR is open, when
MacPorts' maintainer policy lets it be merged. `dockhand console` keeps the
branches current in a table the terminal's size, with keys that run logs, check,
tidy, and submit on the row selected; `console --plain` prints status once and
then each event as a line. `open` opens the PR when there is one. Make requested
changes in the same branch, tidy and check them, then submit again. See
`dockhand usage publishing` for amending, rebasing, drafts, and accepted
failures.

After a merge, inspect cleanup before removing branch worktrees and other
eligible leftovers:

```sh
dockhand clean --plan
dockhand clean
```

The real cleanup asks on a terminal; a script must explicitly request the
removal with `--yes`. Read the plan first: a worktree it removes goes with
its ignored files, which the plan doesn't list.

## Choose the next workflow

| Read | When you need it |
| --- | --- |
| `dockhand usage branches` | Find, start, adopt, rebase, restore, or retire a branch |
| `dockhand usage hand-edits` | Edit a Portfile yourself, refresh checksums, or rebuild dependents |
| `dockhand usage checks` | Choose files, targets, tests, build environments, and retained guests |
| `dockhand usage publishing` | Shape commits, assess readiness, submit, and respond to reviews |
| `dockhand usage recovery` | Diagnose a hold, failed check, interruption, or stale result |
| `dockhand usage batches` | Select and update many ports without losing track of partial work |
| `dockhand usage unattended` | Run `bump`, background checks, or the persistent `serve` process |
| `dockhand usage new-port` | Create and finish a Portfile for a project MacPorts does not have |
| `dockhand usage review` | Inspect or check someone else's pull request |
| `dockhand usage agents` | Use structured output, explicit context, and isolated scratch state |
| `dockhand usage configuration` | Set profiles, holds, service defaults, paths, and retention |
