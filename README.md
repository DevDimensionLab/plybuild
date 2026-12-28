# ply

`ply` is the command line that agents and the plyapp app use to work together in a
Ply workspace. It keeps the shared state of the work and gives people and agents the
same commands to read and change it.

- **Workspaces, Projects, Epics and Tasks:** register repositories, group them in
  Projects, and give each piece of work its own worktree.
- **Plans and Assignments:** write plans with steps, and hand an agent a written
  Assignment that it takes, works on and marks done.
- **Backlog:** keep items with priority, type, notes, attachments and a pipeline from
  planning to delivery.
- **Agents and messages:** define agents, start them with a fitting provider and model,
  let them report their status, and send messages between them.
- **Loop jobs:** run recurring jobs that start agents on a schedule or on demand.
- **Deliveries:** squash an approved Epic onto its target branch, install and push it.
- **Machine:** run heavy commands through a queue so the machine is not overloaded.

### Backlog pipeline

`ply backlog pipeline --project <project> --format json` reports the phases in
order as planning, queue, design, development, review, test and prod. The
`planning` array contains one entry per live planner with an unexpired
`working` or `waiting_background` status, provided the planner has neither a
live worker nor an assigned item in design, development, review or test.
`counts.planning` gives the number of entries.

Each entry gives `agent`, `plan` with `project` and `id`, `title` and `since`.
The registered plan supplies the title of its sole active step, or the plan
title when it has zero or more than one active step. Both `plan` and `title`
are null when the registered plan is absent, finished or unreadable. A plan
in an unknown project is unreadable. The `plans` source is always present
and reports `unavailable` if any plan lookup fails. `since` is the time the
agent reported its status. The array is empty when no planner qualifies.

## Install

Build and install from source with [Go 1.27.4](https://go.dev/doc/install):

```shell
git clone https://github.com/DevDimensionLab/plybuild.git
cd plybuild
PLY_GO=/absolute/go1.27.4/bin/go make install
ply version --format json
```

`PLY_GO` is the absolute path of a Go binary that reports Go 1.27.4.

To install a prebuilt macOS arm64 package, see [INSTALL.md](INSTALL.md).

## Commands

Run `ply --help` for the full list and `ply <command> --help` for each command's
subcommands and flags.

| Command | What it does |
| --- | --- |
| `ply workspace` | Manage workspaces, Projects, Epics, Tasks and worktrees, and read attention, overview and journal |
| `ply repo` | Create, clone, initialize and remove the local repositories of a Project |
| `ply plan` | Add, update, show, list and trace the plans of a Project |
| `ply assignment` | Add, show, list, take, release and finish the Assignments of a Project |
| `ply backlog` | Read, append to and set status, priority, type and notes on backlog items |
| `ply agent` | Define, start, choose, list, message, compact, stop and close agents |
| `ply agent-status` | Set, clear and list the status agents report about themselves |
| `ply workflow` | Start a Goal in its Task worktree, read workflow status and trace, and handle human input and notifications |
| `ply loop` | Manage project jobs, run one job and list recent runs |
| `ply delivery` | Accept an approved Epic onto its target branch, revert a delivery and list deliveries |
| `ply intelligence` | Record and read what agents learn in a Project |
| `ply publication` | Publish, list, show, share and withdraw runs that other applications deliver |
| `ply inbox` | Store and read an owner's conversations in a Project |
| `ply machine` | Read machine load and run heavy commands in a queue |
| `ply quota` | Read the quota history of this machine and report a used-up model |
| `ply data` | Read how much data Ply and its agents have stored |
| `ply issues` | Read issues from configured sources |
| `ply github` | Read what Ply needs from GitHub and create its repositories |
| `ply gcp` | Read what Ply needs from Google Cloud |
| `ply capabilities` | Show the supported workspace core read contracts |
| `ply version` | Identify this executable without reading a workspace |

## Examples

Read the registered work and what needs a human:

```shell
ply workflow status --json
ply workspace attention
ply workspace overview
```

Work through the backlog:

```shell
ply backlog list
ply backlog show <item-id>
ply backlog priority <item-id> 7
```

Start an agent on an Assignment, limited to the commands the Assignment lifecycle needs:

```shell
claude \
  --allowedTools "Bash(ply assignment show:*)" "Bash(ply assignment take:*)" "Bash(ply assignment done:*)" "Bash(ply assignment release:*)" "Bash(ply workspace task:*)" "Read"
```

Send a message to another agent (the text comes from stdin) and run a heavy job through the queue:

```shell
ply agent message send <agent-name> --title '<title>' < message.txt
ply machine run --kind <name> -- <command>
```

Use `--commit` when publishing a review for a commit on the repository's target branch.

```shell
ply publication publish --project agents --repo dot-agents --category review \
  --dir out --entry review.md --title 'Review' --commit dot-agents@OID
```

Repeat `--commit` to link several commits. Each repo ID must belong to the
selected Project, and each commit must be reachable from the target branch of
that repo's registered remote. Ply fetches the remote tip if it is missing
locally. This form publishes without a question and accepts `--backlog-item`.
JSON from `publication list` and
`publication show` includes `commits` when links are present. Each entry has
`repo`, the full `oid`, and Git's committer time in `committed_at` (RFC 3339).
Publication cleanup retains these runs.

## Claude status line

To show the model, context usage and working directory in Claude Code, build the
relay from the Ply checkout. Put the Go version listed under [Install](#install)
on your PATH and choose a permanent absolute path for the binary.

```sh
go build -o /absolute/stable/path/claude-statusline-relay ./cmd/claude-statusline-relay
```

Set `statusLine` in `~/.claude/settings.json`, substituting the path you chose.

```json
{"statusLine": {"type": "command", "command": "'/absolute/stable/path/claude-statusline-relay'"}}
```

## Build and test

```shell
PLY_GO=/absolute/go1.27.4/bin/go make build
PLY_GO=/absolute/go1.27.4/bin/go make test
```
