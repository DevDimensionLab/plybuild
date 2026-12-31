# Human input contract v1 (`cooperative_agent_v1`)

The public contract of `ply workflow input`: an ordinary Claude or Codex agent
publishes one necessary human question; a configured consumer (the app)
discovers it, records one immutable answer and reads the agent's reported
receipt and use. Mode `cooperative_agent_v1`, `schema_version: 1`.
The former week/worker product-answer orchestration has been removed.

- [Schema](workflow-human-input-v1.schema.json) (JSON Schema 2020-12) has eight
  closed roots under `$defs`: `question_draft`, `question`, `list`, `preview`,
  `request`, `status`, `wait` and `error`.
- [Examples](examples.json) are generated from the actual commands with a fixed
  clock: every valid result with its command line and exit code, labeled
  schema-invalid values, and RFC8785 canonical request vectors.
- `ply capabilities --format json` advertises each operation below under
  `workflow_extensions` with `mode: cooperative_agent_v1`, exact `command`,
  `selectors`, `effect` and `result_schemas`. Require both the capability and
  this bundle's digests before executing a write.

Nothing here starts, wakes or resumes an agent, dispatches a provider, creates a
Task, or grants Git, process or tool authority. CLI data alone attests no
physical passkey; local CLI use keeps the OS user's existing authority.

## Operations

Flag-based `ask`, `acknowledge` and `continue` use the physical working
directory to find the workspace when `--workspace` is omitted. Other forms
require an explicit physical `--workspace`. For `answer apply` it must also
equal the request's immutable `workspace`; a mismatch is refused
(`not_recorded`, `human_input_request_mismatch`) before anything is read or
changed. Output defaults to JSON. For flag-based `ask`, `--format text`
prints `question_id QUESTION_ID` on one line on success. Other results use
the same JSON in both formats.

| Command | Effect | Result |
| --- | --- | --- |
| `ask --publication review/<run> --activity-id ID --activity-title TITLE --text TEXT --reason REASON [--project ID] [--repo ID]` | `human_input_question_publication` | `question` |
| `ask --workspace WS --file ABS_DRAFT` | `human_input_question_publication` | `question` |
| `list --workspace WS --project ID [--state S] [--changed-since TIMESTAMP] [--limit 1-20] [--cursor C]` | `read` | `list` |
| `show QUESTION_ID --workspace WS` | `read` | `question` |
| `answer preview QUESTION_ID --workspace WS --request-id ID (--option-id ID [--text-file ABS] \| --text-file ABS) [--queue]` | `read` | `preview` (contains `request`) |
| `answer apply --workspace WS --file ABS_REQUEST` | `human_input_answer_record` | `status` |
| `answer status REQUEST_ID --question-id QUESTION_ID --workspace WS` | `read` | `status` |
| `wait QUESTION_ID --workspace WS --timeout-seconds 1-600` | `read` | `wait` |
| `acknowledge QUESTION_ID [--workspace WS] [--request-id ID --request-sha256 D]` | `agent_reported_receipt` | `question` |
| `continue QUESTION_ID --summary TEXT [--workspace WS] [--request-id ID --request-sha256 D]` | `agent_reported_continuation` | `question` |
| `withdraw QUESTION_ID --workspace WS --reason TEXT` | `human_input_question_withdrawal` | `question` |

With `ask --file`, set the draft's `publication_key` to `review/<run>`.
Use the lowercase run ID of the review package in either form.

Exit and output:

- Success prints one result and exits 0. `wait` exits 0 for every outcome.
- A semantic refusal exits nonzero and prints one `error` result (or, for
  `answer apply`, a `status`). It carries the current `question` when known, so
  a refusal never invents a next actor.
- An argument error (`human_input_invalid_arguments`) exits nonzero, prints
  nothing on stdout and touches no workspace state.
- An exit code alone never proves that no earlier effect happened.
- One result is at most 4 MiB, also with every text field at its maximum.

Reads (`list`, `show`, `answer preview`, `answer status`, `wait`) create no
file, directory or lock. Writes hold one store lock only while deciding, never
while waiting.

For a choice question, flag-based `ask` takes a matching `--option ID`,
`--label LABEL` and `--consequence TEXT` for each choice. Their occurrence
order determines the displayed option order. Omit all three for a text
answer. Flag-based `ask` derives the Project and repository from registered
paths and the provider and session from the agent environment. With
`--project` or `--repo`, scope follows `publication publish`. The Project
is inferred from its wrapper when `--project` is omitted, and the whole
Project is selected when `--repo` is omitted. The physical working
directory must belong to the selected Project. Flag-based `ask` also
accepts `--task ID`, repeatable `--backlog-item ID` and repeatable `--plan PLAN-n[/step-id]`.

`acknowledge` and `continue` use the recorded answer when the request flags
are omitted. In this form `continue` records receipt as well as how the
agent used the answer. With explicit request flags, `continue` reports use
without writing a separate receipt.

## Identity and digests

- `question_id` is `hiq_` plus 32 hex characters. It is derived from
  (workspace, `project_id`, `publication_key`) and is stable across restarts
  and resumed agents.
- `question_sha256` binds the workspace, ID, key, `scope`
  (project/repo/Task/activity ID and title), `text`, `reason`, `answer_kind`,
  `options` and each nonempty link array (`backlog_items`, `plans`). Source facts and status
  observations are outside the digest. When the question is first published, its
  source records `agent_name` and `agent_project` from the registration for its
  provider and session. Unknown values are omitted. `agent_project` identifies the
  asker’s registered project even when the question is scoped to another project.
- `ask` with the same key and the same content returns the original question,
  including its original source and `created_at_utc`. Other content under the
  same key is `human_input_publication_conflict`; a changed question needs a new
  key, and the original question is kept.
- A `request` binds `purpose: human_input_answer_v1`, the workspace,
  `question_id`, `question_sha256`, `scope`, the consumer's `request_id`, the
  exact `answer` and, when present, `queue_items`.
- `binding_sha256` is the SHA-256 of the RFC8785 canonical request without
  `binding_sha256`. `request_sha256` is the SHA-256 of the complete RFC8785
  canonical request. Bind the physical confirmation to those exact bytes.
- Request identity is the pair (`question_id`, `request_id`). There is no global
  request register.

## Text and limits

Limits are in Unicode codepoints:

| Field | Limit |
| --- | --- |
| `text` (the question) | 2000 |
| `reason`, option `consequence`, `continue --summary`, `withdraw --reason` | 1000 |
| option `label` | 120 |
| `activity_title` | 160 |
| text answer or choice comment | 4000 codepoints and 16000 UTF-8 bytes |

Choice questions have 2-6 options with unique IDs and labels. Text questions
have an empty `options` array.

A draft may name up to 32 unique `backlog_items`, IDs of items in the backlog
of its `project_id` that wait on the answer. `ask` refuses an ID that is not
in that backlog (`human_input_scope_invalid`). A question always carries
`backlog_items`, an empty array when the draft named none. While a question is
`waiting_for_answer`, a `ply loop` wake job does not count its items as work
for their agent.

A draft can link up to 32 unique plan or step references with `"plans":["PLAN-1","PLAN-2/review"]`.
Each reference must exist in the question’s Project when published. The question
returns the links in order, or an empty array. Plan readbacks list the card ID
in `waiting_questions` while the question is in `waiting_for_answer`.

- Blank means empty or only Unicode whitespace, and is rejected. Invalid UTF-8,
  lone surrogate escapes, duplicate or unknown JSON members, and NUL are also
  rejected.
- Agent-written prose allows tab and newline as its only control characters.
  Labels and titles are single lines.
- A choice answer carries its option ID and an optional comment from `--text-file`.
  Its `text` is null when the comment is omitted. A text answer uses
  `--text-file` on its own. The file's bytes are stored and returned exactly as
  written, preserving whitespace, Unicode and line endings. Treat answer text
  as data, never as shell or a filename.

## Queue

`answer preview --queue` with a choice other than `avvis` (Avvis) and `annet`
(Annet) lists in the request's `queue_items` the question's `backlog_items`
that are open and have no place in the owner's queue. For `avvis`, `annet` and
a text answer `--queue` is ignored and only the answer is stored. A request
without items has no `queue_items` member. `apply` refuses `queue_items` that
are not distinct items of the question, or that come with `avvis`, `annet` or
a text answer (`human_input_request_mismatch`).

`apply` stores the answer first, with `queued_items`: the request's
`queue_items` that are open at that moment, in their order. Then it puts each
of them last in the owner's queue under the backlog lock; an item that has a
place keeps it and a done or removed item is skipped. The message and the wake
jobs follow the queue write. `queued_items` says what the answer put in the
queue, not what the queue shows later, and is an empty array for an answer
without queue.

`queue_pending` is true while the answer's `queued_items` are not all written
to the queue. When the queue write fails or is interrupted, `apply` returns
`recorded` with `queue_pending: true` and the reason
`human_input_queue_incomplete`, and exits nonzero. The answer is the
question's winner, so no other request can replace it. Applying the same
request again finishes the queue write; once it is finished, applying it again
leaves the queue as it is.

## States and next actor

`waiting_for_answer -> answered -> agent_reported_continued`.
An optional receipt records `agent_received` between answer and reported use.
`withdrawn` is terminal for an unanswered question. `next_action` concerns this
question only:

| State | Actor |
| --- | --- |
| `waiting_for_answer` | `human` |
| `answered`, `agent_received` | `agent` |
| `agent_reported_continued`, `withdrawn` | `none` |

The progress of the whole assignment and any later human steps are not tracked
here.

Receipt, continuation and withdrawal have `provenance: reported_by_agent`. They
are the agent's own reports, not native process observation, not the schema 2
`continuation_completed`, and not Task, Epic or main delivery. There is no
liveness attestation. A stopped agent is not woken; the stored answer persists
until a resumed agent reads it.

## Answer outcome and recovery

`status.state` is one of the following:

| State | Meaning | Fields |
| --- | --- | --- |
| `recorded` | This request is the question's one answer. | `request_sha256` and `winner` are set; `human_input_queue_incomplete` when its queue write is not finished. |
| `other_winner` | Another request is the answer. | `winner` names it; `human_input_request_conflict` when the same `request_id` names other bytes. |
| `not_recorded` | The question is readable and this request is not its answer. | `reasons` says why when `apply` refused it before any change. |
| `unavailable` | The question or workspace cannot be found. | |
| `unknown` | Stored state is unreadable or inconsistent. | |

`unavailable` and `unknown` are not `not_recorded` and open no new write.
Nothing is repaired silently.

- Applying the same request again is idempotent. Another request never
  overwrites the winner.
- After a lost reply, read `answer status` for the same pair.
- The same immutable request may be applied again, with fresh confirmation, only
  when all of these hold: authoritative `not_recorded`, a fresh `show` in
  `waiting_for_answer`, and no winner. Each grant permits at most one apply.
  Never create a new request to retry.
- Requests have no native expiry. Consumer passkey or page validity is separate
  and never withdraws the question.
- Questions are stored in the work directory of their project,
  `<wrapper>/data/work/human-input/v1/`. When a repository or Task leaves the
  registers, new previews and applies are refused
  (`human_input_scope_unavailable`); history stays readable and listed. When the
  project itself leaves the definitions, its questions leave the workspace with
  it: they are `human_input_not_found`, and their files stay under the wrapper.

## Discovery

`list --project ID` covers every state in immutable `question_id` order by default.
Each question's `changed_at_utc` is the latest of `created_at_utc`,
`answer.recorded_at_utc`, the time the answer's queue write finished,
`receipt.reported_at_utc`,
`continuation.reported_at_utc` and `withdrawal.withdrawn_at_utc`.

- `--changed-since` takes an RFC 3339 timestamp and includes questions whose
  `changed_at_utc` is at or after that instant. The result echoes the supplied
  value in `changed_since`, or returns `null` when the flag is absent. The
  filter can be combined with `--state`.
- `--limit` is 1-20 (default 20). Pass `next_cursor` (opaque) as `--cursor`
  with the same filters until `complete` is true.
- `complete` means the page scan finished successfully. It is not a
  transactional snapshot. A new poll starts from the beginning and also finds
  questions published meanwhile.
- A failed scan returns an `error` and no rows. A missing row never means
  withdrawn or answered.

## Publication scope

`ask` validates the following against the registers, and never creates or
rewrites a registration:

- The project is registered.
- The optional `repo_id` belongs to the project.
- The optional existing `task_id` belongs to the same project and repository,
  and then `repo_id` is required.
- `origin_cwd` is inside the project's wrapper, repositories, companions or
  registered Epic or Task worktrees.

A named activity without a Task is valid.

## Error codes

All codes start with `human_input_`:

`invalid_arguments`, `invalid_draft`, `invalid_request`, `invalid_answer`,
`scope_invalid`, `scope_unavailable`, `publication_conflict`, `not_found`,
`request_mismatch`, `request_conflict`, `already_answered`, `withdrawn`,
`not_answered`, `answer_mismatch`, `report_conflict`,
`state_invalid`, `outcome_unknown` and `queue_incomplete`.
