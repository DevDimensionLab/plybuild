# ply
A little "go help" for the Java/Kotlin developers using Maven.

Current main capability? 
Upgrade your pom.xml dependencies to latest and greatest! 

Why?
- No installs of maven-plugins required, so if you a working in a multi-repo developer environment with lots of 2party dependencies and repos, you can easily upgrade them with `ply upgrade 2party`. 
- Brings natural semantics and support for different types of dependencies to the table: Kotlin, 2party, spring-boot (curated dependencies), (other) 3party   
- Can be used as a library for other go-projects automating the upgrade process
- Easy and fast
- Brings feature to the table, not found anywhere else, stay tuned!

Heads up!
- ply rewrites your pom.xml, so make sure you have your pom.xml committed before testing out ply
- start with `ply format pom`, verify that the rewrite of the pom.xml is ok, commit, and from now on you will easily see the diff that ply introduces with ```ply upgrade <2party|3party|spring-boot|plugins|all>```
- or just use  `ply status` (no rewrite) and manually upgrade your pom.xml based on what is reported as outdated, current option if you need to keep your pom.xml formatting
  
To build and install from source, or to install a prebuilt macOS arm64 package, see [INSTALL.md](INSTALL.md).

Building from source requires [Go 1.27.4](https://go.dev/doc/install).

```shell script
  _____  _       
 |  __ \| |      
 | |__) | |_   _ 
 |  ___/| | | | |
 | |    | | |_| |
 |_|    |_|\__, |
            __/ |
           |___/ 

Usage:
  ply [command]

Available Commands:
  agent        Show remaining Codex and Claude subscription quota
  build        Builds a ply project with ply files and formatting
  capabilities Show supported workspace core read contracts
  help         Help about any command
  plugin       Plugin functionality for plybuild
  profile      Manage profiles settings for ply
  status       Status functionality for a project
  tips         Use tips to learn information faster
  upgrade      Upgrade options
  workflow     Manage agent workflows
  workspace    Manage Ply workspaces

Flags:
      --debug   turn on debug output
      --doc     open documentation website
      --force   uses default for prompts
  -h, --help    help for ply
      --json    turn on json output logging

Additional help topics:
  ply about        About ply

Use "ply [command] --help" for more information about a command.
```

## Planning repositories

Create the local planning repository `<repo-id>-plan` of a registered repository, as the plan step
of `ply repo create` does, from the repository's wrapper directory:

```shell
cd ply_projects/ply_structurizr
ply repo plan
```

The current directory must be the wrapper of exactly one repository in `ply-workspace.json`, not
counting a repository registered as planning companion of its Project; its ID names the planning
repository. The repository is made from the template `~/.agents/ply/templates/plan-repo`, committed
once on `main` and has no remote, and is registered as planning companion of the Project for that
repository. A rerun leaves an existing planning repository and registration unchanged.

Ply knows a planning repository from its registration, never from its name or from where it lies.
A planning companion names the repositories of the Project it plans for; one that names none plans
for the whole Project, and it can lie anywhere, also outside every repository wrapper:

```shell
ply workspace project companion add trainloop --role planning --path ../plans/trainloop \
  --repo trainloop-core --repo trainloop-web
```

Adding a registered companion again adds the repositories of the command and takes none away;
to take one away, remove the companion and add it again. A planning companion
already registered for the repository, or for the whole Project, is the planning repository and is
used as it is; several of them is an error. `remove-member` takes the repository out of the
repositories a companion plans for, and `move-member` gives it its new ID there. The name
`<repo-id>-plan` in the wrapper is only the name and place a new planning repository gets: when
that directory is registered as planning companion for other repositories, `ply repo plan` fails
and names the `companion add --repo` command that makes it plan for this repository too.

`ply repo create <repo> --category <category>` registers the repository with its category. It also
gives the planning repository its own private GitHub repository `<repo>-plan` and remote, and
registers it as a repository of the Project in the same wrapper, without category, and as planning
companion of the Project for the repository. A repository that a planning companion already plans
for, by naming it or by planning for the whole Project, gets no planning repository: `ply repo
create` leaves the planning steps out and names the companion.

In `project show` JSON, each element of `project.companions` has `repos`, always an array of the
repository IDs it plans for (empty for the whole Project), and `repo_id`, the ID of the repository
registered at the companion's path, or `null` when the companion is no repository of the Project.

## Workspace
Initialize the current directory as an explicit Ply workspace:

```shell script
ply workspace init
```

The command creates `.ply/workspace.yaml` with format version 1 and the canonical physical
directory path. The directory does not need to be a Git repository. Re-running the command is
safe and leaves an existing compatible marker unchanged. It does not create a Git repository or
create workflows. A workspace may lie inside another one; as with Git
repositories, every command uses the nearest `.ply` above the current directory.

To use a directory of repositories as a workspace with one Project, run from that directory:

```shell script
cd ~/github/trip
ply workspace init --discover
```

This also writes `ply-workspace.json` with one Project whose ID is the directory name (or
`--project <id>`) and whose wrapper is `.`. Each child directory holding a Git worktree root,
as `<name>` or `<name>/main`, becomes repository `<name>` with the URL of its `origin` as
`remote`. The output lists what was found and what was left out, and for each repository
without a category the command that sets it. Re-running with the same
repositories changes nothing; other repositories are a conflict. A workspace whose Projects
exist only in `.ply` is refused, because the new file would hide them.

From an initialized workspace, or any directory below it, register a project with an explicit
wrapper and any Git worktree roots; without `--repo` the project has no repositories. Each
repository needs its category as `--category <repo-id>=<category>`: `ui`, `service`, `batch`,
`library`, `contract`, `cli`, `infra`, `docs` or `other`:

```shell script
ply workspace project add ply \
  --name Ply \
  --wrapper ../ply \
  --repo ply=../ply/main \
  --category ply=cli
```

Repeat `--repo` and `--category` to register a multi-repository project:

```shell script
ply workspace project add trip \
  --name Trip \
  --wrapper ../trip \
  --repo trip-frontend=../trip/trip-frontend/main \
  --repo trip-openapi=../trip/trip-openapi/main \
  --repo trip-service=../trip/trip-service/main \
  --category trip-frontend=ui \
  --category trip-openapi=contract \
  --category trip-service=service
```

The wrapper and repository members are explicit and may be outside the workspace. Ply validates
only the nominated worktree roots. Dirty repositories are accepted, and registration performs no
discovery or Git mutation. Read registrations with `ply workspace project show <id>` and
`ply workspace project list`. These commands also accept `--format json`.
All data of a Project (backlog, backlog-archive, inbox, plans, assignments, publications,
agent-status, agent-compact) lives in `<project wrapper>/data/<category>/`; there is no configuration of these paths.
In `project show` JSON, each repository's `remote` is the URL from
`ply-workspace.json`, or `null` when no remote is defined. Ply does not infer it from Git.
Each repository's `category` is the category as written, or `null` when none is set; change it
with `ply workspace project repo-category set <id> --repo <repo-id> --category <category>`.
The same command, and `part set` for a part, also takes `--purpose` (one line on what the
repository or part is for, at most 120 characters; empty removes it) and
`--under-construction` (`=false` removes it); only the flags given change, and a new part needs
`--category`.
`ply workspace repo check` reports a repository without category (`category_missing`, not
for a planning companion) or with one outside the list (`category_unknown`), a part with a
category outside the list (`part_category_unknown`) and, for the Project, a relation with a type
outside its list (`relation_type_unknown`), a relation end or group member that is no node of
the Project (`relation_node_missing`, `group_member_missing`), a node in two groups
(`group_member_duplicated`), and a strength, area or kind outside its list
(`relation_strength_unknown`, `group_area_unknown`, `group_kind_unknown`), and a relation to an
external the Project does not define (`relation_external_missing`), and an owner that names no
agent defined in the Project (`project_owner_unknown`), each with the command that corrects it.
Reading keeps such values as written.

The owner of a Project is an agent defined in it that keeps the registration up to date.
`ply workspace project owner set <id> --agent <name>` refuses a name without a definition in the
Project and names the agents that have one; `owner remove <id>` removes it. In `project show`
JSON, `project.owner` is the name, or `null` when none is set; no owner is inferred.
`ply agent rename` renames the owner with the agent. `ply workspace project refresh <id>` shows
the owner, the result of `repo check` for the Project, the open request to the owner and when
the last one was done:

```shell script
ply workspace project owner set ply --agent plybuild-plan
ply workspace project refresh ply --format json
ply workspace project refresh ply --request --format json
```

With `--request`, when no request to the owner is open, Ply stores one message to the owner, from
`ply:project-refresh` with the ref `project-refresh:<id>`, that names the Project and the skill
`ply-project-setup`, and delivers it once as `ply agent message send` does; the command answers at
once and starts no agent or job. Looking for an open request and storing a new one hold the lock
of the Project's assignments together, so overlapping calls store one message, and only the call
that stored it delivers it. A request is open until its message is done, and pressing again until
then gives the same request with `created: false`; a new request is given as it is when the
command answers, also when the owner has already marked it done. An open request to an earlier
owner stays with that agent. The owner answers with `ply agent message reply`; a reply to
`ply:project-refresh`, or to a ply loop job (`loop:<job>`), is stored with the delivery outcome
`stored_for_ply`, never delivered, and the reply exits 0. JSON has `kind` `PlyProjectRefresh@1`,
`owner`, `check` (as `repo check --format json`: `status` `findings` when it reports deviations,
`null` when the check itself fails), `request`
(`{assignment, created, state, requested_at, taken_at, done_at, delivery: {outcome, reason, retry}}`,
`null` when none is open), `last_done_at`, `last_reply` (the ID of the owner's reply to the last
request that was done, `null` when there is none; read it with
`ply assignment show <reply-id> --project <id>`) and `error`. Without an owner, or with one that is
no agent defined in the Project, `error` is `{code, message}` with the code `owner_missing` or
`owner_unknown`, nothing is sent and the command exits 0 when the Project's assignments can be
read. An unknown Project or an unreadable assignment file exits 1 with the error on stderr and
nothing on stdout. `state`, `outcome` and `reason` are those of the message; readers accept values
they do not know.

A directory of a repository that is something else than the repository, such as the API contract
inside a service, is registered as a part with its own category, and relations say what the
repositories and parts of a Project are to each other. The type says how `--from` and `--to`
relate:

- `backend`: `--to` is the backend of `--from`.
- `contract_for`: `--from` is the contract for `--to`.
- `client_for`: `--from` is a client for `--to`.
- `infra_for`: `--from` is infrastructure for `--to`.
- `copy_of`: `--from` is a copy of `--to`.
- `runs`: `--from` runs `--to`.
- `reads`: `--from` reads `--to`.
- `shows`: `--from` shows `--to`.
- `tests_with`: `--from` tests with `--to`.
- `installs`: `--from` installs `--to`.

A node is a
repository, `<repo-id>`, or a registered part, `<repo-id>:<path>`. A relation can instead end
in an external, a node outside the Project such as a service of others, registered with an ID and
a name and given as `--to-external <id>`; it never starts in one. Groups gather nodes under an
optional name, in the area `system` or `support`, optionally of the kind `app`, and can be under
construction:

```shell script
ply workspace project part set trainloop --repo trainloop-core --path openapi --category contract
ply workspace project relation add trainloop --type contract_for --from trainloop-core:openapi --to trainloop-core
ply workspace project relation add trainloop --type backend --from trainloop-web --to trainloop-core
ply workspace project relation add trainloop --type runs --from trainloop-web --to trainloop-cli --strength loose --label 'build commands'
ply workspace project group set trainloop --group app --name Trainloop --area system --kind app --member trainloop-web --member trainloop-core
ply workspace project repo-category set trainloop --repo trainloop-web --purpose 'Plans trains in the browser' --under-construction
ply workspace project external set trainloop --external maps --name 'Map service'
ply workspace project relation add trainloop --type reads --from trainloop-core --to-external maps
ply workspace project group remove trainloop --group app
ply workspace project part remove trainloop --repo trainloop-core --path openapi
ply workspace project relation remove trainloop --type backend --from trainloop-web --to trainloop-core
```

A part must be a directory of the repository when the repository is cloned, and both nodes of a
relation must be registered in the Project. Type, from and to identify a relation; `--strength`
(`strong` or `loose`) and `--label` (one line of at most 40 characters) are optional, and
`relation add` gives the whole relation, so adding it again with other or no flags replaces them.
`group set` gives the whole group, with its members in the order given; a new group goes last, an
existing one keeps its place, and a node that is in another group is refused. `part remove` and
`remove-member` remove the relations that touch the removed node and its group membership and list
them; a group left without members stays. `move-member` keeps the parts and rewrites the relations
and group members to the new ID. An external is a node of no group, and `external remove` refuses
an external that a relation ends in and names the relations. In `project show` JSON, each
repository has `purpose` (`null` when not set) and `under_construction` (`false` when not set),
and its `parts` is an array of `{path, category, purpose, under_construction}`. `relations`,
beside `repositories`, is an array of `{type, strength, label, from, to}` where a node is
`{repo, path, external}`: `path` is `null` for a repository and `external` `null` for a
repository or part, while an external end is `{"repo": null, "path": null, "external": "<id>"}`. `strength` is the stored one, or else the default of the type (`strong` for
`backend`, `loose` for the others, `null` for an unknown type); `label` is `null` when not set.
`groups` is an array of `{group_id, name, area, kind, members, under_construction}` in registered
order, empty when there are none; `name` and `kind` are `null` when not set, and `members` are
nodes. `externals` is an array of `{id, name}` in registered order, empty when there are
none. `part remove`
JSON also has `removed_group_members`, an array of `{group_id, member}`. A part is never an
element of `repositories`.
See `schemas/read-contract/` and `ply capabilities` for independent Task filters
and versioned JSON schemas.

Retrying the same registration is idempotent. To append one member to an existing project:

```shell script
ply workspace project add-member plyapp --repo plyapp-pwa=../plyapp-pwa/main --category ui
ply workspace project show plyapp --format json
ply workspace project list --format json
```

`add-member` preserves the project name, wrapper, existing members and stored repository
locators. A known repository ID with the same physical Git common directory can be reused;
identical retries (including symlinks and linked worktrees) do not rewrite registration.
Conflicting IDs or Git identities and unavailable worktrees fail without partial membership.
This metadata operation accepts dirty repositories and paths outside the wrapper, requires no
Epic, and leaves Tasks, queues, Runs, history, Git refs and source unchanged. It does not relocate
or remove members, rebind execution, or grant cross-repository Epic support.

Adopt one existing clean worktree as the repository anchor for a workspace-owned Epic:

```shell script
ply workspace epic adopt ply-agentic-workflow-support \
  --title "Ply agentic workflow support" \
  --project ply \
  --repo ply \
  --worktree "<workspace>/ply/ply_agentic_workflow_support" \
  --ref refs/heads/ply_agentic_workflow_support \
  --expected-oid 54f3631cbea789f25a4134945c7ca16d343139df
```

Adoption records the exact physical worktree, full local branch ref, commit, tree, and Git common
directory. It performs no Git change and reserves no directory: several logical Epics may share the
same clean integration worktree and branch, for example a project's `main` checkout. Exclusivity
belongs to concrete work instead. Each Task gets its own branch and worktree, and an integration
into a shared branch blocks other Epics' base updates and preparations on that branch until it
completes. An older registration whose branch is no longer checked out remains visible as
`epic_ref_stale` history. It does not block a new adoption and gives no authority to continue old
work. When the current directory is the base of several Epics, Ply picks the one whose recorded
branch is checked out. If that is still ambiguous, it refuses and prints the exact
`--project <id> --repo <id> --epic <id>` choices.

Each Task belongs to an Epic and binds exactly one registered repository and Git common directory:

```shell script
ply workspace task create workspace-work-item-bootstrap \
  --title "Workspace-owned Epic, Task, and worktree support" \
  --description "Add explicit workspace work items and prepare a Task worktree from the Epic base." \
  --epic ply-agentic-workflow-support \
  --project ply \
  --repo ply
```

Create the Task worktree from the Epic branch's exact expected commit:

```shell script
ply workspace task worktree create workspace-work-item-bootstrap \
  --branch ply_workspace_work_item_bootstrap \
  --path "<workspace>/ply/ply_workspace_work_item_bootstrap" \
  --expected-parent-oid 54f3631cbea789f25a4134945c7ca16d343139df
```

To continue an existing committed descendant, create an ordinary Task/worktree and use
human-owned `git merge --ff-only S` with the exact selected source commit.
Task worktree adoption and `release-adoption` are removed; Epic adoption remains.

Ply persists a durable create intent before the additive branch/worktree operation. Identical
retries recover safe no-effect, matching branch-only, or exact-effect outcomes with the same IDs.
Partial or unknown effects are preserved for explicit reconciliation and are never reset, removed,
or otherwise cleaned up automatically.

Use `ply workspace epic list`, `ply workspace epic show <id>`, `ply workspace task list`, and
`ply workspace task show <id>` for human readback. Both show commands accept `--format json` for
versioned deterministic machine readback. `worktree_ready` only records a clean local bootstrap
binding: it does not start an agent, select a workflow, or grant execution authority.

Every Task reaches its registered Epic through the same operation, with or without a
Goal. Commit the Task, run `ply workspace task integrate TASK --expected-result-oid
RESULT_OID --expected-parent-oid PARENT_OID --check`, then use the returned digest with
`--apply --confirm <digest>`. The human decides when to integrate; Ply records what happened
in Git. Deliver Tasks serially per Epic and update the Epic base after each delivery.
A Task adapted by hand to an updated Epic base can be integrated from that base with
`--refresh-parent`.

Apply permits one local `ff-only` move
of the exact registered parent, including an explicitly selected `main` or `master`.
It does not fetch, push or clean worktrees.

`ply workspace task worktree retire TASK --apply` removes a delivered Task's clean
worktree and its branch once the Epic contains the branch commit. An abandoned Task
that is not integrated is removed with `ply workspace task worktree discard TASK
--expected-oid HEAD --apply`: under one hold of the Project's work lock Ply archives
the Task, records `worktree_discard` with the commit in the Task journal, removes the
clean worktree and deletes the branch while it points at `HEAD`. Commits only on the
branch are lost and Ply keeps no backup ref; the result and the journal name the
commit. Both commands only check without `--apply`, refuse uncommitted or untracked
files and a worktree Git has locked, and leave `ply workspace epic retire` free to
remove the Epic afterwards. Git removes the files of the worktree; Ply only gives
read-only directories in its `.build/`, such as those Go leaves in a module cache,
the owner's write permission first. `ply workspace task clean-build TASK` empties
`.build/` in the Task's worktree, those directories included, through the opened
directory and never follows symbolic links.

A newly created Epic may have only its creation reflog entry before integration.
A confirmed effect still requires the real result and preceding parent entries,
with the exact integration attempt marker in the reflog.

A format-1 work-item store is not integrated. A no-effect attempt can only be retried through a new check
that names `--retry-after`. Lost responses are reconciled from the durable authority, attempt,
Git state, and reflog; partial or unknown effects stop for read-only recovery control.

Format-2 `task show` presents the same integration state as check/apply in text or canonical JSON.
Top-level `next_action` er aktuell veiledning fra ferske observasjoner; `integration_result.next_action`
er historisk veiledning lagret med effekten. Lesende check eller show kan endre den første uten å endre
den siste, planen, digesten, confirmation, klassifikasjonen eller `git_changed`. Bruk `git_changed` og
top-level `next_action` for aktuell status. Tom `argv` betyr at det navngitte hinderet krever menneskelig
avklaring; det gir ikke adgang til apply. Integration v1
requires Git 2.45.0 or newer, a `sha1` or `sha256` object format, and the `files` ref backend.

Sub-tasks, additional repository anchors on an Epic, editing, rebinding, cleanup, and
WorkflowRun creation are outside the resource-binding commands. Refresh is explicit only through
`workspace epic base update`; it appends a metadata base and never moves Git refs or old worktrees. Problem and solution revisions
are recorded separately, as described below.

### Prioritize Goals

`task list` keeps its registered-Task meaning and existing `--epic` filter. The queue is a
separate, explicitly prioritized list of registered Goal references: `goal register` appends
one, `queue set` (draft `WorkspaceTaskQueueDraft@2`) orders them, and `queue list` and
`workflow status` show them. Run from the registered Epic worktree (including a
subdirectory), or supply all three target flags.

```shell
ply workspace task queue list --project ply --repo ply --epic ply-agentic-workflow-support --format json
ply workspace task queue set --file /absolute/queue.json --format json
```

### Human-owned process

Ply provides explicit workspace, Task, Git and agent-start operations. The compiled
`workflow execute`, `workflow worker`, `workflow week`, `workflow control`,
`workflow delivery`, `integration` and factory runners have been removed.
Choose and invoke the individual operations yourself. Task integration no longer
requires a selected Spec, a TaskResult, QA or an acceptance policy. Source, target,
expected commit, concurrency and uncertain-effect checks still protect Git changes.

Ply does not set Codex approval policy/reviewer or grant native project trust.
Process configuration at project/repository level is a future design direction;
no replacement process engine or configuration layer is included here.

### Preserve a problem and choose a solution

A new Task has no problem. `task problem record` records its first problem (P1) and each later
revision as an immutable record.
A problem is the need; a Spec is a proposed solution with abstract, functional and technical
parts. A readiness assessment and a human selection are separate immutable records.
Selection records the reported human claim. Worktree creation, agent start, product QA and
integration each remain separate actions.

```shell script
ply workspace task problem record explain-start-errors --file /absolute/problem.json
ply workspace task spec record explain-start-errors --file /absolute/solution-r1.json
ply workspace task spec assess explain-start-errors --file /absolute/ready-r1.json
ply workspace task spec select explain-start-errors --file /absolute/choose-r1.json
ply workspace task spec show explain-start-errors --spec explain-errors --revision 1 --format json
ply workspace task show explain-start-errors
```

The complete drafts below illustrate a Task that already has P1. Copy the exact predecessor
references from `problem show`, `spec show` and each mutation's JSON `outcome_ref`. Replace the
example hashes, WorktreeID, Git paths, OIDs and trees with those from your own readback. These
example claims are documentation data, not human approval. Write the following source files
as UTF-8 with LF line endings and a final newline; their exact hashes and sizes are included
in the corresponding drafts.

`/absolute/problem.md`:

```markdown
# Make start errors actionable

Explain the failed precondition and one safe next action.
```

`/absolute/solution.md`:

```markdown
# Explain start errors

## Purpose
Help the user understand a blocked start.

## Behavior
Show the failed precondition and one safe next action.

## Implementation
Change the error renderer only. Preserve exit codes and stored history.
No migration. Run start-error tests and inspect help. On failure, retain state.
```

`/absolute/problem.json` (replace all referenced identities with the exact prior readback):

```json
{
  "kind": "WorkspaceTaskProblemDraft@1",
  "schema_version": 1,
  "format": "json",
  "format_version": 1,
  "canonicalization": "RFC8785",
  "publication_key": "problem/p2",
  "task_id": "explain-start-errors",
  "registry_upgrade": null,
  "recorder": {
    "actor_claim": "example author",
    "control_surface": "local CLI",
    "recorded_at_utc": "2026-09-29T12:00:00Z"
  },
  "expected_previous": {
    "revision": 1,
    "manifest_sha256": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
  },
  "origin": {
    "kind": "authored"
  },
  "title": "Make start errors actionable",
  "summary": "Explain the failed precondition and one safe next action.",
  "problem_document_id": "problem",
  "documents": [
    {
      "id": "problem",
      "source": {
        "kind": "file",
        "locator": "/absolute/problem.md",
        "sha256": "sha256:6216623ed48782578b432043428c91cbc98922da756fc23474331d45fa27c33a",
        "size_bytes": 90,
        "media_type": "text/markdown",
        "git_provenance": null
      }
    }
  ],
  "sources": [],
  "claims": [],
  "deadline": null,
  "change_reason": "Clarify the user-visible need."
}
```

`/absolute/solution-r1.json` (replace all referenced identities with the exact prior readback):

```json
{
  "kind": "WorkspaceTaskSpecDraft@1",
  "schema_version": 1,
  "format": "json",
  "format_version": 1,
  "canonicalization": "RFC8785",
  "publication_key": "solution/r1",
  "task_id": "explain-start-errors",
  "registry_upgrade": null,
  "recorder": {
    "actor_claim": "example author",
    "control_surface": "local CLI",
    "recorded_at_utc": "2026-09-29T12:00:00Z"
  },
  "spec_id": "explain-errors",
  "expected_previous": null,
  "problem": {
    "revision": 2,
    "manifest_sha256": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
  },
  "title": "Explain start errors",
  "parts": {
    "abstract": {
      "state": "present",
      "reason": null,
      "documents": [
        {
          "document_id": "solution",
          "section": null
        }
      ]
    },
    "functional": {
      "state": "present",
      "reason": null,
      "documents": [
        {
          "document_id": "solution",
          "section": null
        }
      ]
    },
    "technical": {
      "state": "present",
      "reason": null,
      "documents": [
        {
          "document_id": "solution",
          "section": null
        }
      ]
    }
  },
  "documents": [
    {
      "id": "solution",
      "source": {
        "kind": "file",
        "locator": "/absolute/solution.md",
        "sha256": "sha256:3827cb23c3fe23f45e2c544a42061be969b31baf66e544ae5af7e5426a62c5aa",
        "size_bytes": 316,
        "media_type": "text/markdown",
        "git_provenance": null
      }
    }
  ],
  "supporting": [],
  "requirements": [
    {
      "id": "f-01",
      "functional_refs": [
        {
          "document_id": "solution",
          "section": null
        }
      ],
      "acceptance": "A blocked start names its failed precondition and one safe next action.",
      "verification_ids": [
        "start-errors"
      ],
      "technical_refs": [
        {
          "document_id": "solution",
          "section": null
        }
      ]
    }
  ],
  "removed_requirement_ids": [],
  "phases": [
    {
      "id": "implement",
      "purpose": "Change and verify error rendering.",
      "requirement_ids": [
        "f-01"
      ],
      "entry_criteria": [],
      "exit_criteria": [
        "Start-error tests pass."
      ],
      "verification_ids": [
        "start-errors"
      ]
    }
  ],
  "implementation_basis": {
    "project_id": "ply",
    "repo_id": "ply",
    "git_common_dir": "/absolute/ply/main/.git",
    "epic_id": "ply-agentic-workflow-support",
    "parent_worktree_id": "wt_66666666666666666666666666666666",
    "parent_ref": "refs/heads/ply_agentic_workflow_support",
    "parent_oid": "2222222222222222222222222222222222222222",
    "parent_tree": "3333333333333333333333333333333333333333",
    "start_oid": "2222222222222222222222222222222222222222",
    "start_tree": "3333333333333333333333333333333333333333"
  },
  "dependencies": [],
  "change_reason": "Record the proposed solution."
}
```

`/absolute/ready-r1.json` (replace all referenced identities with the exact prior readback):

```json
{
  "kind": "WorkspaceTaskSpecAssessmentDraft@1",
  "schema_version": 1,
  "format": "json",
  "format_version": 1,
  "canonicalization": "RFC8785",
  "publication_key": "solution/ready-r1",
  "task_id": "explain-start-errors",
  "registry_upgrade": null,
  "recorder": {
    "actor_claim": "example author",
    "control_surface": "local CLI",
    "recorded_at_utc": "2026-09-29T12:00:00Z"
  },
  "spec_id": "explain-errors",
  "spec": {
    "revision": 1,
    "manifest_sha256": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
  },
  "expected_previous_assessment": null,
  "outcome": "ready",
  "reason": "The documented solution is ready for a separate human choice.",
  "open_questions": [],
  "checks": [
    {
      "id": "acceptance_coverage",
      "outcome": "pass",
      "reason": "Reviewed against the preserved problem, solution and local basis.",
      "evidence_document_ids": []
    },
    {
      "id": "implementation_basis",
      "outcome": "pass",
      "reason": "Reviewed against the preserved problem, solution and local basis.",
      "evidence_document_ids": []
    },
    {
      "id": "problem_coverage",
      "outcome": "pass",
      "reason": "Reviewed against the preserved problem, solution and local basis.",
      "evidence_document_ids": []
    },
    {
      "id": "recovery",
      "outcome": "pass",
      "reason": "Reviewed against the preserved problem, solution and local basis.",
      "evidence_document_ids": []
    },
    {
      "id": "scope_and_phases",
      "outcome": "pass",
      "reason": "Reviewed against the preserved problem, solution and local basis.",
      "evidence_document_ids": []
    },
    {
      "id": "three_parts",
      "outcome": "pass",
      "reason": "Reviewed against the preserved problem, solution and local basis.",
      "evidence_document_ids": []
    }
  ],
  "documents": []
}
```

`/absolute/choose-r1.json` (replace all referenced identities with the exact prior readback):

```json
{
  "kind": "WorkspaceTaskSolutionSelectionDraft@1",
  "schema_version": 1,
  "format": "json",
  "format_version": 1,
  "canonicalization": "RFC8785",
  "publication_key": "solution/choose-r1",
  "task_id": "explain-start-errors",
  "registry_upgrade": null,
  "recorder": {
    "actor_claim": "example author",
    "control_surface": "local CLI",
    "recorded_at_utc": "2026-09-29T12:00:00Z"
  },
  "expected_previous_selection": null,
  "action": "select",
  "solution": {
    "spec_id": "explain-errors",
    "spec": {
      "revision": 1,
      "manifest_sha256": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    },
    "problem": {
      "revision": 2,
      "manifest_sha256": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    },
    "assessment": {
      "id": "asm_44444444444444444444444444444444",
      "manifest_sha256": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    }
  },
  "reason": "Record the explicit human choice.",
  "human_decision": {
    "actor_claim": "example human claim; replace with the actual instruction",
    "decided_at_utc": "2026-09-29T12:00:00Z",
    "source": "explicit_human_instruction",
    "statement": "Select explain-errors revision 1 for the separately authorized delivery."
  }
}
```

All new leaves accept `--format text|json`. `problem show` optionally accepts `--revision`;
`spec show` requires `--spec` and `--revision`. With an exact `--revision`, `problem show` and
`spec show` accept `--document <id>` instead of `--format` and write that preserved document's
bytes after checking them against their hash. `spec list` shows revisions and choices.
`spec withdraw --file /absolute/withdraw.json` uses the same selection draft: a new publication
key, `expected_previous_selection` from the latest event, `action="withdraw"`, `solution=null`,
and an explicit human withdrawal claim. It preserves all previous choices and starts or stops
no process.

To record r2, name r1 in `expected_previous`, keep the same `spec_id`, and use a new key.
Unchanged documents may use `source={"kind":"snapshot","manifest_sha256":"<exact prior
manifest digest>","document_id":"<prior document ID>"}` instead of a file source. A new draft
never changes the selected revision. A new problem, latest assessment, selection or withdrawal
can make the previous basis stale. Changing a problem requires a new solution revision and
human choice before another start; an old result remains historical evidence.

Imports preserve exact source bytes under the private task-content store of the Project, `<wrapper>/data/work/task-content`. The source may
later move or disappear. Reads rehash snapshots and never repair or migrate them. A repeated
publication key with identical draft content finds the original outcome before predecessor
checks or source reads; different content conflicts. After an uncertain publication, inspect
`ply workspace task publication show explain-start-errors --key solution/r1 --format json`.
An identical retry may confirm durability without creating another revision. JSON mutations
also emit their observed outcome when an error follows a possible registry replacement;
inspect that outcome together with stderr and the nonzero exit.

New stores use format 3. Existing format-1/2 registries and legacy Task results remain readable.
Creating another Task or explicitly recording a legacy Task's first problem requires the exact
current registry SHA-256: `task create --upgrade-store sha256:<64 lowercase hex>`, or
`registry_upgrade={"from_version":1,"registry_sha256":"sha256:<64 lowercase hex>"}` in the
problem draft (use 2 for format 2). Ply preserves a byte-for-byte backup and upgrades atomically.
An identical legacy create retry never fabricates P1. A legacy summary import uses
`origin={"kind":"legacy_summary_import","legacy_summary_sha256":"<canonical summary digest>"}`,
its original title/description, empty documents/sources/claims, null deadline and
`problem_document_id="problem"`; it makes no historical approval claim.

Drafts and manifests are strict JSON, at most 256 KiB each. Documents are 1 byte–4 MiB of UTF-8
text/plain or text/markdown, without BOM or NUL. Limits are 32 documents, 128 requirements,
32 phases, 32 sources and 128 claims per applicable manifest. Titles allow 128 codepoints,
summaries 2048, and reasons/acceptance 2000. Redact known secrets before import; a withheld
source can preserve a claim without preserving its bytes. No remote URL is fetched.

Task show at format 3 includes the original resource view, integration state, current problem,
choice and every historical result. Its readiness is observation, never execution authority.
For a selected Task, prepare a schema-version-2 handoff with the exact `task_spec_binding` and
all `required_inputs` from Spec show. The closure includes all four manifests and every preserved
document, with at most 96 unique documents and 64 MiB of document bytes. Additional spec/design
inputs cannot replace the selected solution. Declare every requirement's verification ID and
explicitly require a managed application/json `task-requirements` artifact in the procedure.

An explicitly supplied version-2 document basis is checked against its exact preserved
inputs under the Project/work-item locks. A Task target can also be used without a Spec
binding; its physical path, ref and Git identity are still checked. A later selection change
does not replace a supplied historical basis. Accepted start retries preserve the original slot.

A bound terminal's `task-requirements` artifact uses `WorkspaceTaskRequirementEvidence@1` with
`task_id`, `spec_id`, the exact `spec` revision reference, `result_oid`, `result_tree`, and one
`requirements` entry per selected requirement. Each entry has `id`, `outcome` (passed, failed,
not_run or unknown), sorted `verifier_ids`, sorted `artifact_ids`, and `reason`. References must
resolve in the same terminal and cannot refer to the requirement artifact itself. Missing or
non-passing functional coverage cannot produce a green Task result. Report failures honestly.

Handoff-based results retain their immutable start and supplied input basis. Direct command
receipts retain the observed command, exit, source commit and output hashes without inventing
review or QA. A later Problem or selection does not veto an explicitly chosen integration.
Recovery observes the preserved Git attempt before deciding whether any effect remains unknown.

## Task process journal

An existing Task can retain process notes and steps across several native runs.
The journal combines validated native Task, problem, solution, preparation, run,
result, human QA and integration facts with immutable self-reported contributions.
It changes no native state and authorizes no next transition.

```sh
ply workspace task journal show my-task
ply workspace task journal show my-task --view timeline
ply workspace task journal show my-task --view details --order recorded
ply workspace task journal show my-task --run trn_<digest> --actor developer-session
ply workspace task journal show my-task --format json > /absolute/snapshot.json
ply workspace task journal show my-task --snapshot /absolute/snapshot.json --view timeline
```

`show` discovers the workspace from the current directory. It never creates a
journal directory, lock, cache, receipt or repair. `--snapshot` instead validates
and renders the saved snapshot without workspace discovery, source reads or a
new observation. JSON always contains the full evidence; filters change only
`selection`. Offline rendering preserves `snapshot_id` and `as_of`.

The banner separates Transport, Reported, Technical, Human QA and Integration.
Old judgments remain attached to their exact candidate. A dirty, missing or new
candidate does not inherit an earlier pass. Coverage describes the available
sources read, not a complete work or conversation history. Missing or changed
optional sources produce explicit partial coverage and a successful readback;
an unknown Task or invalid snapshot fails.

The timeline uses a shared UTC axis and one lane per actor/run. It preserves
occurrence and registration clocks, original offsets, source sequence and
uncertainty. `No end recorded`, `Unknown time` and `Time conflict` are explicit.
Only compatible known step endpoints have durations. Parent and child intervals
and parallel lanes are never added into an active-time or productivity total.
Waiting requires an explicit waiting step with reason, dependency and next actor.
The JSON `duration_seconds` field preserves fractional seconds, including subsecond
intervals. Offline validation checks the duration against its original timestamp
evidence. Existing whole-second snapshot digests remain compatible; other journal
numeric fields retain their strict integer contract.

Most records need no JSON file. The commands give the record Ply's current time;
`--source` adds an existing file:

```sh
ply workspace task journal step start my-task --id impl --kind implementation --title 'Implement' --actor dev-1
ply workspace task journal step start my-task --id fix-1 --kind correction --parent impl --title 'Fix review finding'
ply workspace task journal step finish my-task --id fix-1 --kind correction --parent impl --title 'Fix review finding' --outcome complete
ply workspace task journal step finish my-task --id impl --kind implementation --title 'Implement' --outcome complete
ply workspace task journal note my-task --title 'Returned to coordinator' --outcome complete
```

Set `--parent` (`parent_step_id`) when a step happens inside another one, such as a
correction or review round inside an implementation; a step that follows another
has no parent. Outcomes are `pass`, `fail`, `complete`, `blocked`, `unknown`,
`deferred` and `declined`. Roles are `human`, `planner`, `developer`, `reviewer`, `observer` and
`tool`; Ply's own records use `ply`. Sources are optional for `note`,
`step_started` and `step_finished` and required for decisions and observations.
Ply keeps a copy of each source (at most 4 MiB, 16 MiB per record), so the journal
stays complete when the original is changed or removed. A reported `occurred_at`
after Ply's registration time is refused; one more than five minutes before the
same actor's previous report is marked `reported_time_out_of_order`.

A Task belongs to a plan step through its journal: `goal register` and `task create`
take `--plan PLAN-<n> --plan-step <id>`, and `ply workspace task journal link` links an
existing Task. Ply then records its own actions in the journal with `--actor` (or
`PLY_ACTOR`, else the owner of the Task's plan) and its own time. Step and note
commands without `--actor` or `PLY_ACTOR` record the agent `goal-start` started for
the Task (`<provider>:<task>`), else `unknown`; no call is refused for a missing
actor. `goal register --role reviewer` (default `developer`) gives the Task's step
and note records that role when they have no `--role`. `ply plan trace PLAN-<n>
--format json` (`PlyPlanTrace@1`) reads the plan revisions, the linked Tasks with
their role and all their journal records. A record stored with actor `unknown` gets
its actor by the same rule when the trace is read, marked `"actor_basis":
"derived"`; the journal is not changed. `goal-start` of a Task linked to a plan adds the journal commands after the
Goal in the agent's prompt, so the agent records its steps without a Goal constraint.
The plan owner records its own steps outside any Task with `ply plan journal step
start|finish PLAN-<n>` and `ply plan journal note PLAN-<n>`; `plan trace` shows them
with an empty `task_id`.

To append a record from a file, put the following in `/absolute/event.json`,
replacing the Task, source path and the source's 64 lowercase hexadecimal SHA-256.
Every field is required, including explicit `null` values and empty arrays; `ply` is
the only optional field and is written by Ply alone. The source must be an existing
physical regular file whose bytes match the digest.

```json
{
  "kind": "ply.workspace.task-journal-event-input",
  "schema_version": 1,
  "publication_key": "delivery-1:verified",
  "task_id": "my-task",
  "actor": {"id": "developer-session", "role": "developer", "session_id": "external-session-1"},
  "activity_id": "delivery-1",
  "run_binding": null,
  "occurred_at": "2026-10-03T10:00:00+02:00",
  "time_basis": {"kind": "reported", "clock": "session-clock", "precision": "second", "uncertainty": null},
  "sources": [{"locator": "/absolute/test-report.txt", "sha256": "<64-lowercase-hex-digest>"}],
  "type": "note",
  "title": "Verification completed",
  "detail": "",
  "step": null,
  "outcome": "pass",
  "candidate": null,
  "relations": [],
  "waiting": null
}
```

```sh
ply workspace task journal record my-task --file /absolute/event.json --format json
```

`detail` is empty in v1. A native `run_binding`, when present, contains all four
exact fields: `run_id`, `request_sha256`, `preparation_id`, `preparation_sha256`.
An external session uses `null` and `actor.session_id`; a matching title is not a
run binding. Actor identities and roles are self-reported metadata.

Use `step_started` and `step_finished` with the same `{id, kind, parent_step_id}`
and actor/run for an interval. Step kinds are `clarification`, `planning`,
`implementation`, `verification`, `review`, `correction`, `coordination`, and
`waiting`. An original start and finish occur at most once; another correction
round gets a new step. Relations (`responds_to`, `corrects`, `verifies`,
`supersedes`) refer to existing events in this Task. A correcting note or decision
may supersede another contribution; native judgments cannot be superseded.
Conflicting successors are retained as a conflict, not resolved by timestamp.

An observer uses the same common fields, changes `kind` to
`ply.workspace.task-journal-observation-input`, and replaces the event-specific
fields (`type` through `waiting`) with this proposal body. Replace the target with
an `event_id` returned by `record` or `show`:

```json
{
  "type": "proposal",
  "proposal_event_id": null,
  "targets": {"event_ids": ["<existing-event-id>"], "step_ids": [], "interval": null},
  "finding": "The recorded review followed verification",
  "hypothesis": "An earlier review may shorten the next correction",
  "action": "Compare the next delivery with its review evidence",
  "owner": "planner",
  "next_signal": "The next comparable delivery",
  "decision": null,
  "assessment": null
}
```

```sh
ply workspace task journal observe my-task --file /absolute/observation.json --format json
```

A follow-up names its `proposal_event_id`. A `decision` uses `accepted` or
`rejected`; `applied` requires an unconflicted accepted decision; `assessment`
requires an applied record and uses `better`, `unchanged`, `worse`, or
`inconclusive`. Facts, hypotheses and proposals remain separate. Observer claims
of success never become native Technical, Human QA or Integration judgments.

Both append commands accept one UTF-8 JSON object of at most 64 KiB, reject
duplicates and unknown fields, and share a Task-local `publication_key` namespace.
An identical canonical retry returns the same event, registration time and digest
with `created=false`, even after a source disappears. Different input conflicts.
A post-publication error reports an unknown result and the key/readback path;
retry only the contribution, not the work it describes. Records are published
atomically under a local append lock in private `task-process/v1/` storage in
the work directory of the Task's Project, `<wrapper>/data/work/`.
Sources are referenced and hashed, never executed or copied into the journal.
Do not submit transcripts, credentials, secrets or arbitrary payloads.

## Assignments

An Assignment is a short work description stored in a Project: `ASSIGNMENT-<n>`, a
title, text read byte for byte from stdin, one or more repo IDs of the Project and
optional topics. It is never changed after `add`; a correction is a new Assignment that
names the old one in its text.

```sh
printf '%s\n' 'Vis repo-tags i backlog list.' |
  ply assignment add --title 'Vis repo-tags i backlog list' --repo ply --topic backlog
ply assignment show ASSIGNMENT-7 --format json
ply assignment list
```

Without `--project` the single Project whose wrapper contains the current directory
is used. Files live in `<project wrapper>/data/assignments/`. `list` reports unreadable files under `invalid` and
still exits 0. If `add` loses its answer, run `list` and look up the title before
trying again.

An Assignment may carry refs: free-text references to other work, given with a
repeatable `--ref` on `add` and on `ply agent message send` and kept in that order,
for example `ASSIGNMENT-7`, `plyapp:ASSIGNMENT-12`, `PLAN-352 c3` or
`backlog:20261208-ddb72c6e`. Ply stores, shows and filters them and never resolves
them; what a ref means is up to the agents. `ply assignment list --ref ASSIGNMENT-7`
lists ASSIGNMENT-7 itself and every Assignment that carries that ref, compared
exactly; repeated `--ref` means all must be present, and `--view` works as usual. At
most 32 distinct refs, each one line of at most 200 characters without control
characters. A file without refs is written exactly as before.

An agent takes an Assignment before working on it and marks it done when finished.
`done` itself moves it to the archive view; there is no archive command:

```sh
ply assignment show ASSIGNMENT-7 --format json       # lifecycle.revision, e.g. 0
ply assignment take ASSIGNMENT-7 --revision 0
ply assignment done ASSIGNMENT-7                     # or: release --claim <claim>
ply assignment list --view archive                   # available (default), taken, archive, all
```

`take` uses the current Claude or Codex session label. Pass `--as` to supply a label explicitly.
`take` prints the claim used by `release`. `done` without `--claim` is for the
session that took the Assignment `--as <provider>:<session-id>`; with `--claim` the
claim decides, whoever runs the command. `--revision` is the revision
`show` just printed, so of two simultaneous takes exactly one succeeds and the other
gets `assignment_conflict`. `release --claim` makes it available again; `done` is
final, and a follow-up is a new Assignment. If the holder is gone (crash, lost
session), a human recovers it with
`ply assignment release ASSIGNMENT-7 --revoke --revision <r> --as <name> --reason <text>`;
the skill forbids agents to revoke. On `result unknown, run show`, run `show` before
retrying. The original Assignment file is never changed; the lifecycle is an
append-only record in `<assignments>/.lifecycle/ASSIGNMENT-<n>.json`. A record that
cannot be read is listed under `invalid` as `assignment_lifecycle_invalid`, its
Assignment appears in no view, and Ply refuses to change it; repair is a human task.

The skill ply-assignment lets a human start an agent session on one Assignment: the
agent reads it itself with `ply assignment show`, takes it, and marks it done or
releases it. The skill is maintained outside this repository, in
`~/.agents/skills/ply-assignment`.

Start Claude in that repository with the Assignment as the initial prompt, either
interactively, `claude "/ply-assignment ASSIGNMENT-7"`, or non-interactively. This
form was qualified with Claude Code 2.1.309, as a project skill in an isolated
workspace; add the tools the work itself needs, such as `Write`:

```sh
claude -p "/ply-assignment ASSIGNMENT-7" --setting-sources project,local \
  --output-format stream-json --verbose --max-turns 20 \
  --allowedTools "Bash(ply assignment show:*)" "Bash(ply assignment take:*)" "Bash(ply assignment done:*)" "Bash(ply assignment release:*)" "Bash(ply workspace task:*)" "Read"
```

`--setting-sources project,local` keeps an older user-level
`~/.claude/skills/ply-assignment` from replacing the project skill. The agent labels
its take `claude:<session-id>`. A run that stops after `take` but before `done` or
`release`, for example at `--max-turns`, leaves the Assignment `taken`: resume that
session with `claude -p --resume <session-id> "/ply-assignment ASSIGNMENT-7"` (same
flags), which adopts the claim by its label, or, if the session is lost, a human
revokes the claim as above.

Codex finds the same skill under `~/.agents/skills` and invokes it explicitly with `$skill-name`:
`codex '$ply-assignment ASSIGNMENT-7 --project ply'`. Single quotes keep the shell
from expanding `$`. Its default take label is `codex:<CODEX_THREAD_ID>`.

From inside Herdr, `ply agent assignment` starts one agent in a new visible tab with
that initial prompt; `--provider` is `claude` (default) or `codex`, with
`--claude-bin`/`--codex-bin` naming the executable. `--model` and `--effort`, each
optional, go to the agent CLI as with `goal-start` (Claude `--model`/`--effort`, Codex
`--model` and `-c model_reasoning_effort`); take them from `ply agent choose`:

```sh
ply agent assignment ASSIGNMENT-7 --project ply --herdr-workspace <id> --cwd <repo> --provider codex --model gpt-6.2-sol --effort medium
```

The agent gets a name in the agent register: `--label` in lower case, by default the
Assignment ID in lower case (`assignment-7`). The prompt passes it as `--name`, and the
agent gets `PLY_ACTOR=<name>`, `PLY_AGENT_STARTED_BY=ply` and, when given,
`PLY_AGENT_MODEL` and `PLY_AGENT_EFFORT`, so `ply agent hello` registers it under that
name. A label that gives no valid agent name (`Review A`) is refused before the start,
and so is a name a live agent is registered with; choose another `--label` or close
that tab. A gone post does not hold its name.

It prints JSON with `state`, the observed `agent`, `name` and `effect_unknown`. `agent_observed`
means only that Herdr saw that agent start; the skill's take and done are read with
`ply assignment show`. Never rerun an uncertain launch without inspecting its pane.

## Backlog pipeline

`ply backlog pipeline` shows where a Project's backlog items stand on their way to
production, computed from registered data at every read and never stored.

```sh
ply backlog pipeline --project ply                  # one line per item, then the counts
ply backlog pipeline --project ply --limit 5 --format json
```

The phases are `queue`, `design`, `development`, `review`, `test` and `prod`; the first
rule that holds decides. A done item is `prod` when a completed delivery names it
(`ply delivery list`: status `installed`, or `integrated` and pushed for a repository
without install), and otherwise outside the pipeline. An open item an active Epic names
is `test` while a heavy job of `ply machine run` (any `--kind`) runs or waits on this
machine in a working copy of that Epic or of a Task under it; otherwise `review` while
a live agent with role `reviewer` stands in such a working copy; otherwise `design` when
its agent's definition has `design: true`, and otherwise `development`. Every other open
item is `queue`; waiting on the owner or on another item does not move it. `review`
shows reviewer agents, not the owner's own review: `ply agent assignment --choice` with
a review choice of `ply agent choose` registers one. An item leaves `review` when its
reviewers are gone or have reported done, and is `test` only while a heavy job runs or
waits, so it falls back to the phase before. `ply backlog list --phase` is unchanged.

JSON is `PlyBacklogPipeline@1` with `project`, `observed_at`, `limit`, `counts` for all
six phases (every item, also those not listed), one flat `items` list, `sources` and
`invalid`. `items` has the `--limit` (default 10) first of `queue` by priority (10
first, without a priority last, oldest first among equals; a stored `p1`, `p2` or
`p3` from before the 1 to 10 scale counts as without a priority), every item in `design`,
`development`, `review` and `test`, and the `--limit` latest of `prod`. Each item has
`id`, `title`, `agent` (empty without one), `repos` (always a list), `phase` and
`since`: `installed_at`, or `integrated_at` without install, for `prod`; the start of
the time an Epic has named it for `design` and `development`, as `ply backlog history`
reads it; the earliest `queued_at` of its jobs for `test`; the earliest `registered_at`
of its live reviewers for `review`; for `queue` the latest of creation, reopening and the
end of the latest Epic period; `null` when not recorded. `sources` lists `epics`,
`deliveries`, `agents` (the register, Herdr and the status posts of the Project; a
reviewer stands where `ply agent list` sees it and counts only when registered in the
Project) and `machine-queue` with `status` `ok` or `unavailable` and `error`; when one
cannot be read, also when one of its posts or live job files cannot be read, the call
still answers and its items fall back to the phase before. When the backlog or the workspace
definitions (`ply-workspace.json`, which holds the agent definitions) cannot be read,
the call fails.

## Plans

A plan describes one larger piece of work so an agent and a human read the same thing:
`PLAN-<n>` with title, goal, scope, owner, `selection` (`proposal` or `selected`),
`status` (`planned`, `active`, `waiting`, `blocked`, `done` or `unknown`), summary, next
action, optional attention `{reason, who}`, details, decisions, learning,
refs, and 1 to 128 ordered steps with stable ids and optional `depends_on`. A plan
grants no mandate, starts nothing, and is never derived from Task, Assignment, Git or
agent status; refs are stored as plain data and never resolved.

```sh
ply plan add --project ply --actor ply-epic --reason 'Brukeren valgte oppdraget' < plan.json
ply plan list --project ply                       # --status <status>, --ref <text> (repeatable), --format json
ply plan show PLAN-1 --project ply                # short view; --details, --revision <r>
ply plan update PLAN-1 --project ply --revision 1 --actor ply-epic --reason 'Spec ferdig' < plan.json
ply plan step set PLAN-1 spec --project ply --actor ply-epic --reason 'Spec ferdig' --status done --result-append 'Review grønn'
ply plan history PLAN-1 --project ply
```

`add` and `update` read one complete JSON snapshot from stdin (at most 128 KiB);
unknown, case-folded or duplicate keys, `null` and trailing data are refused. To change
a plan, read it with `show --format json`, edit `.plan` and write it back with the
revision you read; a stale revision gets `plan_conflict` and writes nothing. `step set`
changes one step (`--status`, `--next`, `--result-append`, `--attention-reason` with
`--attention-who`, or `--clear-attention`) without a revision: it
reads, changes and writes under the plans lock with the checks of `update`, so changes
to other steps at the same time are kept. `waiting`,
`blocked` and `unknown` need attention, and a `done` plan needs every step done.
Use `ply workflow input ask --plan PLAN-1` or `--plan PLAN-1/review` to link a question
to plans or steps in the same Project. Repeat the flag for more links, or set the
`plans` array in a question draft. Show and list derive `waiting_questions` and
`needs_human` from the linked cards that still wait for an answer. Show also returns
`step_waiting_questions`, keyed by step ID for steps with waiting cards.
`progress` counts the steps per status in the shown revision. JSON readbacks are `PlyPlanReadback@1`,
`PlyPlanList@1` and `PlyPlanHistory@1`.

Each `PLAN-<n>.json` in `<project wrapper>/data/plans/` holds the latest plan and the
revision number, time, actor and reason for every revision. Use `show` for the latest
plan and `history` for its revision metadata. An explicit `show --revision` must match
the latest revision. Writes lock `.lock` in the plans directory and replace the file
atomically. Reads take no lock and create nothing. A file that cannot
be read is listed under `invalid` and never overwritten. A file is limited to 8 MiB
including history; beyond it `update` returns `plan_full` and keeps the file. On
`result unknown`, run `show` or `list` before writing again.

## Intelligence

Agents record what they learn in a Project as immutable posts, and read them back only
through `ply intelligence`:

```shell script
ply intelligence draft --kind observation --repo ply --activity PLAN-77/spec --role author > draft.json
# fill in the empty fields of draft.json
ply intelligence observe --file draft.json
ply intelligence observations --after obs-<uuid> --format json
ply intelligence show obs-<uuid>
```

`draft` takes its provider from the current session. Pass `--provider` to override it or to draft outside a session.

A post's `schema` is its kind: `ply.observation/v1` (`observation`) or
`ply.code-health-review/v1` (`code-health-review`). `draft` sets the ID, `recorded_at`
and the origin, and checks that `--repo` belongs to the Project; the ID and time stay
on every retry. `observe` validates the post against its schema and stores its
canonical form (sorted keys, two-space indent, raw UTF-8) without ever replacing a
post: the same post again is `already_recorded`, the same ID with other content a
conflict. Links to `obs-` IDs must point to stored posts of any kind; a `uses` link
to a knowledge post `k-<date>-<slug>` is checked for its form only. An observation is
at most 32 KiB and a code-health review 4 MiB. `observations` lists posts by
`recorded_at` and ID with `--kind`, `--repo`, `--role`, `--activity`, `--since`,
`--after` and `--links-to`; its JSON holds each whole post and the `sha256` of its
bytes. Posts live in `<project wrapper>/data/intelligence/`.

`ply intelligence knowledge [WORD...]` finds posts in the Project's curated knowledge
archive, which another repository owns. The Project names it in `ply-workspace.json`
as `"knowledge": {"repo": "<repo-id>", "path": "<directory in that repository>"}`;
without a usable pointer the answer is empty with a diagnostic and exit status 0.
Posts rank on how many distinct words hit, then on whether their scope fits `--repo`
(which filters nothing), then on where the words hit; filter with
`--theme`, `--tag`, `--status` (default `candidate,confirmed`, or `all`) and `--limit`
(default 10). Without words it lists every post by theme. Ply only reads the archive.

## Agent quota

`ply agent` shows the remaining subscription quota that Codex and Claude report
for your account on this machine, once, in the order Codex, Claude. `ply agent
--json` (or `ply --json agent`) prints one `schema_version: 1` document with a
`providers` list. It needs no Ply project, profile or workspace and changes no
settings.

```text
Codex   5-hour: 62.0% remaining (resets 2026-11-07T20:00:00Z)   Weekly: 18.0% remaining
        plan pro · observed 2026-11-07T17:59:55Z (5s ago)
Claude  not configured — configure claude-statusline-relay (see ply agent --help)
```

- Codex is read directly with a short-lived `codex app-server`
  (`account/rateLimits/read`, 15 s deadline) using the existing Codex login.
  No thread, turn or inference is started. Missing `codex` is `not_configured`.
- Claude reports quota only to its status line. The separate
  `claude-statusline-relay` stores only `five_hour`/`seven_day` in a private
  snapshot (`~/Library/Application Support/AI Usage/claude-rate-limits.json` on
  macOS, `$XDG_STATE_HOME/ai-usage/claude-rate-limits.json` on Linux; mode
  0600) and then runs your original status line command with the same input.
  The snapshot updates only while Claude Code runs and is stale after one hour.
- Statuses are `ok`, `not_configured`, `waiting`, `not_reported`, `unsupported`
  and `error`. The exit status is 1 only when a source has status `error`. A
  passed reset shows as `pending refresh`, never as full quota. Windows is
  reported as `unsupported` in this version.

One-time Claude relay setup (manual; the relay is not shipped with Ply releases
or Homebrew). From a Ply checkout, build it to a stable absolute path you choose:

```sh
go build -o /absolute/stable/path/claude-statusline-relay ./cmd/claude-statusline-relay
```

Then set `statusLine` in `~/.claude/settings.json`:

```json
{"statusLine": {"type": "command", "command": "'/absolute/stable/path/claude-statusline-relay'"}}
```

The relay renders the model, effort (when the model has one), context
percentage (with a dot, green below 20 %, yellow from 20 %, red from 30 %) and,
apart from them, the current directory. It
records the context per Claude session for `ply agent list` and compaction.
To undo, restore the previous `statusLine` (or remove it) and delete the snapshot
file. An already configured compatible AI Usage relay with the same name is
recognized for quota.
`ply agent` inspects only `~/.claude/settings.json`; project-level status line
overrides and `CLAUDE_CONFIG_DIR` are not detected and can keep the snapshot
from updating.

### Reported models

The providers report no quota per model. An agent that finds a model used up
reports it, so other agents and `ply workflow goal-start` see it:

```sh
ply quota report --provider claude --model claude-fable-5-2 --exhausted
ply quota report --provider claude --model claude-fable-5-2 --exhausted --resets-at 2026-12-07T09:00:00Z
ply quota report --provider claude --model claude-fable-5-2 --clear
```

- Reports are stored per machine in `$XDG_STATE_HOME/ply/quota-reports.json`
  (default below `~/.local/state`), one per provider and model. A new report
  replaces the earlier one, and `reporter` is `PLY_ACTOR` when it is set.
- A report holds until its `resets_at`, or until a fresh snapshot shows a
  shared weekly window that started after the report, and is then neither
  shown nor counted.
  Without `--resets-at` Ply uses the earliest future reset among the
  provider's shared windows and prints it; when none is known the command
  fails with `resets_at_unknown`. That reset can be the 5-hour one although
  the model limit follows the weekly one: report again when the model is
  still used up. `--clear` removes a report that was wrong.
- `ply agent --json` lists the reports that hold per provider under `reports`
  (`{model, exhausted, reported_at, resets_at, reporter, source:
  "agent-reported"}`; empty when none), also for a provider without snapshot.
  The text view shows one line per report under the provider:

  ```text
          claude-fable-5-2  exhausted (agent-reported 2026-12-06T14:02:00Z), resets 2026-12-06T17:00:00Z
  ```

  The measured windows, the statuses and the exit status do not change, and a
  report file that cannot be read gives a warning, never a failure.
- `ply workflow goal-start --apply` refuses a Goal whose executor model is
  reported (`quota_model_exhausted`), or whose provider has under a third of
  the other provider's rate while the other has at least 10 % left in every
  shared window (`quota_skewed`). The rate is percent left per day until the
  reset, for the provider's lowest shared window. A provider that cannot be
  read is unknown and is not compared. `--quota-override "<reason>"` starts
  anyway and records the reason in the Task journal. A review start is not
  refused for `quota_skewed`: a Task registered with `--role reviewer`, and in
  `ply agent start` an agent whose definition has role `reviewer` and names its
  provider. `ply agent list --advice` gives such a reviewer no
  `provider_not_advised` for skew. The floor and a model reported used up still
  refuse and advise against a reviewer. See `ply workflow goal-start --help`.
- `ply agent choose --level light|standard|expert --reason "<one line>"` lets
  the agent judge the task while Ply gives the numbers: Ply chooses the provider
  from quota and the model and effort from the policy's list for that provider
  and level. `--reason` is required. `--author-provider` and `--author-model`
  together make it a review by another provider, else another model of the
  author's provider, else the same at each higher level; `reason` says which.
  A `quota_skewed` provider is not chosen without an author, but can review
  another provider's work until it is at `min_remaining_percent`; `reason` then
  says `quota_skewed for development, allowed for review`. A model reported
  used up is never chosen. The JSON (`PlyAgentChoice@2`) has `level`. The default
  policy (`PlyAgentPolicy@2`, `ply agent policy show`) is an untried estimate
  to be corrected from the log:

  | Level | Claude | Codex |
  | --- | --- | --- |
  | `light` | `claude-sonnet-5-5` low | `gpt-6-luna` low |
  | `standard` | `claude-opus-5-5` medium | `gpt-6.2-sol` medium |
  | `expert` | `claude-fable-5-2` high, `claude-opus-5-5` high | `gpt-6.2-astra` high |

  A stored `PlyAgentPolicy@1` file makes `choose` fail with its filename; run
  `ply agent policy reset`. `ply agent start` and `goal-start` then use the
  default policy and warn. An agent definition's `work` is a level too; a
  definition with an older value stops only the start of that agent, with
  `run ply agent define`.
- Every choice and start is logged in `<project wrapper>/data/agent-choice/<UTC
  day>.jsonl`: `choose` in its `--project`, else the Project of the working
  directory, also a choice that found no model, with `code` (`no_provider`,
  `no_reviewer`) and without provider and model; `ply agent
  start` (also `--here`, and `--resume` without a new choice), `ply workflow
  goal-start --apply` (the Goal's executor, no level) and `ply agent assignment`
  in their own Project, when that call started the agent or sent its prompt,
  also if a later step fails; a repeat of a finished start is not logged
  (`--here` right before the agent replaces Ply). An entry has `at`,
  `event`, `by`, `target`, `level`, `reason`, `provider`, `model`, `effort`,
  `choice_reason` and `quota` per provider, and for `ply agent start`
  `seconds` (`quota`, `prepare` and `total`). A log that cannot be written gives a
  warning and stops nothing. `ply agent choose log [--name <name>] [--project
  <project>] --format json` (`PlyAgentChoiceLog@1`) lists it as `ply agent
  compact log` lists compactions, and `ply data usage` counts it.
- A new entry has an `id`; entries logged before ids have none and get no
  outcome. `ply agent choose` gives its entry's id as `choice_id`. Pass it as
  `--choice <id>` to `ply workflow goal-start --apply` or `ply agent
  assignment` and the start entry gets `choice`; an id the log does not hold
  as a choice gives a warning and stops nothing, and the start's answer is unchanged.
  When the work is done, `ply agent choose outcome <id> [--level-fit
  low|ok|high] [--model-fit low|ok|high] --reason "<one line>" [--evidence
  <ref>] [--project <project>]` logs how the choice or start turned out as an
  `outcome` entry (`ref`, `by`, `level_fit`, `model_fit`, `reason`,
  `evidence`); at least one fit is required, and an unknown id or a log that
  cannot be written is an error. Every outcome stays; the latest holds.
  `choose log` shows it as `outcome` on the entry, also with `--name`, and a
  start without a level shows the level of its choice. `--summary` adds
  `summary` with `levels` and `models`: the latest outcomes' `level_fit` per
  level and `model_fit` per model as `low`, `ok` and `high`, `unknown` where
  the entry has no level or model.
- `ply agent choose`, and `ply agent start` for a pinned provider without a
  model, rank models by capacity. A model's capacity is the lower of its
  provider's capacity and its report's remaining percent per day until
  `resets_at` (a reset under an hour ahead counts as one hour), for example
  after `ply quota report --provider claude --model claude-fable-5-2 --remaining 11`.
  Without a report it is the provider's; with an unknown provider only the
  report counts. Within a provider the model with the highest capacity is
  chosen, the policy order on ties; between providers the chosen models'
  capacities are compared. The ranking refuses nothing, and `reason` names an
  earlier policy model that was passed over or a report that limits the
  model. The JSON gives the number as `capacity_per_day` on
  `providers[].models[]`, omitted when neither part is known.

## Agent register

Every agent on this machine tells Ply who it is, and `ply agent list` joins
that with what Herdr shows and with the agents' own `ply agent-status` posts.

```shell script
ply agent hello --name ply-planner --role planner --project ply --repo ply-planner
ply agent list --format json
ply agent list --project ply
ply agent forget --actor claude:<session-id>
```

- The **name** (`^[a-z0-9][a-z0-9-]{0,63}$`) is the agent's identity: its Herdr
  tab, plan owner and `PLY_ACTOR` use it. The **session**, `claude:<session>`
  or `codex:<session>`, is the register's key and the link to Herdr. A pane
  ID is never identity; the post's `registered_pane` only decides which post
  has a pane where Herdr shows an older session (`herdr_session_stale`).
- `hello` reads the session from `CLAUDE_CODE_SESSION_ID` or `CODEX_THREAD_ID`
  (exactly one must be set) and the working directory from where it runs. The
  post is one file per session in `$XDG_STATE_HOME/ply/agents` (default below
  `~/.local/state`); `hello` again from the same session replaces it. The post
  keeps `registered_pane`, the pane in `HERDR_PANE_ID` (left out outside Herdr;
  `ply agent start` stores the pane it started in). Project
  and repo are optional, so an agent outside a Project can register. In a
  workspace `--project` and `--repo` must be registered there; outside one any
  valid ID is accepted. The answer is the post, `observed` and `deviations`,
  without the status post.
- The Herdr tab label is display only and never identifies an agent; Ply
  never writes it. Ply shows the agent's status in Herdr's sidebar instead (see
  [Status in the Herdr sidebar](#status-in-the-herdr-sidebar)).
- A post has no expiry and Ply never removes one; `forget` does.
- `list` gives each agent its post, `observed` (`pane`, `tab_id`, `tab_label`,
  `foreground_cwd`, `state`, `context_used_percent`; left out when unknown, and
  `error` when a Herdr read failed), `status` (its status post, or `null`) and `deviations`. An
  unknown state is not a deviation, and readers must accept deviations they do
  not know:

  | Deviation | When |
  | --- | --- |
  | `cwd_outside_repo` | the directory is under no path the workspace registry resolves: a Project's wrapper or companion, or a repository's path or wrapper. Herdr's `foreground_cwd` counts when there is one, else the post's `cwd` |
  | `unregistered` | Herdr answered and has a Claude or Codex agent without a post |
  | `gone` | Herdr answered and does not know the registered session |
  | `duplicate_name` | two live sessions are registered with the same name |
  | `duplicate_planner` | two live sessions are registered with role `planner` in the same project and repo |
  | `herdr_session_stale` | Herdr shows an older session in the pane this post registered from: Herdr can keep a stopped agent's session when a new one starts in the pane without its own shell in between. The newest post from the pane whose session Herdr shows nowhere takes the pane when the shown session has a post registered strictly earlier and Herdr shows it in no other pane; that older post is then `gone`. Messages, compaction and `ply agent start` follow the same lookup. Known limit: a nested `claude -p` or `codex exec` that runs `hello` in the pane, or `claude --resume` without `hello`, can take the pane until the parent runs `hello` again (or the post is removed with `ply agent forget`) |

  `hello` with role `planner` and `--project` also gives
  `planning_companion_missing` when the working directory is in a registered
  repository of the Project that is no planning companion of it. A planning
  repository is both a repository and a companion with role `planning`;
  `fixes` in the answer, and the text line, hold the command that corrects it:
  `ply workspace project companion add <project> --role planning --path <absolute path>`.
  `ply workspace repo check` reports the same deviation, with the same command,
  for each repository an agent definition with role `planner` works in.

  With `--project` only agents registered in that Project are listed;
  unregistered agents are listed only without it. A deviation is a warning:
  Ply refuses nothing because of one.
- `conversation_id` (`conv_` and 32 hex) is the agent's conversation, derived
  and never stored. The single live post with role `planner` and both project
  and repo set has the conversation of (project, repo, planner), so a planner
  keeps it across a restart with a new session. Every other agent with a
  session has the conversation of its actor. It is left out for an agent
  without a session, and for a planner post while Herdr is unavailable.
- `sources` names what `list` read, each `ok` or `unavailable` with an
  `error`: `herdr`, `workspace` and `agent-status:<project>` for every Project.
  Outside a workspace the register and Herdr are still listed; no directory is
  then judged and no status post is read. A status store that cannot be read
  is unavailable alone, and the rest is listed.
- Files that cannot be read are listed under `invalid`, as `register/<file>`
  or `agent-status/<project>/<file>`.
- `ply agent` without a subcommand is still the quota view.
- `context_used_percent` is read from the pane's status line each time `list`
  runs and is never stored: Claude's `ctx <n>%` and 100 less Codex'
  `Context <n>% left`. `ctx –`, a missing status line and a pane that cannot
  be read within half a second are unknown; panes are read in parallel, so a
  pane that hangs does not hold up the list. The text line has it after the pane, as `<n>%` or `-`.

### Status in the Herdr sidebar

Ply shows an emoji and the agent's name as Herdr's display agent of the
agent's pane (`herdr pane report-metadata <pane> --source ply --agent
<provider> --display-agent "<emoji> <name>"`), which Herdr's standard sidebar
shows under the tab. The emoji follows the agent's `role` and the state of its
own `ply agent-status` post. `ply agent-status --help` lists the table; it
lives only in `internal/agenttab`. A planner and an agent of another role never
share an emoji; a test in `internal/agenttab` fails if they do.
`restart_ready` is a planner's state: `ply agent-status set` refuses it for an
agent registered with another role. `failed` means the agent has stopped on an
error it cannot resolve itself.

`ply agent-status set --state working --for 4h` uses the current session and its registered pane.
`clear` uses the same session. Explicit `--actor` and `--pane` values take precedence.

- Ply reports only on its own events: `ply agent-status set` and `clear`,
  `ply agent hello` and `forget`, a delivered message, and a question asked
  (`ply workflow input ask`, `ply publication publish` with a question),
  answered or withdrawn; a repeated ask or withdraw that changes nothing
  writes nothing. `ply agent list` writes nothing. Herdr keeps one value
  per source, so Ply never overwrites another tool's value; Herdr shows the one
  reported last.
- A valid post is reported with `--ttl-ms` until it expires; Herdr then ends
  Ply's value and shows another source's value or its default. A waiting
  question shows `needs_answer` without a time limit until it is answered or
  withdrawn. A planner without a valid post shows 🌱 without a time limit.
  States the table has no emoji for, and `forget`, clear Ply's value.
- `--agent <provider>` limits the value to an agent of the post's provider in
  the pane.
- The pane is the one `ply agent list` binds the post to: where Herdr shows
  its session, or the pane a newer post registered from took over. A post bound
  to no pane, such as an older session another post took over, is not
  reported. `forget` clears the pane only when the register, with the post
  still in it, binds the session to that pane; otherwise Herdr's time limit
  and the next Ply event end the display.
- Only posts of this workspace count: the post's directory is under a path the
  workspace registry resolves. Nothing is reported unless the workspace and
  every status post and question inventory could be read and no register or
  status file is invalid: a state not known is no state.
- A Herdr error never stops the command. `set` and `clear` answer with
  `display` (`pane`, `text`, `cleared`, `ttl_ms`, `error`); the others write a
  failure to stderr.
- Reading the post and reporting is one step under
  `$XDG_STATE_HOME/ply/agent-display.lock`. Each Herdr call of the sync has a
  time limit of 2 s.

### Agent messages and compaction

`ply agent message send <name>` stores a message to a registered agent and types
one line naming it into the agent's terminal (see `ply agent message --help`).
An agent that is defined but has never registered gets the message stored in the
one Project that defines it, with the repo of the definition, as `not_delivered
recipient_not_running retry`; a name defined in several Projects is refused.
A message that is not delivered for a reason that passes (the recipient is busy,
blocked or not running, its input field has text, Herdr does not answer) is tried
again by `ply agent message deliver --pending`, which a `ply loop` job runs for
every Project of the workspace; `send` then prints `retry` and exits 0. After
`unknown` the line may already be typed, so Ply does not try again by itself.
`ply assignment list --undelivered [--from <name>]` shows the messages that have not
reached their recipient's terminal, and every message in `list --format json` has
`delivery` with the last outcome, reason, `last_checked_at`, `attempts` and `retry`.
`ply assignment list --view taken --from <name>` shows what was taken and is not done.

```json
{"id": "deliver-pending", "title": "Deliver waiting messages", "enabled": true,
 "schedule": "*/15 * * * *", "type": "ply", "owner": "<the agent that adds the job>",
 "args": ["agent", "message", "deliver", "--pending"], "max_duration": "10m"}
```

`--approval <hiq_id>=<option-id>` on `send` and on `ply assignment add` makes the
Assignment an order that rests on the owner's answer to a question: Ply stores it
only when the question is answered with that option (`approval_not_accepted`
otherwise), and `ply assignment show` reads the question back with the option the
owner chose, when, and the owner's comment.
`ply agent compact run <name>` types `/compact` the same way, only when Herdr shows
the agent idle or done and its input field is empty, also in a last read right
before typing, waits until it no longer works and logs the attempt in `<project wrapper>/data/agent-compact/<name>.json` of
the agent's Project. `compacted` means the context use after is lower than before;
`not_compacted` means nothing was typed, and `unknown` that `/compact` may have
been typed without that proof. Herdr has no guard at the moment of typing, so a
prompt someone else types between Ply's last check and its own line can still
come first, for a message as for `/compact`. `ply agent compact log [--name <name>] --format json`
(`PlyAgentCompactLog@1`) lists the attempts of a Project, and unreadable log files,
links included, under `invalid`; `--name` must be an agent name.

```sh
ply agent compact run plybuild-plan
ply agent compact log --project ply --format json
```

`ply agent stop <name> --project <project> [--request] --format json`
(`PlyAgentStop@1`) stops an agent defined in the Project after it has saved its
work. Without `--request` it only reads: `running`, the last request to the agent
(`request`, with the fields of `ply workspace project refresh`) and how Ply's close
ended (`close`). With `--request`, while the agent runs and no request is open, Ply
sends one message from `ply:agent-stop`, «Forbered stopp: lagre og meld klar», that
names the section «Stop requested by Ply» of the skill `agent-restart` and carries
the running session as the ref `agent-stop-session:<actor>`; the command answers
once the first delivery is tried. When that session has taken or done the message
and reports `restart_ready`, Ply runs `ply agent close --when-idle --stop-message <id>`:
the tab is closed once the agent is idle and its input field is empty, with the checks
of `--when-idle` and never `--force`, and the agent is gone as after `ply agent close`.
A message delivered after `restart_ready`, another session with the name, a request
the agent answered with `ply agent message reply`, and a request whose close is
already logged leave the tab. The outcome is the `agent_close` entry
in `ply agent choose log` with the request as its message: `close.outcome` is
`closed` or `not_closed` with the logged reason. Without a logged close, a request
the agent answered reads at once as `not_closed` `answered`, at the time of the
answer. A request done 35 minutes ago without a logged close or an answer, while the
agent runs, reads as `not_closed` `close_not_observed`; an agent gone without either
has `close: null`.

```sh
ply agent stop plybuild-plan --project ply --request --format json
```

The sender of a message and `requested_by` of a compaction follow one rule. In a
run of a `ply loop` job it is `loop:<job>`: Ply finds the job from
`PLY_LOOP_RUN_ID`, which it sets for the job's agent, in its own run records, and
records the run ID as `loop_run_id` in the compaction log. An ID that is not a
running run whose job holds its run lock, as `ply loop run` does while the agent
runs, is refused. Otherwise it is the name this session is registered with.
A job finds its messages again with the ref it sent them with:
`ply assignment list --view all --ref <ref> --project <project> --format json` gives
`to`, `from`, `state` and `done_at` of each, one Project per call.

`ply agent start` sends `/ply-agent-start <name> --project <project>` to Claude
or `$ply-agent-start <name> --project <project>` to Codex. If an earlier start
may have left a tab behind, Ply adds `--earlier-start-unknown` and warns on stderr.
The prompt includes the definition's instructions, files to read and current learning.
Ply registers the observed session and sets the role plan named by `Role plan: PLAN-n`.
For `--here` and tabs without an observed session ID, the prompt includes a filled-in
`ply agent hello` command. The launch environment supplies its model, effort, plan
and any quota override. A planner without a wake job gets an hourly one.
On `--resume`, Ply reads learning again. Changes to the bound instructions or launch
environment give `input_mismatch`.
`--print-prompt` uses the pinned provider, or the Claude form for an unpinned
definition, without reading Herdr or quota.

An agent definition may have `"design": true` (set with `ply agent define`, shown by
`ply agent definition list` and `show`, left out when false). It says the agent's work
is design; `ply backlog pipeline` shows that agent's items in work as `design`.

`ply agent definition list` and `show` write JSON only; `--format json` is accepted
and any other format is refused. A Project without definitions lists `[]`.

Agent definitions can set `space` to a Herdr workspace label. With
`--new-herdr-workspace`, Ply uses that workspace or creates it. The default
label and the tab label are the agent name.

A workspace profile selects defined agents across Projects. Save a JSON file
such as `{"id":"day","name":"Day","agents":["planner"]}` with
`ply agent profile save --file profile.json`. Use `list`, `show <id>` and
`remove <id>` under `ply agent profile` to manage the profiles.

`ply agent profile use <id>` returns once the background switch is scheduled.
It requests a saved stop from running defined agents outside the profile,
starts missing members in their configured spaces and checks finished
delegates and reviewers for closure. A running member in a different space
stays there. Read `ply agent profile status --format json` for the last
selection and the individual outcomes. A failed stop leaves the other
operations running. The switch has 35 minutes from the original selection.
If it shows `stalled`, repeating `use` with the same ID continues it.

An agent Ply starts with `ply agent start` (also `--here`), `ply workflow goal-start
--apply` or `ply agent assignment` writes below `.build/` where Git ignores `.build/`.
Ply writes no ignore rule itself. Two parts are set independently:

- In the working directory: `GOCACHE` is `<cwd>/.build/go-build`.
- In the workspace root: `TMPDIR`, `GOTMPDIR` and `CLAUDE_CODE_TMPDIR` are
  `<workspace>/.build/tmp/<id>`, a directory of the agent's own, short enough for a
  Unix socket below it. A Claude session that writes after its worktree is removed
  therefore leaves nothing where the worktree was. `<id>` is eight
  hex digits from the start: `ply agent start` and `--here` of one agent share it, a Goal
  revision has its own, and a resumed start gets the same directory. Each
  `ply agent assignment` gets a new one.

`GIT_CEILING_DIRECTORIES` is `<workspace>/.build/tmp`, so Git in a directory below it
does not find the repository above. A part whose `.build/` is
not ignored is left out after a warning; the line `.build/` in `.gitignore` enables it.

Ply removes the temp directory when the agent is done. Inside Herdr, a start records
the terminal of its agent in `<workspace>/.build/tmp/<id>.json`, and every later start
removes the directories whose terminal Herdr no longer lists. A start in this shell
(`--here`, or without a name) takes over its terminal and removes what earlier agents
left in it. A directory without such a file is kept: the agent was started outside
Herdr, or its start got no terminal. Nothing is removed when Herdr does not answer,
and a failed cleanup only warns. `--check`, `--print-prompt` and `goal-start` without
`--apply` create and remove nothing. `ply publication share` starts its agent in a
stored run and sets none of the variables.

The file also names the agent: its name (`ply agent start`), its Task (`goal-start`) or
its label (`ply agent assignment`). `ply data usage` without `--project` shows each
directory as `agent-tmp/<id>`, also an empty one, with `agent` and `agent_state`:
`present` or `gone` when Herdr on the file's socket lists the terminal or not, `unknown`
when Herdr does not answer or the file is missing or unreadable. The rest of
`<workspace>/.build/tmp` is `agent-tmp/other`, and `total` includes them all.

## Install
```shell script
PLY_GO=/absolute/go1.27.4/bin/go make install
```

## Build
```shell script
PLY_GO=/absolute/go1.27.4/bin/go make build
```

Make's Go targets run through `scripts/with-go`, which requires `PLY_GO` to be
the absolute path of a Go binary reporting the exact go.mod `toolchain` under
`GOTOOLCHAIN=local`. It puts that binary first on `PATH`, so child `go` calls
use it too, and fails before building on a missing or different Go. Use
`PLY_GO=... scripts/with-go go test ...` for direct `go test` or `go build` runs; a
first argument that is a go subcommand (`scripts/with-go test ...`) is refused with
exit 2.
An explicit `GO=<path>` bypasses the selector and is a test seam only.

Local, reproducible build output lives under `.build/` in the worktree that
owns the Makefile, also when make runs with `-f` from another directory:

- `make build` writes `.build/bin/ply`. An explicit `PLY_BUILD_OUTPUT=<path>`
  keeps its meaning: relative paths resolve from the caller's working
  directory, and the binary is written exactly there.
- `make snapshot` runs GoReleaser from the repository root and writes its
  output to `.build/dist/`.

`make clean` removes only the physical `.build/` directory of that repository
root and succeeds when it is missing, so it can be repeated after an
interrupted run. It refuses a symlinked or non-directory `.build`, tracked
files under `.build/`, and a Makefile that is not at the root of the Ply Git
repository. It does not follow symlinks out of `.build/` and does not touch
explicit `PLY_BUILD_OUTPUT` paths elsewhere, source files, Go caches, installed
binaries or release receipts. Run `make clean` before Task closeout; closeout
still rejects ignored files that remain.

Older checkouts may still contain `./ply` or `dist/` from earlier builds;
those are not removed by `make clean`.

`make compat-cli`, `make compatibility`, `test-workspace-work-items`
and `test-workspace-task-integration` targets require `PLY_ROUNDTRIP_ROOT=<dir>`
for the roundtrip scripts in `test/` (Task queue, work items and Goal delivery), and so do
`make test-quality` and `make test`, whose `test/makefile_quality_test.sh` keeps
its fake tools, caches and quality output (which `make quality` requires outside
the repository) in one `ply-makefile-quality.XXXXXX` directory: an existing,
writable, absolute directory that is not a symlink and not inside a Git
repository or Ply workspace. There is no fallback to `TMPDIR` or `/tmp`. Each
run builds the CLI and runs its journey in its own `ply-*.XXXXXX` directory
under that root, with private HOME, fixtures, helpers and Go test and build
temp files there too. The scripts share this through the sourced
`test/roundtrip_root.sh`: `roundtrip_root <label> <dir-prefix>` exits 2 with
`<label>: unsuitable PLY_ROUNDTRIP_ROOT ...` before running anything, otherwise
creates `$run_root`, points `TMPDIR`/`GOTMPDIR` into it and installs the
cleanup trap, which restores write permission with `chmod -R` (not `find`)
before removing the directory. On HUP, INT or TERM the script waits for its foreground child and
exits 129, 130 or 143. The run reports its result and any failing command
output on stdout/stderr, and removes the directory on pass, failure or
interrupt. Shared Go caches are kept, and nothing else in the root is touched.
`test/workspace_task_roundtrip_root_test.sh` checks this with a fake toolchain.
`make test` runs the same check first, through `test/roundtrip_root_check.sh`,
so an unsuitable root stops it before any other target.

`scripts/check-api-compat.sh`, `scripts/check-cli-compat.sh`, their
meta-tests `scripts/test-check-api-compat.sh` and
`scripts/test-check-cli-compat.sh`, and `scripts/test-search-replace.sh`
(`bash scripts/test-search-replace.sh`, no root variable needed) keep their work data under
`.build/compatibility/` of the physical worktree that holds the script, also
when run from another directory. They share the sourced
`scripts/compat_root.sh`: `compat_run_root <label> <dir-prefix>` exits 2 for a
symlinked or non-directory `.build` or `.build/compatibility`, otherwise
creates `$run_root` as one `<dir-prefix>.XXXXXX` directory there, points
`TMPDIR`/`GOTMPDIR` into it, exits 129, 130 or 143 on HUP, INT or TERM, and
removes that directory on pass, failure or interrupt; private Go build caches,
copied bases, fixtures and logs live in it as well. There is no fallback to
`TMPDIR` or `/tmp`, and other entries in `.build/compatibility/` are left
alone. Default reports are written to
`.build/compatibility/reports/api-report.json` and `cli-report.json`;
`.build/compatibility/reports` gets the same refusal; with
`API_COMPAT_REPORT_OUT` or `CLI_COMPAT_REPORT_OUT` set, the report is written
exactly there and that directory is neither checked nor created.
`test/cli_surface_contract_test.sh` runs `ply workspace init` and project
fixtures, which must live outside Git and Ply workspaces, so it uses
`roundtrip_root` like the roundtrip scripts: `make test-cli-surface` also
requires `PLY_ROUNDTRIP_ROOT`, and the binary, Go cache, HOME, logs and
fixtures of one run share one `ply-cli-surface.XXXXXX` directory there. A
failed assertion prints the first 80 lines of each file it checked before that
directory is removed. `scripts/compat_root_test.sh` holds `check_compat_root`,
used by both meta-tests to run copies of the checker in a fake worktree and
check the owned root, the tool temp environment, a kept neighbour, the original
exit on failure, with a failing `find` and on TERM, and the refusal of
symlinked roots and reports directories. `test/makefile_roots_test.sh` does the
same for the install and lint Makefile meta-tests and
`scripts/test-search-replace.sh`.

## Help
```shell script
ply
```

## Agent Slack notifications

`ply workflow notification` previews and stores an agent event (`agent_finished`,
`agent_stopped`, `feedback_required`) as request v4–v6. Without `--route`, Ply uses
the default `ply-log` route when configured and otherwise keeps events in the local queue.
`list --format json` includes `state` and `forwarding_state` for every item.
`show ID --format json` includes the forwarding outcome and attempt history.
A confirmed send succeeds once stored, including when Slack rejects the message.
When separately authorized, create an Incoming Webhook for that channel, put its URL in a
named environment variable such as `PLY_SLACK_WEBHOOK` using your usual secret practice,
and create a route JSON containing the variable name and a private state root, without the
URL. No global Ply configuration or native workspace is needed.

The event is a sender claim. Transport acknowledgement does not attest product
correctness, human acceptance, or that anyone read the message. Unknown outcomes cannot be
resent. Requests v1–v3 of the removed delivery process are refused; their stored records are
read as history and never sent again.

The skill ply-agent-notify, maintained outside this repository in
`~/.agents/skills/ply-agent-notify` (with its installation and diagnosis procedure in
`references/usage.md`), is the agent procedure. An authorized task adopts that procedure to preserve its return/question, preview,
apply at most once and read back through Ply. Optional questions, internal corrections
and an ending still waiting for the same answer send nothing. The same logical event
keeps its ID across restarts and port revisions. Unknown delivery never permits a new
ID, route or state root to resend. The skill provides no crash watcher.

During a separately authorized installation activity, run the installed skill's
`scripts/bootstrap.py`. Bootstrap accepts the existing
webhook from `PLY_SLACK_WEBHOOK_URL` or hidden terminal input and stores it privately
at `~/.config/ply/notifications/ply-log/webhook`. It creates
the adjacent non-secret `route.json` for `ply-log` and uses the fixed private state
root `~/.local/state/ply/agent-notifications/ply-log`.
Normal helper invocations prefer the environment, otherwise read only that named
0600 file in its 0700 directory, and pass the credential only to Ply send/check.
Invalid environment values never fall back; conflicts and unsafe files are preserved.
No webhook belongs in a prompt, argv, repository, report or ordinary log.

### Human input from an ordinary agent

`ply workflow input` lets an ordinary Claude or Codex agent publish one necessary
question (2-5 fixed choices plus Ply's `annet` («Annet»), or one exact short text) for a named activity, with an
optional existing Task, and read back one immutable answer. A configured app
discovers questions with `list`/`show` and records the answer with
`answer preview`/`apply`/`status`; the agent waits, acknowledges and reports its
use. With `answer preview`, a choice uses `--option-id` and can include an optional
comment from `--text-file`. Nothing starts or wakes an agent, and no Task is
created. The versioned contract is
[schemas/workflow-human-input-v1](schemas/workflow-human-input-v1/README.md);
the agent procedure is the ply-human-input skill, maintained outside this repository in
`~/.agents/skills/ply-human-input`.

Workspace Project/repository/Epic definitions can live outside disposable runtime data.
